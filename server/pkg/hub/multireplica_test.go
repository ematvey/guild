package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/restateexec"
)

func TestMultiReplicaWSTicketsAndCrossPodReplayProtection(t *testing.T) {
	ctx := t.Context()
	busA, natsURL := bustest.Start(t)

	busB, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busB.Close)

	const secret = "shared-cluster-jwt-secret"
	ticketsA := hub.NewTicketStore(secret, busA)
	t.Cleanup(ticketsA.Close)
	ticketsB := hub.NewTicketStore(secret, busB)
	t.Cleanup(ticketsB.Close)
	ticketsWrong := hub.NewTicketStore("different-secret", nil)
	t.Cleanup(ticketsWrong.Close)
	ticketsWrongBus := hub.NewTicketStore("different-secret", busB)
	t.Cleanup(ticketsWrongBus.Close)

	user := &auth.User{
		ID:    crypto.UUIDv7(),
		OrgID: crypto.UUIDv7(),
		Email: "alice@example.com",
		Role:  "member",
	}
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)

	// Mint on Pod A.
	ticket := ticketsA.Mint(hub.TicketIdentity{
		User:        user,
		Surface:     "work",
		SessionHash: "hash-123",
		ExpiresAt:   expires,
	})
	require.True(t, strings.HasPrefix(ticket, "gst_"), "ticket must preserve gst_ prefix: %q", ticket)

	// Wrong signing secret rejects at HMAC check before hitting NATS and without consuming.
	require.Nil(t, ticketsWrong.Consume(ticket))
	require.Nil(t, ticketsWrongBus.Consume(ticket))

	// Consume on Pod B succeeds via atomic issuer-pod claim and preserves full identity.
	got := ticketsB.Consume(ticket)
	require.NotNil(t, got)
	require.NotNil(t, got.User)
	require.Equal(t, user.ID, got.User.ID)
	require.Equal(t, user.OrgID, got.User.OrgID)
	require.Equal(t, "work", got.Surface)
	require.Equal(t, "hash-123", got.SessionHash)
	require.True(t, got.ExpiresAt.Equal(expires))

	// Immediate replay on Pod B and on issuer Pod A both fail atomically.
	require.Nil(t, ticketsB.Consume(ticket))
	require.Nil(t, ticketsA.Consume(ticket))
}

func TestMultiReplicaWSTicketAtomicConcurrentClaimAndFailClosed(t *testing.T) {
	ctx := t.Context()
	busA, natsURL := bustest.Start(t)

	busB, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busB.Close)

	busC, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busC.Close)

	const secret = "shared-cluster-jwt-secret"
	ticketsA := hub.NewTicketStore(secret, busA)
	t.Cleanup(ticketsA.Close)
	ticketsB := hub.NewTicketStore(secret, busB)
	t.Cleanup(ticketsB.Close)
	ticketsC := hub.NewTicketStore(secret, busC)
	t.Cleanup(ticketsC.Close)

	user := &auth.User{
		ID:    crypto.UUIDv7(),
		OrgID: crypto.UUIDv7(),
		Email: "alice@example.com",
		Role:  "member",
	}

	// 1. Concurrent stress: 30 goroutines (10 on Pod A, 10 on Pod B, 10 on Pod C)
	// race to consume 1 ticket minted by Pod A. Exactly 1 must succeed.
	ticket := ticketsA.Mint(hub.TicketIdentity{
		User:      user,
		Surface:   "work",
		ExpiresAt: time.Now().Add(time.Hour).UTC(),
	})

	start := make(chan struct{})
	var (
		wg        sync.WaitGroup
		successes atomic.Int32
	)
	stores := []*hub.TicketStore{ticketsA, ticketsB, ticketsC}
	for _, store := range stores {
		for range 10 {
			wg.Add(1)
			go func(s *hub.TicketStore) {
				defer wg.Done()
				<-start
				if got := s.Consume(ticket); got != nil {
					successes.Add(1)
				}
			}(store)
		}
	}
	close(start)
	wg.Wait()
	require.Equal(t, int32(1), successes.Load(), "exactly 1 goroutine across all 3 pods must consume the ticket")

	// 2. Fail-closed when issuer pod closes: Pod B must reject Pod A's unconsumed ticket.
	unconsumedA := ticketsA.Mint(hub.TicketIdentity{
		User:      user,
		Surface:   "work",
		ExpiresAt: time.Now().Add(time.Hour).UTC(),
	})
	ticketsA.Close()
	require.Nil(t, ticketsB.Consume(unconsumedA))

	// 3. Fail-closed when consumer has no NATS bus or NATS is disconnected.
	unconsumedC := ticketsC.Mint(hub.TicketIdentity{
		User:      user,
		Surface:   "work",
		ExpiresAt: time.Now().Add(time.Hour).UTC(),
	})
	noBusStore := hub.NewTicketStore(secret, nil)
	t.Cleanup(noBusStore.Close)
	require.Nil(t, noBusStore.Consume(unconsumedC))

	busB.Close()
	require.Nil(t, ticketsB.Consume(unconsumedC))

	// Failed cross-pod claims must not have consumed the ticket on Pod C.
	require.NotNil(t, ticketsC.Consume(unconsumedC))
	require.Nil(t, ticketsC.Consume(unconsumedC))
}

func TestMultiReplicaPairedMachinePresenceRPCAndDisplacement(t *testing.T) {
	ctx := t.Context()
	busA, natsURL := bustest.Start(t)

	busB, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busB.Close)

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

	hubA := hub.NewLiveHub()
	hubA.AttachBus(busA)
	t.Cleanup(hubA.Close)

	hubB := hub.NewLiveHub()
	var statusMu sync.Mutex
	var podBStatuses []bool
	hubB.OnMachineStatus = func(machineID, userID, gotOrg string, online bool) {
		if machineID == "mach-cross-1" && userID == aliceID && gotOrg == orgID {
			statusMu.Lock()
			podBStatuses = append(podBStatuses, online)
			statusMu.Unlock()
		}
	}
	hubB.AttachBus(busB)
	t.Cleanup(hubB.Close)

	// Start real WebSocket server on Pod A.
	const secret = "cluster-secret"
	ticketsA := hub.NewTicketStore(secret, busA)
	t.Cleanup(ticketsA.Close)
	wsHandlerA := hub.NewHandler(hubA, ticketsA, nil, nil, nil)
	muxA := http.NewServeMux()
	wsHandlerA.RegisterRoutes(muxA, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), alice)))
		})
	})
	srvA := httptest.NewServer(muxA)
	t.Cleanup(srvA.Close)

	// Connect paired Machine to Pod A (paired machine sockets connect without a browser surface).
	ticket := ticketsA.Mint(hub.TicketIdentity{User: alice, ExpiresAt: time.Now().Add(time.Hour)})
	wsURL := "ws" + strings.TrimPrefix(srvA.URL, "http") + "/api/v1/ws?ticket=" + ticket + "&machine_id=mach-cross-1&label=WORKSTATION-A"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)
	defer conn.Close()

	// Read initial hello.
	_, rawHello, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(rawHello), `"type":"hello"`)

	// Pod B sees machine online + label via NATS presence.
	require.Eventually(t, func() bool {
		return hubB.MachineOnline("mach-cross-1") && hubB.MachineLabel("mach-cross-1") == "WORKSTATION-A"
	}, 3*time.Second, 10*time.Millisecond)
	require.False(t, hubB.IsMachineLocal("mach-cross-1"))
	require.True(t, hubA.IsMachineLocal("mach-cross-1"))

	// Newly booted Pod C warms its remoteMachines cache immediately via MachinePresenceSyncSubject.
	busC, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busC.Close)
	hubC := hub.NewLiveHub()
	hubC.AttachBus(busC)
	t.Cleanup(hubC.Close)
	require.Eventually(t, func() bool {
		return hubC.MachineOnline("mach-cross-1") && hubC.MachineLabel("mach-cross-1") == "WORKSTATION-A"
	}, 3*time.Second, 10*time.Millisecond)

	// Run simulated Machine reader/responder loop on the WS connected to Pod A.
	var (
		gotCancel    atomic.Bool
		gotDisplaced atomic.Bool
		loopDone     = make(chan struct{})
	)
	go func() {
		defer close(loopDone)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var frame struct {
				Type      string          `json:"type"`
				RequestID string          `json:"request_id"`
				Op        string          `json:"op"`
				Payload   json.RawMessage `json:"payload"`
				ChatID    string          `json:"chat_id"`
				CallID    string          `json:"call_id"`
				Name      string          `json:"name"`
				Arguments string          `json:"arguments"`
			}
			if json.Unmarshal(data, &frame) != nil {
				continue
			}
			switch frame.Type {
			case "machine_request":
				reply, _ := json.Marshal(map[string]any{
					"type":       "machine_response",
					"request_id": frame.RequestID,
					"ok":         true,
					"payload":    map[string]any{"op": frame.Op, "entries": []string{"README.md"}},
				})
				_ = conn.WriteMessage(websocket.TextMessage, reply)
			case "tool_dispatch":
				if frame.Name == "slow_tool" {
					continue
				}
				reply, _ := json.Marshal(map[string]any{
					"type":     "tool_result",
					"chat_id":  frame.ChatID,
					"call_id":  frame.CallID,
					"content":  "read:" + frame.Name + ":" + frame.Arguments,
					"is_error": false,
				})
				_ = conn.WriteMessage(websocket.TextMessage, reply)
			case "tool_cancel":
				gotCancel.Store(true)
			case "displaced":
				gotDisplaced.Store(true)
				return
			}
		}
	}()

	// 1. MachineRequest initiated from Pod B reaches Machine on Pod A and returns payload.
	reqPayload, err := hubB.MachineRequestForUser(ctx, "mach-cross-1", orgID, aliceID, "fs_list", map[string]any{"path": "/workspace"}, 3*time.Second)
	require.NoError(t, err)
	require.Contains(t, string(reqPayload), `"README.md"`)

	// Wrong user is rejected with ErrForeignOwner even across pods.
	_, err = hubB.MachineRequestForUser(ctx, "mach-cross-1", orgID, crypto.UUIDv7(), "fs_list", nil, 3*time.Second)
	require.ErrorIs(t, err, hub.ErrForeignOwner)

	// 2. tool_dispatch initiated from Pod B reaches Machine on Pod A and returns tool_result.
	chatID := crypto.UUIDv7()
	callID := crypto.UUIDv7()
	resp, err := hubB.DispatchToolRemote(ctx, "mach-cross-1", hub.ToolDispatchRPCRequest{
		OrgID:     orgID,
		UserID:    aliceID,
		ChatID:    chatID,
		CallID:    callID,
		Name:      "project_read",
		Arguments: `{"path":"AGENTS.md"}`,
		TimeoutMs: 3000,
	})
	require.NoError(t, err)
	require.True(t, resp.OK)
	require.False(t, resp.IsError)
	require.Equal(t, `read:project_read:{"path":"AGENTS.md"}`, resp.Content)

	// 3. tool_cancel initiated from Pod B reaches Machine on Pod A.
	require.True(t, hubB.SendToolCancelRemote("mach-cross-1", orgID, "cancel-call-1"))
	require.Eventually(t, gotCancel.Load, 2*time.Second, 10*time.Millisecond)

	// 4. DisplaceMachine initiated from Pod B evicts Machine socket on Pod A!
	require.True(t, hubB.DisplaceMachine("mach-cross-1"))
	select {
	case <-loopDone:
	case <-time.After(3 * time.Second):
		t.Fatal("expected machine socket on Pod A to receive displaced frame and exit")
	}
	require.True(t, gotDisplaced.Load())

	require.Eventually(t, func() bool {
		return !hubA.MachineOnline("mach-cross-1") && !hubB.MachineOnline("mach-cross-1") && !hubC.MachineOnline("mach-cross-1")
	}, 3*time.Second, 10*time.Millisecond)

	// Dispatching to now-offline machine returns ErrMachineOffline cleanly (<1ms via ErrNoResponders).
	_, err = hubB.DispatchToolRemote(ctx, "mach-cross-1", hub.ToolDispatchRPCRequest{
		OrgID: orgID, UserID: aliceID, ChatID: chatID, CallID: crypto.UUIDv7(), Name: "project_read", Arguments: "{}", TimeoutMs: 1000,
	})
	require.ErrorIs(t, err, hub.ErrMachineOffline)
	_, err = hubB.MachineRequestForUser(ctx, "mach-cross-1", orgID, aliceID, "fs_list", nil, time.Second)
	require.ErrorIs(t, err, hub.ErrMachineOffline)

	statusMu.Lock()
	require.GreaterOrEqual(t, len(podBStatuses), 2)
	require.True(t, podBStatuses[0])
	require.False(t, podBStatuses[len(podBStatuses)-1])
	statusMu.Unlock()
}

func TestMultiReplicaLiveStreamingAndColdPodSnapshotRecovery(t *testing.T) {
	ctx := t.Context()
	workerBus, natsURL := bustest.Start(t)

	busA, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busA.Close)

	busB, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busB.Close)

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	turnID := crypto.UUIDv7()
	idleChatID := crypto.UUIDv7()
	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

	hubA := hub.NewLiveHub()
	hubA.ChatOwnerLookup = func(context.Context, string) (string, string, bool) { return orgID, aliceID, true }
	hubA.AttachBus(busA)
	t.Cleanup(hubA.Close)

	hubB := hub.NewLiveHub()
	hubB.ChatOwnerLookup = func(context.Context, string) (string, string, bool) { return orgID, aliceID, true }
	hubB.AttachBus(busB)
	t.Cleanup(hubB.Close)

	// Cold pod querying an idle chat returns immediately (<50ms) with empty buffers.
	startIdle := time.Now()
	require.Empty(t, hubB.LiveBuffersOrFetch(ctx, idleChatID))
	require.Less(t, time.Since(startIdle), 100*time.Millisecond)

	// Browser viewer on Pod A opens chatID -> triggers 0->1 dynamic NATS subscription.
	sinkA := hub.NewSocketSink("work", nil)
	memberA := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Sink: sinkA}
	memberA.SetUser(alice)
	require.True(t, hubA.RegisterMember(memberA))
	sinkA.SetView(chatID)

	// Worker publishes step 1 deltas via NATSLivePublisher.
	pub := restateexec.NewNATSLivePublisher(workerBus)
	stepPub, finish := pub.NewStepPublisher(chatID, turnID, 1)
	defer finish()

	require.NoError(t, stepPub.Publish(ctx, agentloop.LiveChunk{ChatID: chatID, TurnID: turnID, Step: 1, Kind: agentloop.LiveReset}))
	require.NoError(t, stepPub.Publish(ctx, agentloop.LiveChunk{ChatID: chatID, TurnID: turnID, Step: 1, Kind: agentloop.LiveThinkingDelta, Thinking: "plan"}))
	require.NoError(t, stepPub.Publish(ctx, agentloop.LiveChunk{ChatID: chatID, TurnID: turnID, Step: 1, Kind: agentloop.LiveDelta, Content: "hello "}))
	if flusher, ok := stepPub.(interface{ Flush(context.Context) error }); ok {
		require.NoError(t, flusher.Flush(ctx))
	}
	require.NoError(t, workerBus.Flush(ctx))

	// Pod A receives live buffer and live_frame on Alice's WS sink.
	require.Eventually(t, func() bool {
		return hubA.LiveBuffers(chatID).Text == "hello " && hubA.LiveBuffers(chatID).Thinking == "plan"
	}, 3*time.Second, 10*time.Millisecond)
	itemsA, _, _, _, _, _ := sinkA.Drain()
	require.NotEmpty(t, itemsA)

	// Pod B has NO viewers yet, so its local LiveBuffers is still empty (dynamic subscription!).
	require.Empty(t, hubB.LiveBuffers(chatID).Text)

	// Browser viewer opens chatID on cold Pod B mid-turn without fetching snapshot first:
	// when the next delta (Seq > 1) arrives, ApplyLiveChunk returns needSnapshot == true
	// and Pod B asynchronously fetches the full snapshot via bus.LiveSnapshotSubject(chatID)!
	var resetCalled atomic.Bool
	hubB.OnLiveResetCallback = func(_ context.Context, gotChat string) {
		if gotChat == chatID {
			resetCalled.Store(true)
		}
	}
	sinkB := hub.NewSocketSink("work", nil)
	memberB := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Sink: sinkB}
	memberB.SetUser(alice)
	require.True(t, hubB.RegisterMember(memberB))
	sinkB.SetView(chatID)

	require.NoError(t, stepPub.Publish(ctx, agentloop.LiveChunk{ChatID: chatID, TurnID: turnID, Step: 1, Kind: agentloop.LiveDelta, Content: "world"}))
	if flusher, ok := stepPub.(interface{ Flush(context.Context) error }); ok {
		require.NoError(t, flusher.Flush(ctx))
	}
	require.NoError(t, workerBus.Flush(ctx))

	require.Eventually(t, func() bool {
		buf := hubB.LiveBuffers(chatID)
		return buf.Text == "hello world" && buf.Thinking == "plan" && resetCalled.Load()
	}, 3*time.Second, 10*time.Millisecond)

	// Disconnect viewer on Pod A (1->0) and verify Pod A unsubscribes cleanly and stops receiving further chunks.
	hubA.UnregisterMember(aliceID, memberA.ConnID)
	require.NoError(t, busA.Flush(ctx))

	require.NoError(t, stepPub.Publish(ctx, agentloop.LiveChunk{ChatID: chatID, TurnID: turnID, Step: 1, Kind: agentloop.LiveDelta, Content: "!"}))
	if flusher, ok := stepPub.(interface{ Flush(context.Context) error }); ok {
		require.NoError(t, flusher.Flush(ctx))
	}
	require.NoError(t, workerBus.Flush(ctx))

	require.Eventually(t, func() bool {
		return hubB.LiveBuffers(chatID).Text == "hello world!"
	}, 3*time.Second, 10*time.Millisecond)
	require.Empty(t, hubA.LiveBuffers(chatID).Text, "Pod A should have cleared local buffer and unsubscribed after 1->0 viewers")
	require.Equal(t, "hello world!", hubA.LiveBuffersOrFetch(ctx, chatID).Text)

	// Also verify LiveBuffersOrFetch on a brand-new cold Pod C recovers the full buffer immediately.
	busC, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busC.Close)
	hubC := hub.NewLiveHub()
	hubC.AttachBus(busC)
	t.Cleanup(hubC.Close)
	bufC := hubC.LiveBuffersOrFetch(ctx, chatID)
	require.Equal(t, "hello world!", bufC.Text)
	require.Equal(t, "plan", bufC.Thinking)
}
