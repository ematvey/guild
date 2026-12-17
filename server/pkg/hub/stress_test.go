package hub_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/restateexec"
)

type stressHubMachineSender struct {
	liveHub *hub.LiveHub
	userID  string
}

func (s *stressHubMachineSender) IsMachineOnline(machineID string) bool {
	return s.liveHub.MachineOnline(machineID)
}

func (s *stressHubMachineSender) IsMachineLocal(machineID string) bool {
	return s.liveHub.IsMachineLocal(machineID)
}

func (s *stressHubMachineSender) SendToMachine(_ context.Context, machineID string, frame machines.MachineOutboundFrame) (string, error) {
	if frame.Type != "tool_dispatch" {
		return "", machines.ErrMachineOffline
	}
	argsJSON := "{}"
	if frame.Args != nil {
		raw, err := json.Marshal(frame.Args)
		if err != nil {
			return "", err
		}
		argsJSON = string(raw)
	}
	chatID := frame.ChatID
	if !crypto.IsUUID(chatID) {
		chatID = crypto.UUIDv7()
	}
	connID, ok := s.liveHub.SendToolDispatchForUser(machineID, frame.OrgID, s.userID, chatID, frame.RequestID, frame.Tool, argsJSON, frame.Workdir)
	if !ok {
		return "", machines.ErrMachineOffline
	}
	return connID, nil
}

func (s *stressHubMachineSender) CancelTool(machineID, orgID, connID, callID string) {
	s.liveHub.SendToolCancel(machineID, orgID, connID, callID)
}

func (s *stressHubMachineSender) DispatchToolRemote(ctx context.Context, req machines.ToolDispatchRequest, callID string) (*machines.ToolDispatchOutcome, error) {
	argsJSON := "{}"
	if req.Args != nil {
		raw, err := json.Marshal(req.Args)
		if err != nil {
			return nil, err
		}
		argsJSON = string(raw)
	}
	chatID := req.ChatID
	if !crypto.IsUUID(chatID) {
		chatID = crypto.UUIDv7()
	}
	resp, err := s.liveHub.DispatchToolRemote(ctx, req.MachineID, hub.ToolDispatchRPCRequest{
		OrgID:     req.OrgID,
		UserID:    s.userID,
		ChatID:    chatID,
		CallID:    callID,
		Name:      req.Tool,
		Arguments: argsJSON,
		Workdir:   req.Workdir,
		TimeoutMs: int(req.Timeout.Milliseconds()),
	})
	if err != nil {
		if errors.Is(err, hub.ErrMachineOffline) {
			return nil, machines.ErrMachineOffline
		}
		if errors.Is(err, hub.ErrMachineTimeout) {
			return nil, machines.ErrMachineTimeout
		}
		return nil, err
	}
	return &machines.ToolDispatchOutcome{
		Content: resp.Content,
		IsError: resp.IsError || (!resp.OK && resp.Error != ""),
		Error:   resp.Error,
	}, nil
}

func (s *stressHubMachineSender) CancelToolRemote(machineID, orgID, callID string) {
	s.liveHub.SendToolCancelRemote(machineID, orgID, callID)
}

func wireStressPod(t *testing.T, natsBus *bus.Bus, secret string, user *auth.User) (*hub.LiveHub, *hub.TicketStore, *machines.Dispatcher, *httptest.Server) {
	t.Helper()
	liveHub := hub.NewLiveHub()
	liveHub.ChatOwnerLookup = func(context.Context, string) (string, string, bool) {
		return user.OrgID, user.ID, true
	}

	sender := &stressHubMachineSender{liveHub: liveHub, userID: user.ID}
	dispatcher := machines.NewDispatcher(sender, 5*time.Second)

	liveHub.OnToolResult = func(res hub.ToolResultPayload) {
		dispatcher.Resolve(machines.MachineInboundResult{
			RequestID: res.CallID,
			OK:        !res.IsError,
			IsError:   res.IsError,
			Content:   res.Content,
		})
	}
	liveHub.OnMachineDisconnected = func(machineID, connID string) {
		dispatcher.FailConnection(machineID, connID)
	}
	liveHub.OnRemoteToolDispatch = func(ctx context.Context, machineID string, req hub.ToolDispatchRPCRequest) hub.ToolDispatchRPCResponse {
		var args map[string]any
		if req.Arguments != "" && req.Arguments != "{}" {
			_ = json.Unmarshal([]byte(req.Arguments), &args)
		}
		out, err := dispatcher.DispatchLocal(ctx, machines.ToolDispatchRequest{
			MachineID: machineID,
			OrgID:     req.OrgID,
			ChatID:    req.ChatID,
			CallID:    req.CallID,
			Tool:      req.Name,
			Args:      args,
			Workdir:   req.Workdir,
			Timeout:   time.Duration(req.TimeoutMs) * time.Millisecond,
		})
		if err != nil {
			resp := hub.ToolDispatchRPCResponse{OK: false, IsError: true, Error: err.Error()}
			switch {
			case errors.Is(err, machines.ErrMachineOffline), errors.Is(err, hub.ErrMachineOffline):
				resp.ErrorCode = "offline"
			case errors.Is(err, machines.ErrMachineTimeout), errors.Is(err, hub.ErrMachineTimeout), errors.Is(err, context.DeadlineExceeded):
				resp.ErrorCode = "timeout"
			case errors.Is(err, hub.ErrForeignOwner):
				resp.ErrorCode = "foreign_owner"
			}
			return resp
		}
		return hub.ToolDispatchRPCResponse{
			OK:      !out.IsError,
			Content: out.Content,
			IsError: out.IsError,
			Error:   out.Error,
		}
	}

	liveHub.AttachBus(natsBus)
	t.Cleanup(liveHub.Close)

	tickets := hub.NewTicketStore(secret, natsBus)
	t.Cleanup(tickets.Close)

	wsHandler := hub.NewHandler(liveHub, tickets, nil, nil, nil)
	mux := http.NewServeMux()
	wsHandler.RegisterRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), user)))
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	return liveHub, tickets, dispatcher, srv
}

type simMachine struct {
	id           string
	label        string
	podIdx       int
	conn         *websocket.Conn
	writeMu      sync.Mutex
	loopDone     chan struct{}
	displaced    atomic.Bool
	cancelMu     sync.Mutex
	cancels      map[string]int
	slowEntered  chan string
	slowRelease  chan struct{}
	releaseOnce  sync.Once
}

func (m *simMachine) sendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	return m.conn.WriteMessage(websocket.TextMessage, raw)
}

func (m *simMachine) releaseSlow() {
	m.releaseOnce.Do(func() { close(m.slowRelease) })
}

func (m *simMachine) hasCancel(callID string) bool {
	m.cancelMu.Lock()
	defer m.cancelMu.Unlock()
	return m.cancels[callID] > 0
}

func (m *simMachine) totalCancels() int {
	m.cancelMu.Lock()
	defer m.cancelMu.Unlock()
	total := 0
	for _, n := range m.cancels {
		total += n
	}
	return total
}

func connectSimMachine(t *testing.T, srv *httptest.Server, tickets *hub.TicketStore, user *auth.User, machineID, label string, podIdx int) *simMachine {
	t.Helper()
	ticket := tickets.Mint(hub.TicketIdentity{
		User:      user,
		ExpiresAt: time.Now().Add(time.Hour),
	})
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/ws?ticket=" + ticket + "&machine_id=" + machineID + "&label=" + label
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	require.NoError(t, err)

	_, rawHello, err := conn.ReadMessage()
	require.NoError(t, err)
	require.Contains(t, string(rawHello), `"type":"hello"`)

	m := &simMachine{
		id:          machineID,
		label:       label,
		podIdx:      podIdx,
		conn:        conn,
		loopDone:    make(chan struct{}),
		cancels:     make(map[string]int),
		slowEntered: make(chan string, 64),
		slowRelease: make(chan struct{}),
	}

	go func() {
		defer close(m.loopDone)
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
				if frame.Op == "slow_op" {
					select {
					case m.slowEntered <- frame.RequestID:
					default:
					}
					go func(reqID string) {
						<-m.slowRelease
						_ = m.sendJSON(map[string]any{
							"type":       "machine_response",
							"request_id": reqID,
							"ok":         true,
							"payload":    map[string]any{"machine": m.id, "slow": true},
						})
					}(frame.RequestID)
					continue
				}
				_ = m.sendJSON(map[string]any{
					"type":       "machine_response",
					"request_id": frame.RequestID,
					"ok":         true,
					"payload":    map[string]any{"machine": m.id, "op": frame.Op},
				})
			case "tool_dispatch":
				if frame.Name == "slow_tool" {
					select {
					case m.slowEntered <- frame.CallID:
					default:
					}
					continue
				}
				_ = m.sendJSON(map[string]any{
					"type":     "tool_result",
					"chat_id":  frame.ChatID,
					"call_id":  frame.CallID,
					"content":  fmt.Sprintf("ok:%s:%s:%s", m.id, frame.Name, frame.Arguments),
					"is_error": false,
				})
			case "tool_cancel":
				m.cancelMu.Lock()
				m.cancels[frame.CallID]++
				m.cancelMu.Unlock()
			case "displaced":
				m.displaced.Store(true)
				return
			}
		}
	}()

	t.Cleanup(func() {
		m.releaseSlow()
		_ = conn.Close()
		select {
		case <-m.loopDone:
		case <-time.After(2 * time.Second):
		}
	})
	return m
}

func TestStressMultiReplicaNATSChaos(t *testing.T) {
	ctx := t.Context()
	natsSrv, busA, natsURL := bustest.StartWithServer(t)

	busB, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busB.Close)

	busC, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busC.Close)

	workerBus1, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(workerBus1.Close)

	workerBus2, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(workerBus2.Close)

	orgID := crypto.UUIDv7()
	alice := &auth.User{
		ID:    crypto.UUIDv7(),
		OrgID: orgID,
		Email: "alice@example.com",
		Role:  "member",
	}

	const secret = "stress-cluster-shared-secret"
	hubA, ticketsA, dispA, srvA := wireStressPod(t, busA, secret, alice)
	hubB, ticketsB, dispB, srvB := wireStressPod(t, busB, secret, alice)
	hubC, ticketsC, dispC, srvC := wireStressPod(t, busC, secret, alice)

	hubs := []*hub.LiveHub{hubA, hubB, hubC}
	ticketStores := []*hub.TicketStore{ticketsA, ticketsB, ticketsC}
	dispatchers := []*machines.Dispatcher{dispA, dispB, dispC}
	servers := []*httptest.Server{srvA, srvB, srvC}
	buses := []*bus.Bus{busA, busB, busC}

	// Scenario F — Concurrent 3-Pod WS Ticket Claim Race (20 rounds x 30 goroutines).
	t.Run("ScenarioF_Concurrent3PodTicketClaimRace", func(t *testing.T) {
		const rounds = 20
		const perPod = 10
		var totalWinners atomic.Int32
		var totalAttempts atomic.Int32

		for round := range rounds {
			issuer := ticketStores[round%len(ticketStores)]
			sessionHash := fmt.Sprintf("session-hash-%02d", round)
			expires := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
			ticket := issuer.Mint(hub.TicketIdentity{
				User:        alice,
				Surface:     "work",
				SessionHash: sessionHash,
				ExpiresAt:   expires,
			})
			require.True(t, strings.HasPrefix(ticket, "gst_"))

			start := make(chan struct{})
			var wg sync.WaitGroup
			var roundWinners atomic.Int32
			for _, store := range ticketStores {
				for range perPod {
					wg.Add(1)
					go func(s *hub.TicketStore) {
						defer wg.Done()
						<-start
						totalAttempts.Add(1)
						if got := s.Consume(ticket); got != nil {
							roundWinners.Add(1)
							totalWinners.Add(1)
							require.NotNil(t, got.User)
							require.Equal(t, alice.ID, got.User.ID)
							require.Equal(t, orgID, got.User.OrgID)
							require.Equal(t, "work", got.Surface)
							require.Equal(t, sessionHash, got.SessionHash)
							require.True(t, got.ExpiresAt.Equal(expires))
						}
					}(store)
				}
			}
			close(start)
			wg.Wait()
			require.Equal(t, int32(1), roundWinners.Load(), "round %d must have exactly 1 winner", round)
		}
		require.Equal(t, int32(rounds*len(ticketStores)*perPod), totalAttempts.Load())
		require.Equal(t, int32(rounds), totalWinners.Load(), "exactly 20 winners across 600 attempts")
	})

	// Scenario G — Mid-Stream NATS Restart + Sequence-Gap Recovery + Cold Pod Join.
	parentT := t
	t.Run("ScenarioG_MidStreamNATSRestartAndColdPodJoin", func(t *testing.T) {
		const numChats = 8
		const preRestartChunks = 10
		const duringRestartChunks = 15
		const postRestartChunks = 15

		pub1 := restateexec.NewNATSLivePublisher(workerBus1)
		pub2 := restateexec.NewNATSLivePublisher(workerBus2)

		type chatStream struct {
			chatID        string
			turnID        string
			stepPub       agentloop.LivePublisher
			finish        func()
			expectedText  strings.Builder
			expectedThink strings.Builder
			members       []struct {
				h      *hub.LiveHub
				connID string
			}
		}

		streams := make([]*chatStream, numChats)
		for i := range numChats {
			cs := &chatStream{
				chatID: crypto.UUIDv7(),
				turnID: crypto.UUIDv7(),
			}
			pub := pub1
			if i >= numChats/2 {
				pub = pub2
			}
			cs.stepPub, cs.finish = pub.NewStepPublisher(cs.chatID, cs.turnID, 1)
			t.Cleanup(cs.finish)

			// Spread browser viewers across Pods A & B (Pod C stays cold until later).
			attachViewer := func(h *hub.LiveHub) {
				sink := hub.NewSocketSink("work", nil)
				member := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: alice.ID, OrgID: orgID, Sink: sink}
				member.SetUser(alice)
				require.True(t, h.RegisterMember(member))
				sink.SetView(cs.chatID)
				cs.members = append(cs.members, struct {
					h      *hub.LiveHub
					connID string
				}{h: h, connID: member.ConnID})
			}
			switch i % 3 {
			case 0:
				attachViewer(hubA)
			case 1:
				attachViewer(hubB)
			default:
				attachViewer(hubA)
				attachViewer(hubB)
			}
			streams[i] = cs
		}
		t.Cleanup(func() {
			for _, cs := range streams {
				for _, m := range cs.members {
					m.h.UnregisterMember(alice.ID, m.connID)
				}
			}
		})

		require.NoError(t, busA.Flush(ctx))
		require.NoError(t, busB.Flush(ctx))

		// Wave 1: reset + initial bursts before NATS restart.
		for i, cs := range streams {
			require.NoError(t, cs.stepPub.Publish(ctx, agentloop.LiveChunk{
				ChatID: cs.chatID, TurnID: cs.turnID, Step: 1, Kind: agentloop.LiveReset,
			}))
			for j := range preRestartChunks {
				think := fmt.Sprintf("T%d-%02d ", i, j)
				tok := fmt.Sprintf("A%d-%02d ", i, j)
				cs.expectedThink.WriteString(think)
				cs.expectedText.WriteString(tok)
				require.NoError(t, cs.stepPub.Publish(ctx, agentloop.LiveChunk{
					ChatID: cs.chatID, TurnID: cs.turnID, Step: 1, Kind: agentloop.LiveThinkingDelta, Thinking: think,
				}))
				require.NoError(t, cs.stepPub.Publish(ctx, agentloop.LiveChunk{
					ChatID: cs.chatID, TurnID: cs.turnID, Step: 1, Kind: agentloop.LiveDelta, Content: tok,
				}))
			}
			if flusher, ok := cs.stepPub.(interface{ Flush(context.Context) error }); ok {
				require.NoError(t, flusher.Flush(ctx))
			}
		}
		require.NoError(t, workerBus1.Flush(ctx))
		require.NoError(t, workerBus2.Flush(ctx))

		for _, cs := range streams {
			wantText := cs.expectedText.String()
			wantThink := cs.expectedThink.String()
			for _, m := range cs.members {
				require.Eventually(t, func() bool {
					buf := m.h.LiveBuffers(cs.chatID)
					return buf.Text == wantText && buf.Thinking == wantThink
				}, 5*time.Second, 10*time.Millisecond)
			}
		}

		// Wave 2: restart embedded NATS server mid-stream while workers keep publishing rapid bursts
		// on chats 2..7; chats 0..1 stay completely silent across and after the restart so any pod
		// that reconnects before the worker must still recover the pre-restart live buffer!
		restartStarted := make(chan struct{})
		streamErrCh := make(chan error, numChats)
		var streamWG sync.WaitGroup
		for i, cs := range streams {
			if i < 2 {
				continue
			}
			streamWG.Add(1)
			go func(idx int, cs *chatStream) {
				defer streamWG.Done()
				<-restartStarted
				for j := range duringRestartChunks {
					think := fmt.Sprintf("M%d-%02d ", idx, j)
					tok := fmt.Sprintf("B%d-%02d ", idx, j)
					cs.expectedThink.WriteString(think)
					cs.expectedText.WriteString(tok)
					_ = cs.stepPub.Publish(ctx, agentloop.LiveChunk{
						ChatID: cs.chatID, TurnID: cs.turnID, Step: 1, Kind: agentloop.LiveThinkingDelta, Thinking: think,
					})
					_ = cs.stepPub.Publish(ctx, agentloop.LiveChunk{
						ChatID: cs.chatID, TurnID: cs.turnID, Step: 1, Kind: agentloop.LiveDelta, Content: tok,
					})
					time.Sleep(5 * time.Millisecond)
				}
				streamErrCh <- nil
			}(i, cs)
		}

		close(restartStarted)
		natsSrv, _ = bustest.Restart(parentT, natsSrv)
		streamWG.Wait()
		close(streamErrCh)
		for err := range streamErrCh {
			require.NoError(t, err)
		}

		// Wait for every bus to reconnect to the restarted NATS server.
		allBuses := []*bus.Bus{busA, busB, busC, workerBus1, workerBus2}
		require.Eventually(t, func() bool {
			for _, b := range allBuses {
				if !b.IsConnected() {
					return false
				}
			}
			return true
		}, 10*time.Second, 20*time.Millisecond)
		for _, b := range allBuses {
			require.NoError(t, b.Flush(ctx))
		}

		// Wave 3: post-restart streaming bursts on chats 4..7 while cold Pod C also joins live
		// viewers on chats 4..5 mid-burst to stress snapshotInFlight vs concurrent tail deltas!
		var podCViewers []string
		for i := 4; i <= 5; i++ {
			sinkC := hub.NewSocketSink("work", nil)
			memberC := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: alice.ID, OrgID: orgID, Sink: sinkC}
			memberC.SetUser(alice)
			require.True(t, hubC.RegisterMember(memberC))
			sinkC.SetView(streams[i].chatID)
			podCViewers = append(podCViewers, memberC.ConnID)
		}
		t.Cleanup(func() {
			for _, connID := range podCViewers {
				hubC.UnregisterMember(alice.ID, connID)
			}
		})
		require.NoError(t, busC.Flush(ctx))

		for i, cs := range streams {
			if i >= numChats/2 {
				for j := range postRestartChunks {
					tok := fmt.Sprintf("C%d-%02d ", i, j)
					cs.expectedText.WriteString(tok)
					require.NoError(t, cs.stepPub.Publish(ctx, agentloop.LiveChunk{
						ChatID: cs.chatID, TurnID: cs.turnID, Step: 1, Kind: agentloop.LiveDelta, Content: tok,
					}))
					// Flush every chunk on chats 4..5 to create rapid back-to-back Seq increments
					// racing cold Pod C's snapshot fetch!
					if i == 4 || i == 5 {
						if flusher, ok := cs.stepPub.(interface{ Flush(context.Context) error }); ok {
							require.NoError(t, flusher.Flush(ctx))
						}
					}
				}
			}
			if i >= 2 {
				if flusher, ok := cs.stepPub.(interface{ Flush(context.Context) error }); ok {
					require.NoError(t, flusher.Flush(ctx))
				}
			}
		}
		require.NoError(t, workerBus1.Flush(ctx))
		require.NoError(t, workerBus2.Flush(ctx))

		// Verify Pods A & B recover exact complete text + thinking with zero dropped chunks and zero duplication.
		for i, cs := range streams {
			wantText := cs.expectedText.String()
			wantThink := cs.expectedThink.String()
			for _, m := range cs.members {
				require.Eventually(t, func() bool {
					buf := m.h.LiveBuffers(cs.chatID)
					return buf.Text == wantText && buf.Thinking == wantThink
				}, 5*time.Second, 15*time.Millisecond, "chat %d buffer mismatch: got text len=%d want len=%d", i, len(m.h.LiveBuffers(cs.chatID).Text), len(wantText))
			}
		}
		// Verify Pod C live viewers on chats 4..5 also converged without losing tail deltas during snapshotInFlight!
		for i := 4; i <= 5; i++ {
			cs := streams[i]
			wantText := cs.expectedText.String()
			wantThink := cs.expectedThink.String()
			require.Eventually(t, func() bool {
				buf := hubC.LiveBuffers(cs.chatID)
				return buf.Text == wantText && buf.Thinking == wantThink
			}, 5*time.Second, 15*time.Millisecond, "Pod C live viewer chat %d mismatch: got text len=%d want len=%d", i, len(hubC.LiveBuffers(cs.chatID).Text), len(wantText))
		}

		// Cold Pod C joins via LiveBuffersOrFetch across all 8 chats and recovers exact complete state.
		var coldWG sync.WaitGroup
		for i, cs := range streams {
			coldWG.Add(1)
			go func(idx int, cs *chatStream) {
				defer coldWG.Done()
				wantText := cs.expectedText.String()
				wantThink := cs.expectedThink.String()
				got := hubC.LiveBuffersOrFetch(ctx, cs.chatID)
				require.Equal(t, wantText, got.Text, "cold Pod C text mismatch on chat %d", idx)
				require.Equal(t, wantThink, got.Thinking, "cold Pod C thinking mismatch on chat %d", idx)
			}(i, cs)
		}
		coldWG.Wait()
	})

	// Scenario H — Cross-Pod Paired-Machine RPC Storm + Turn-Stop Cancellation + Displacement.
	t.Run("ScenarioH_CrossPodMachineRPCStormCancelAndDisplacement", func(t *testing.T) {
		// Connect 5 paired machines across Pods A, B, and C.
		machinePods := []int{0, 0, 1, 1, 2}
		sims := make([]*simMachine, len(machinePods))
		for i, podIdx := range machinePods {
			mID := fmt.Sprintf("mach-stress-%d", i)
			label := fmt.Sprintf("WORKSTATION-%d", i)
			sims[i] = connectSimMachine(t, servers[podIdx], ticketStores[podIdx], alice, mID, label, podIdx)
		}

		// Verify accurate presence across all 3 pods for all 5 machines.
		require.Eventually(t, func() bool {
			for i, podIdx := range machinePods {
				mID := sims[i].id
				for p, h := range hubs {
					if !h.MachineOnline(mID) || h.MachineLabel(mID) != sims[i].label {
						return false
					}
					if h.IsMachineLocal(mID) != (p == podIdx) {
						return false
					}
				}
			}
			return true
		}, 5*time.Second, 15*time.Millisecond)

		// 1. Fire 30 concurrent cross-pod Dispatch + MachineRequest calls across Pods A/B/C.
		const rpcCount = 30
		var rpcWG sync.WaitGroup
		rpcStart := make(chan struct{})
		for i := range rpcCount {
			rpcWG.Add(1)
			go func(idx int) {
				defer rpcWG.Done()
				<-rpcStart
				target := sims[idx%len(sims)]
				// Always pick a caller pod DIFFERENT from the pod hosting target.
				callerPod := (target.podIdx + 1 + (idx % 2)) % len(hubs)
				if idx%2 == 0 {
					out, err := dispatchers[callerPod].Dispatch(ctx, machines.ToolDispatchRequest{
						MachineID: target.id,
						OrgID:     orgID,
						ChatID:    crypto.UUIDv7(),
						CallID:    crypto.UUIDv7(),
						Tool:      "project_read",
						Args:      map[string]any{"idx": idx},
						Timeout:   4 * time.Second,
					})
					require.NoError(t, err, "cross-pod Dispatch #%d failed", idx)
					require.False(t, out.IsError)
					require.Contains(t, out.Content, "ok:"+target.id+":project_read:")
				} else {
					payload, err := hubs[callerPod].MachineRequestForUser(ctx, target.id, orgID, alice.ID, "fs_list", map[string]any{"idx": idx}, 4*time.Second)
					require.NoError(t, err, "cross-pod MachineRequest #%d failed", idx)
					require.Contains(t, string(payload), target.id)
				}
			}(i)
		}
		close(rpcStart)
		rpcWG.Wait()

		// 2. Concurrent tool_cancel triggered via NATS guild.stop.<turn_id> on 3 slow cross-pod dispatches.
		stopPublisher := restateexec.NewNATSStopPublisher(workerBus1)
		const cancelCount = 3
		cancelCallIDs := make([]string, cancelCount)
		cancelTurnIDs := make([]string, cancelCount)
		cancelTargets := make([]*simMachine, cancelCount)
		cancelErrs := make(chan error, cancelCount)
		var cancelWG sync.WaitGroup

		for i := range cancelCount {
			target := sims[i] // mach-stress-0 (Pod A), mach-stress-1 (Pod A), mach-stress-2 (Pod B)
			callerPod := (target.podIdx + 1) % len(hubs)
			callID := crypto.UUIDv7()
			turnID := crypto.UUIDv7()
			cancelCallIDs[i] = callID
			cancelTurnIDs[i] = turnID
			cancelTargets[i] = target

			callCtx, cancelCall := context.WithTimeout(ctx, 5*time.Second)
			stopSub, err := buses[callerPod].Subscribe(bus.TurnStopSubject(turnID), func(_ *nats.Msg) {
				cancelCall()
			})
			require.NoError(t, err)
			require.NoError(t, buses[callerPod].Flush(ctx))

			cancelWG.Add(1)
			go func(pod int, m *simMachine, cID string, cCtx context.Context, sub *nats.Subscription, cancelFn context.CancelFunc) {
				defer cancelWG.Done()
				defer func() {
					_ = sub.Unsubscribe()
					cancelFn()
				}()
				_, err := dispatchers[pod].Dispatch(cCtx, machines.ToolDispatchRequest{
					MachineID: m.id,
					OrgID:     orgID,
					ChatID:    crypto.UUIDv7(),
					CallID:    cID,
					Tool:      "slow_tool",
					Args:      map[string]any{"wait": true},
					Timeout:   5 * time.Second,
				})
				cancelErrs <- err
			}(callerPod, target, callID, callCtx, stopSub, cancelCall)
		}

		// Wait until all 3 slow tool_dispatch calls reach their target machines.
		for i := range cancelCount {
			select {
			case gotCall := <-cancelTargets[i].slowEntered:
				require.Equal(t, cancelCallIDs[i], gotCall)
			case <-time.After(4 * time.Second):
				t.Fatalf("slow_tool %d did not reach machine %s", i, cancelTargets[i].id)
			}
		}

		// Fire guild.stop.<turn_id> concurrently for all 3 turns.
		for _, turnID := range cancelTurnIDs {
			require.NoError(t, stopPublisher.Stop(ctx, turnID))
		}
		require.NoError(t, workerBus1.Flush(ctx))

		cancelWG.Wait()
		close(cancelErrs)
		for err := range cancelErrs {
			require.Error(t, err, "cancelled cross-pod Dispatch must return an error")
		}
		for i := range cancelCount {
			require.Eventually(t, func() bool {
				return cancelTargets[i].hasCancel(cancelCallIDs[i])
			}, 3*time.Second, 10*time.Millisecond, "machine %s must receive tool_cancel for %s", cancelTargets[i].id, cancelCallIDs[i])
		}

		// 3. Mid-flight machine displacement from another pod on machines 3 (Pod B) and 4 (Pod C).
		displaceTargets := []*simMachine{sims[3], sims[4]}
		var inflightWG sync.WaitGroup
		dispErrCh := make(chan error, len(displaceTargets)*2)

		for _, target := range displaceTargets {
			callerPod := (target.podIdx + 1) % len(hubs)
			// In-flight slow tool Dispatch.
			inflightWG.Add(1)
			go func(pod int, m *simMachine) {
				defer inflightWG.Done()
				_, err := dispatchers[pod].Dispatch(ctx, machines.ToolDispatchRequest{
					MachineID: m.id,
					OrgID:     orgID,
					ChatID:    crypto.UUIDv7(),
					CallID:    crypto.UUIDv7(),
					Tool:      "slow_tool",
					Timeout:   5 * time.Second,
				})
				dispErrCh <- err
			}(callerPod, target)

			// In-flight slow MachineRequest.
			inflightWG.Add(1)
			go func(pod int, m *simMachine) {
				defer inflightWG.Done()
				_, err := hubs[pod].MachineRequestForUser(ctx, m.id, orgID, alice.ID, "slow_op", map[string]any{"k": "v"}, 5*time.Second)
				dispErrCh <- err
			}(callerPod, target)
		}

		// Wait until both slow calls (tool_dispatch + machine_request) have reached each displaced target.
		for _, target := range displaceTargets {
			for range 2 {
				select {
				case <-target.slowEntered:
				case <-time.After(4 * time.Second):
					t.Fatalf("in-flight RPC did not reach %s before displacement", target.id)
				}
			}
		}

		// Displace each target from a DIFFERENT pod.
		dispStart := time.Now()
		for _, target := range displaceTargets {
			evictPod := (target.podIdx + 2) % len(hubs)
			require.True(t, hubs[evictPod].DisplaceMachine(target.id))
		}

		inflightWG.Wait()
		close(dispErrCh)
		require.Less(t, time.Since(dispStart), 3*time.Second, "displaced in-flight RPCs must unblock immediately, not wait for timeout")
		for err := range dispErrCh {
			require.True(t, errors.Is(err, hub.ErrMachineOffline) || errors.Is(err, machines.ErrMachineOffline),
				"expected ErrMachineOffline after displacement, got %v", err)
		}

		for _, target := range displaceTargets {
			select {
			case <-target.loopDone:
			case <-time.After(3 * time.Second):
				t.Fatalf("displaced machine %s loop did not exit", target.id)
			}
			require.True(t, target.displaced.Load())
		}

		// Verify accurate presence across all 3 pods: machines 3 & 4 offline, machines 0..2 still online.
		require.Eventually(t, func() bool {
			for i, m := range sims {
				wantOnline := i < 3
				for _, h := range hubs {
					if h.MachineOnline(m.id) != wantOnline {
						return false
					}
				}
			}
			return true
		}, 3*time.Second, 15*time.Millisecond)

		// Subsequent calls to displaced machines fail fast with ErrMachineOffline.
		for _, target := range displaceTargets {
			callerPod := (target.podIdx + 1) % len(hubs)
			_, err := dispatchers[callerPod].Dispatch(ctx, machines.ToolDispatchRequest{
				MachineID: target.id, OrgID: orgID, ChatID: crypto.UUIDv7(), CallID: crypto.UUIDv7(), Tool: "project_read", Timeout: time.Second,
			})
			require.ErrorIs(t, err, machines.ErrMachineOffline)
			_, err = hubs[callerPod].MachineRequestForUser(ctx, target.id, orgID, alice.ID, "fs_list", nil, time.Second)
			require.ErrorIs(t, err, hub.ErrMachineOffline)
		}

		// 4. Concurrent displacement TOCTOU storm on machine 2: race 20 concurrent MachineRequests & Dispatches
		// against simultaneous DisplaceMachine — zero calls may hang until timeout!
		raceTarget := sims[2]
		raceStart := make(chan struct{})
		raceBegin := time.Now()
		var raceWG sync.WaitGroup
		for i := range 20 {
			raceWG.Add(1)
			go func(idx int) {
				defer raceWG.Done()
				<-raceStart
				callerPod := (raceTarget.podIdx + (idx % 3)) % len(hubs)
				if idx%2 == 0 {
					_, err := hubs[callerPod].MachineRequestForUser(ctx, raceTarget.id, orgID, alice.ID, "fs_list", nil, 4*time.Second)
					if err != nil {
						require.ErrorIs(t, err, hub.ErrMachineOffline)
					}
				} else {
					_, err := dispatchers[callerPod].Dispatch(ctx, machines.ToolDispatchRequest{
						MachineID: raceTarget.id, OrgID: orgID, ChatID: crypto.UUIDv7(), CallID: crypto.UUIDv7(), Tool: "project_read", Timeout: 4 * time.Second,
					})
					if err != nil {
						require.ErrorIs(t, err, machines.ErrMachineOffline)
					}
				}
			}(i)
		}
		raceWG.Add(1)
		go func() {
			defer raceWG.Done()
			<-raceStart
			hubs[(raceTarget.podIdx+1)%len(hubs)].DisplaceMachine(raceTarget.id)
		}()
		close(raceStart)
		raceWG.Wait()
		require.Less(t, time.Since(raceBegin), 2*time.Second, "concurrent displacement race must not leave any orphaned waiter hanging until timeout")
		require.Eventually(t, func() bool {
			for _, h := range hubs {
				if h.MachineOnline(raceTarget.id) {
					return false
				}
			}
			return true
		}, 3*time.Second, 15*time.Millisecond)
	})
}
