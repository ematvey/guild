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
	switch {
	case in.MessageID == "retention":
		hook = agentloop.LifecycleHook{Event: agentloop.HookEventAfterTurn, MCPURL: s.hookURL, ToolName: "retain"}
	case in.MessageID == "recall-failure":
		failOpen := false
		hook = agentloop.LifecycleHook{Event: agentloop.HookEventBeforeTurn, MCPURL: s.hookURL, ToolName: "recall", FailOpen: &failOpen}
	case in.ChatID == "0194e1c0-0000-7000-8000-000000000001":
		hook = agentloop.LifecycleHook{Event: agentloop.HookEventSessionEnd, MCPURL: s.hookURL, ToolName: "session_end"}
	default:
		return agentloop.HooksConfig{}, nil
	}
	return agentloop.HooksConfig{Hooks: []agentloop.LifecycleHook{hook}}, nil
}

func (s *testStore) Settings(_ context.Context, in SubmitRequest) (TurnSettings, error) {
	settings := TurnSettings{Model: "example-model", ContextLimit: 4096, Protocol: agentloop.OpenAIChat,
		Policy: agentloop.ToolPolicy{ApprovalRequiredTools: []string{"check"}}, Tools: slices.Clone(subagentTools)}
	if !in.Unattended {
		settings.Tools = append(settings.Tools, askUserTool)
	}
	switch in.MessageID {
	case "sandbox", "question", "parallel":
		settings.Policy.Mode = "none"
	case "child-control":
		settings.Policy.Mode, settings.Policy.Integrations = "selected", []string{"another-integration"}
	}
	return settings, nil
}

type testPromptSections struct{}

func (testPromptSections) Sections(context.Context, SubmitRequest) (agentloop.PromptSections, error) {
	return agentloop.PromptSections{SkillsCatalog: "Fixture Skills catalog", OpenUIGuidance: "Fixture OpenUI guidance",
		MachineInstructions: "Fixture Project AGENTS.md"}, nil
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
	mu           sync.Mutex
	outcomes     map[string]TurnResult
	paused       bool
	deliveryChat string
	store        *testStore
}

func (s *testRoutines) UpdateSchedule(_ context.Context, _ string, _ time.Time, paused bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paused = paused
	return nil
}
func (s *testRoutines) BeginRoutine(_ context.Context, in RoutineInput, id string) (SubmitRequest, error) {
	s.mu.Lock()
	delivery := s.deliveryChat
	s.mu.Unlock()
	return SubmitRequest{ChatID: "run-" + in.OccurrenceID, DeliveryChatID: delivery, MessageID: id, Text: "routine", Unattended: true, Ephemeral: true}, nil
}
func (s *testRoutines) FinishRoutine(ctx context.Context, in RoutineInput, out TurnResult) (string, error) {
	s.mu.Lock()
	s.outcomes[in.OccurrenceID] = out
	delivery := s.deliveryChat
	st := s.store
	s.mu.Unlock()
	if delivery != "" && st != nil {
		_ = st.Events(ctx, delivery, []Event{{
			ID:      eventID(in.OccurrenceID, "routine-delivery"),
			Type:    "assistant_message",
			Payload: map[string]any{"type": "assistant_message", "turn": 0, "step": 0, "blocks": []map[string]string{{"type": "text", "text": "Routine delivered: " + out.Text}}},
		}})
	}
	return delivery, nil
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
func (testChildren) ChildTarget(_ context.Context, parent SubmitRequest, id string) (subagentTarget, error) {
	child := strings.TrimPrefix(id, "run-")
	if !strings.HasPrefix(child, parent.MessageID+"-") {
		return subagentTarget{}, badRequest("subagent does not belong to this thread", 404)
	}
	return subagentTarget{ChatID: child, TurnID: child}, nil
}
func (testChildren) DeliverChild(context.Context, string) error { return nil }

type testGuildTools struct{}

func (testGuildTools) ToolDefinitions(context.Context, SubmitRequest) ([]agentloop.ToolDef, error) {
	return []agentloop.ToolDef{
		toolDefinition("fixture_tool", "Fixture", `{"type":"object"}`),
		toolDefinition("check", "Check", `{"type":"object"}`),
		toolDefinition("app_call_function", "Call an App function", `{"type":"object"}`),
	}, nil
}

func (testGuildTools) Execute(_ context.Context, in SubmitRequest, _ agentloop.ToolCall) (agentloop.ToolResult, error) {
	if in.MessageID == "large-tool-output" {
		return agentloop.ToolResult{Content: strings.Repeat("fixture output ", 1600)}, nil
	}
	return agentloop.ToolResult{Content: "tool succeeded"}, nil
}

func TestMaxStepsDefault(t *testing.T) {
	require.Zero(t, Config{}.defaults().MaxSteps)
	require.Equal(t, 5, (Config{MaxSteps: 5}).defaults().MaxSteps)
}

func TestAlwaysReplay(t *testing.T) {
	store := newTestStore()
	var retentionAttempts atomic.Int32
	var sessionEndCalls atomic.Int32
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
			var failed bool
			switch req.Params.Name {
			case "session_end":
				sessionEndCalls.Add(1)
			case "recall":
				failed = true
			default:
				failed = retentionAttempts.Add(1) == 1
			}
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
	routineStore := &testRoutines{outcomes: make(map[string]TurnResult), store: store}
	var mu sync.Mutex
	seen := map[string]int{}
	entered := make(chan string, 16)
	gate := make(chan struct{})
	controlChildStarted := make(chan struct{})
	idleChildGate := make(chan struct{})
	busyParentGate := make(chan struct{})
	ephemeralSteerGate := make(chan struct{})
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
		switch id {
		case "sandbox", "parallel", "question", "child-control":
			for _, name := range []string{"bash", "read_file", "ask_user", "spawn_subagent", "steer_subagent", "cancel_subagent"} {
				assert.Contains(t, string(body), `"name":"`+name+`"`)
			}
			assert.NotContains(t, string(body), `"name":"fixture_tool"`)
		case "dynamic-prompt":
			var request struct {
				Messages []struct{ Role, Content string }
			}
			if assert.NoError(t, json.Unmarshal(body, &request)) && assert.NotEmpty(t, request.Messages) {
				assert.Equal(t, "system", request.Messages[0].Role)
				for _, section := range []string{"Fixture Skills catalog", "Fixture OpenUI guidance", "Fixture Project AGENTS.md"} {
					assert.Contains(t, request.Messages[0].Content, section)
				}
			}
		}
		switch {
		case id == "large-tool-output" && attempt == 1:
			send(map[string]any{"choices": []any{}, "usage": map[string]int{"prompt_tokens": 100, "completion_tokens": 10}})
			tool("large", "fixture_tool", `{}`)
		case id == "large-tool-output" && attempt == 2:
			assert.True(t, summarizing, "second model request must summarize the large tool result")
			delta(map[string]any{"content": "Compacted fixture conversation"})
		case id == "large-tool-output":
			assert.False(t, summarizing)
			assert.Contains(t, string(body), "Compacted fixture conversation")
			delta(map[string]any{"content": "answer after compaction"})
		case id == "step-limit":
			tool("repeat", "fixture_tool", `{}`)
		case id == "child-control" && attempt == 1:
			tool("child", "spawn_subagent", `{"prompt":"wait","mode":"async"}`)
		case id == "child-control" && attempt == 2:
			select {
			case <-controlChildStarted:
			case <-r.Context().Done():
				return
			}
			tool("steer", "steer_subagent", `{"subagent_run_id":"run-child-control-child","text":"new instructions"}`)
		case id == "child-control" && attempt == 3:
			assert.Contains(t, string(body), "Steered subagent")
			tool("cancel", "cancel_subagent", `{"subagent_run_id":"run-child-control-child","reason":"fixture complete"}`)
		case id == "child-control-child":
			close(controlChildStarted)
			<-r.Context().Done()
			return
		case id == "sandbox" && attempt == 2:
			tool("read-call", "read_file", `{"path":"fixture.txt"}`)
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
		case id == "ephemeral-steer-sandbox" && attempt == 1:
			tool("ephemeral-write", "bash", `{"command":"printf steered > steered.txt"}`)
		case id == "ephemeral-steer-sandbox" && attempt == 2:
			entered <- id
			select {
			case <-ephemeralSteerGate:
			case <-finishGateway:
			case <-r.Context().Done():
				return
			}
			delta(map[string]any{"content": "initial answer"})
		case id == "ephemeral-steer-sandbox" && attempt == 3:
			assert.Contains(t, string(body), "follow up with file")
			tool("ephemeral-read", "read_file", `{"path":"steered.txt"}`)
		case id == "ephemeral-steer-sandbox" && attempt == 4:
			assert.Contains(t, string(body), "steered")
			delta(map[string]any{"content": "final steered answer"})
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
		case id == "truncated":
			delta(map[string]any{"content": "partial truncated output"})
			send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "length"}}})
			fmt.Fprint(w, "data: [DONE]\n\n")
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
	env := restatetest.StartWithOptions(t, NewRestateServer(Deps{Store: store, Stops: stops, Prompt: testPromptSections{}, LLM: agentloop.NewLLMClient(gateway.URL), GuildTools: testGuildTools{}, Sandbox: sandbox, Subagents: testChildren{}, Routines: routineStore, Hooks: agentloop.NewHookRunner(nil, nil)},
		Config{MaxSteps: 8, StopGrace: 350 * time.Millisecond, InteractionTimeout: 3 * time.Second, SandboxIdleTimeout: 200 * time.Millisecond}).WithLogger(slog.NewTextHandler(io.Discard, nil), true),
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
	t.Run("dynamic prompt sections reach the model", func(t *testing.T) {
		submit(t, "prompt-chat", "dynamic-prompt", "", false)
		require.Equal(t, "completed", waitTurn(t, "dynamic-prompt").Status)
	})
	t.Run("large tool output compacts before the next model step", func(t *testing.T) {
		submit(t, "large-tool-chat", "large-tool-output", "", false)
		result := waitTurn(t, "large-tool-output")
		require.Equal(t, "completed", result.Status)
		require.Equal(t, "answer after compaction", result.Text)
		require.NotNil(t, result.Compaction)
	})
	t.Run("explicit model step cap", func(t *testing.T) {
		submit(t, "step-limit-chat", "step-limit", "", false)
		require.Contains(t, waitTurn(t, "step-limit").Error, "model step limit")
		mu.Lock()
		defer mu.Unlock()
		require.Equal(t, 8, seen["step-limit"])
	})
	t.Run("model steers and cancels its child", func(t *testing.T) {
		submit(t, "child-control-chat", "child-control", "", false)
		require.Equal(t, "completed", waitTurn(t, "child-control").Status)
		require.Equal(t, "cancelled", waitTurn(t, "child-control-child").Status)
		require.Never(t, func() bool {
			state, err := client.State(t.Context(), "child-control-chat")
			return err == nil && state.ActiveTurnID != ""
		}, 300*time.Millisecond, 20*time.Millisecond)
		store.mu.Lock()
		defer store.mu.Unlock()
		require.Equal(t, "fixture complete", store.results["child-control-child"].Error)
		require.True(t, slices.ContainsFunc(store.history["child-control-child"], func(event agentloop.ThreadEvent) bool {
			return strings.Contains(string(event.Event), "new instructions")
		}))
	})
	t.Run("truncated model output fails while preserving partial text", func(t *testing.T) {
		submit(t, "truncated-chat", "truncated", "", false)
		res := waitTurn(t, "truncated")
		require.Equal(t, "failed", res.Status)
		require.Contains(t, res.Error, "output_truncated")
		require.Equal(t, "partial truncated output", res.Text)
	})
	t.Run("failed async child delivery includes diagnostic error", func(t *testing.T) {
		delivery := SubagentDelivery{
			ID:     "failed-child-delivery",
			Result: TurnResult{TurnID: "failed-child-turn", Status: "failed", Text: "", Error: "upstream gateway 502"},
			Parent: SubmitRequest{ChatID: "failed-async-parent", OrgID: "org-1", UserID: "user-1"},
		}
		require.NoError(t, objectCommand(t.Context(), client, chatService, "failed-async-parent", "DeliverSubagentResult", delivery))
		require.Equal(t, "completed", waitTurn(t, "failed-child-delivery").Status)
		state, err := client.State(t.Context(), "failed-async-parent")
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(state.Messages, func(m agentloop.ModelMessage) bool {
			return m.Role == "user" && strings.Contains(m.Text, "upstream gateway 502")
		}), "failed async child delivery must include error diagnostic")
	})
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
	t.Run("session end dispatches on_session_end hook once", func(t *testing.T) {
		adapter := TurnRuntimeAdapter{Ingress: client}
		const sessionEndChat = "0194e1c0-0000-7000-8000-000000000001"
		adapter.EndSession(t.Context(), "org-1", "user-1", sessionEndChat, "thread_archived")
		require.Eventually(t, func() bool { return sessionEndCalls.Load() == 1 }, 5*time.Second, 20*time.Millisecond)
		adapter.EndSession(t.Context(), "org-1", "user-1", sessionEndChat, "thread_deleted")
		require.Never(t, func() bool { return sessionEndCalls.Load() > 1 }, 300*time.Millisecond, 20*time.Millisecond)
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
		scopedCallID := eventID("approval", 1, "call-1", "approval")
		require.NotEqual(t, "call-1", scopedCallID)
		_, err := ingress.Workflow[ApprovalDecision, restate.Void](env.Ingress(), turnService, "approval", "ResolveApproval").Request(t.Context(), ApprovalDecision{scopedCallID, true})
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

		beforeCreates := 0
		beforeDeletes := 0
		for _, c := range mock.Calls() {
			switch c.Method {
			case "CreateActor":
				beforeCreates++
			case "DeleteActor":
				beforeDeletes++
			}
		}
		_, err = client.Submit(t.Context(), "ephemeral-steer-chat", SubmitRequest{MessageID: "ephemeral-steer-sandbox", Text: "hello", Ephemeral: true})
		require.NoError(t, err)
		waitEntered(t, "ephemeral-steer-sandbox")
		require.NoError(t, objectCommand(t.Context(), client, chatService, "ephemeral-steer-chat", "EnqueueSteer",
			SteerInput{ID: "ephemeral-steer", TurnID: "ephemeral-steer-sandbox", Text: "follow up with file"}))
		close(ephemeralSteerGate)
		steeredResult := waitTurn(t, "ephemeral-steer-sandbox")
		require.Equal(t, "completed", steeredResult.Status, steeredResult.Error)
		require.Equal(t, "final steered answer", steeredResult.Text)
		afterCreates := 0
		afterDeletes := 0
		for _, c := range mock.Calls() {
			switch c.Method {
			case "CreateActor":
				afterCreates++
			case "DeleteActor":
				afterDeletes++
			}
		}
		require.Equal(t, beforeCreates+1, afterCreates, "steered ephemeral turn must keep its single sandbox actor")
		require.Equal(t, beforeDeletes+1, afterDeletes, "ephemeral sandbox actor must be deleted once turn settles")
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

		// Hydrate destination chat, then deliver a routine into it; destination session must invalidate so follow-ups see the delivery.
		submit(t, "routine-dest-chat", "routine-dest-seed", "", false)
		require.Equal(t, "completed", waitTurn(t, "routine-dest-seed").Status)
		destState, err := client.State(t.Context(), "routine-dest-chat")
		require.NoError(t, err)
		require.True(t, destState.Hydrated)
		routineStore.mu.Lock()
		routineStore.deliveryChat = "routine-dest-chat"
		routineStore.mu.Unlock()
		deliveredOcc, err := adapter.RunRoutineNow(t.Context(), cfg.ID, "delivered-routine")
		require.NoError(t, err)
		deliveredRes, err := ingress.WorkflowHandle[TurnResult](env.Ingress(), routineService, deliveredOcc).Attach(t.Context())
		require.NoError(t, err)
		require.Equal(t, "completed", deliveredRes.Status)
		destState, err = client.State(t.Context(), "routine-dest-chat")
		require.NoError(t, err)
		require.False(t, destState.Hydrated, "routine delivery must invalidate hydrated destination session")
		submit(t, "routine-dest-chat", "routine-dest-followup", "", false)
		require.Equal(t, "completed", waitTurn(t, "routine-dest-followup").Status)
		destState, err = client.State(t.Context(), "routine-dest-chat")
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(destState.Messages, func(m agentloop.ModelMessage) bool {
			return m.Role == "assistant" && strings.Contains(m.Text, "Routine delivered:")
		}), "follow-up turn must include the delivered routine message")
		routineStore.mu.Lock()
		routineStore.deliveryChat = ""
		routineStore.mu.Unlock()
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

type artifactRecordingStore struct {
	Store
	spilledContent string
	spilledID      string
}

func (s *artifactRecordingStore) SpillToolOutput(_ context.Context, _ SubmitRequest, _ agentloop.ToolCall, id, content string) (agentloop.AttachmentRef, error) {
	s.spilledID = id
	s.spilledContent = content
	return agentloop.AttachmentRef{ID: id, Filename: "tool-output.txt", ContentType: "text/plain; charset=utf-8", SizeBytes: int64(len(content))}, nil
}

func TestBoundOutputSpillsLargeMCPResult(t *testing.T) {
	large := strings.Repeat("m", 64*1024+2048)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rpc struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		var result any
		switch rpc.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": mcp.ProtocolVersion}
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/call":
			result = map[string]any{"content": []mcp.ContentBlock{{Type: "text", Text: large}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
	}))
	defer srv.Close()

	bridge := agentloop.NewMCPBridge(srv.URL, srv.Client(), 0)
	raw, err := bridge.Execute(t.Context(), agentloop.PreparedToolCall{
		Route: agentloop.MCPToolRoute{GatewayName: "docs__dump", RawToolName: "dump", ServerName: "docs"},
	}, agentloop.CallerAuth{InternalKey: "key", RunID: "run"}, agentloop.ToolExecutionOptions{})
	require.NoError(t, err)

	rec := &artifactRecordingStore{}
	wf := &TurnWorkflow{deps: Deps{Store: rec}}
	bounded, err := wf.boundOutput(t.Context(), TurnInput{SubmitRequest: SubmitRequest{MessageID: "turn-1", ChatID: "chat-1"}}, 1,
		agentloop.ToolCall{ID: "call-1", Name: "docs__dump"}, raw, nil)
	require.NoError(t, err)
	require.Equal(t, large, rec.spilledContent)
	require.NotEmpty(t, rec.spilledID)
	require.Len(t, bounded.Attachments, 1)
	require.Equal(t, "artifact", bounded.Attachments[0].Modality)
	require.Equal(t, rec.spilledID, bounded.Attachments[0].ID)
	require.LessOrEqual(t, len(bounded.Content), 64*1024)
	require.Contains(t, bounded.Content, "tool output truncated")
}
