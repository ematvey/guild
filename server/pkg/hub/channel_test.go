package hub_test

import (
	"context"
	"encoding/json"
	"testing"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/hub"
)

func TestFeedForwarder_ChannelsHydrationSyncAndLiveNotify(t *testing.T) {
	ctx := context.Background()
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	resetBus := db.SetDefaultBus(b)
	t.Cleanup(resetBus)

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	channelID := crypto.UUIDv7()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{
		ConnID:  "conn-chan-alice",
		UserID:  aliceID,
		OrgID:   orgID,
		Sink:    aliceSink,
		Surface: "work",
	}
	aliceUser := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	aliceMember.SetUser(aliceUser)
	liveHub.RegisterMember(aliceMember)
	defer liveHub.UnregisterMember(aliceID, "conn-chan-alice")

	bobSink := hub.NewSocketSink("work", nil)
	bobMember := &hub.LiveMember{
		ConnID:  "conn-chan-bob",
		UserID:  bobID,
		OrgID:   orgID,
		Sink:    bobSink,
		Surface: "work",
	}
	bobUser := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}
	bobMember.SetUser(bobUser)
	liveHub.RegisterMember(bobMember)
	defer liveHub.UnregisterMember(bobID, "conn-chan-bob")

	controlSink := hub.NewSocketSink("control", nil)
	controlMember := &hub.LiveMember{
		ConnID:  "conn-chan-control",
		UserID:  aliceID,
		OrgID:   orgID,
		Sink:    controlSink,
		Surface: "control",
	}
	controlMember.SetUser(&auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "admin"})
	liveHub.RegisterMember(controlMember)
	defer liveHub.UnregisterMember(aliceID, "conn-chan-control")

	feed := hub.NewFeedForwarder(liveHub, nil, nh, hub.SnapshotProviders{}, nil)
	feed.SetChannelListProvider(func(_ context.Context, oid, _ string) (json.RawMessage, error) {
		if oid != orgID {
			return json.RawMessage("[]"), nil
		}
		return json.RawMessage(`[{"id":"` + channelID + `","name":"general"}]`), nil
	})
	feed.SetChannelStateProvider(func(_ context.Context, _, _, cid string) (json.RawMessage, json.RawMessage, bool, error) {
		if cid != channelID {
			return nil, nil, false, context.Canceled
		}
		return json.RawMessage(`{"id":"` + channelID + `","name":"general"}`),
			json.RawMessage(`[{"id":"` + crypto.UUIDv7() + `","channel_id":"` + channelID + `","seq":1,"body":"hello"}]`),
			false,
			nil
	})
	feed.SetChannelMessageProvider(func(_ context.Context, _, _, cid string, afterSeq int64) (json.RawMessage, error) {
		if cid != channelID || afterSeq != 1 {
			return json.RawMessage("[]"), nil
		}
		return json.RawMessage(`[{"id":"` + crypto.UUIDv7() + `","channel_id":"` + channelID + `","seq":2,"body":"world"}]`), nil
	})
	feed.Start()
	defer feed.Close()

	// 1. Sync Alice into channelID: receives channel_list (hydration), sync_begin, channel_state, sync_done.
	if err := feed.SyncMember(ctx, aliceMember, aliceUser, hub.SyncRequest{ChannelID: channelID}); err != nil {
		t.Fatalf("SyncMember(alice): %v", err)
	}
	items, _, _, _, _, _ := aliceSink.Drain()
	var sawList, sawBegin, sawState, sawDone bool
	for _, it := range items {
		switch it.Frame.Type {
		case "channel_list":
			sawList = true
		case "sync_begin":
			if it.Frame.ChatID == channelID {
				sawBegin = true
			}
		case "channel_state":
			sawState = true
		case "sync_done":
			if it.Frame.ChatID == channelID {
				sawDone = true
			}
		}
	}
	if !sawList || !sawBegin || !sawState || !sawDone {
		t.Fatalf("expected channel_list, sync_begin, channel_state, sync_done; got list=%v begin=%v state=%v done=%v",
			sawList, sawBegin, sawState, sawDone)
	}
	if got := aliceSink.CurrentChannelView(); got != channelID {
		t.Fatalf("CurrentChannelView = %q, want %q", got, channelID)
	}

	// Control surface should NOT receive channel_list.
	feed.PushWorkspaceSnapshot(ctx, controlMember, controlMember.CurrentUser())
	ctrlItems, _, _, _, _, _ := controlSink.Drain()
	for _, it := range ctrlItems {
		if it.Frame.Type == "channel_list" || it.Frame.Type == "channel_state" || it.Frame.Type == "channel_messages" {
			t.Fatalf("control socket received disallowed channel frame %q", it.Frame.Type)
		}
	}

	// 2. guild_channels notification pushes channel_list to connected work sockets.
	if err := db.Notify(ctx, nil, "guild_channels", `{"org_id":"`+orgID+`","channel_id":"`+channelID+`"}`); err != nil {
		t.Fatalf("db.Notify(guild_channels): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_channels): %v", err)
	}
	bobItems, _, _, _, _, _ := bobSink.Drain()
	var bobSawList bool
	for _, it := range bobItems {
		if it.Frame.Type == "channel_list" {
			bobSawList = true
		}
	}
	if !bobSawList {
		t.Fatalf("expected bob to receive channel_list on guild_channels notify")
	}
	aliceSink.Drain()

	// 3. guild_channel_messages pushes channel_messages ONLY to sockets viewing channelID,
	// and refreshes channel_list for all connected org members.
	if err := db.Notify(ctx, nil, "guild_channel_messages", `{"org_id":"`+orgID+`","channel_id":"`+channelID+`","seq":2}`); err != nil {
		t.Fatalf("db.Notify(guild_channel_messages): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_channel_messages): %v", err)
	}
	aliceItems, _, _, _, _, _ := aliceSink.Drain()
	var aliceSawMsgs, aliceSawListRefresh bool
	for _, it := range aliceItems {
		if it.Frame.Type == "channel_messages" && it.Frame.ChannelID == channelID {
			aliceSawMsgs = true
		}
		if it.Frame.Type == "channel_list" {
			aliceSawListRefresh = true
		}
	}
	if !aliceSawMsgs || !aliceSawListRefresh {
		t.Fatalf("expected alice to receive channel_messages and channel_list; got msgs=%v list=%v",
			aliceSawMsgs, aliceSawListRefresh)
	}

	bobItems, _, _, _, _, _ = bobSink.Drain()
	var bobSawMsgs, bobSawListRefresh bool
	for _, it := range bobItems {
		if it.Frame.Type == "channel_messages" {
			bobSawMsgs = true
		}
		if it.Frame.Type == "channel_list" {
			bobSawListRefresh = true
		}
	}
	if bobSawMsgs {
		t.Fatalf("bob is not viewing channelID and must not receive channel_messages")
	}
	if !bobSawListRefresh {
		t.Fatalf("expected bob to receive channel_list refresh for unread count")
	}
}

func TestFeedForwarder_ChannelTasksSyncAndLiveNotify(t *testing.T) {
	ctx := context.Background()
	b, _ := bustest.Start(t)
	nh := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(nh.Close)
	if err := nh.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
	resetBus := db.SetDefaultBus(b)
	t.Cleanup(resetBus)

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	channelID := crypto.UUIDv7()
	taskID := crypto.UUIDv7()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{
		ConnID:  "conn-tasks-alice",
		UserID:  aliceID,
		OrgID:   orgID,
		Sink:    aliceSink,
		Surface: "work",
	}
	aliceUser := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	aliceMember.SetUser(aliceUser)
	liveHub.RegisterMember(aliceMember)
	defer liveHub.UnregisterMember(aliceID, "conn-tasks-alice")

	bobSink := hub.NewSocketSink("work", nil)
	bobMember := &hub.LiveMember{
		ConnID:  "conn-tasks-bob",
		UserID:  bobID,
		OrgID:   orgID,
		Sink:    bobSink,
		Surface: "work",
	}
	bobUser := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}
	bobMember.SetUser(bobUser)
	liveHub.RegisterMember(bobMember)
	defer liveHub.UnregisterMember(bobID, "conn-tasks-bob")

	controlSink := hub.NewSocketSink("control", nil)
	controlMember := &hub.LiveMember{
		ConnID:  "conn-tasks-control",
		UserID:  aliceID,
		OrgID:   orgID,
		Sink:    controlSink,
		Surface: "control",
	}
	controlMember.SetUser(&auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "admin"})
	liveHub.RegisterMember(controlMember)
	defer liveHub.UnregisterMember(aliceID, "conn-tasks-control")

	tasksPayload := json.RawMessage(`[{"id":"` + taskID + `","channel_id":"` + channelID + `","title":"Triage backlog","status":"queued"}]`)

	feed := hub.NewFeedForwarder(liveHub, nil, nh, hub.SnapshotProviders{}, nil)
	feed.SetChannelStateProvider(func(_ context.Context, _, _, cid string) (json.RawMessage, json.RawMessage, bool, error) {
		if cid != channelID {
			return nil, nil, false, context.Canceled
		}
		return json.RawMessage(`{"id":"` + channelID + `","name":"general"}`),
			json.RawMessage(`[]`),
			false,
			nil
	})
	feed.SetChannelTasksProvider(func(_ context.Context, _, _, cid string) (json.RawMessage, error) {
		if cid != channelID {
			return json.RawMessage(`[]`), nil
		}
		return tasksPayload, nil
	})
	feed.Start()
	defer feed.Close()

	// 1. Sync Alice into channelID: channel_tasks is sent after channel_state inside sync_begin..sync_done.
	if err := feed.SyncMember(ctx, aliceMember, aliceUser, hub.SyncRequest{ChannelID: channelID}); err != nil {
		t.Fatalf("SyncMember(alice): %v", err)
	}
	items, _, _, _, _, _ := aliceSink.Drain()
	beginIdx, stateIdx, tasksIdx, doneIdx := -1, -1, -1, -1
	for i, it := range items {
		switch it.Frame.Type {
		case "sync_begin":
			if it.Frame.ChatID == channelID {
				beginIdx = i
			}
		case "channel_state":
			stateIdx = i
		case "channel_tasks":
			if it.Frame.ChannelID == channelID && string(it.Frame.Tasks) == string(tasksPayload) {
				tasksIdx = i
			}
		case "sync_done":
			if it.Frame.ChatID == channelID {
				doneIdx = i
			}
		}
	}
	if beginIdx < 0 || stateIdx < 0 || tasksIdx < 0 || doneIdx < 0 {
		t.Fatalf("expected sync_begin, channel_state, channel_tasks, sync_done; got indices begin=%d state=%d tasks=%d done=%d",
			beginIdx, stateIdx, tasksIdx, doneIdx)
	}
	if !(beginIdx < stateIdx && stateIdx < tasksIdx && tasksIdx < doneIdx) {
		t.Fatalf("expected order sync_begin < channel_state < channel_tasks < sync_done; got %d < %d < %d < %d",
			beginIdx, stateIdx, tasksIdx, doneIdx)
	}

	// 2. Live guild_channel_tasks notify pushes channel_tasks ONLY to work sockets viewing channelID.
	tasksPayload = json.RawMessage(`[{"id":"` + taskID + `","channel_id":"` + channelID + `","title":"Triage backlog","status":"in_progress"}]`)
	if err := db.Notify(ctx, nil, "guild_channel_tasks", `{"org_id":"`+orgID+`","channel_id":"`+channelID+`"}`); err != nil {
		t.Fatalf("db.Notify(guild_channel_tasks): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_channel_tasks): %v", err)
	}

	aliceItems, _, _, _, _, _ := aliceSink.Drain()
	var aliceSawTasks bool
	for _, it := range aliceItems {
		if it.Frame.Type == "channel_tasks" && it.Frame.ChannelID == channelID && string(it.Frame.Tasks) == string(tasksPayload) {
			aliceSawTasks = true
		}
	}
	if !aliceSawTasks {
		t.Fatalf("expected alice to receive updated channel_tasks on guild_channel_tasks notify")
	}

	bobItems, _, _, _, _, _ := bobSink.Drain()
	for _, it := range bobItems {
		if it.Frame.Type == "channel_tasks" {
			t.Fatalf("bob is not viewing channelID and must not receive channel_tasks")
		}
	}

	ctrlItems, _, _, _, _, _ := controlSink.Drain()
	for _, it := range ctrlItems {
		if it.Frame.Type == "channel_tasks" {
			t.Fatalf("control socket must not receive channel_tasks")
		}
	}
}
