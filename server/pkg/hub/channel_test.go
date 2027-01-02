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
	projectID := crypto.UUIDv7()
	taskID := crypto.UUIDv7()
	standaloneTaskID := crypto.UUIDv7()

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

	// Second work socket for Alice (not viewing channelID) to verify per-user deduplication.
	aliceSink2 := hub.NewSocketSink("work", nil)
	aliceMember2 := &hub.LiveMember{
		ConnID:  "conn-tasks-alice-2",
		UserID:  aliceID,
		OrgID:   orgID,
		Sink:    aliceSink2,
		Surface: "work",
	}
	aliceMember2.SetUser(aliceUser)
	liveHub.RegisterMember(aliceMember2)
	defer liveHub.UnregisterMember(aliceID, "conn-tasks-alice-2")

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

	tasksPayload := json.RawMessage(`[{"id":"` + taskID + `","channel_id":"` + channelID + `","project_id":null,"title":"Triage backlog","status":"queued"}]`)
	globalTasksPayload := json.RawMessage(`[{"id":"` + taskID + `","channel_id":"` + channelID + `","project_id":null,"title":"Triage backlog","status":"in_progress"},{"id":"` + standaloneTaskID + `","channel_id":null,"project_id":"` + projectID + `","title":"Audit release","status":"queued"}]`)

	globalQueryCount := make(map[string]int)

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
	feed.SetChannelTasksProvider(func(_ context.Context, _, uid, cid string) (json.RawMessage, error) {
		if cid == "" {
			globalQueryCount[uid]++
			return globalTasksPayload, nil
		}
		if cid != channelID {
			return json.RawMessage(`[]`), nil
		}
		return tasksPayload, nil
	})
	feed.Start()
	defer feed.Close()

	// 1. Sync Alice into channelID: global channel_tasks is hydrated on connect AND
	// channel-scoped channel_tasks is sent after channel_state inside sync_begin..sync_done.
	if err := feed.SyncMember(ctx, aliceMember, aliceUser, hub.SyncRequest{ChannelID: channelID}); err != nil {
		t.Fatalf("SyncMember(alice): %v", err)
	}
	items, _, _, _, _, _ := aliceSink.Drain()
	beginIdx, stateIdx, tasksIdx, doneIdx := -1, -1, -1, -1
	var sawGlobalOnHydrate bool
	for i, it := range items {
		switch it.Frame.Type {
		case "sync_begin":
			if it.Frame.ChatID == channelID {
				beginIdx = i
			}
		case "channel_state":
			stateIdx = i
		case "channel_tasks":
			if it.Frame.ChannelID == "" && string(it.Frame.Tasks) == string(globalTasksPayload) {
				sawGlobalOnHydrate = true
			}
			if it.Frame.ChannelID == channelID && string(it.Frame.Tasks) == string(tasksPayload) {
				tasksIdx = i
			}
		case "sync_done":
			if it.Frame.ChatID == channelID {
				doneIdx = i
			}
		}
	}
	if !sawGlobalOnHydrate {
		t.Fatalf("expected global channel_tasks snapshot during connect hydration")
	}
	if beginIdx < 0 || stateIdx < 0 || tasksIdx < 0 || doneIdx < 0 {
		t.Fatalf("expected sync_begin, channel_state, channel_tasks, sync_done; got indices begin=%d state=%d tasks=%d done=%d",
			beginIdx, stateIdx, tasksIdx, doneIdx)
	}
	if !(beginIdx < stateIdx && stateIdx < tasksIdx && tasksIdx < doneIdx) {
		t.Fatalf("expected order sync_begin < channel_state < channel_tasks < sync_done; got %d < %d < %d < %d",
			beginIdx, stateIdx, tasksIdx, doneIdx)
	}

	// 2. Live guild_channel_tasks notify with channel_id pushes channel-scoped channel_tasks
	// to work sockets viewing channelID AND global (channel_id: null) channel_tasks to all
	// connected work sockets in the org, querying once per user.
	globalQueryCount[aliceID] = 0
	globalQueryCount[bobID] = 0
	tasksPayload = json.RawMessage(`[{"id":"` + taskID + `","channel_id":"` + channelID + `","project_id":null,"title":"Triage backlog","status":"in_progress"}]`)
	if err := db.Notify(ctx, nil, "guild_channel_tasks", `{"org_id":"`+orgID+`","channel_id":"`+channelID+`","project_id":"","task_id":"`+taskID+`"}`); err != nil {
		t.Fatalf("db.Notify(guild_channel_tasks): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_channel_tasks): %v", err)
	}

	aliceItems, _, _, _, _, _ := aliceSink.Drain()
	var aliceSawChannelTasks, aliceSawGlobalTasks bool
	for _, it := range aliceItems {
		if it.Frame.Type != "channel_tasks" {
			continue
		}
		if it.Frame.ChannelID == channelID && string(it.Frame.Tasks) == string(tasksPayload) {
			aliceSawChannelTasks = true
		}
		if it.Frame.ChannelID == "" && string(it.Frame.Tasks) == string(globalTasksPayload) {
			rawJSON, err := json.Marshal(it.Frame)
			if err != nil {
				t.Fatalf("marshal global channel_tasks: %v", err)
			}
			var decoded map[string]json.RawMessage
			if err := json.Unmarshal(rawJSON, &decoded); err != nil {
				t.Fatalf("unmarshal global channel_tasks: %v", err)
			}
			if string(decoded["channel_id"]) != "null" {
				t.Fatalf("expected global channel_tasks channel_id=null, got %s", string(decoded["channel_id"]))
			}
			aliceSawGlobalTasks = true
		}
	}
	if !aliceSawChannelTasks || !aliceSawGlobalTasks {
		t.Fatalf("expected alice to receive both channel-scoped and global channel_tasks; got channel=%v global=%v",
			aliceSawChannelTasks, aliceSawGlobalTasks)
	}

	alice2Items, _, _, _, _, _ := aliceSink2.Drain()
	var alice2SawGlobalTasks bool
	for _, it := range alice2Items {
		if it.Frame.Type == "channel_tasks" {
			if it.Frame.ChannelID != "" {
				t.Fatalf("alice2 is not viewing channelID and must not receive channel-scoped channel_tasks")
			}
			if string(it.Frame.Tasks) == string(globalTasksPayload) {
				alice2SawGlobalTasks = true
			}
		}
	}
	if !alice2SawGlobalTasks {
		t.Fatalf("expected alice2 to receive global channel_tasks")
	}
	if globalQueryCount[aliceID] != 1 {
		t.Fatalf("expected global ChannelTasks query to be deduplicated once per user for alice, got %d", globalQueryCount[aliceID])
	}

	bobItems, _, _, _, _, _ := bobSink.Drain()
	var bobSawGlobalTasks bool
	for _, it := range bobItems {
		if it.Frame.Type == "channel_tasks" {
			if it.Frame.ChannelID != "" {
				t.Fatalf("bob is not viewing channelID and must not receive channel-scoped channel_tasks")
			}
			if string(it.Frame.Tasks) == string(globalTasksPayload) {
				bobSawGlobalTasks = true
			}
		}
	}
	if !bobSawGlobalTasks {
		t.Fatalf("expected bob to receive global channel_tasks on guild_channel_tasks notify")
	}

	ctrlItems, _, _, _, _, _ := controlSink.Drain()
	for _, it := range ctrlItems {
		if it.Frame.Type == "channel_tasks" {
			t.Fatalf("control socket must not receive channel_tasks")
		}
	}

	// 3. Live guild_channel_tasks notify for a project/standalone task (channel_id: null)
	// pushes ONLY global (channel_id: null) channel_tasks to all connected work sockets.
	globalQueryCount[aliceID] = 0
	globalQueryCount[bobID] = 0
	if err := db.Notify(ctx, nil, "guild_channel_tasks", `{"org_id":"`+orgID+`","channel_id":null,"project_id":"`+projectID+`","task_id":"`+standaloneTaskID+`"}`); err != nil {
		t.Fatalf("db.Notify(guild_channel_tasks standalone): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_channel_tasks standalone): %v", err)
	}

	aliceItems, _, _, _, _, _ = aliceSink.Drain()
	aliceSawChannelTasks, aliceSawGlobalTasks = false, false
	for _, it := range aliceItems {
		if it.Frame.Type != "channel_tasks" {
			continue
		}
		if it.Frame.ChannelID != "" {
			aliceSawChannelTasks = true
		} else if string(it.Frame.Tasks) == string(globalTasksPayload) {
			aliceSawGlobalTasks = true
		}
	}
	if aliceSawChannelTasks || !aliceSawGlobalTasks {
		t.Fatalf("expected alice to receive only global channel_tasks for standalone task; got channel=%v global=%v",
			aliceSawChannelTasks, aliceSawGlobalTasks)
	}
	if globalQueryCount[aliceID] != 1 || globalQueryCount[bobID] != 1 {
		t.Fatalf("expected 1 global query per user, got alice=%d bob=%d", globalQueryCount[aliceID], globalQueryCount[bobID])
	}

	bobItems, _, _, _, _, _ = bobSink.Drain()
	bobSawGlobalTasks = false
	for _, it := range bobItems {
		if it.Frame.Type == "channel_tasks" && it.Frame.ChannelID == "" && string(it.Frame.Tasks) == string(globalTasksPayload) {
			bobSawGlobalTasks = true
		}
	}
	if !bobSawGlobalTasks {
		t.Fatalf("expected bob to receive global channel_tasks for standalone task")
	}

	ctrlItems, _, _, _, _, _ = controlSink.Drain()
	for _, it := range ctrlItems {
		if it.Frame.Type == "channel_tasks" {
			t.Fatalf("control socket must not receive global channel_tasks")
		}
	}
}

func TestFeedForwarder_ChannelMentionsAndWorkspaceSync(t *testing.T) {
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
	boardID := crypto.UUIDv7()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{
		ConnID:  "conn-mentions-alice",
		UserID:  aliceID,
		OrgID:   orgID,
		Sink:    aliceSink,
		Surface: "work",
	}
	aliceUser := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	aliceMember.SetUser(aliceUser)
	liveHub.RegisterMember(aliceMember)
	defer liveHub.UnregisterMember(aliceID, "conn-mentions-alice")

	bobSink := hub.NewSocketSink("work", nil)
	bobMember := &hub.LiveMember{
		ConnID:  "conn-mentions-bob",
		UserID:  bobID,
		OrgID:   orgID,
		Sink:    bobSink,
		Surface: "work",
	}
	bobUser := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}
	bobMember.SetUser(bobUser)
	liveHub.RegisterMember(bobMember)
	defer liveHub.UnregisterMember(bobID, "conn-mentions-bob")

	controlSink := hub.NewSocketSink("control", nil)
	controlMember := &hub.LiveMember{
		ConnID:  "conn-mentions-control",
		UserID:  aliceID,
		OrgID:   orgID,
		Sink:    controlSink,
		Surface: "control",
	}
	controlMember.SetUser(&auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "admin"})
	liveHub.RegisterMember(controlMember)
	defer liveHub.UnregisterMember(aliceID, "conn-mentions-control")

	mentionsPayload := json.RawMessage(`[{"id":"` + crypto.UUIDv7() + `","channel_id":"` + crypto.UUIDv7() + `","channel_name":"general","message_id":"` + crypto.UUIDv7() + `","author_label":"Bob","excerpt":"@alice check this","created_at":"2026-01-02T12:35:00Z"}]`)
	boardsPayload := json.RawMessage(`[{"id":"` + boardID + `","board_key":"ENG","name":"Engineering"}]`)

	feed := hub.NewFeedForwarder(liveHub, nil, nh, hub.SnapshotProviders{
		Boards: func(_ context.Context, _ string) (json.RawMessage, error) {
			return boardsPayload, nil
		},
	}, nil)
	feed.SetChannelMentionsProvider(func(_ context.Context, _, uid string) (json.RawMessage, error) {
		if uid == aliceID {
			return mentionsPayload, nil
		}
		return json.RawMessage(`[]`), nil
	})
	feed.Start()
	defer feed.Close()

	// 1. Connect hydration pushes channel_mentions to work sockets, not control.
	feed.PushWorkspaceSnapshot(ctx, aliceMember, aliceUser)
	aliceItems, _, _, _, _, _ := aliceSink.Drain()
	var aliceSawMentions bool
	for _, it := range aliceItems {
		if it.Frame.Type == "channel_mentions" && string(it.Frame.Mentions) == string(mentionsPayload) {
			aliceSawMentions = true
		}
	}
	if !aliceSawMentions {
		t.Fatalf("expected alice to receive channel_mentions on workspace snapshot")
	}

	feed.PushWorkspaceSnapshot(ctx, controlMember, controlMember.CurrentUser())
	ctrlItems, _, _, _, _, _ := controlSink.Drain()
	for _, it := range ctrlItems {
		if it.Frame.Type == "channel_mentions" || it.Frame.Type == "workspace_sync" {
			t.Fatalf("control socket must not receive %q", it.Frame.Type)
		}
	}

	// 2. Targeted guild_channel_mentions notify pushes only to the mentioned user(s).
	if err := db.Notify(ctx, nil, "guild_channel_mentions", `{"org_id":"`+orgID+`","user_ids":["`+aliceID+`"]}`); err != nil {
		t.Fatalf("db.Notify(guild_channel_mentions): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_channel_mentions): %v", err)
	}
	aliceItems, _, _, _, _, _ = aliceSink.Drain()
	aliceSawMentions = false
	for _, it := range aliceItems {
		if it.Frame.Type == "channel_mentions" && string(it.Frame.Mentions) == string(mentionsPayload) {
			aliceSawMentions = true
		}
	}
	if !aliceSawMentions {
		t.Fatalf("expected alice to receive targeted channel_mentions notify")
	}
	bobItems, _, _, _, _, _ := bobSink.Drain()
	for _, it := range bobItems {
		if it.Frame.Type == "channel_mentions" {
			t.Fatalf("bob was not targeted and must not receive channel_mentions")
		}
	}

	// 3. guild_workspace_sync pushes board snapshot data to all work sockets in the org.
	if err := db.Notify(ctx, nil, "guild_workspace_sync", `{"org_id":"`+orgID+`","resource":"boards","entity_id":"`+boardID+`"}`); err != nil {
		t.Fatalf("db.Notify(guild_workspace_sync): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_workspace_sync): %v", err)
	}
	for name, sink := range map[string]*hub.SocketSink{"alice": aliceSink, "bob": bobSink} {
		items, _, _, _, _, _ := sink.Drain()
		var sawSync bool
		for _, it := range items {
			if it.Frame.Type == "workspace_sync" && it.Frame.Resource == "boards" && it.Frame.EntityID == boardID && string(it.Frame.Data) == string(boardsPayload) {
				sawSync = true
			}
		}
		if !sawSync {
			t.Fatalf("expected %s to receive workspace_sync(boards, %s) with snapshot data", name, boardID)
		}
	}
	ctrlItems, _, _, _, _, _ = controlSink.Drain()
	for _, it := range ctrlItems {
		if it.Frame.Type == "workspace_sync" {
			t.Fatalf("control socket must not receive workspace_sync")
		}
	}
}

func TestFeedForwarder_SharedInternalThreadLiveFanoutForNonAdmin(t *testing.T) {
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
	aliceID := crypto.UUIDv7() // owner of internal swarm thread
	bobID := crypto.UUIDv7()   // non-admin teammate authorized to view shared thread
	carolID := crypto.UUIDv7() // non-admin teammate NOT authorized
	chatID := crypto.UUIDv7()

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)
	liveHub.ChatOwnerLookup = func(_ context.Context, cid string) (string, string, bool) {
		if cid == chatID {
			return orgID, aliceID, true
		}
		return "", "", false
	}
	liveHub.CanViewChat = func(_ context.Context, oid, uid, role, cid string) bool {
		if oid != orgID || cid != chatID {
			return false
		}
		return uid == aliceID || uid == bobID || role == "admin"
	}

	register := func(connID, uid string) *hub.SocketSink {
		sink := hub.NewSocketSink("work", nil)
		sink.SetView(chatID)
		m := &hub.LiveMember{
			ConnID:  connID,
			UserID:  uid,
			OrgID:   orgID,
			Sink:    sink,
			Surface: "work",
		}
		m.SetUser(&auth.User{ID: uid, OrgID: orgID, Role: "member"})
		liveHub.RegisterMember(m)
		t.Cleanup(func() { liveHub.UnregisterMember(uid, connID) })
		return sink
	}

	aliceSink := register("conn-shared-alice", aliceID)
	bobSink := register("conn-shared-bob", bobID)
	carolSink := register("conn-shared-carol", carolID)

	feed := hub.NewFeedForwarder(liveHub, nil, nh, hub.SnapshotProviders{}, nil)
	feed.Start()
	defer feed.Close()

	// 1. Live streaming delta reaches owner Alice and authorized non-admin Bob, not Carol.
	liveHub.OnLiveDelta(chatID, crypto.UUIDv7(), "delta", "hello teammate")
	for name, sink := range map[string]*hub.SocketSink{"alice": aliceSink, "bob": bobSink} {
		items, _, _, _, _, _ := sink.Drain()
		var sawLive bool
		for _, it := range items {
			if it.Frame.Type == "live_frame" && it.Frame.ChatID == chatID {
				sawLive = true
			}
		}
		if !sawLive {
			t.Fatalf("expected %s to receive live_frame on shared internal thread", name)
		}
	}
	carolItems, _, _, _, _, _ := carolSink.Drain()
	if len(carolItems) != 0 {
		t.Fatalf("unauthorized carol must not receive live_frame, got %d frames", len(carolItems))
	}

	// 2. guild_chat_status fans out to authorized non-admin Bob viewing chatID, not Carol.
	if err := db.Notify(ctx, nil, "guild_chat_status", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`","chat_id":"`+chatID+`","generating":true}`); err != nil {
		t.Fatalf("db.Notify(guild_chat_status): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_chat_status): %v", err)
	}
	for name, sink := range map[string]*hub.SocketSink{"alice": aliceSink, "bob": bobSink} {
		items, _, _, _, _, _ := sink.Drain()
		count := 0
		for _, it := range items {
			if it.Frame.Type == "chat_status" && it.Frame.ChatID == chatID && it.Frame.Generating != nil && *it.Frame.Generating {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("expected %s to receive exactly 1 chat_status frame, got %d", name, count)
		}
	}
	carolItems, _, _, _, _, _ = carolSink.Drain()
	if len(carolItems) != 0 {
		t.Fatalf("unauthorized carol must not receive chat_status, got %d frames", len(carolItems))
	}

	// 3. guild_context_usage fans out to authorized non-admin Bob viewing chatID, not Carol.
	if err := db.Notify(ctx, nil, "guild_context_usage", `{"org_id":"`+orgID+`","user_id":"`+aliceID+`","chat_id":"`+chatID+`","tokens":4096,"context_limit":128000}`); err != nil {
		t.Fatalf("db.Notify(guild_context_usage): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_context_usage): %v", err)
	}
	for name, sink := range map[string]*hub.SocketSink{"alice": aliceSink, "bob": bobSink} {
		items, _, _, _, _, _ := sink.Drain()
		count := 0
		for _, it := range items {
			if it.Frame.Type == "context_usage" && it.Frame.ChatID == chatID && it.Frame.Tokens != nil && *it.Frame.Tokens == 4096 {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("expected %s to receive exactly 1 context_usage frame, got %d", name, count)
		}
	}
	carolItems, _, _, _, _, _ = carolSink.Drain()
	if len(carolItems) != 0 {
		t.Fatalf("unauthorized carol must not receive context_usage, got %d frames", len(carolItems))
	}
}

func TestFeedForwarder_TeamExecutorMachineStatusAndReconnectWorkspaceSync(t *testing.T) {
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
	machineID := "team-gpu-box-1"

	liveHub := hub.NewLiveHub()
	t.Cleanup(liveHub.Close)

	aliceSink := hub.NewSocketSink("work", nil)
	aliceMember := &hub.LiveMember{ConnID: "conn-te-alice", UserID: aliceID, OrgID: orgID, Sink: aliceSink, Surface: "work"}
	aliceMember.SetUser(&auth.User{ID: aliceID, OrgID: orgID, Role: "admin"})
	liveHub.RegisterMember(aliceMember)
	defer liveHub.UnregisterMember(aliceID, "conn-te-alice")

	bobSink := hub.NewSocketSink("work", nil)
	bobMember := &hub.LiveMember{ConnID: "conn-te-bob", UserID: bobID, OrgID: orgID, Sink: bobSink, Surface: "work"}
	bobMember.SetUser(&auth.User{ID: bobID, OrgID: orgID, Role: "member"})
	liveHub.RegisterMember(bobMember)
	defer liveHub.UnregisterMember(bobID, "conn-te-bob")

	ctrlSink := hub.NewSocketSink("control", nil)
	ctrlMember := &hub.LiveMember{ConnID: "conn-te-ctrl", UserID: aliceID, OrgID: orgID, Sink: ctrlSink, Surface: "control"}
	ctrlMember.SetUser(&auth.User{ID: aliceID, OrgID: orgID, Role: "admin"})
	liveHub.RegisterMember(ctrlMember)
	defer liveHub.UnregisterMember(aliceID, "conn-te-ctrl")

	boardsSnap := json.RawMessage(`[{"id":"b1","board_key":"ENG","name":"Engineering"}]`)
	swarmsSnap := json.RawMessage(`[{"id":"s1","name":"Core Swarm"}]`)
	swarmInstancesSnap := json.RawMessage(`[{"id":"inst-1","slug":"ad-hoc-1","peers":[],"posts":[]}]`)
	execSnap := json.RawMessage(`[{"machine_id":"` + machineID + `","online":true}]`)
	feed := hub.NewFeedForwarder(liveHub, nil, nh, hub.SnapshotProviders{
		Boards:         func(_ context.Context, _ string) (json.RawMessage, error) { return boardsSnap, nil },
		Swarms:         func(_ context.Context, _, _ string) (json.RawMessage, error) { return swarmsSnap, nil },
		SwarmInstances: func(_ context.Context, _, _ string) (json.RawMessage, error) { return swarmInstancesSnap, nil },
		TeamExecutors:  func(_ context.Context, _ string) (json.RawMessage, error) { return execSnap, nil },
	}, nil)
	feed.Start()
	defer feed.Close()

	// 1. Live machine connect/disconnect triggers OnMachineStatus -> workspace_sync("team_executors", machineID)
	// with snapshot data for admin work sockets only (never non-admin members or control sockets).
	liveHub.OnMachineStatus(machineID, "", orgID, true)
	aliceItems, _, _, _, _, _ := aliceSink.Drain()
	var aliceSaw bool
	for _, it := range aliceItems {
		if it.Frame.Type == "workspace_sync" && it.Frame.Resource == "team_executors" && it.Frame.EntityID == machineID && string(it.Frame.Data) == string(execSnap) {
			aliceSaw = true
		}
	}
	if !aliceSaw {
		t.Fatalf("expected admin alice to receive workspace_sync(team_executors, %s) with snapshot data on OnMachineStatus", machineID)
	}
	bobItems, _, _, _, _, _ := bobSink.Drain()
	for _, it := range bobItems {
		if it.Frame.Type == "workspace_sync" && it.Frame.Resource == "team_executors" {
			t.Fatalf("non-admin bob must not receive admin-only team_executors snapshot")
		}
	}
	ctrlItems, _, _, _, _, _ := ctrlSink.Drain()
	for _, it := range ctrlItems {
		if it.Frame.Type == "workspace_sync" {
			t.Fatalf("control socket must not receive workspace_sync")
		}
	}

	// 2. guild_machine_status notification with empty user_id broadcasts team_executors snapshot to admins.
	if err := db.Notify(ctx, nil, "guild_machine_status", `{"org_id":"`+orgID+`","user_id":"","machine_id":"`+machineID+`","online":false}`); err != nil {
		t.Fatalf("db.Notify(guild_machine_status): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_machine_status): %v", err)
	}
	aliceItems, _, _, _, _, _ = aliceSink.Drain()
	aliceSaw = false
	for _, it := range aliceItems {
		if it.Frame.Type == "workspace_sync" && it.Frame.Resource == "team_executors" && it.Frame.EntityID == machineID && string(it.Frame.Data) == string(execSnap) {
			aliceSaw = true
		}
	}
	if !aliceSaw {
		t.Fatalf("expected admin alice to receive workspace_sync(team_executors, %s) on guild_machine_status", machineID)
	}

	// 3. HandleReconnect pushes snapshots for boards and swarms to all work sockets, and team_executors to admins.
	feed.HandleReconnect()
	aliceItems, _, _, _, _, _ = aliceSink.Drain()
	aliceGot := make(map[string]string)
	for _, it := range aliceItems {
		if it.Frame.Type == "workspace_sync" {
			aliceGot[it.Frame.Resource] = string(it.Frame.Data)
		}
	}
	for res, want := range map[string]string{
		"boards":          string(boardsSnap),
		"swarms":          string(swarmsSnap),
		"swarm_instances": string(swarmInstancesSnap),
		"team_executors":  string(execSnap),
	} {
		if aliceGot[res] != want {
			t.Errorf("expected admin alice to receive workspace_sync(%q)=%s on HandleReconnect, got %q", res, want, aliceGot[res])
		}
	}
	bobItems, _, _, _, _, _ = bobSink.Drain()
	bobGot := make(map[string]string)
	for _, it := range bobItems {
		if it.Frame.Type == "workspace_sync" {
			bobGot[it.Frame.Resource] = string(it.Frame.Data)
		}
	}
	if bobGot["boards"] != string(boardsSnap) || bobGot["swarms"] != string(swarmsSnap) || bobGot["swarm_instances"] != string(swarmInstancesSnap) {
		t.Errorf("expected member bob to receive boards, swarms, and swarm_instances snapshots on HandleReconnect, got %+v", bobGot)
	}
	if _, leaked := bobGot["team_executors"]; leaked {
		t.Errorf("non-admin bob must not receive team_executors on HandleReconnect")
	}
	ctrlItems, _, _, _, _, _ = ctrlSink.Drain()
	for _, it := range ctrlItems {
		if it.Frame.Type == "workspace_sync" {
			t.Fatalf("control socket must not receive workspace_sync on HandleReconnect")
		}
	}

	// 4. Live guild_workspace_sync("swarms") pushes both backward-compatible "swarms" array
	// and additive "swarm_instances" array to work sockets.
	if err := db.Notify(ctx, nil, "guild_workspace_sync", `{"org_id":"`+orgID+`","resource":"swarms","entity_id":"inst-1"}`); err != nil {
		t.Fatalf("db.Notify(guild_workspace_sync swarms): %v", err)
	}
	if err := nh.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(guild_workspace_sync swarms): %v", err)
	}
	bobItems, _, _, _, _, _ = bobSink.Drain()
	bobLive := make(map[string]string)
	for _, it := range bobItems {
		if it.Frame.Type == "workspace_sync" {
			bobLive[it.Frame.Resource] = string(it.Frame.Data)
		}
	}
	if bobLive["swarms"] != string(swarmsSnap) || bobLive["swarm_instances"] != string(swarmInstancesSnap) {
		t.Errorf("expected live swarms sync to push both swarms and swarm_instances arrays, got %+v", bobLive)
	}
}
