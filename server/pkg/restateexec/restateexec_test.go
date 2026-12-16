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

	"github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	restatetest "github.com/restatedev/sdk-go/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"guild.dev/server/cmd/guild-sandboxd/sandboxd"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/substrate/subtest"
	"guild.dev/server/pkg/threads"
)

type testStore struct {
	mu       sync.Mutex
	history  map[string][]agentloop.ThreadEvent
	reads    map[string]int
	commands map[string]threads.TurnCommand
	results  map[string]TurnResult
	hookURL  string
}

func newTestStore() *testStore {
	return &testStore{history: map[string][]agentloop.ThreadEvent{}, reads: map[string]int{}, commands: map[string]threads.TurnCommand{}, results: map[string]TurnResult{}}
}
func (s *testStore) Hydrate(_ context.Context, chat string) ([]agentloop.ModelMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads[chat]++
	return agentloop.BuildColdHydrationMessages(s.history[chat])
}
func (s *testStore) Hooks(_ context.Context, in SubmitRequest) (agentloop.HooksConfig, error) {
	var hook agentloop.LifecycleHook
	switch in.MessageID {
	case "retention":
		hook = agentloop.LifecycleHook{Event: agentloop.HookEventAfterTurn, MCPURL: s.hookURL, ToolName: "retain"}
	case "recall-failure":
		failOpen := false
		hook = agentloop.LifecycleHook{Event: agentloop.HookEventBeforeTurn, MCPURL: s.hookURL, ToolName: "recall", FailOpen: &failOpen}
	default:
		return agentloop.HooksConfig{}, nil
	}
	return agentloop.HooksConfig{Hooks: []agentloop.LifecycleHook{hook}}, nil
}

func (s *testStore) Settings(context.Context, SubmitRequest) (TurnSettings, error) {
	return TurnSettings{Model: "example-model", ContextLimit: 4096, Protocol: agentloop.OpenAIChat,
		Policy: agentloop.ToolPolicy{ApprovalRequiredTools: []string{"check"}}}, nil
}
func (s *testStore) Admit(_ context.Context, in SubmitRequest) (threads.TurnCommand, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cmd, ok := s.commands[in.MessageID]; ok {
		return cmd, nil
	}
	cmd := threads.TurnCommand{ID: in.MessageID, ChatID: in.ChatID, Status: "pending"}
	s.commands[cmd.ID] = cmd
	return cmd, nil
}
func (s *testStore) Withdraw(_ context.Context, _ string, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cmd := s.commands[id]
	cmd.Status = "cancelled"
	s.commands[id] = cmd
	return nil
}
func (s *testStore) SetRunning(_ context.Context, in SubmitRequest, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cmd := s.commands[in.MessageID]
	cmd.Status = "running"
	cmd.InvocationID = &id
	s.commands[cmd.ID] = cmd
	return nil
}
func (s *testStore) SetStopping(context.Context, string, string) error { return nil }
func (s *testStore) Events(_ context.Context, chat string, events []Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, event := range events {
		raw, err := json.Marshal(event.Payload)
		if err != nil {
			return err
		}
		s.history[chat] = append(s.history[chat], agentloop.ThreadEvent{Seq: int64(len(s.history[chat]) + 1), Event: raw})
	}
	return nil
}
func (s *testStore) Finish(_ context.Context, in SubmitRequest, result TurnResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.results[in.MessageID] = result
	cmd := s.commands[in.MessageID]
	cmd.Status = result.Status
	s.commands[cmd.ID] = cmd
	return nil
}
func (s *testStore) SaveSandbox(context.Context, string, SandboxRef) error { return nil }

type sandboxFixture struct {
	*subtest.MockManager
	server *sandboxd.Server
}

func (m sandboxFixture) ProvisionActor(ctx context.Context, spec substrate.ActorSpec) (*substrate.ActorHandle, error) {
	previous := spec.OnCreated
	spec.OnCreated = func(ctx context.Context, actor *substrate.ActorHandle) error {
		m.RegisterSandboxServer(actor.Atespace, actor.Name, m.server)
		if previous != nil {
			return previous(ctx, actor)
		}
		return nil
	}
	return m.MockManager.ProvisionActor(ctx, spec)
}

type testRoutines struct {
	mu       sync.Mutex
	outcomes map[string]TurnResult
	paused   bool
}

func (s *testRoutines) UpdateSchedule(_ context.Context, _ string, _ time.Time, paused bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paused = paused
	return nil
}
func (s *testRoutines) BeginRoutine(_ context.Context, in RoutineInput, id string) (SubmitRequest, error) {
	return SubmitRequest{ChatID: "run-" + in.OccurrenceID, MessageID: id, Text: "routine", Unattended: true, Ephemeral: true}, nil
}
func (s *testRoutines) FinishRoutine(_ context.Context, in RoutineInput, out TurnResult) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.outcomes[in.OccurrenceID] = out
	return nil
}
func (s *testRoutines) ActiveRoutines(context.Context) ([]routines.Routine, error) { return nil, nil }

type testChildren struct{}

func (testChildren) ReserveChild(_ context.Context, parent TurnInput, call agentloop.ToolCall, _ string) (SubmitRequest, bool, error) {
	id := parent.MessageID + "-" + call.ID
	async := strings.Contains(call.Arguments, "async")
	kind := "user_message"
	if async {
		kind = "async_subagent"
	}
	child := SubmitRequest{MessageID: id, ChatID: id, SubagentID: "run-" + id, Text: "child", Ephemeral: true,
		Depth: parent.Depth + 1, ParentChatID: parent.ChatID, Kind: kind, Unattended: async || parent.Unattended}
	if strings.HasPrefix(parent.MessageID, "deadline-") {
		child.TimeoutSeconds = 1
	}
	return child, async, nil
}
func (testChildren) DeliverChild(context.Context, string) error { return nil }

type testGuildTools struct{}

func (testGuildTools) Execute(_ context.Context, _ SubmitRequest, _ agentloop.ToolCall) (agentloop.ToolResult, error) {
	return agentloop.ToolResult{Content: "tool succeeded"}, nil
}

func TestAlwaysReplay(t *testing.T) {
	store := newTestStore()
	var retentionAttempts atomic.Int32
	hookServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
			Params struct{ Name string }
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": mcp.ProtocolVersion}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/call":
			failed := req.Params.Name == "recall" || retentionAttempts.Add(1) == 1
			result = map[string]any{"content": []mcp.ContentBlock{{Type: "text", Text: "fixture"}}, "isError": failed}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(hookServer.Close)
	store.hookURL = hookServer.URL
	stops := NewStopRegistry()
	mock := subtest.NewMockManager()
	t.Cleanup(func() { require.NoError(t, mock.Close()) })
	require.NoError(t, mock.EnsureAtespace(t.Context(), "sandbox-test"))
	daemon, err := sandboxd.New(t.TempDir(), "")
	require.NoError(t, err)
	manager := sandboxFixture{mock, daemon}
	sandbox := &SubstrateSandboxManager{Manager: manager, Template: substrate.TemplateSpec{Atespace: "sandbox-test", HarnessName: "sandbox", CPUMillicores: 500, MemoryBytes: 512 << 20, Image: "example.test/sandbox@sha256:" + strings.Repeat("a", 64), DisableGoldenSnapshot: true}, Stops: stops}
	routineStore := &testRoutines{outcomes: make(map[string]TurnResult)}
	var mu sync.Mutex
	seen := map[string]int{}
	entered := make(chan string, 16)
	gate := make(chan struct{})
	idleChildGate := make(chan struct{})
	busyParentGate := make(chan struct{})
	finishGateway := make(chan struct{})
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Guild-Run-Id")
		body, _ := io.ReadAll(r.Body)
		summarizing := strings.Contains(string(body), "You are compacting a conversation history")

		mu.Lock()
		seen[id]++
		attempt := seen[id]
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(value any) {
			raw, _ := json.Marshal(value)
			fmt.Fprintf(w, "data: %s\n\n", raw)
			w.(http.Flusher).Flush()
		}
		delta := func(value map[string]any) {
			send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": value}}})
		}
		text := "answer"
		tool := func(id, name, args string) {
			delta(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": id, "type": "function", "function": map[string]string{"name": name, "arguments": args}}}})
		}
		switch {
		case id == "deadline-sync" && attempt == 1:
			tool("child", "spawn_subagent", `{"prompt":"slow child"}`)
		case id == "deadline-async" && attempt == 1:
			tool("child", "spawn_subagent", `{"prompt":"slow child","mode":"async"}`)
		case id == "deadline-sync-child" || id == "deadline-async-child":
			select {
			case <-r.Context().Done():
			case <-finishGateway:
			}
			return
		case id == "sandbox" && attempt == 1:
			tool("shell-call", "bash", `{"command":"printf fixture > fixture.txt; cat fixture.txt"}`)
		case id == "parallel" && attempt == 1:
			delta(map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "first", "type": "function", "function": map[string]string{"name": "spawn_subagent", "arguments": `{"prompt":"first"}`}},
				map[string]any{"index": 1, "id": "second", "type": "function", "function": map[string]string{"name": "spawn_subagent", "arguments": `{"prompt":"second"}`}},
			}})
		case (id == "async-parent" || id == "busy-parent") && attempt == 1:
			tool("child", "spawn_subagent", `{"prompt":"child","mode":"async"}`)
		case id == "async-parent-child":
			entered <- id
			select {
			case <-idleChildGate:
			case <-finishGateway:
			case <-r.Context().Done():
				return
			}
			delta(map[string]any{"content": "async result"})
		case id == "busy-parent" && attempt == 2:
			entered <- id
			select {
			case <-busyParentGate:
			case <-finishGateway:
			case <-r.Context().Done():
				return
			}
			delta(map[string]any{"content": "waiting on child"})
		case id == "cascade" && attempt == 1:
			tool("child", "spawn_subagent", `{"prompt":"long task"}`)
		case id == "cascade-child":
			delta(map[string]any{"content": "partial child text"})
			entered <- id
			select {
			case <-finishGateway:
			case <-r.Context().Done():
			}
			return
		case id == "ephemeral-sandbox" && attempt == 1:
			tool("ephemeral-shell", "bash", `{"command":"printf child"}`)
		case id == "overflow" && attempt == 2 && !summarizing:
			send(map[string]any{"type": "error", "error": map[string]string{"code": "context_window_exceeded", "message": "limit"}})
			return
		case id == "proactive-seed":
			send(map[string]any{"choices": []any{}, "usage": map[string]int{"prompt_tokens": 3900, "completion_tokens": 5, "total_tokens": 3905}})
			delta(map[string]any{"content": text})
		case id == "question" && attempt == 1:
			tool("invalid-question", "ask_user", `{"questions":[{"question":"  "}]}`)
		case id == "question" && attempt == 2:
			assert.Contains(t, string(body), "must contain non-empty text")
			tool("call-1", "ask_user", `{"questions":[{"prompt":" Which option? ","options":[" first ","second"],"multi_select":true}]}`)
		case id == "multi" && attempt == 1, id == "approval" && attempt == 1, id == "unattended" && attempt == 1:
			name, args := "fixture_tool", "{}"
			if id == "approval" || id == "unattended" {
				name = "check"
			}
			delta(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "call-1", "type": "function", "function": map[string]string{"name": name, "arguments": args}}}})
		case (id == "steer" || id == "queue-active") && attempt == 1:
			entered <- id
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
			delta(map[string]any{"content": text})
		case id == "force":
			entered <- id
			select {
			case <-r.Context().Done():
			case <-finishGateway:
			}
			return
		case strings.HasPrefix(id, "stoppable"):
			delta(map[string]any{"content": "partial answer"})
			entered <- id
			select {
			case <-r.Context().Done():
			case <-finishGateway:
			}
			return
		default:
			delta(map[string]any{"content": text})
		}
		send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}})
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(func() { close(finishGateway); gateway.Close() })
	env := restatetest.StartWithOptions(t, NewRestateServer(Deps{Store: store, Stops: stops, LLM: agentloop.NewLLMClient(gateway.URL), GuildTools: testGuildTools{}, Sandbox: sandbox, Subagents: testChildren{}, Routines: routineStore, Hooks: agentloop.NewHookRunner(nil, nil)},
		Config{StopGrace: 350 * time.Millisecond, InteractionTimeout: 3 * time.Second, SandboxIdleTimeout: 200 * time.Millisecond}).WithLogger(slog.NewTextHandler(io.Discard, nil), true),
		restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"),
		restatetest.WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0m"}), restatetest.DisableRestateLogs)
	client := &IngressClient{client: env.Ingress()}
	submit := func(t *testing.T, chat, id, mode string, unattended bool) threads.TurnCommand {
		t.Helper()
		cmd, err := client.Submit(t.Context(), chat, SubmitRequest{MessageID: id, Text: "hello", Mode: mode, Unattended: unattended})
		require.NoError(t, err)
		return cmd
	}
	waitTurn := func(t *testing.T, id string) TurnResult {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		result, err := ingress.WorkflowHandle[TurnResult](env.Ingress(), turnService, id).Attach(ctx)
		require.NoError(t, err)
		return result
	}
	waitEntered := func(t *testing.T, id string) {
		t.Helper()
		select {
		case got := <-entered:
			require.Equal(t, id, got)
		case <-time.After(5 * time.Second):
			t.Fatal("gateway was not entered")
		}
	}
	t.Run("message survives failed recall", func(t *testing.T) {
		_, err := client.Submit(t.Context(), "recall", SubmitRequest{MessageID: "recall-failure", Text: "keep this prompt", AttachmentIDs: []string{"example-attachment"}})
		require.NoError(t, err)
		require.Equal(t, "failed", waitTurn(t, "recall-failure").Status)
		store.mu.Lock()
		events := slices.Clone(store.history["recall"])
		store.mu.Unlock()
		require.Len(t, events, 1)
		require.JSONEq(t, `{"type":"user_message","content":"keep this prompt","attachments":[{"id":"example-attachment"}],"run_id":"recall-failure"}`, string(events[0].Event))
	})
	t.Run("retention retries after settlement", func(t *testing.T) {
		submit(t, "retention-chat", "retention", "", false)
		require.Equal(t, "completed", waitTurn(t, "retention").Status)
		require.Eventually(t, func() bool { return retentionAttempts.Load() == 2 }, 10*time.Second, 20*time.Millisecond)
	})
	t.Run("child execution deadlines", func(t *testing.T) {
		for _, id := range []string{"deadline-sync", "deadline-async"} {
			submit(t, id, id, "", false)
			require.Equal(t, "completed", waitTurn(t, id).Status)
			require.Eventually(t, func() bool {
				store.mu.Lock()
				defer store.mu.Unlock()
				return store.results[id+"-child"].Status == "timed_out"
			}, 5*time.Second, 20*time.Millisecond)
			require.Eventually(t, func() bool {
				state, err := client.State(t.Context(), id+"-child")
				return err == nil && state.ActiveTurnID == ""
			}, 5*time.Second, 20*time.Millisecond)
		}
	})

	t.Run("multi-step hot state and cold hydration", func(t *testing.T) {
		submit(t, "hot", "multi", "", false)
		require.Equal(t, "completed", waitTurn(t, "multi").Status)
		submit(t, "hot", "second", "", false)
		require.Equal(t, "completed", waitTurn(t, "second").Status)
		state, err := client.State(t.Context(), "hot")
		require.NoError(t, err)
		require.Len(t, state.Messages, 6)
		require.NoError(t, objectCommand(t.Context(), client, chatService, "hot", "EvictColdState", state.ActivitySeq))
		submit(t, "hot", "cold", "", false)
		require.Equal(t, "completed", waitTurn(t, "cold").Status)
		store.mu.Lock()
		reads := store.reads["hot"]
		store.mu.Unlock()
		require.Equal(t, 2, reads)
		mu.Lock()
		steps := seen["multi"]
		mu.Unlock()
		require.Equal(t, 2, steps)
	})
	t.Run("steer wins settlement and compact conflicts", func(t *testing.T) {
		submit(t, "steering", "steer", "", false)
		waitEntered(t, "steer")
		_, err := ingress.Object[SubmitRequest, threads.TurnCommand](env.Ingress(), chatService, "steering", "StartCompaction").Request(t.Context(), SubmitRequest{MessageID: "busy-compact"})
		var conflict ingress.Error
		require.ErrorAs(t, err, &conflict)
		require.EqualValues(t, 409, conflict.Code())
		require.NoError(t, objectCommand(t.Context(), client, chatService, "steering", "EnqueueSteer", SteerInput{ID: "steer-input", TurnID: "steer", Text: "one more detail"}))
		close(gate)
		require.Equal(t, "completed", waitTurn(t, "steer").Status)
		mu.Lock()
		steps := seen["steer"]
		mu.Unlock()
		require.Equal(t, 2, steps)
	})
	t.Run("stop-and-send deduplicates and preserves partial text", func(t *testing.T) {
		submit(t, "stop", "stoppable", "", false)
		waitEntered(t, "stoppable")
		submit(t, "stop", "withdraw-me", "queue", false)
		require.NoError(t, client.WithdrawQueued(t.Context(), "stop", "withdraw-me"))
		submit(t, "stop", "replacement", "stop_and_send", false)
		submit(t, "stop", "replacement", "stop_and_send", false)
		result := waitTurn(t, "stoppable")
		require.Equal(t, "cancelled", result.Status)
		require.Equal(t, "partial answer", result.Text)
		require.Equal(t, "completed", waitTurn(t, "replacement").Status)
		mu.Lock()
		steps := seen["replacement"]
		mu.Unlock()
		require.Equal(t, 1, steps)
		store.mu.Lock()
		defer store.mu.Unlock()
		found := false
		for _, row := range store.history["stop"] {
			if strings.Contains(string(row.Event), `"interrupted":true`) {
				found = true
			}
		}
		require.True(t, found)
	})
	t.Run("durable approval and question with unattended denial", func(t *testing.T) {
		waitEvent := func(chat, kind string) {
			require.Eventually(t, func() bool {
				store.mu.Lock()
				defer store.mu.Unlock()
				for _, row := range store.history[chat] {
					if strings.Contains(string(row.Event), kind) {
						return true
					}
				}
				return false
			}, 3*time.Second, 10*time.Millisecond)
		}
		submit(t, "approvals", "approval", "", false)
		waitEvent("approvals", "approval_request")
		_, err := ingress.Workflow[ApprovalDecision, restate.Void](env.Ingress(), turnService, "approval", "ResolveApproval").Request(t.Context(), ApprovalDecision{"call-1", true})
		require.NoError(t, err)
		require.Equal(t, "completed", waitTurn(t, "approval").Status)
		submit(t, "questions", "question", "", false)
		waitEvent("questions", "question_request")
		store.mu.Lock()
		questionEvents := slices.Clone(store.history["questions"])
		store.mu.Unlock()
		var requests []json.RawMessage
		var invalidResult bool
		for _, row := range questionEvents {
			var event struct {
				Type      string          `json:"type"`
				Questions json.RawMessage `json:"questions"`
				CallID    string          `json:"call_id"`
				IsError   bool            `json:"is_error"`
			}
			require.NoError(t, json.Unmarshal(row.Event, &event))
			if event.Type == "question_request" {
				requests = append(requests, event.Questions)
			}
			if event.Type == "tool_result" && event.CallID == "invalid-question" {
				invalidResult = event.IsError
			}
		}
		require.True(t, invalidResult)
		require.Len(t, requests, 1)
		require.JSONEq(t, `[{"question":"Which option?","choices":["first","second"],"multiple":true}]`, string(requests[0]))
		_, err = ingress.Workflow[QuestionAnswer, restate.Void](env.Ingress(), turnService, "question", "AnswerQuestion").Request(t.Context(), QuestionAnswer{eventID("question", 2, "call-1", "question"), [][]string{{"first"}}})
		require.NoError(t, err)
		require.Equal(t, "completed", waitTurn(t, "question").Status)
		submit(t, "unattended", "unattended", "", true)
		require.Equal(t, "completed", waitTurn(t, "unattended").Status)
		waitEvent("unattended", "tool approval denied")
	})
	t.Run("force cancellation safety net", func(t *testing.T) {
		submit(t, "force-chat", "force", "", false)
		waitEntered(t, "force")
		require.NoError(t, objectCommand(t.Context(), client, chatService, "force-chat", "RequestStop", "force"))
		require.Eventually(t, func() bool {
			store.mu.Lock()
			defer store.mu.Unlock()
			return store.results["force"].Status == "cancelled"
		}, 4*time.Second, 20*time.Millisecond)
	})
	t.Run("parallel children and asynchronous delivery", func(t *testing.T) {
		submit(t, "parallel-chat", "parallel", "", false)
		require.Equal(t, "completed", waitTurn(t, "parallel").Status)
		for _, id := range []string{"parallel-first", "parallel-second"} {
			require.Equal(t, "completed", waitTurn(t, id).Status)
			state, err := client.State(t.Context(), id)
			require.NoError(t, err)
			require.False(t, state.Hydrated)
		}
		submit(t, "async-chat", "async-parent", "", false)
		require.Equal(t, "completed", waitTurn(t, "async-parent").Status)
		waitEntered(t, "async-parent-child")
		close(idleChildGate)
		require.Equal(t, "completed", waitTurn(t, "async-parent-child").Status)
		require.Eventually(t, func() bool {
			state, err := client.State(t.Context(), "async-chat")
			if err != nil {
				return false
			}
			return slices.ContainsFunc(state.Messages, func(msg agentloop.ModelMessage) bool {
				return strings.Contains(msg.Text, "Subagent run-async-parent-child completed")
			})
		}, 5*time.Second, 20*time.Millisecond)
	})
	t.Run("busy parent delivery and cascading stop", func(t *testing.T) {
		submit(t, "busy-chat", "busy-parent", "", false)
		waitEntered(t, "busy-parent")
		require.Equal(t, "completed", waitTurn(t, "busy-parent-child").Status)
		require.Eventually(t, func() bool {
			state, err := client.State(t.Context(), "busy-chat")
			return err == nil && len(state.Steers) == 1 && strings.Contains(state.Steers[0].Text, "run-busy-parent-child")
		}, 4*time.Second, 10*time.Millisecond)
		close(busyParentGate)
		require.Equal(t, "completed", waitTurn(t, "busy-parent").Status)
		mu.Lock()
		steps := seen["busy-parent"]
		mu.Unlock()
		require.Equal(t, 3, steps)

		submit(t, "cascade-chat", "cascade", "", false)
		waitEntered(t, "cascade-child")
		require.NoError(t, objectCommand(t.Context(), client, chatService, "cascade-chat", "RequestStop", "cascade"))
		require.Equal(t, "cancelled", waitTurn(t, "cascade").Status)
		require.Equal(t, "cancelled", waitTurn(t, "cascade-child").Status)
	})

	t.Run("sandbox is lazy, idempotent, and suspended", func(t *testing.T) {
		require.False(t, slices.ContainsFunc(mock.Calls(), func(c subtest.CallRecord) bool { return c.Method == "CreateActor" }))
		submit(t, "sandbox-chat", "sandbox", "", false)
		require.Equal(t, "completed", waitTurn(t, "sandbox").Status)
		state, err := client.State(t.Context(), "sandbox-chat")
		require.NoError(t, err)
		require.NotEmpty(t, state.Sandbox.ActorUID)
		require.True(t, slices.ContainsFunc(state.Messages, func(msg agentloop.ModelMessage) bool {
			return msg.Role == "tool" && strings.Contains(msg.Text, "fixture")
		}))
		replay, err := sandbox.Execute(t.Context(), SubmitRequest{MessageID: "sandbox"}, state.Sandbox,
			agentloop.ToolCall{Name: "bash", Arguments: `{"command":"printf different"}`}, "sandbox:1:shell-call")
		require.NoError(t, err)
		require.Contains(t, replay.Content, "fixture")
		require.Eventually(t, func() bool {
			return slices.ContainsFunc(mock.Calls(), func(c subtest.CallRecord) bool { return c.Method == "SuspendActor" })
		}, 4*time.Second, 10*time.Millisecond)
		require.NoError(t, objectCommand(t.Context(), client, chatService, "sandbox-chat", "EvictColdState", state.ActivitySeq))
		state, err = client.State(t.Context(), "sandbox-chat")
		require.NoError(t, err)
		require.False(t, state.Hydrated)
		_, err = client.Submit(t.Context(), "ephemeral-sandbox-chat", SubmitRequest{MessageID: "ephemeral-sandbox", Text: "hello", Ephemeral: true})
		require.NoError(t, err)
		require.Equal(t, "completed", waitTurn(t, "ephemeral-sandbox").Status)
		state, err = client.State(t.Context(), "ephemeral-sandbox-chat")
		require.NoError(t, err)
		require.False(t, state.Hydrated)
		require.Empty(t, state.Sandbox.ActorUID)
		require.True(t, slices.ContainsFunc(mock.Calls(), func(c subtest.CallRecord) bool { return c.Method == "DeleteActor" }))
	})
	t.Run("proactive overflow and manual compaction", func(t *testing.T) {
		submit(t, "compact-chat", "proactive-seed", "", false)
		require.Equal(t, "completed", waitTurn(t, "proactive-seed").Status)
		submit(t, "compact-chat", "overflow", "", false)
		turn := waitTurn(t, "overflow")
		require.Equal(t, "completed", turn.Status, turn.Error)
		mu.Lock()
		steps := seen["overflow"]
		mu.Unlock()
		require.GreaterOrEqual(t, steps, 4)
		cmd, err := ingress.Object[SubmitRequest, threads.TurnCommand](env.Ingress(), chatService, "compact-chat", "StartCompaction").Request(t.Context(), SubmitRequest{MessageID: "manual"})
		require.NoError(t, err)
		result, err := ingress.WorkflowHandle[threads.CompactionResult](env.Ingress(), compactService, cmd.ID).Attach(t.Context())
		require.NoError(t, err)
		require.True(t, result.OK)
		require.True(t, result.Compacted)
	})
	t.Run("routine generation, run now, and auto-pause", func(t *testing.T) {
		adapter := TurnRuntimeAdapter{Ingress: client}
		cfg := routines.Routine{ID: "routine", Enabled: true, Schedule: "0 0 * * *", Timezone: "UTC"}
		require.NoError(t, adapter.SyncRoutine(t.Context(), cfg))
		schedule := func() RoutineScheduleState {
			state, err := ingress.Object[restate.Void, RoutineScheduleState](env.Ingress(), schedulerService, cfg.ID, "GetSchedule").Request(t.Context(), restate.Void{})
			require.NoError(t, err)
			return state
		}
		old := schedule()
		cfg.Schedule = "1 0 * * *"
		require.NoError(t, adapter.SyncRoutine(t.Context(), cfg))
		current := schedule()
		require.NotEqual(t, old.Generation, current.Generation)
		require.NoError(t, objectCommand(t.Context(), client, schedulerService, cfg.ID, "Tick", RoutineTick{old.Generation, old.Next}))
		require.Equal(t, current, schedule())
		require.NoError(t, objectCommand(t.Context(), client, schedulerService, cfg.ID, "Tick", RoutineTick{current.Generation, current.Next}))
		occurrence := threads.RuntimeEventID(routines.ScheduledOccurrenceKey(cfg.ID, current.Next))
		scheduled, err := ingress.WorkflowHandle[TurnResult](env.Ingress(), routineService, occurrence).Attach(t.Context())
		require.NoError(t, err)
		require.Equal(t, "completed", scheduled.Status)
		id, err := adapter.RunRoutineNow(t.Context(), cfg.ID, "manual-routine")
		require.NoError(t, err)
		result, err := ingress.WorkflowHandle[TurnResult](env.Ingress(), routineService, id).Attach(t.Context())
		require.NoError(t, err)
		require.Equal(t, "completed", result.Status)
		routineStore.mu.Lock()
		outcome := routineStore.outcomes[id]
		routineStore.mu.Unlock()
		require.Equal(t, "answer", outcome.Text)
		for _, id := range []string{"scheduled-a", "scheduled-b", "scheduled-c"} {
			require.NoError(t, objectCommand(t.Context(), client, schedulerService, cfg.ID, "RecordOutcome", RoutineOutcome{Input: RoutineInput{OccurrenceID: id, Scheduled: true}, Result: TurnResult{Status: "failed"}}))
		}
		routineStore.mu.Lock()
		paused := routineStore.paused
		routineStore.mu.Unlock()
		require.True(t, paused)
	})

}

func TestLiveSnapshot(t *testing.T) {
	var mu sync.Mutex
	var frames []agentloop.LiveChunk
	var streams int
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Guild-Internal-Key") != "fixture-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		streams++
		stream := streams
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-ndjson")
		decoder, encoder := json.NewDecoder(r.Body), json.NewEncoder(w)
		for {
			var chunk agentloop.LiveChunk
			if decoder.Decode(&chunk) != nil {
				return
			}
			mu.Lock()
			frames = append(frames, chunk)
			mu.Unlock()
			if stream == 1 && chunk.Kind == agentloop.LiveDelta {
				return
			}
			if encoder.Encode(liveAck{NeedSnapshot: chunk.Kind == agentloop.LiveDelta}) != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer downstream.Close()
	batch, closeStep := newStepPublisher(&HTTPLivePublisher{URL: downstream.URL, InternalKey: "fixture-key"})
	ctx := t.Context()
	defer closeStep(ctx)
	require.NoError(t, batch.Publish(ctx, agentloop.LiveChunk{Kind: agentloop.LiveReset, ChatID: "thread", TurnID: "turn", Step: 1}))
	require.NoError(t, batch.Publish(ctx, agentloop.LiveChunk{Kind: agentloop.LiveDelta, ChatID: "thread", TurnID: "turn", Step: 1, Content: "first "}))
	_ = batch.Flush(ctx) // The first downstream stream drops the delta before acknowledging it.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(frames) >= 3 && frames[len(frames)-1].Kind == agentloop.LiveSnapshot && frames[len(frames)-1].Content == "first "
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, batch.Publish(ctx, agentloop.LiveChunk{Kind: agentloop.LiveDelta, ChatID: "thread", TurnID: "turn", Step: 1, Content: "second"}))
	require.NoError(t, batch.Flush(ctx))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(frames) >= 5 && frames[len(frames)-1].Kind == agentloop.LiveSnapshot && frames[len(frames)-1].Content == "first second"
	}, 5*time.Second, 10*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 2, streams)
	for i := 1; i < len(frames); i++ {
		require.Greater(t, frames[i].Seq, frames[i-1].Seq)
	}
}

type templateRecorder struct {
	*subtest.MockManager
	spec substrate.TemplateSpec
}

func (m *templateRecorder) EnsureActorTemplate(ctx context.Context, spec substrate.TemplateSpec) (string, error) {
	m.spec = spec
	return m.MockManager.EnsureActorTemplate(ctx, spec)
}

func TestSandboxProfileEgress(t *testing.T) {
	ctx := t.Context()
	mock := &templateRecorder{MockManager: subtest.NewMockManager()}
	t.Cleanup(func() { require.NoError(t, mock.Close()) })
	const space = "sandbox-test"
	require.NoError(t, mock.EnsureAtespace(ctx, space))
	manager := SubstrateSandboxManager{Manager: mock, Template: substrate.TemplateSpec{
		Atespace: space, HarnessName: "sandbox", CPUMillicores: 500, MemoryBytes: 512 << 20,
		Image: "example.test/sandbox@sha256:" + strings.Repeat("a", 64), DisableGoldenSnapshot: true,
	}}
	in := TurnInput{}
	airGapped, err := manager.Ensure(ctx, in, SandboxRef{})
	require.NoError(t, err)
	require.Empty(t, mock.EgressPolicy(space, airGapped.ActorName).Rules)
	require.False(t, mock.spec.IncludeMITMTrustBundle)

	in.EgressProfile = runtime.EgressProfileConfig{
		HTTPSAllowlist: []string{"api.example.test", "*.examples.test"},
		TLSAllowlist:   []string{"tls.example.test"},
	}
	allowed, err := manager.Ensure(ctx, in, airGapped)
	require.NoError(t, err)
	require.True(t, mock.spec.IncludeMITMTrustBundle)
	require.NotEqual(t, airGapped.ActorUID, allowed.ActorUID)
	require.NotEqual(t, airGapped.EgressHash, allowed.EgressHash)
	rules := mock.EgressPolicy(space, allowed.ActorName).Rules
	require.Len(t, rules, 2)
	require.Equal(t, []string{"*.examples.test", "api.example.test"}, rules[0].GetHttps().GetHostnames())
	require.Equal(t, []string{"tls.example.test"}, rules[1].GetTlsPassthrough().GetHostnames())
	require.Equal(t, []int32{443}, rules[1].GetTlsPassthrough().GetPorts().GetNumbers())

	slices.Reverse(in.EgressProfile.HTTPSAllowlist)
	same, err := manager.Ensure(ctx, in, allowed)
	require.NoError(t, err)
	require.Equal(t, allowed, same)

	_, err = manager.Ensure(ctx, TurnInput{EgressProfile: runtime.EgressProfileConfig{IncludeMITMCert: true}}, SandboxRef{})
	require.NoError(t, err)
	require.True(t, mock.spec.IncludeMITMTrustBundle)
}
