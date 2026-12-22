package restateexec

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	restatetest "github.com/restatedev/sdk-go/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/threads"
)

type stressPushRecorder struct {
	mu     sync.Mutex
	events []SubmitRequest
}

func (p *stressPushRecorder) OnTurnEnded(_ context.Context, in SubmitRequest, _ TurnResult) {
	p.mu.Lock()
	p.events = append(p.events, in)
	p.mu.Unlock()
}

func (p *stressPushRecorder) routineEvents(routineIDs map[string]bool) []SubmitRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []SubmitRequest
	for _, ev := range p.events {
		if routineIDs[ev.RoutineID] {
			out = append(out, ev)
		}
	}
	return out
}

type stressGuildTools struct{}

func (stressGuildTools) ToolDefinitions(context.Context, SubmitRequest) ([]agentloop.ToolDef, error) {
	return []agentloop.ToolDef{
		toolDefinition("fixture_tool", "Fixture echo tool", `{"type":"object"}`),
	}, nil
}

func (stressGuildTools) Execute(_ context.Context, _ SubmitRequest, call agentloop.ToolCall) (agentloop.ToolResult, error) {
	return agentloop.ToolResult{Content: "tool-ok:" + call.ID}, nil
}

type stressLLMController struct {
	mu       sync.Mutex
	handlers map[string]func(w http.ResponseWriter, r *http.Request, body string, attempt int)
	matchers []struct {
		match func(runID, body string) bool
		fn    func(w http.ResponseWriter, r *http.Request, body string, attempt int)
	}
	attempts map[string]int
}

func newStressLLMController() *stressLLMController {
	return &stressLLMController{
		handlers: make(map[string]func(w http.ResponseWriter, r *http.Request, body string, attempt int)),
		attempts: make(map[string]int),
	}
}

func (c *stressLLMController) handleRun(runID string, fn func(w http.ResponseWriter, r *http.Request, body string, attempt int)) {
	c.mu.Lock()
	c.handlers[runID] = fn
	c.mu.Unlock()
}

func (c *stressLLMController) handleMatch(match func(runID, body string) bool, fn func(w http.ResponseWriter, r *http.Request, body string, attempt int)) {
	c.mu.Lock()
	c.matchers = append(c.matchers, struct {
		match func(runID, body string) bool
		fn    func(w http.ResponseWriter, r *http.Request, body string, attempt int)
	}{match: match, fn: fn})
	c.mu.Unlock()
}

func (c *stressLLMController) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	runID := r.Header.Get("X-Guild-Run-Id")
	rawBody, _ := io.ReadAll(r.Body)
	body := string(rawBody)

	c.mu.Lock()
	c.attempts[runID]++
	attempt := c.attempts[runID]
	fn := c.handlers[runID]
	if fn == nil {
		for _, m := range c.matchers {
			if m.match(runID, body) {
				fn = m.fn
				break
			}
		}
	}
	c.mu.Unlock()

	if fn != nil {
		fn(w, r, body, attempt)
		return
	}
	sseWriteText(w, "default-reply", 20, 5)
}

func sseSend(w http.ResponseWriter, value any) {
	raw, _ := json.Marshal(value)
	fmt.Fprintf(w, "data: %s\n\n", raw)
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func sseWriteText(w http.ResponseWriter, text string, promptTokens, completionTokens int) {
	w.Header().Set("Content-Type", "text/event-stream")
	if promptTokens > 0 || completionTokens > 0 {
		sseSend(w, map[string]any{
			"choices": []any{},
			"usage": map[string]int{
				"prompt_tokens":     promptTokens,
				"completion_tokens": completionTokens,
				"total_tokens":      promptTokens + completionTokens,
			},
		})
	}
	if text != "" {
		sseSend(w, map[string]any{
			"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": text}}},
		})
	}
	sseSend(w, map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
	})
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func sseWriteTools(w http.ResponseWriter, calls []agentloop.ToolCall, promptTokens, completionTokens int) {
	w.Header().Set("Content-Type", "text/event-stream")
	if promptTokens > 0 || completionTokens > 0 {
		sseSend(w, map[string]any{
			"choices": []any{},
			"usage": map[string]int{
				"prompt_tokens":     promptTokens,
				"completion_tokens": completionTokens,
				"total_tokens":      promptTokens + completionTokens,
			},
		})
	}
	tc := make([]any, 0, len(calls))
	for i, call := range calls {
		tc = append(tc, map[string]any{
			"index": i,
			"id":    call.ID,
			"type":  "function",
			"function": map[string]string{
				"name":      call.Name,
				"arguments": call.Arguments,
			},
		})
	}
	sseSend(w, map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": tc}}},
	})
	sseSend(w, map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
	})
	fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func assertBalancedToolPairs(t *testing.T, msgs []agentloop.ModelMessage, label string) {
	t.Helper()
	for i := 0; i < len(msgs); i++ {
		if len(msgs[i].ToolCalls) > 0 {
			require.Equal(t, "assistant", msgs[i].Role, "%s: message %d with tool calls must be assistant", label, i)
			expected := make(map[string]bool, len(msgs[i].ToolCalls))
			for _, tc := range msgs[i].ToolCalls {
				expected[tc.ID] = true
			}
			j := i + 1
			for j < len(msgs) && msgs[j].Role == "tool" {
				require.True(t, expected[msgs[j].ToolCallID], "%s: unexpected tool result %q at index %d", label, msgs[j].ToolCallID, j)
				delete(expected, msgs[j].ToolCallID)
				j++
			}
			require.Empty(t, expected, "%s: dangling tool_calls without matching tool_result after index %d", label, i)
			i = j - 1
		} else {
			require.NotEqual(t, "tool", msgs[i].Role, "%s: orphaned tool result %q at index %d", label, msgs[i].ToolCallID, i)
		}
	}
}

func TestStressEngineConcurrencyAndChaos(t *testing.T) {
	ctx := t.Context()

	// 1. Start real Postgres 17 container and apply all migrations.
	pgContainer, err := testcontainers.Run(ctx, "public.ecr.aws/docker/library/postgres:17-alpine",
		testcontainers.WithEnv(map[string]string{"POSTGRES_DB": "guild", "POSTGRES_USER": "guild", "POSTGRES_PASSWORD": "fixture"}),
		testcontainers.WithExposedPorts("5432/tcp"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2)))
	testcontainers.CleanupContainer(t, pgContainer)
	require.NoError(t, err)
	pgHost, err := pgContainer.Host(ctx)
	require.NoError(t, err)
	pgPort, err := pgContainer.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)

	poolCfg, err := pgxpool.ParseConfig(fmt.Sprintf("postgres://guild:fixture@%s:%s/guild?sslmode=disable", pgHost, pgPort.Port()))
	require.NoError(t, err)
	poolCfg.MaxConns = 40
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, db.ApplyAllMigrations(ctx, pool, slog.New(slog.NewTextHandler(io.Discard, nil))))

	// 2. Seed org, user, harness, model route (4096 context limit), and profiles.
	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	_, err = pool.Exec(ctx, `INSERT INTO orgs(id,name) VALUES($1,'Stress Org')`, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO users(id,org_id,email,password_hash,role) VALUES($1,$2,'alice@example.com','fixture','member')`, aliceID, orgID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO model_routes(org_id,alias,provider,model,context_window,enabled,price_per_mtok_in_usd,price_per_mtok_out_usd)
		VALUES($1,'stress-model','openai','stress-model',4096,true,0,0)`, orgID)
	require.NoError(t, err)

	pgStore := NewPGStore(pool)
	pgStore.Objects = s3.NewMemoryStore()

	harnesses, err := pgStore.Runtime.EnsureBuiltinHarnesses(ctx, &orgID, []runtime.HarnessRow{{
		Slug: "general", Label: "General", ImageRef: "example.test/sandbox@sha256:" + strings.Repeat("a", 64),
		DefaultCPUMillicores: 500, DefaultMemoryBytes: 512 << 20, WakeupProbePort: 8081, WakeupProbePath: "/healthz", SnapshotFidelity: "volumes",
	}})
	require.NoError(t, err)

	defaultProfile, err := pgStore.Runtime.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID: orgID, Slug: "general", Label: "General", HarnessID: harnesses[0].ID, ModelRoute: "stress-model",
		IsDefaultThread: true, IsDefaultRoutine: true, AvailableInWork: true,
		SubagentPolicy: runtime.SubagentPolicy{Enabled: true, MaxDepth: 2, MaxConcurrent: 4, MaxTotalPerTurn: 8},
	})
	require.NoError(t, err)

	tightQuotaProfile, err := pgStore.Runtime.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID: orgID, Slug: "tight-quota", Label: "Tight Quota", HarnessID: harnesses[0].ID, ModelRoute: "stress-model",
		AvailableInWork: true,
		SubagentPolicy: runtime.SubagentPolicy{
			Enabled:         true,
			MaxDepth:        2,
			MaxConcurrent:   2,
			MaxTotalPerTurn: 3,
		},
	})
	require.NoError(t, err)

	// 3. Start embedded Core NATS + LiveHub + StopRegistry + controllable mock SSE LLM server.
	_, workerBus, natsURL := bustest.StartWithServer(t)
	hubBus, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(hubBus.Close)

	liveHub := hub.NewLiveHub()
	liveHub.ChatOwnerLookup = func(context.Context, string) (string, string, bool) { return orgID, aliceID, true }
	liveHub.AttachBus(hubBus)
	t.Cleanup(liveHub.Close)

	stops := NewStopRegistry()
	stopSub, err := SubscribeTurnStops(workerBus, stops)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stopSub.Unsubscribe() })

	llmCtrl := newStressLLMController()
	llmSrv := httptest.NewServer(llmCtrl)
	t.Cleanup(llmSrv.Close)

	pushRec := &stressPushRecorder{}

	// 4. Start real Restate 1.8.1 container with long StopGrace (10s) so Scenario B proves
	// immediate cancellation happens via NATS guild.stop.<turn_id> (<2s), never via StopGrace fallback!
	restateServer := NewRestateServer(Deps{
		Store:         pgStore,
		Routines:      pgStore,
		Subagents:     pgStore,
		GuildTools:    stressGuildTools{},
		Live:          NewNATSLivePublisher(workerBus),
		Stops:         stops,
		StopPublisher: NewNATSStopPublisher(workerBus),
		LLM:           agentloop.NewLLMClient(llmSrv.URL),
		Push:          pushRec,
	}, Config{
		MaxSteps:           12,
		StopGrace:          10 * time.Second,
		InteractionTimeout: 10 * time.Second,
		RoutineTimeout:     15 * time.Second,
	}).WithLogger(slog.NewTextHandler(io.Discard, nil), true)

	env := restatetest.StartWithOptions(t, restateServer,
		restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"),
		restatetest.WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0m"}),
		restatetest.DisableRestateLogs)
	client := &IngressClient{client: env.Ingress()}
	adapter := &TurnRuntimeAdapter{Ingress: client, Store: pgStore}

	createChat := func(t *testing.T, profileID string) string {
		t.Helper()
		chatID := crypto.UUIDv7()
		_, err := pool.Exec(ctx, `INSERT INTO chats(id,org_id,user_id,profile_id) VALUES($1,$2,$3,$4)`, chatID, orgID, aliceID, profileID)
		require.NoError(t, err)
		return chatID
	}
	waitTurn := func(t *testing.T, turnID string) TurnResult {
		t.Helper()
		wCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		res, err := ingress.WorkflowHandle[TurnResult](env.Ingress(), turnService, turnID).Attach(wCtx)
		require.NoError(t, err)
		return res
	}
	waitCompaction := func(t *testing.T, taskID string) threads.CompactionResult {
		t.Helper()
		wCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		res, err := ingress.WorkflowHandle[threads.CompactionResult](env.Ingress(), compactService, taskID).Attach(wCtx)
		require.NoError(t, err)
		return res
	}
	waitRoutine := func(t *testing.T, occID string) TurnResult {
		t.Helper()
		wCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		res, err := ingress.WorkflowHandle[TurnResult](env.Ingress(), routineService, occID).Attach(wCtx)
		require.NoError(t, err)
		return res
	}
	assertNoStuckState := func(t *testing.T, chatIDs []string) {
		t.Helper()
		var stuckCmds int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM turn_commands WHERE chat_id=ANY($1::uuid[]) AND status IN ('pending','running')`,
			chatIDs).Scan(&stuckCmds))
		require.Zero(t, stuckCmds, "expected zero pending/running turn_commands")
		var generatingChats int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM chats WHERE id=ANY($1::uuid[]) AND generating=true`,
			chatIDs).Scan(&generatingChats))
		require.Zero(t, generatingChats, "expected zero chats stuck with generating=true")
	}

	// =========================================================================
	// Scenario A — Concurrent Multi-Session Throughput & Steer-Bounce Storm
	// =========================================================================
	t.Run("ScenarioA_ConcurrentMultiSessionThroughputAndSteerBounceStorm", func(t *testing.T) {
		const numSessions = 16
		aliceUser := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}

		type sessionFixture struct {
			idx       int
			chatID    string
			turn1ID   string
			turn2ID   string
			steer1ID  string
			steer2ID  string
			steer1Txt string
			steer2Txt string
			step1In   chan struct{}
			step1Go   chan struct{}
			step2In   chan struct{}
			step2Go   chan struct{}
			stepCount atomic.Int32
		}

		sessions := make([]*sessionFixture, numSessions)
		chatIDs := make([]string, numSessions)
		for i := range numSessions {
			sf := &sessionFixture{
				idx:       i,
				chatID:    createChat(t, defaultProfile.ID),
				turn1ID:   crypto.UUIDv7(),
				turn2ID:   crypto.UUIDv7(),
				steer1ID:  crypto.UUIDv7(),
				steer2ID:  crypto.UUIDv7(),
				steer1Txt: fmt.Sprintf("steer-mid-stream-%02d", i),
				steer2Txt: fmt.Sprintf("steer-commit-bounce-%02d", i),
				step1In:   make(chan struct{}, 1),
				step1Go:   make(chan struct{}),
				step2In:   make(chan struct{}, 1),
				step2Go:   make(chan struct{}),
			}
			sessions[i] = sf
			chatIDs[i] = sf.chatID

			// Register live viewer on the first 4 chats to exercise NATS live fan-out under storm.
			if i < 4 {
				sink := hub.NewSocketSink("work", nil)
				member := &hub.LiveMember{ConnID: crypto.UUIDv7(), UserID: aliceID, OrgID: orgID, Sink: sink}
				member.SetUser(aliceUser)
				require.True(t, liveHub.RegisterMember(member))
				sink.SetView(sf.chatID)
				t.Cleanup(func() { liveHub.UnregisterMember(aliceID, member.ConnID) })
			}

			llmCtrl.handleRun(sf.turn1ID, func(w http.ResponseWriter, r *http.Request, body string, attempt int) {
				sf.stepCount.Store(int32(attempt))
				switch attempt {
				case 1:
					// Pause mid-stream so Steer 1 arrives while LLM is active + turn2 is queued.
					select {
					case sf.step1In <- struct{}{}:
					default:
					}
					select {
					case <-sf.step1Go:
					case <-r.Context().Done():
						return
					}
					sseWriteTools(w, []agentloop.ToolCall{{
						ID:        fmt.Sprintf("call-a-%02d", sf.idx),
						Name:      "fixture_tool",
						Arguments: `{}`,
					}}, 40, 10)
				case 2:
					// Step 2 already drained Steer 1; pause so Steer 2 arrives BEFORE CommitTurnResult,
					// deterministically triggering the CommitTurnResult steer-bounce path!
					assert.Contains(t, body, sf.steer1Txt)
					select {
					case sf.step2In <- struct{}{}:
					default:
					}
					select {
					case <-sf.step2Go:
					case <-r.Context().Done():
						return
					}
					sseWriteText(w, fmt.Sprintf("pre-bounce-reply-%02d", sf.idx), 50, 10)
				default:
					// Step 3 runs after CommitTurnResult bounced with Steer 2!
					assert.Contains(t, body, sf.steer2Txt)
					sseWriteText(w, fmt.Sprintf("final-turn1-reply-%02d", sf.idx), 60, 10)
				}
			})

			llmCtrl.handleRun(sf.turn2ID, func(w http.ResponseWriter, _ *http.Request, body string, _ int) {
				assert.Contains(t, body, sf.steer1Txt)
				assert.Contains(t, body, sf.steer2Txt)
				sseWriteText(w, fmt.Sprintf("followup-turn2-reply-%02d", sf.idx), 70, 10)
			})
		}

		// Launch all 16 concurrent sessions simultaneously behind a start barrier!
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, sf := range sessions {
			wg.Add(1)
			go func(sf *sessionFixture) {
				defer wg.Done()
				<-start

				_, err := client.Submit(ctx, sf.chatID, SubmitRequest{
					MessageID: sf.turn1ID, OrgID: orgID, UserID: aliceID, ChatID: sf.chatID,
					ProfileID: &defaultProfile.ID, Text: fmt.Sprintf("turn1-prompt-%02d", sf.idx),
				})
				require.NoError(t, err)

				// Wait for Step 1 to enter LLM, then fire Steer 1 AND queue follow-up turn2 concurrently.
				select {
				case <-sf.step1In:
				case <-time.After(15 * time.Second):
					t.Errorf("session %d step1 did not enter LLM", sf.idx)
					return
				}

				var midWG sync.WaitGroup
				midWG.Add(2)
				go func() {
					defer midWG.Done()
					require.NoError(t, objectCommand(ctx, client, chatService, sf.chatID, "EnqueueSteer", SteerInput{
						ID: sf.steer1ID, TurnID: sf.turn1ID, Text: sf.steer1Txt,
					}))
				}()
				go func() {
					defer midWG.Done()
					_, err := client.Submit(ctx, sf.chatID, SubmitRequest{
						MessageID: sf.turn2ID, OrgID: orgID, UserID: aliceID, ChatID: sf.chatID,
						ProfileID: &defaultProfile.ID, Text: fmt.Sprintf("turn2-prompt-%02d", sf.idx), Mode: "queue",
					})
					require.NoError(t, err)
				}()
				midWG.Wait()
				close(sf.step1Go)

				// Wait for Step 2 (after DrainSteers) to enter LLM, then enqueue Steer 2 to hit CommitTurnResult bounce.
				select {
				case <-sf.step2In:
				case <-time.After(15 * time.Second):
					t.Errorf("session %d step2 did not enter LLM", sf.idx)
					return
				}
				require.NoError(t, objectCommand(ctx, client, chatService, sf.chatID, "EnqueueSteer", SteerInput{
					ID: sf.steer2ID, TurnID: sf.turn1ID, Text: sf.steer2Txt,
				}))
				close(sf.step2Go)

				res1 := waitTurn(t, sf.turn1ID)
				require.Equal(t, "completed", res1.Status, "session %d turn1 failed: %s", sf.idx, res1.Error)
				res2 := waitTurn(t, sf.turn2ID)
				require.Equal(t, "completed", res2.Status, "session %d turn2 failed: %s", sf.idx, res2.Error)
			}(sf)
		}
		close(start)
		wg.Wait()

		assertNoStuckState(t, chatIDs)

		// Verify warm ChatSession state, EvictColdState, cold PGStore.Hydrate parity, and zero duplicate user_message rows.
		for _, sf := range sessions {
			require.Equal(t, int32(3), sf.stepCount.Load(), "session %d turn1 must have executed 3 steps (including steer-bounce)", sf.idx)

			warmState, err := client.State(ctx, sf.chatID)
			require.NoError(t, err)
			require.Empty(t, warmState.ActiveTurnID)
			require.Empty(t, warmState.Queue)
			require.Empty(t, warmState.Steers)

			hasUserText := func(msgs []agentloop.ModelMessage, want string) bool {
				return slices.ContainsFunc(msgs, func(m agentloop.ModelMessage) bool {
					return m.Role == "user" && m.Text == want
				})
			}
			require.True(t, hasUserText(warmState.Messages, sf.steer1Txt), "warm state missing steer1 on session %d", sf.idx)
			require.True(t, hasUserText(warmState.Messages, sf.steer2Txt), "warm state missing steer2 on session %d", sf.idx)

			require.NoError(t, objectCommand(ctx, client, chatService, sf.chatID, "EvictColdState", warmState.ActivitySeq))
			evictedState, err := client.State(ctx, sf.chatID)
			require.NoError(t, err)
			require.False(t, evictedState.Hydrated)

			coldMsgs, err := pgStore.Hydrate(ctx, sf.chatID)
			require.NoError(t, err)
			require.True(t, hasUserText(coldMsgs, sf.steer1Txt), "cold Hydrate missing steer1 on session %d", sf.idx)
			require.True(t, hasUserText(coldMsgs, sf.steer2Txt), "cold Hydrate missing steer2 on session %d", sf.idx)
			assertBalancedToolPairs(t, coldMsgs, fmt.Sprintf("ScenarioA-session-%02d", sf.idx))

			// Verify zero duplicate user_message rows (exact 4: turn1, steer1, steer2, turn2).
			var userMsgCount, distinctContent int
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT count(*), count(DISTINCT payload->>'content') FROM thread_events WHERE chat_id=$1 AND type='user_message'`,
				sf.chatID).Scan(&userMsgCount, &distinctContent))
			require.Equal(t, 4, userMsgCount, "session %d expected 4 user_message rows, got %d", sf.idx, userMsgCount)
			require.Equal(t, 4, distinctContent, "session %d detected duplicate user_message content", sf.idx)
		}
	})

	// =========================================================================
	// Scenario B — Mid-Stream Stop & StopAndSend Race Storm
	// =========================================================================
	t.Run("ScenarioB_MidStreamStopAndStopAndSendRaceStorm", func(t *testing.T) {
		const numChats = 6
		type stopFixture struct {
			idx           int
			chatID        string
			turnID        string
			replacementID string
			partialText   string
			stopAndSend   bool
			useQueueThen  bool
			entered       chan struct{}
			aborted       chan time.Time
		}

		fixtures := make([]*stopFixture, numChats)
		chatIDs := make([]string, numChats)
		for i := range numChats {
			f := &stopFixture{
				idx:          i,
				chatID:       createChat(t, defaultProfile.ID),
				turnID:       crypto.UUIDv7(),
				partialText:  fmt.Sprintf("partial-stream-chat-%d", i),
				stopAndSend:  i >= 3,
				useQueueThen: i == 5,
				entered:      make(chan struct{}, 1),
				aborted:      make(chan time.Time, 1),
			}
			if f.stopAndSend {
				f.replacementID = crypto.UUIDv7()
			}
			fixtures[i] = f
			chatIDs[i] = f.chatID

			llmCtrl.handleRun(f.turnID, func(w http.ResponseWriter, r *http.Request, _ string, _ int) {
				w.Header().Set("Content-Type", "text/event-stream")
				sseSend(w, map[string]any{
					"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": f.partialText}}},
				})
				select {
				case f.entered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case f.aborted <- time.Now():
				default:
				}
			})

			if f.replacementID != "" {
				llmCtrl.handleRun(f.replacementID, func(w http.ResponseWriter, _ *http.Request, _ string, _ int) {
					sseWriteText(w, fmt.Sprintf("replacement-answer-%d", f.idx), 30, 10)
				})
			}
		}

		// Submit all 6 slow turns concurrently.
		for _, f := range fixtures {
			_, err := client.Submit(ctx, f.chatID, SubmitRequest{
				MessageID: f.turnID, OrgID: orgID, UserID: aliceID, ChatID: f.chatID,
				ProfileID: &defaultProfile.ID, Text: fmt.Sprintf("slow-prompt-%d", f.idx),
			})
			require.NoError(t, err)
		}

		// Wait until all 6 have emitted partial streamed text and blocked in the mock SSE handler.
		for _, f := range fixtures {
			select {
			case <-f.entered:
			case <-time.After(15 * time.Second):
				t.Fatalf("chat %d slow turn never entered mock LLM", f.idx)
			}
		}

		// Queue replacement first on chat 5 so we exercise both Mode="stop_and_send" AND StopAndSend(queuedID)!
		_, err := client.Submit(ctx, fixtures[5].chatID, SubmitRequest{
			MessageID: fixtures[5].replacementID, OrgID: orgID, UserID: aliceID, ChatID: fixtures[5].chatID,
			ProfileID: &defaultProfile.ID, Text: "queued-then-stop-and-send", Mode: "queue",
		})
		require.NoError(t, err)

		// Concurrently fire duplicate RequestStop storms on chats 0..2 and StopAndSend on chats 3..5.
		stopTriggerTime := time.Now()
		var stormWG sync.WaitGroup
		stormStart := make(chan struct{})
		for _, f := range fixtures {
			if !f.stopAndSend {
				// 3 concurrent duplicate RequestStop calls on the same turn!
				for range 3 {
					stormWG.Add(1)
					go func(f *stopFixture) {
						defer stormWG.Done()
						<-stormStart
						require.NoError(t, objectCommand(ctx, client, chatService, f.chatID, "RequestStop", f.turnID))
					}(f)
				}
			} else if f.useQueueThen {
				stormWG.Add(1)
				go func(f *stopFixture) {
					defer stormWG.Done()
					<-stormStart
					require.NoError(t, adapter.StopAndSend(ctx, orgID, aliceID, f.chatID, f.replacementID))
				}(f)
			} else {
				// Fire duplicate concurrent Submit(Mode="stop_and_send") for idempotency under race!
				for range 2 {
					stormWG.Add(1)
					go func(f *stopFixture) {
						defer stormWG.Done()
						<-stormStart
						_, err := client.Submit(ctx, f.chatID, SubmitRequest{
							MessageID: f.replacementID, OrgID: orgID, UserID: aliceID, ChatID: f.chatID,
							ProfileID: &defaultProfile.ID, Text: fmt.Sprintf("stop-and-send-%d", f.idx), Mode: "stop_and_send",
						})
						require.NoError(t, err)
					}(f)
				}
			}
		}
		close(stormStart)
		stormWG.Wait()

		// Verify NATS guild.stop.<turn_id> aborted EVERY in-flight mock LLM stream immediately (<2s, NOT 10s StopGrace!).
		for _, f := range fixtures {
			select {
			case abortedAt := <-f.aborted:
				elapsed := abortedAt.Sub(stopTriggerTime)
				require.Less(t, elapsed, 2*time.Second, "chat %d LLM stream abort took %s (expected <2s via NATS stop)", f.idx, elapsed)
			case <-time.After(3 * time.Second):
				t.Fatalf("chat %d LLM stream was not aborted within 3s", f.idx)
			}
		}

		// Verify all 6 original turns cancelled cleanly with partial text + interrupted:true, and 3 replacements completed.
		for _, f := range fixtures {
			res := waitTurn(t, f.turnID)
			require.Equal(t, "cancelled", res.Status, "chat %d original turn status", f.idx)
			require.Equal(t, f.partialText, res.Text, "chat %d partial text must be preserved", f.idx)

			if f.replacementID != "" {
				rep := waitTurn(t, f.replacementID)
				require.Equal(t, "completed", rep.Status, "chat %d replacement turn failed: %s", f.idx, rep.Error)
				require.Equal(t, fmt.Sprintf("replacement-answer-%d", f.idx), rep.Text)
			}

			// Verify persisted assistant_message with interrupted:true and partial text.
			var interruptedCount int
			require.NoError(t, pool.QueryRow(ctx,
				`SELECT count(*) FROM thread_events
				 WHERE chat_id=$1 AND type='assistant_message'
				   AND (payload->>'interrupted')::boolean = true
				   AND payload::text LIKE $2`,
				f.chatID, "%"+f.partialText+"%").Scan(&interruptedCount))
			require.Equal(t, 1, interruptedCount, "chat %d must persist partial text with interrupted:true", f.idx)

			st, err := client.State(ctx, f.chatID)
			require.NoError(t, err)
			require.Empty(t, st.ActiveTurnID)
			require.Empty(t, st.StoppingTurnID)
		}
		assertNoStuckState(t, chatIDs)
	})

	// =========================================================================
	// Scenario C — Subagent Fan-Out, Quota Contention & Async Delivery Storm
	// =========================================================================
	t.Run("ScenarioC_SubagentFanOutQuotaContentionAndAsyncDeliveryStorm", func(t *testing.T) {
		parentChat := createChat(t, tightQuotaProfile.ID)
		parentTurnID := crypto.UUIDv7()

		syncChild1Entered := make(chan struct{}, 1)
		syncChild1Release := make(chan struct{})
		asyncChild2Entered := make(chan struct{}, 1)
		asyncChild2Release := make(chan struct{})
		asyncChild5Entered := make(chan struct{}, 1)
		asyncChild5Release := make(chan struct{})
		parentStep3Entered := make(chan struct{}, 1)
		parentStep3Release := make(chan struct{})
		wakeupDone := make(chan string, 1)

		var step2Body, step3Body, step4Body string
		var bodyMu sync.Mutex

		llmCtrl.handleRun(parentTurnID, func(w http.ResponseWriter, r *http.Request, body string, attempt int) {
			switch attempt {
			case 1:
				// Step 1: 4 parallel spawns against max_concurrent=2, max_total_per_turn=3.
				// call_1 (sync) & call_2 (async) succeed; call_3 (sync) & call_4 (async) hit 409 quota!
				sseWriteTools(w, []agentloop.ToolCall{
					{ID: "call_1", Name: "spawn_subagent", Arguments: `{"prompt":"[SCENARIO-C:sync-1]","mode":"sync"}`},
					{ID: "call_2", Name: "spawn_subagent", Arguments: `{"prompt":"[SCENARIO-C:async-2]","mode":"async"}`},
					{ID: "call_3", Name: "spawn_subagent", Arguments: `{"prompt":"[SCENARIO-C:excess-sync-3]","mode":"sync"}`},
					{ID: "call_4", Name: "spawn_subagent", Arguments: `{"prompt":"[SCENARIO-C:excess-async-4]","mode":"async"}`},
				}, 50, 15)
			case 2:
				// Step 2: reuse call_1 to spawn 5th subagent (async-5 -> total=3), plus call_6 hitting max_total_per_turn=3!
				bodyMu.Lock()
				step2Body = body
				bodyMu.Unlock()
				sseWriteTools(w, []agentloop.ToolCall{
					{ID: "call_1", Name: "spawn_subagent", Arguments: `{"prompt":"[SCENARIO-C:async-5]","mode":"async"}`},
					{ID: "call_6", Name: "spawn_subagent", Arguments: `{"prompt":"[SCENARIO-C:excess-total-6]","mode":"async"}`},
				}, 60, 15)
			case 3:
				// Step 3: pause while busy so async-2 completes and delivers as an internal steer!
				bodyMu.Lock()
				step3Body = body
				bodyMu.Unlock()
				select {
				case parentStep3Entered <- struct{}{}:
				default:
				}
				select {
				case <-parentStep3Release:
				case <-r.Context().Done():
					return
				}
				sseWriteText(w, "parent-step3-before-bounce", 70, 10)
			default:
				// Step 4: bounced by async-2's internal steer!
				bodyMu.Lock()
				step4Body = body
				bodyMu.Unlock()
				sseWriteText(w, "parent-final-after-busy-async", 80, 10)
			}
		})

		llmCtrl.handleMatch(func(runID, body string) bool {
			return runID != parentTurnID && strings.Contains(body, "fan-out subagents") && strings.Contains(body, "async-child-5-idle-wakeup-output")
		}, func(w http.ResponseWriter, _ *http.Request, _ string, _ int) {
			sseWriteText(w, "parent-acknowledged-idle-async-5", 40, 10)
			select {
			case wakeupDone <- "ok":
			default:
			}
		})

		llmCtrl.handleMatch(func(_ string, body string) bool {
			return !strings.Contains(body, "fan-out subagents") && strings.Contains(body, "[SCENARIO-C:sync-1]")
		}, func(w http.ResponseWriter, r *http.Request, _ string, _ int) {
			select {
			case syncChild1Entered <- struct{}{}:
			default:
			}
			select {
			case <-syncChild1Release:
			case <-r.Context().Done():
				return
			}
			sseWriteText(w, "sync-child-1-output", 25, 10)
		})

		llmCtrl.handleMatch(func(_ string, body string) bool {
			return !strings.Contains(body, "fan-out subagents") && strings.Contains(body, "[SCENARIO-C:async-2]")
		}, func(w http.ResponseWriter, r *http.Request, _ string, _ int) {
			select {
			case asyncChild2Entered <- struct{}{}:
			default:
			}
			select {
			case <-asyncChild2Release:
			case <-r.Context().Done():
				return
			}
			sseWriteText(w, "async-child-2-busy-delivery-output", 25, 10)
		})

		llmCtrl.handleMatch(func(_ string, body string) bool {
			return !strings.Contains(body, "fan-out subagents") && strings.Contains(body, "[SCENARIO-C:async-5]")
		}, func(w http.ResponseWriter, r *http.Request, _ string, _ int) {
			select {
			case asyncChild5Entered <- struct{}{}:
			default:
			}
			select {
			case <-asyncChild5Release:
			case <-r.Context().Done():
				return
			}
			sseWriteText(w, "async-child-5-idle-wakeup-output", 25, 10)
		})

		_, err := client.Submit(ctx, parentChat, SubmitRequest{
			MessageID: parentTurnID, OrgID: orgID, UserID: aliceID, ChatID: parentChat,
			ProfileID: &tightQuotaProfile.ID, Text: "fan-out subagents",
		})
		require.NoError(t, err)

		// Wait until both sync-1 and async-2 are running concurrently (holding both slots of max_concurrent=2).
		select {
		case <-syncChild1Entered:
		case <-time.After(15 * time.Second):
			t.Fatal("sync-1 child did not start")
		}
		select {
		case <-asyncChild2Entered:
		case <-time.After(15 * time.Second):
			t.Fatal("async-2 child did not start")
		}
		// Release sync-1 so Step 1 finishes and parent moves to Step 2.
		close(syncChild1Release)

		// Wait for parent Step 3 (busy!) and async-5 (reused call_1!) to start.
		select {
		case <-parentStep3Entered:
		case <-time.After(15 * time.Second):
			t.Fatal("parent step 3 did not start")
		}
		select {
		case <-asyncChild5Entered:
		case <-time.After(15 * time.Second):
			t.Fatal("async-5 child (reused call_1 in step 2) did not start")
		}

		// Deliver async-2 WHILE parent is busy -> internal steer enqueued on parent ChatSession!
		close(asyncChild2Release)
		require.Eventually(t, func() bool {
			st, err := client.State(ctx, parentChat)
			return err == nil && slices.ContainsFunc(st.Steers, func(s SteerInput) bool {
				return s.Internal && strings.Contains(s.Text, "async-child-2-busy-delivery-output")
			})
		}, 10*time.Second, 20*time.Millisecond, "async-2 must enqueue internal steer while parent is busy")

		// Release parent Step 3 -> bounces to Step 4 -> parent turn settles!
		close(parentStep3Release)
		parentRes := waitTurn(t, parentTurnID)
		require.Equal(t, "completed", parentRes.Status, "parent turn must complete cleanly, got err=%s", parentRes.Error)
		require.Equal(t, "parent-final-after-busy-async", parentRes.Text)

		// Wait until parent is completely idle, then release async-5 -> triggers idle wakeup turn!
		require.Eventually(t, func() bool {
			st, err := client.State(ctx, parentChat)
			return err == nil && st.ActiveTurnID == ""
		}, 10*time.Second, 20*time.Millisecond)
		close(asyncChild5Release)

		select {
		case <-wakeupDone:
		case <-time.After(15 * time.Second):
			t.Fatal("parent idle wakeup turn for async-5 did not run")
		}

		// Wait for wakeup turn to settle cleanly.
		require.Eventually(t, func() bool {
			st, err := client.State(ctx, parentChat)
			return err == nil && st.ActiveTurnID == ""
		}, 10*time.Second, 20*time.Millisecond)

		// Inspect Step 2, Step 3, and Step 4 bodies.
		bodyMu.Lock()
		require.Contains(t, step2Body, "sync-child-1-output")
		require.Contains(t, step2Body, "subagent quota reached")
		require.Contains(t, step3Body, "subagent quota reached")
		require.Contains(t, step4Body, "async-child-2-busy-delivery-output")
		bodyMu.Unlock()

		// Verify DB state: 3 subagent_runs total, step:1:call_1 and step:2:call_1 both distinct, ZERO leaked spawning/running/waiting_approval!
		var totalRuns, activeRuns, step1Call1, step2Call1, undeliveredAsync int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM subagent_runs WHERE parent_chat_id=$1`, parentChat).Scan(&totalRuns))
		require.Equal(t, 3, totalRuns, "exact max_total_per_turn=3 subagent_runs expected")
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM subagent_runs WHERE parent_chat_id=$1 AND status IN ('spawning','running','waiting_approval')`, parentChat).Scan(&activeRuns))
		require.Zero(t, activeRuns, "zero subagent_runs may remain in spawning/running/waiting_approval")
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM subagent_runs WHERE parent_chat_id=$1 AND request_id='step:1:call_1'`, parentChat).Scan(&step1Call1))
		require.Equal(t, 1, step1Call1)
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM subagent_runs WHERE parent_chat_id=$1 AND request_id='step:2:call_1'`, parentChat).Scan(&step2Call1))
		require.Equal(t, 1, step2Call1)
		require.Eventually(t, func() bool {
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM subagent_runs WHERE parent_chat_id=$1 AND mode='async' AND delivered_at IS NULL`, parentChat).Scan(&undeliveredAsync); err != nil {
				return false
			}
			return undeliveredAsync == 0
		}, 5*time.Second, 20*time.Millisecond, "all async subagent_runs must record delivered_at")

		// Verify BOTH async deliveries are persisted as system_message events and survive EvictColdState + PGStore.Hydrate!
		var sysCount int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM thread_events WHERE chat_id=$1 AND type='system_message'`, parentChat).Scan(&sysCount))
		require.Equal(t, 2, sysCount, "both busy-parent and idle-parent async deliveries must be persisted as system_message")

		warmSt, err := client.State(ctx, parentChat)
		require.NoError(t, err)
		require.NoError(t, objectCommand(ctx, client, chatService, parentChat, "EvictColdState", warmSt.ActivitySeq))
		coldMsgs, err := pgStore.Hydrate(ctx, parentChat)
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(coldMsgs, func(m agentloop.ModelMessage) bool {
			return strings.Contains(m.Text, "async-child-2-busy-delivery-output")
		}), "cold Hydrate must preserve busy-parent async delivery")
		require.True(t, slices.ContainsFunc(coldMsgs, func(m agentloop.ModelMessage) bool {
			return strings.Contains(m.Text, "async-child-5-idle-wakeup-output")
		}), "cold Hydrate must preserve idle-parent async delivery")
		assertBalancedToolPairs(t, coldMsgs, "ScenarioC-parent")
		assertNoStuckState(t, []string{parentChat})
	})

	// =========================================================================
	// Scenario D — Compaction + Steers + Cold Eviction Parity
	// =========================================================================
	t.Run("ScenarioD_CompactionSteersAndColdEvictionParity", func(t *testing.T) {
		chatID := createChat(t, defaultProfile.ID)
		turn1ID := crypto.UUIDv7()
		steer1ID := crypto.UUIDv7()
		steer2ID := crypto.UUIDv7()
		const steer1Text = "steer-before-proactive-compaction"
		const steer2Text = "steer-after-overflow-compaction"

		step1Entered := make(chan struct{}, 1)
		step1Release := make(chan struct{})
		retryEntered := make(chan struct{}, 1)
		retryRelease := make(chan struct{})
		var proactiveCompactions, overflowCompactions, manualCompactions atomic.Int32
		var normalStep atomic.Int32

		llmCtrl.handleRun(turn1ID, func(w http.ResponseWriter, r *http.Request, body string, _ int) {
			if strings.Contains(body, "You are compacting a conversation history") {
				if proactiveCompactions.Load() == 0 {
					proactiveCompactions.Add(1)
					sseWriteText(w, "Proactive summary of early conversation.", 120, 20)
				} else {
					overflowCompactions.Add(1)
					sseWriteText(w, "Overflow recovery summary after context_window_exceeded.", 110, 20)
				}
				return
			}
			n := normalStep.Add(1)
			switch n {
			case 1:
				// Pause so steer1 arrives mid-step, then emit high prompt_tokens (3900 / 4096) + tool call -> triggers proactive compaction before step 2!
				select {
				case step1Entered <- struct{}{}:
				default:
				}
				select {
				case <-step1Release:
				case <-r.Context().Done():
					return
				}
				sseWriteTools(w, []agentloop.ToolCall{{ID: "call-pre-compact", Name: "fixture_tool", Arguments: `{}`}}, 3900, 10)
			case 2:
				// After proactive compaction ran, return reactive context_window_exceeded -> triggers overflow compaction!
				assert.Contains(t, body, "Proactive summary")
				w.Header().Set("Content-Type", "text/event-stream")
				sseSend(w, map[string]any{
					"type":  "error",
					"error": map[string]string{"code": "context_window_exceeded", "message": "context window limit exceeded"},
				})
			case 3:
				// Overflow retry step: pause so post-compaction steer2 arrives, then emit a tool call!
				assert.Contains(t, body, "Overflow recovery summary")
				select {
				case retryEntered <- struct{}{}:
				default:
				}
				select {
				case <-retryRelease:
				case <-r.Context().Done():
					return
				}
				sseWriteTools(w, []agentloop.ToolCall{{ID: "call-post-compact", Name: "fixture_tool", Arguments: `{}`}}, 300, 15)
			default:
				// Final step sees steer2 AND balanced tool result for call-post-compact!
				assert.Contains(t, body, steer2Text)
				assert.Contains(t, body, "tool-ok:call-post-compact")
				sseWriteText(w, "completed-after-proactive-and-overflow-compaction", 350, 20)
			}
		})

		_, err := client.Submit(ctx, chatID, SubmitRequest{
			MessageID: turn1ID, OrgID: orgID, UserID: aliceID, ChatID: chatID,
			ProfileID: &defaultProfile.ID, Text: "initial turn triggering compaction",
		})
		require.NoError(t, err)

		select {
		case <-step1Entered:
		case <-time.After(15 * time.Second):
			t.Fatal("Scenario D step 1 did not enter LLM")
		}
		// Manual /compact while turn1 is active MUST fail with 409!
		_, conflictErr := ingress.Object[SubmitRequest, threads.TurnCommand](env.Ingress(), chatService, chatID, "StartCompaction").Request(ctx, SubmitRequest{
			MessageID: crypto.UUIDv7(), OrgID: orgID, UserID: aliceID, ChatID: chatID, ProfileID: &defaultProfile.ID,
		})
		var ingErr ingress.Error
		require.ErrorAs(t, conflictErr, &ingErr)
		require.EqualValues(t, 409, ingErr.Code(), "StartCompaction during active turn must return 409")

		// Fire concurrent steer1 during step 1 and release step 1.
		require.NoError(t, objectCommand(ctx, client, chatService, chatID, "EnqueueSteer", SteerInput{
			ID: steer1ID, TurnID: turn1ID, Text: steer1Text,
		}))
		close(step1Release)

		// Wait for overflow retry step, fire post-compaction steer2, and release.
		select {
		case <-retryEntered:
		case <-time.After(15 * time.Second):
			t.Fatal("Scenario D overflow retry step did not enter LLM")
		}
		require.NoError(t, objectCommand(ctx, client, chatService, chatID, "EnqueueSteer", SteerInput{
			ID: steer2ID, TurnID: turn1ID, Text: steer2Text,
		}))
		close(retryRelease)

		res1 := waitTurn(t, turn1ID)
		require.Equal(t, "completed", res1.Status, "turn1 failed: %s", res1.Error)
		require.Equal(t, int32(1), proactiveCompactions.Load(), "expected proactive compaction")
		require.Equal(t, int32(1), overflowCompactions.Load(), "expected reactive overflow compaction")

		// Verify warm vs cold parity after EvictColdState (post-compaction steer2 + balanced tool call/result pair).
		warm1, err := client.State(ctx, chatID)
		require.NoError(t, err)
		assertBalancedToolPairs(t, warm1.Messages, "ScenarioD-warm-before-evict")
		require.NoError(t, objectCommand(ctx, client, chatService, chatID, "EvictColdState", warm1.ActivitySeq))

		cold1, err := pgStore.Hydrate(ctx, chatID)
		require.NoError(t, err)
		assertBalancedToolPairs(t, cold1, "ScenarioD-cold-after-proactive-overflow")
		require.True(t, slices.ContainsFunc(cold1, func(m agentloop.ModelMessage) bool {
			return m.Role == "user" && m.Text == steer2Text
		}), "cold Hydrate must preserve post-compaction steer")
		require.True(t, slices.ContainsFunc(cold1, func(m agentloop.ModelMessage) bool {
			return m.Role == "tool" && m.ToolCallID == "call-post-compact"
		}), "cold Hydrate must preserve post-compaction tool result")
		require.Equal(t, len(warm1.Messages), len(cold1), "warm and cold hydrated message count parity mismatch")

		// Now test manual /compact racing concurrent StartCompaction (409), EnqueueSteer (409), and Submit (queues cleanly).
		manualCompactID := crypto.UUIDv7()
		queuedAfterCompactID := crypto.UUIDv7()
		manualEntered := make(chan struct{}, 1)
		manualRelease := make(chan struct{})

		llmCtrl.handleRun(manualCompactID, func(w http.ResponseWriter, r *http.Request, _ string, _ int) {
			manualCompactions.Add(1)
			select {
			case manualEntered <- struct{}{}:
			default:
			}
			select {
			case <-manualRelease:
			case <-r.Context().Done():
				return
			}
			sseWriteText(w, "Manual compaction summary preserving everything cleanly.", 100, 15)
		})
		llmCtrl.handleRun(queuedAfterCompactID, func(w http.ResponseWriter, _ *http.Request, body string, _ int) {
			assert.Contains(t, body, "Manual compaction summary")
			sseWriteText(w, "reply-after-manual-compaction", 120, 10)
		})

		_, err = ingress.Object[SubmitRequest, threads.TurnCommand](env.Ingress(), chatService, chatID, "StartCompaction").Request(ctx, SubmitRequest{
			MessageID: manualCompactID, OrgID: orgID, UserID: aliceID, ChatID: chatID, ProfileID: &defaultProfile.ID,
		})
		require.NoError(t, err)

		select {
		case <-manualEntered:
		case <-time.After(15 * time.Second):
			t.Fatal("manual compaction did not enter LLM")
		}

		// Concurrent second StartCompaction -> 409; concurrent EnqueueSteer -> 409; concurrent Submit -> queues cleanly!
		var raceWG sync.WaitGroup
		raceWG.Add(3)
		go func() {
			defer raceWG.Done()
			_, cErr := ingress.Object[SubmitRequest, threads.TurnCommand](env.Ingress(), chatService, chatID, "StartCompaction").Request(ctx, SubmitRequest{
				MessageID: crypto.UUIDv7(), OrgID: orgID, UserID: aliceID, ChatID: chatID, ProfileID: &defaultProfile.ID,
			})
			var ce ingress.Error
			require.ErrorAs(t, cErr, &ce)
			require.EqualValues(t, 409, ce.Code())
		}()
		go func() {
			defer raceWG.Done()
			sErr := objectCommand(ctx, client, chatService, chatID, "EnqueueSteer", SteerInput{
				ID: crypto.UUIDv7(), TurnID: manualCompactID, Text: "cannot-steer-compaction",
			})
			var ce ingress.Error
			require.ErrorAs(t, sErr, &ce)
			require.EqualValues(t, 409, ce.Code())
		}()
		go func() {
			defer raceWG.Done()
			_, qErr := client.Submit(ctx, chatID, SubmitRequest{
				MessageID: queuedAfterCompactID, OrgID: orgID, UserID: aliceID, ChatID: chatID,
				ProfileID: &defaultProfile.ID, Text: "queued-behind-manual-compact",
			})
			require.NoError(t, qErr)
		}()
		raceWG.Wait()
		close(manualRelease)

		compRes := waitCompaction(t, manualCompactID)
		require.Equal(t, "completed", compRes.Status)
		require.True(t, compRes.Compacted)

		afterRes := waitTurn(t, queuedAfterCompactID)
		require.Equal(t, "completed", afterRes.Status)
		require.Equal(t, "reply-after-manual-compaction", afterRes.Text)

		warm2, err := client.State(ctx, chatID)
		require.NoError(t, err)
		require.NoError(t, objectCommand(ctx, client, chatService, chatID, "EvictColdState", warm2.ActivitySeq))
		cold2, err := pgStore.Hydrate(ctx, chatID)
		require.NoError(t, err)
		assertBalancedToolPairs(t, cold2, "ScenarioD-cold-final")
		require.True(t, slices.ContainsFunc(cold2, func(m agentloop.ModelMessage) bool {
			return m.Role == "user" && m.Text == "queued-behind-manual-compact"
		}))
		assertNoStuckState(t, []string{chatID})
	})

	// =========================================================================
	// Scenario E — Routine Burst + NO_REPLY Suppression & Isolation
	// =========================================================================
	t.Run("ScenarioE_RoutineBurstNoReplySuppressionAndIsolation", func(t *testing.T) {
		deliveryThreadChat := createChat(t, defaultProfile.ID)

		var nonInternalBefore int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM chats WHERE org_id=$1 AND user_id=$2 AND NOT internal`, orgID, aliceID).Scan(&nonInternalBefore))

		type routineCase struct {
			name      string
			delivery  string
			scheduled bool
			promptTag string
			reply     string
			fail      bool
			expectMsg bool
		}
		cases := []routineCase{
			{name: "Thread Normal", delivery: "thread", scheduled: false, promptTag: "[ROUT:thread-normal]", reply: "Thread routine report ready.", expectMsg: true},
			{name: "Thread NoReply", delivery: "thread", scheduled: true, promptTag: "[ROUT:thread-noreply]", reply: "NO_REPLY", expectMsg: false},
			{name: "Thread Backtick NoReply", delivery: "thread", scheduled: true, promptTag: "[ROUT:thread-backtick]", reply: " `NO_REPLY` \n", expectMsg: false},
			{name: "Thread Empty", delivery: "thread", scheduled: false, promptTag: "[ROUT:thread-empty]", reply: "   \t\n ", expectMsg: false},
			{name: "Thread Scheduled Failure", delivery: "thread", scheduled: true, promptTag: "[ROUT:thread-fail]", fail: true, expectMsg: true},
			{name: "NewChat Normal", delivery: "new_chat", scheduled: false, promptTag: "[ROUT:newchat-normal]", reply: "New chat routine alert.", expectMsg: true},
			{name: "NewChat NoReply", delivery: "new_chat", scheduled: true, promptTag: "[ROUT:newchat-noreply]", reply: "NO_REPLY", expectMsg: false},
			{name: "NewChat Backtick NoReply", delivery: "new_chat", scheduled: false, promptTag: "[ROUT:newchat-backtick]", reply: "`NO_REPLY`", expectMsg: false},
			{name: "NewChat Empty", delivery: "new_chat", scheduled: true, promptTag: "[ROUT:newchat-empty]", reply: "", expectMsg: false},
			{name: "NewChat Scheduled Failure", delivery: "new_chat", scheduled: true, promptTag: "[ROUT:newchat-fail]", fail: true, expectMsg: true},
		}

		routineIDs := make([]string, len(cases))
		routineIDSet := make(map[string]bool, len(cases))
		occIDs := make([]string, len(cases))
		gens := make([]string, len(cases))

		for i, rc := range cases {
			rID := crypto.UUIDv7()
			routineIDs[i] = rID
			routineIDSet[rID] = true
			occIDs[i] = crypto.UUIDv7()

			var delChat any
			if rc.delivery == "thread" {
				delChat = deliveryThreadChat
			}
			_, err := pool.Exec(ctx,
				`INSERT INTO agent_routines(id,org_id,owner_user_id,created_by_user_id,delivery_chat_id,profile_id,name,kind,schedule,timezone,prompt,delivery)
				 VALUES($1,$2,$3,$3,$4,$5,$6,'cron','0 9 * * *','UTC',$7,$8)`,
				rID, orgID, aliceID, delChat, defaultProfile.ID, rc.name, rc.promptTag, rc.delivery)
			require.NoError(t, err)

			rRow, err := pgStore.RoutineStore.GetByID(ctx, rID)
			require.NoError(t, err)
			require.NotNil(t, rRow)
			require.NoError(t, adapter.SyncRoutine(ctx, *rRow))

			schedState, err := ingress.Object[restate.Void, RoutineScheduleState](env.Ingress(), schedulerService, rID, "GetSchedule").Request(ctx, restate.Void{})
			require.NoError(t, err)
			gens[i] = schedState.Generation

			localCase := rc
			llmCtrl.handleMatch(func(_ string, body string) bool {
				return strings.Contains(body, localCase.promptTag)
			}, func(w http.ResponseWriter, _ *http.Request, _ string, _ int) {
				if localCase.fail {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"simulated routine permanent failure"}}`))
					return
				}
				sseWriteText(w, localCase.reply, 30, 5)
			})
		}

		// Fire all 10 routine occurrences concurrently!
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i, rc := range cases {
			wg.Add(1)
			go func(idx int, rc routineCase) {
				defer wg.Done()
				<-start
				if !rc.scheduled {
					gotOcc, err := adapter.RunRoutineNow(ctx, routineIDs[idx], occIDs[idx])
					require.NoError(t, err)
					require.Equal(t, occIDs[idx], gotOcc)
				} else {
					_, err := ingress.WorkflowSend[RoutineInput](env.Ingress(), routineService, occIDs[idx], "Run").Send(ctx, RoutineInput{
						RoutineID:    routineIDs[idx],
						OccurrenceID: occIDs[idx],
						Scheduled:    true,
						ScheduledFor: time.Now().UTC(),
						Generation:   gens[idx],
					})
					require.NoError(t, err)
				}
			}(i, rc)
		}
		close(start)
		wg.Wait()

		// Wait for all 10 RoutineRunWorkflow invocations to finish.
		for i, rc := range cases {
			res := waitRoutine(t, occIDs[i])
			if rc.fail {
				require.Equal(t, "failed", res.Status, "routine %q expected failed", rc.name)
			} else {
				require.Equal(t, "completed", res.Status, "routine %q failed: %s", rc.name, res.Error)
			}
		}

		// Verify thread delivery chat received EXACTLY 2 events (1 normal assistant_message + 1 scheduled failure system_message).
		var threadAssistantCnt, threadSystemCnt int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FILTER (WHERE type='assistant_message'), count(*) FILTER (WHERE type='system_message')
			 FROM thread_events WHERE chat_id=$1`, deliveryThreadChat).Scan(&threadAssistantCnt, &threadSystemCnt))
		require.Equal(t, 1, threadAssistantCnt, "NO_REPLY/empty thread routines must deliver zero assistant_message rows")
		require.Equal(t, 1, threadSystemCnt, "scheduled thread failure must deliver 1 system_message")

		// Verify new_chat routines created EXACTLY 2 new non-internal delivery chats (1 normal + 1 scheduled failure; 0 for NO_REPLY/empty!).
		var nonInternalAfter int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM chats WHERE org_id=$1 AND user_id=$2 AND NOT internal`, orgID, aliceID).Scan(&nonInternalAfter))
		require.Equal(t, nonInternalBefore+2, nonInternalAfter, "silent new_chat routines must create zero delivery chats")

		// Verify Push.OnTurnEnded fired ONLY for the 4 delivered occurrences, NEVER for any NO_REPLY/empty run!
		pushEvents := pushRec.routineEvents(routineIDSet)
		require.Len(t, pushEvents, 4, "Push.OnTurnEnded must fire only for delivered routines (got %d)", len(pushEvents))
		for _, ev := range pushEvents {
			idx := slices.Index(routineIDs, ev.RoutineID)
			require.GreaterOrEqual(t, idx, 0)
			require.True(t, cases[idx].expectMsg, "Push.OnTurnEnded fired unexpectedly for silent routine %q", cases[idx].name)
		}

		// Verify GetSidebarChatRow returns nil for EVERY internal routine run chat!
		rows, err := pool.Query(ctx, `SELECT run_chat_id::text FROM routine_occurrences WHERE routine_id=ANY($1::uuid[])`, routineIDs)
		require.NoError(t, err)
		defer rows.Close()
		var runChatIDs []string
		for rows.Next() {
			var cid string
			require.NoError(t, rows.Scan(&cid))
			runChatIDs = append(runChatIDs, cid)
		}
		require.NoError(t, rows.Err())
		require.Len(t, runChatIDs, len(cases), "all 10 occurrences must have internal run_chat_id")
		for _, runChatID := range runChatIDs {
			row, err := pgStore.Threads.GetSidebarChatRow(ctx, orgID, aliceID, runChatID)
			require.NoError(t, err)
			require.Nil(t, row, "internal routine run chat %s must not appear in GetSidebarChatRow", runChatID)
		}

		// Ensure no routine run chat or delivery chat is stuck.
		assertNoStuckState(t, append(runChatIDs, deliveryThreadChat))
	})
}
