package hub

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/threads"
)

func TestApplyLiveChunkAndCommit(t *testing.T) {
	h := NewLiveHub()
	feed := NewFeedForwarder(h, nil, nil, SnapshotProviders{}, nil)
	var resets []threads.LiveBuffers
	h.OnLiveResetCallback = func(_ context.Context, chat string) {
		resets = append(resets, h.LiveBuffers(chat))
	}
	chunk := agentloop.LiveChunk{ChatID: "chat", TurnID: "turn", Step: 1, Seq: 2, Kind: agentloop.LiveDelta, Content: "tail"}
	require.True(t, h.ApplyLiveChunk(chunk))
	require.Empty(t, h.LiveBuffers("chat"))
	require.Empty(t, resets)

	chunk.Kind, chunk.Content, chunk.Thinking, chunk.Phase = agentloop.LiveSnapshot, "prefix tail", "reason", "working"
	require.False(t, h.ApplyLiveChunk(chunk))
	require.Equal(t, []threads.LiveBuffers{{Text: "prefix tail", Thinking: "reason", Phase: "working"}}, resets)
	chunk.Seq, chunk.Kind, chunk.Content = 3, agentloop.LiveDelta, " end"
	require.False(t, h.ApplyLiveChunk(chunk))
	require.False(t, h.ApplyLiveChunk(chunk))
	chunk.Seq, chunk.Kind, chunk.Content, chunk.Thinking = 4, agentloop.LiveThinkingDelta, "", " more"
	require.False(t, h.ApplyLiveChunk(chunk))
	require.Equal(t, threads.LiveBuffers{Text: "prefix tail end", Thinking: "reason more", Phase: "working"}, h.LiveBuffers("chat"))

	feed.handleNotify("guild_thread_committed", "chat")
	require.Empty(t, h.LiveBuffers("chat"))
	chunk.Seq, chunk.Kind = 1, agentloop.LiveReset
	require.False(t, h.ApplyLiveChunk(chunk))
	require.Empty(t, resets[1])
	chunk.Seq, chunk.Kind, chunk.Content = 2, agentloop.LiveDelta, "new attempt"
	require.False(t, h.ApplyLiveChunk(chunk))
	require.Equal(t, "new attempt", h.LiveBuffers("chat").Text)
}

func TestLivePhaseDoesNotSuppressSnapshotAfterRestart(t *testing.T) {
	h := NewLiveHub()
	// Freshly restarted server: no liveBuffer exists for "chat".
	phase := agentloop.LiveChunk{ChatID: "chat", TurnID: "turn", Step: 1, Seq: 0, Kind: agentloop.LivePhase, Phase: "thinking"}
	require.False(t, h.ApplyLiveChunk(phase))
	require.Equal(t, "thinking", h.LiveBuffers("chat").Phase)

	// Next LiveDelta with Seq > 1 MUST still request a snapshot rather than dropping prefix chunks.
	delta := agentloop.LiveChunk{ChatID: "chat", TurnID: "turn", Step: 1, Seq: 5, Kind: agentloop.LiveDelta, Content: "tail"}
	require.True(t, h.ApplyLiveChunk(delta))
	require.Empty(t, h.LiveBuffers("chat").Text)

	// Snapshot restores the full buffer and marks the stream initialized.
	snap := agentloop.LiveChunk{ChatID: "chat", TurnID: "turn", Step: 1, Seq: 5, Kind: agentloop.LiveSnapshot, Content: "prefix tail", Thinking: "thought", Phase: "working"}
	require.False(t, h.ApplyLiveChunk(snap))
	require.Equal(t, threads.LiveBuffers{Text: "prefix tail", Thinking: "thought", Phase: "working"}, h.LiveBuffers("chat"))

	// Subsequent delta appends cleanly without requesting another snapshot.
	next := agentloop.LiveChunk{ChatID: "chat", TurnID: "turn", Step: 1, Seq: 6, Kind: agentloop.LiveDelta, Content: " end"}
	require.False(t, h.ApplyLiveChunk(next))
	require.Equal(t, "prefix tail end", h.LiveBuffers("chat").Text)
}

func TestStreamDoneSerializesAllRequiredFields(t *testing.T) {
	msgID := crypto.UUIDv7()
	raw, err := json.Marshal(StreamEvent{Type: "done", MessageID: msgID})
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Equal(t, map[string]any{
		"type":       "done",
		"message_id": msgID,
		"cost_usd":   float64(0),
		"tokens_in":  float64(0),
		"tokens_out": float64(0),
	}, decoded)

	// Non-zero values are preserved faithfully.
	cost := 0.0125
	inTok := int64(1200)
	outTok := int64(340)
	raw2, err := json.Marshal(StreamEvent{Type: "done", MessageID: msgID, CostUSD: &cost, TokensIn: &inTok, TokensOut: &outTok})
	require.NoError(t, err)
	var decoded2 map[string]any
	require.NoError(t, json.Unmarshal(raw2, &decoded2))
	require.Equal(t, map[string]any{
		"type":       "done",
		"message_id": msgID,
		"cost_usd":   0.0125,
		"tokens_in":  float64(1200),
		"tokens_out": float64(340),
	}, decoded2)

	// OnLiveDone with empty messageID falls back to commandID UUID and emits valid StreamDone JSON.
	h := NewLiveHub()
	orgID, userID, chatID, cmdID := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	h.ChatOwnerLookup = func(context.Context, string) (string, string, bool) { return orgID, userID, true }
	sink := NewSocketSink("work", nil)
	sink.SetView(chatID)
	m := &LiveMember{ConnID: crypto.UUIDv7(), UserID: userID, OrgID: orgID, Sink: sink}
	m.SetUser(&auth.User{ID: userID, OrgID: orgID, Role: "member"})
	h.RegisterMember(m)

	h.OnLiveDone(chatID, cmdID, "")
	items, _, _, _, _, _ := sink.Drain()
	require.Len(t, items, 1)
	require.Equal(t, "live_frame", items[0].Frame.Type)
	var ev map[string]any
	require.NoError(t, json.Unmarshal(items[0].Frame.Event, &ev))
	require.Equal(t, map[string]any{
		"type":       "done",
		"message_id": cmdID,
		"cost_usd":   float64(0),
		"tokens_in":  float64(0),
		"tokens_out": float64(0),
	}, ev)
}

func TestLiveDonePreservesBufferUntilDurableClearAndWatermarkDropsLateChunks(t *testing.T) {
	h := NewLiveHub()
	feed := NewFeedForwarder(h, nil, nil, SnapshotProviders{}, nil)
	orgID, userID, chatID, turn1, turn2 := crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7()
	h.ChatOwnerLookup = func(context.Context, string) (string, string, bool) { return orgID, userID, true }
	sink := NewSocketSink("work", nil)
	sink.SetView(chatID)
	m := &LiveMember{ConnID: crypto.UUIDv7(), UserID: userID, OrgID: orgID, Sink: sink}
	m.SetUser(&auth.User{ID: userID, OrgID: orgID, Role: "member"})
	h.RegisterMember(m)
	defer h.UnregisterMember(userID, m.ConnID)

	_, subCh, unsub := h.SubscribeLive(chatID)
	defer unsub()

	// Stream step 1 of turn1.
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 1, Seq: 1, Kind: agentloop.LiveReset}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 1, Seq: 2, Kind: agentloop.LiveDelta, Content: "step1 text"}))
	require.Equal(t, "step1 text", h.LiveBuffers(chatID).Text)
	_, _, _, _, _, _ = sink.Drain()
	for len(subCh) > 0 {
		<-subCh
	}

	// LiveDone MUST NOT delete liveBuffers prematurely, while still notifying WS and SSE subscribers.
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 0, Kind: agentloop.LiveDone}))
	require.Equal(t, "step1 text", h.LiveBuffers(chatID).Text, "LiveDone must preserve liveBuffers until durable PG commit")
	items, _, _, _, _, _ := sink.Drain()
	require.Len(t, items, 1)
	require.Equal(t, "live_frame", items[0].Frame.Type)
	var doneEv map[string]any
	require.NoError(t, json.Unmarshal(items[0].Frame.Event, &doneEv))
	require.Equal(t, "done", doneEv["type"])
	select {
	case subChunk := <-subCh:
		require.Equal(t, agentloop.LiveDone, subChunk.Kind)
	default:
		t.Fatal("expected SSE subscriber to receive LiveDone")
	}

	// Durable assistant_message commit for (turn1, step 1) clears liveBuffers and advances step watermark.
	step1Commit, _ := json.Marshal(map[string]any{
		"chat_id":    chatID,
		"turn_id":    turn1,
		"step":       1,
		"event_type": "assistant_message",
	})
	feed.handleNotify("guild_thread_committed", string(step1Commit))
	require.Empty(t, h.LiveBuffers(chatID))
	_, _, _, _, _, _ = sink.Drain()
	for len(subCh) > 0 {
		<-subCh
	}

	// Late step 1 streaming chunks MUST be dropped without requesting snapshot or resurrecting liveBuffers.
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 1, Seq: 3, Kind: agentloop.LiveDelta, Content: "late"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 1, Seq: 4, Kind: agentloop.LiveThinkingDelta, Thinking: "late thought"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 1, Seq: 0, Kind: agentloop.LivePhase, Phase: "working"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 0, Seq: 0, Kind: agentloop.LivePhase, Phase: "starting"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 1, Seq: 5, Kind: agentloop.LiveSnapshot, Content: "resurrect"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 1, Seq: 1, Kind: agentloop.LiveReset}))
	require.Empty(t, h.LiveBuffers(chatID))
	items, _, _, _, _, _ = sink.Drain()
	require.Empty(t, items, "stale step 1 chunks must not be broadcast")

	// Tool live events for step 1 still pass through between assistant_message(step 1) and tool_result(step 1).
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 1, Kind: agentloop.LiveToolStarted, ToolCallID: "c1", ToolName: "bash"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 1, Kind: agentloop.LiveToolCompleted, ToolCallID: "c1", ToolName: "bash", Content: "ok"}))
	items, _, _, _, _, _ = sink.Drain()
	require.Len(t, items, 2)
	require.Empty(t, h.LiveBuffers(chatID))

	// After tool_result(step 1) commits, late step 1 tool chunks are dropped too.
	tool1Commit, _ := json.Marshal(map[string]any{
		"chat_id":    chatID,
		"turn_id":    turn1,
		"step":       1,
		"event_type": "tool_result",
	})
	feed.handleNotify("guild_thread_committed", string(tool1Commit))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 1, Kind: agentloop.LiveToolStarted, ToolCallID: "c1", ToolName: "bash"}))
	items, _, _, _, _, _ = sink.Drain()
	require.Empty(t, items, "late tool_started after tool_result commit must be dropped")

	// Step 2 on the SAME turn1 streams cleanly.
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 2, Kind: agentloop.LivePhase, Phase: "working"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 2, Seq: 1, Kind: agentloop.LiveReset}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 2, Seq: 2, Kind: agentloop.LiveDelta, Content: "step2 text"}))
	require.Equal(t, "step2 text", h.LiveBuffers(chatID).Text)

	// A duplicate/late step 1 commit MUST NOT clobber step 2's active live buffer.
	feed.handleNotify("guild_thread_committed", string(step1Commit))
	require.Equal(t, "step2 text", h.LiveBuffers(chatID).Text)

	// Failed/aborted turn with no step 2 assistant_message clears liveBuffers via guild_chat_status (generating: false, settled_turn_id).
	settledStatus, _ := json.Marshal(map[string]any{
		"org_id":          orgID,
		"user_id":         userID,
		"chat_id":         chatID,
		"generating":      false,
		"settled_turn_id": turn1,
	})
	feed.handleNotify("guild_chat_status", string(settledStatus))
	require.Empty(t, h.LiveBuffers(chatID))
	_, _, _, _, _, _ = sink.Drain()

	// All late chunks for settled turn1 (even step 3!) are dropped, while LiveDone still delivers without resurrecting buffers.
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 2, Seq: 3, Kind: agentloop.LiveDelta, Content: "late2"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 3, Seq: 1, Kind: agentloop.LiveDelta, Content: "late3"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 2, Kind: agentloop.LivePhase, Phase: "working"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 2, Kind: agentloop.LiveToolStarted, ToolCallID: "c2", ToolName: "bash"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 2, Kind: agentloop.LiveToolCompleted, ToolCallID: "c2", ToolName: "bash"}))
	require.Empty(t, h.LiveBuffers(chatID))
	items, _, _, _, _, _ = sink.Drain()
	require.Empty(t, items)

	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn1, Step: 0, Kind: agentloop.LiveDone}))
	require.Empty(t, h.LiveBuffers(chatID))
	items, _, _, _, _, _ = sink.Drain()
	require.Len(t, items, 1)

	// New turn2 streams freely on the same chat.
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn2, Step: 1, Seq: 1, Kind: agentloop.LiveReset}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn2, Step: 1, Seq: 2, Kind: agentloop.LiveDelta, Content: "turn2 text"}))
	require.Equal(t, "turn2 text", h.LiveBuffers(chatID).Text)

	// Idle guild_chat_status without settled_turn_id also clears buffer and settles active turn2.
	idleStatus, _ := json.Marshal(map[string]any{
		"org_id":     orgID,
		"user_id":    userID,
		"chat_id":    chatID,
		"generating": false,
	})
	feed.handleNotify("guild_chat_status", string(idleStatus))
	require.Empty(t, h.LiveBuffers(chatID))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turn2, Step: 1, Seq: 3, Kind: agentloop.LiveDelta, Content: "late turn2"}))
	require.Empty(t, h.LiveBuffers(chatID))
}

func TestClearedWatermarksBounded(t *testing.T) {
	h := NewLiveHub()
	for i := 0; i < maxClearedWatermarks+128; i++ {
		h.clearLiveBuffersForTurn(crypto.UUIDv7(), crypto.UUIDv7())
	}
	h.mu.RLock()
	n := len(h.clearedWatermarks)
	h.mu.RUnlock()
	require.LessOrEqual(t, n, maxClearedWatermarks)
}

func TestLiveSequenceGapRequestsSnapshotAndReconnectInvalidatesBuffer(t *testing.T) {
	h := NewLiveHub()
	chatID := crypto.UUIDv7()
	turnID := crypto.UUIDv7()

	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turnID, Step: 1, Seq: 1, Kind: agentloop.LiveReset}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turnID, Step: 1, Seq: 2, Kind: agentloop.LiveDelta, Content: "part1 "}))
	require.Equal(t, "part1 ", h.LiveBuffers(chatID).Text)

	// Missing Seq: 3 -> Seq: 4 must trigger needSnapshot without mutating the partial buffer.
	require.True(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turnID, Step: 1, Seq: 4, Kind: agentloop.LiveDelta, Content: "part3"}))
	require.Equal(t, "part1 ", h.LiveBuffers(chatID).Text)

	// Applying a recovered snapshot restores the complete text and allows Seq: 5.
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turnID, Step: 1, Seq: 4, Kind: agentloop.LiveSnapshot, Content: "part1 part2 part3"}))
	require.False(t, h.ApplyLiveChunk(agentloop.LiveChunk{ChatID: chatID, TurnID: turnID, Step: 1, Seq: 5, Kind: agentloop.LiveDelta, Content: "!"}))
	require.Equal(t, "part1 part2 part3!", h.LiveBuffers(chatID).Text)

	// Reconnect invalidation clears cached live buffers so stale partial text is not reused.
	h.invalidateLiveBuffersOnReconnect()
	require.Empty(t, h.LiveBuffers(chatID))
}

func TestMaxSocketsPerUserGuardrail(t *testing.T) {
	h := NewLiveHub()
	userID := crypto.UUIDv7()
	orgID := crypto.UUIDv7()
	user := &auth.User{ID: userID, OrgID: orgID, Role: "member"}

	members := make([]*LiveMember, 0, MaxSocketsPerUser)
	for i := 0; i < MaxSocketsPerUser; i++ {
		m := &LiveMember{
			ConnID: crypto.UUIDv7(),
			UserID: userID,
			OrgID:  orgID,
			Sink:   NewSocketSink("work", nil),
		}
		m.SetUser(user)
		require.True(t, h.RegisterMember(m))
		members = append(members, m)
	}

	extra := &LiveMember{
		ConnID: crypto.UUIDv7(),
		UserID: userID,
		OrgID:  orgID,
		Sink:   NewSocketSink("work", nil),
	}
	extra.SetUser(user)
	require.False(t, h.RegisterMember(extra), "cap must reject an over-limit member socket")

	h.UnregisterMember(userID, members[0].ConnID)
	require.True(t, h.RegisterMember(extra), "a freed slot must admit a new member socket")
}

func TestMemberConnectionsNotifyDoesNotBlockDispatcher(t *testing.T) {
	h := NewLiveHub()
	orgID, userID := crypto.UUIDv7(), crypto.UUIDv7()
	sink := NewSocketSink("work", nil)
	member := &LiveMember{ConnID: crypto.UUIDv7(), OrgID: orgID, UserID: userID, Sink: sink}
	member.SetUser(&auth.User{ID: userID, OrgID: orgID, Role: "member"})
	h.RegisterMember(member)
	defer h.UnregisterMember(userID, member.ConnID)

	started := make(chan struct{}, 1)
	unblock := make(chan struct{})
	providers := SnapshotProviders{
		MemberConnections: func(ctx context.Context, org, uid string) (int, json.RawMessage, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-unblock:
				return 0, json.RawMessage(`[{"id":"c1"}]`), nil
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			}
		},
	}
	feed := NewFeedForwarder(h, nil, nil, providers, nil)
	defer feed.Close()

	payload, err := json.Marshal(map[string]string{"org_id": orgID, "user_id": userID})
	require.NoError(t, err)
	start := time.Now()
	feed.handleNotify("guild_member_connections", string(payload))
	require.Less(t, time.Since(start), 100*time.Millisecond)

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("member connections refresh did not start")
	}
	close(unblock)

	require.Eventually(t, func() bool {
		items, _, _, _, _, _ := sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "member_connections" {
				return true
			}
		}
		return false
	}, time.Second, 10*time.Millisecond)
}

func TestMemberConnectionsTimeoutDoesNotStarveAppsRefresh(t *testing.T) {
	h := NewLiveHub()
	orgID, userID := crypto.UUIDv7(), crypto.UUIDv7()
	sink := NewSocketSink("work", nil)
	member := &LiveMember{ConnID: crypto.UUIDv7(), OrgID: orgID, UserID: userID, Sink: sink}
	member.SetUser(&auth.User{ID: userID, OrgID: orgID, Role: "member"})
	h.RegisterMember(member)
	defer h.UnregisterMember(userID, member.ConnID)

	providers := SnapshotProviders{
		MemberConnections: func(ctx context.Context, org, uid string) (int, json.RawMessage, error) {
			<-ctx.Done()
			return 0, nil, ctx.Err()
		},
		Apps: func(ctx context.Context, org, uid string) (json.RawMessage, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return json.RawMessage(`[{"id":"app-1"}]`), nil
		},
	}
	feed := NewFeedForwarder(h, nil, nil, providers, nil)
	defer feed.Close()

	payload, err := json.Marshal(map[string]string{"org_id": orgID, "user_id": userID})
	require.NoError(t, err)
	feed.handleNotify("guild_member_connections", string(payload))

	require.Eventually(t, func() bool {
		items, _, _, _, _, _ := sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "app_list" {
				return true
			}
		}
		return false
	}, catalogProviderTimeout+2*time.Second, 50*time.Millisecond)
}

func TestAppRefreshPathsAreSerialized(t *testing.T) {
	h := NewLiveHub()
	orgID, userID := crypto.UUIDv7(), crypto.UUIDv7()
	sink := NewSocketSink("work", nil)
	member := &LiveMember{ConnID: crypto.UUIDv7(), OrgID: orgID, UserID: userID, Sink: sink}
	member.SetUser(&auth.User{ID: userID, OrgID: orgID, Role: "member"})
	h.RegisterMember(member)
	defer h.UnregisterMember(userID, member.ConnID)

	var calls atomic.Int32
	started := make(chan struct{}, 2)
	releaseFirst := make(chan struct{})
	providers := SnapshotProviders{
		Apps: func(ctx context.Context, org, uid string) (json.RawMessage, error) {
			n := calls.Add(1)
			started <- struct{}{}
			if n == 1 {
				select {
				case <-releaseFirst:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return json.RawMessage(`[{"call":1}]`), nil
			}
			return json.RawMessage(`[{"call":2}]`), nil
		},
	}
	feed := NewFeedForwarder(h, nil, nil, providers, nil)
	defer feed.Close()

	payload, err := json.Marshal(map[string]string{"org_id": orgID, "user_id": userID})
	require.NoError(t, err)
	feed.handleNotify("guild_member_connections", string(payload))
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first App refresh did not start")
	}

	feed.handleNotify("guild_apps", `{"org_id":"`+orgID+`"}`)
	feed.handleNotify("guild_workspace", `{"org_id":"`+orgID+`","user_id":"`+userID+`","parts":["member"]}`)
	select {
	case <-started:
		t.Fatal("second App refresh started before the first finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseFirst)

	var apps []string
	require.Eventually(t, func() bool {
		items, _, _, _, _, _ := sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "app_list" {
				apps = append(apps, string(it.Frame.Apps))
			}
		}
		return len(apps) == 2
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, `[{"call":1}]`, apps[0])
	require.Equal(t, `[{"call":2}]`, apps[1])
}

func TestMemberWorkspaceAppsRefreshDoesNotBlockDispatcher(t *testing.T) {
	h := NewLiveHub()
	orgID, userID := crypto.UUIDv7(), crypto.UUIDv7()
	sink := NewSocketSink("work", nil)
	member := &LiveMember{ConnID: crypto.UUIDv7(), OrgID: orgID, UserID: userID, Sink: sink}
	member.SetUser(&auth.User{ID: userID, OrgID: orgID, Role: "member"})
	h.RegisterMember(member)
	defer h.UnregisterMember(userID, member.ConnID)

	started := make(chan struct{}, 1)
	unblock := make(chan struct{})
	providers := SnapshotProviders{
		Apps: func(ctx context.Context, org, uid string) (json.RawMessage, error) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-unblock:
				return json.RawMessage(`[{"id":"app-1"}]`), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	feed := NewFeedForwarder(h, nil, nil, providers, nil)
	defer feed.Close()

	payload, err := json.Marshal(map[string]any{
		"org_id":  orgID,
		"user_id": userID,
		"parts":   []string{"member"},
	})
	require.NoError(t, err)
	start := time.Now()
	feed.handleNotify("guild_workspace", string(payload))
	require.Less(t, time.Since(start), 100*time.Millisecond)

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("member workspace Apps refresh did not start")
	}
	close(unblock)

	require.Eventually(t, func() bool {
		items, _, _, _, _, _ := sink.Drain()
		for _, it := range items {
			if it.Frame.Type == "app_list" {
				return true
			}
		}
		return false
	}, time.Second, 10*time.Millisecond)
}
