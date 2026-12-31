package restateexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/restatedev/sdk-go"
	"github.com/restatedev/sdk-go/ingress"
	restatetest "github.com/restatedev/sdk-go/testing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"guild.dev/server/cmd/guild-sandboxd/sandboxd"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/sandboxpb"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/substrate/subtest"
	"guild.dev/server/pkg/telemetry"
	"guild.dev/server/pkg/threads"
)

type eventBatch struct {
	chat   string
	events []Event
}

type testStore struct {
	mu           sync.Mutex
	history      map[string][]agentloop.ThreadEvent
	eventBatches []eventBatch
	reads        map[string]int
	commands     map[string]threads.TurnCommand
	results      map[string]TurnResult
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
	s.eventBatches = append(s.eventBatches, eventBatch{chat: chat, events: slices.Clone(events)})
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
	natsBus, _ := bustest.Start(t)
	stops := NewStopRegistry()
	stopSub, err := SubscribeTurnStops(natsBus, stops)
	require.NoError(t, err)
	t.Cleanup(func() { _ = stopSub.Unsubscribe() })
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
		summarizing := strings.Contains(string(body), "Primary Request and Intent")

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
			for _, name := range []string{"exec", "read", "ask_user", "spawn_subagent", "steer_subagent", "cancel_subagent"} {
				assert.Contains(t, string(body), `"name":"`+name+`"`)
			}
			assert.NotContains(t, string(body), `"name":"fixture_tool"`)
		case "dynamic-prompt":
			var request struct {
				Messages []struct{ Role, Content string }
			}
			if assert.NoError(t, json.Unmarshal(body, &request)) && assert.NotEmpty(t, request.Messages) {
				assert.Equal(t, "system", request.Messages[0].Role)
				assert.Contains(t, request.Messages[0].Content, "Fixture OpenUI guidance")
				var all strings.Builder
				for _, message := range request.Messages {
					all.WriteString(message.Content)
					all.WriteByte('\n')
				}
				for _, section := range []string{"Fixture Skills catalog", "Fixture Project AGENTS.md"} {
					assert.Contains(t, all.String(), section)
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
			tool("read-call", "read", `{"path":"fixture.txt"}`)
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
			tool("shell-call", "exec", `{"command":"printf fixture > fixture.txt; cat fixture.txt"}`)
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
			tool("ephemeral-shell", "exec", `{"command":"printf child"}`)
		case id == "ephemeral-steer-sandbox" && attempt == 1:
			tool("ephemeral-write", "exec", `{"command":"printf steered > steered.txt"}`)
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
			tool("ephemeral-read", "read", `{"path":"steered.txt"}`)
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
		case id == "partial-cancel" && attempt == 1:
			delta(map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "call-ok", "type": "function", "function": map[string]string{"name": "fixture_tool", "arguments": "{}"}},
				map[string]any{"index": 1, "id": "call-ask", "type": "function", "function": map[string]string{"name": "ask_user", "arguments": `{"questions":[{"prompt":"Confirm?","options":["yes","no"]}]}`}},
			}})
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
	env := restatetest.StartWithOptions(t, NewRestateServer(Deps{Store: store, Stops: stops, StopPublisher: NewNATSStopPublisher(natsBus), Live: NewNATSLivePublisher(natsBus), Prompt: testPromptSections{}, LLM: agentloop.NewLLMClient(gateway.URL), GuildTools: testGuildTools{}, Sandbox: sandbox, Subagents: testChildren{}, Routines: routineStore},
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
		return attachWorkflowEventually[TurnResult](t, env.Ingress(), turnService, id, 10*time.Second)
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
	t.Run("truncated model output nudges continuation while preserving partial text", func(t *testing.T) {
		submit(t, "truncated-chat", "truncated", "", false)
		res := waitTurn(t, "truncated")
		require.Equal(t, "failed", res.Status)
		require.Contains(t, res.Error, "max_steps_exceeded")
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
		require.Len(t, state.Messages, 8)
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

		// Multi-call step where call #1 succeeds and call #2 (ask_user) is cancelled mid-wait:
		// call #1's completed result must be persisted and retained in history, not overwritten as cancelled.
		submit(t, "partial-cancel-chat", "partial-cancel", "", false)
		waitEvent("partial-cancel-chat", `"question_request"`)
		require.NoError(t, objectCommand(t.Context(), client, chatService, "partial-cancel-chat", "RequestStop", "partial-cancel"))
		require.Equal(t, "cancelled", waitTurn(t, "partial-cancel").Status)
		store.mu.Lock()
		pcEvents := slices.Clone(store.history["partial-cancel-chat"])
		store.mu.Unlock()
		require.True(t, slices.ContainsFunc(pcEvents, func(row agentloop.ThreadEvent) bool {
			return strings.Contains(string(row.Event), `"call_id":"call-ok"`) &&
				strings.Contains(string(row.Event), `"content":"tool succeeded"`) &&
				strings.Contains(string(row.Event), `"is_error":false`)
		}), "completed tool outcome before cancellation must be persisted with its real result")
		pcState, err := client.State(t.Context(), "partial-cancel-chat")
		require.NoError(t, err)
		require.True(t, slices.ContainsFunc(pcState.Messages, func(m agentloop.ModelMessage) bool {
			return m.Role == "tool" && m.ToolCallID == "call-ok" && m.Text == "tool succeeded" && !m.IsError
		}), "completed tool outcome must remain intact in session history")
		require.True(t, slices.ContainsFunc(pcState.Messages, func(m agentloop.ModelMessage) bool {
			return m.Role == "tool" && m.ToolCallID == "call-ask" && m.IsError
		}), "cancelled ask_user call must be recorded as an error")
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
			agentloop.ToolCall{Name: "exec", Arguments: `{"command":"printf different"}`}, "sandbox:1:shell-call")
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
		result := attachWorkflowEventually[threads.CompactionResult](t, env.Ingress(), compactService, cmd.ID, 10*time.Second)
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
		waitRoutine := func(t *testing.T, id string) TurnResult {
			t.Helper()
			var res TurnResult
			require.Eventually(t, func() bool {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				out, err := ingress.WorkflowHandle[TurnResult](env.Ingress(), routineService, id).Attach(ctx)
				if err != nil {
					var notFound *ingress.InvocationNotFoundError
					var ierr ingress.Error
					if errors.As(err, &notFound) || (errors.As(err, &ierr) && ierr.Code() == 404) {
						return false
					}
					require.NoError(t, err)
				}
				res = out
				return true
			}, 10*time.Second, 25*time.Millisecond)
			return res
		}
		require.NoError(t, objectCommand(t.Context(), client, schedulerService, cfg.ID, "Tick", RoutineTick{current.Generation, current.Next}))
		occurrence := threads.RuntimeEventID(routines.ScheduledOccurrenceKey(cfg.ID, current.Next))
		scheduled := waitRoutine(t, occurrence)
		require.Equal(t, "completed", scheduled.Status)
		id, err := adapter.RunRoutineNow(t.Context(), cfg.ID, "manual-routine")
		require.NoError(t, err)
		result := waitRoutine(t, id)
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
		deliveredRes := waitRoutine(t, deliveredOcc)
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
		// Stale generation outcome must be ignored and must not count toward auto-pause.
		require.NoError(t, objectCommand(t.Context(), client, schedulerService, cfg.ID, "RecordOutcome", RoutineOutcome{Input: RoutineInput{OccurrenceID: "stale-gen", Scheduled: true, Generation: old.Generation}, Result: TurnResult{Status: "failed"}}))
		for _, id := range []string{"scheduled-a", "scheduled-b", "scheduled-c"} {
			require.NoError(t, objectCommand(t.Context(), client, schedulerService, cfg.ID, "RecordOutcome", RoutineOutcome{Input: RoutineInput{OccurrenceID: id, Scheduled: true, Generation: current.Generation}, Result: TurnResult{Status: "failed"}}))
		}
		routineStore.mu.Lock()
		paused := routineStore.paused
		routineStore.mu.Unlock()
		require.True(t, paused)
	})

	t.Run("routine record outcome reconciles persisted failures across ordinary edits and resume", func(t *testing.T) {
		pStore := &persistedTestRoutines{
			rows: map[string]routines.Routine{
				"r-reconcile": {
					ID:                  "r-reconcile",
					Name:                "Before Rename",
					Enabled:             true,
					Schedule:            "0 0 * * *",
					Timezone:            "UTC",
					ConsecutiveFailures: 2,
				},
			},
		}
		pEnv := restatetest.StartWithOptions(t, NewRestateServer(Deps{
			Store:    newTestStore(),
			Routines: pStore,
		}, Config{InteractionTimeout: 5 * time.Second, RoutineTimeout: 5 * time.Second}),
			restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"),
			restatetest.WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0m"}),
			restatetest.DisableRestateLogs)
		pClient := &IngressClient{client: pEnv.Ingress()}
		pAdapter := TurnRuntimeAdapter{Ingress: pClient}

		cfg := pStore.get("r-reconcile")
		require.NoError(t, pAdapter.SyncRoutine(t.Context(), cfg))
		genBeforeRename, err := ingress.Object[restate.Void, RoutineScheduleState](pEnv.Ingress(), schedulerService, cfg.ID, "GetSchedule").Request(t.Context(), restate.Void{})
		require.NoError(t, err)

		// Member renames the routine while the 3rd scheduled occurrence is still running.
		// Ordinary edits keep consecutive_failures=2 in PostgreSQL, while SyncSchedule rotates Generation.
		cfg.Name = "After Rename"
		pStore.set(cfg)
		require.NoError(t, pAdapter.SyncRoutine(t.Context(), cfg))
		genAfterRename, err := ingress.Object[restate.Void, RoutineScheduleState](pEnv.Ingress(), schedulerService, cfg.ID, "GetSchedule").Request(t.Context(), restate.Void{})
		require.NoError(t, err)
		require.NotEqual(t, genBeforeRename.Generation, genAfterRename.Generation)

		// The 3rd scheduled occurrence finishes in PG (consecutive_failures reaches 3) and reports
		// its outcome carrying the pre-rename Generation. Scheduler must reconcile and auto-pause.
		cfg.ConsecutiveFailures = 3
		pStore.set(cfg)
		require.NoError(t, objectCommand(t.Context(), pClient, schedulerService, cfg.ID, "RecordOutcome", RoutineOutcome{
			Input:  RoutineInput{RoutineID: cfg.ID, OccurrenceID: "occ-3", Scheduled: true, Generation: genBeforeRename.Generation},
			Result: TurnResult{Status: "failed", Error: "boom"},
		}))
		afterAutoPause, err := ingress.Object[restate.Void, RoutineScheduleState](pEnv.Ingress(), schedulerService, cfg.ID, "GetSchedule").Request(t.Context(), restate.Void{})
		require.NoError(t, err)
		require.True(t, afterAutoPause.Paused, "scheduler must auto-pause when PG failure count reaches threshold across a rename")
		require.True(t, pStore.isPaused(cfg.ID))

		// Now simulate user resuming the routine (PG resets consecutive_failures=0, enabled=true)
		// BEFORE a stale failed RecordOutcome arrives. Scheduler must NOT re-pause.
		cfg.ConsecutiveFailures = 0
		cfg.Enabled = true
		cfg.Paused = false
		pStore.set(cfg)
		require.NoError(t, pAdapter.SyncRoutine(t.Context(), cfg))
		require.NoError(t, objectCommand(t.Context(), pClient, schedulerService, cfg.ID, "RecordOutcome", RoutineOutcome{
			Input:  RoutineInput{RoutineID: cfg.ID, OccurrenceID: "occ-stale-after-resume", Scheduled: true, Generation: genBeforeRename.Generation},
			Result: TurnResult{Status: "failed", Error: "late failure"},
		}))
		afterResume, err := ingress.Object[restate.Void, RoutineScheduleState](pEnv.Ingress(), schedulerService, cfg.ID, "GetSchedule").Request(t.Context(), restate.Void{})
		require.NoError(t, err)
		require.False(t, afterResume.Paused, "stale failure arriving after user Resume must not re-pause")
	})

}

type persistedTestRoutines struct {
	mu     sync.Mutex
	rows   map[string]routines.Routine
	paused map[string]bool
}

func (s *persistedTestRoutines) get(id string) routines.Routine {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[id]
}

func (s *persistedTestRoutines) set(r routines.Routine) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[r.ID] = r
}

func (s *persistedTestRoutines) isPaused(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused[id]
}

func (s *persistedTestRoutines) GetRoutine(_ context.Context, id string) (*routines.Routine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.rows[id]
	if !ok {
		return nil, nil
	}
	copyRow := r
	return &copyRow, nil
}

func (s *persistedTestRoutines) UpdateSchedule(_ context.Context, id string, _ time.Time, paused bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused == nil {
		s.paused = map[string]bool{}
	}
	s.paused[id] = paused
	if r, ok := s.rows[id]; ok {
		r.Enabled = !paused
		r.Paused = paused
		s.rows[id] = r
	}
	return nil
}

func (s *persistedTestRoutines) BeginRoutine(_ context.Context, in RoutineInput, id string) (SubmitRequest, error) {
	return SubmitRequest{ChatID: "run-" + in.OccurrenceID, MessageID: id, Text: "routine", Unattended: true, Ephemeral: true}, nil
}

func (s *persistedTestRoutines) FinishRoutine(_ context.Context, _ RoutineInput, _ TurnResult) (string, error) {
	return "", nil
}

func (s *persistedTestRoutines) ActiveRoutines(context.Context) ([]routines.Routine, error) {
	return nil, nil
}

func TestLiveSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	workerBus, natsURL := bustest.Start(t)
	serverBus, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(serverBus.Close)

	var mu sync.Mutex
	var frames []agentloop.LiveChunk
	liveSub, err := serverBus.Subscribe(bus.LiveSubject("thread"), func(msg *nats.Msg) {
		var chunk agentloop.LiveChunk
		if json.Unmarshal(msg.Data, &chunk) == nil {
			mu.Lock()
			frames = append(frames, chunk)
			mu.Unlock()
		}
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = liveSub.Unsubscribe() })
	require.NoError(t, serverBus.Flush(ctx))

	// Nil-safe publisher must not panic or error.
	var nilPub *NATSLivePublisher
	require.NoError(t, nilPub.Publish(ctx, agentloop.LiveChunk{ChatID: "thread", Kind: agentloop.LivePhase, Phase: "working"}))
	require.NoError(t, NewNATSLivePublisher(nil).Publish(ctx, agentloop.LiveChunk{ChatID: "thread", Kind: agentloop.LivePhase, Phase: "working"}))

	pub := NewNATSLivePublisher(workerBus)
	stepPub, closeStep := pub.NewStepPublisher("thread", "turn-1", 2)
	defer closeStep()

	requestSnapshot := func() agentloop.LiveChunk {
		reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		reply, err := serverBus.Request(reqCtx, bus.LiveSnapshotSubject("thread"), nil)
		require.NoError(t, err)
		var snap agentloop.LiveChunk
		require.NoError(t, json.Unmarshal(reply.Data, &snap))
		return snap
	}

	// Snapshot before any delta carries the seeded chat/turn/step metadata.
	initial := requestSnapshot()
	require.Equal(t, agentloop.LiveSnapshot, initial.Kind)
	require.Equal(t, "thread", initial.ChatID)
	require.Equal(t, "turn-1", initial.TurnID)
	require.Equal(t, 2, initial.Step)
	require.Zero(t, initial.Seq)
	require.Empty(t, initial.Content)
	require.Empty(t, initial.Thinking)

	require.NoError(t, stepPub.Publish(ctx, agentloop.LiveChunk{Kind: agentloop.LiveReset, ChatID: "thread", TurnID: "turn-1", Step: 2}))
	require.NoError(t, stepPub.Publish(ctx, agentloop.LiveChunk{Kind: agentloop.LivePhase, ChatID: "thread", TurnID: "turn-1", Step: 2, Phase: "working"}))
	require.NoError(t, stepPub.Publish(ctx, agentloop.LiveChunk{Kind: agentloop.LiveThinkingDelta, ChatID: "thread", TurnID: "turn-1", Step: 2, Thinking: "plan"}))
	require.NoError(t, stepPub.Publish(ctx, agentloop.LiveChunk{Kind: agentloop.LiveDelta, ChatID: "thread", TurnID: "turn-1", Step: 2, Content: "first "}))

	// Snapshot request while deltas are buffered returns exact accumulated+pending state.
	snap := requestSnapshot()
	require.Equal(t, agentloop.LiveSnapshot, snap.Kind)
	require.Equal(t, "thread", snap.ChatID)
	require.Equal(t, "turn-1", snap.TurnID)
	require.Equal(t, 2, snap.Step)
	require.Equal(t, "working", snap.Phase)
	require.Equal(t, "plan", snap.Thinking)
	require.Equal(t, "first ", snap.Content)
	require.Equal(t, uint64(4), snap.Seq)

	// Publish additional delta and close the step; verify final delta arrives without duplicating "first ".
	require.NoError(t, stepPub.Publish(ctx, agentloop.LiveChunk{Kind: agentloop.LiveDelta, ChatID: "thread", TurnID: "turn-1", Step: 2, Content: "second"}))
	closeStep()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(frames) >= 5 && frames[len(frames)-1].Content == "second"
	}, 2*time.Second, 10*time.Millisecond)

	mu.Lock()
	got := slices.Clone(frames)
	mu.Unlock()
	require.Len(t, got, 5)
	var assembled strings.Builder
	for i, f := range got {
		if i > 0 {
			require.Greater(t, f.Seq, got[i-1].Seq)
		}
		if f.Kind == agentloop.LiveDelta {
			assembled.WriteString(f.Content)
		}
	}
	require.Equal(t, "first second", assembled.String())

	// Once closed, snapshot request returns nats.ErrNoResponders.
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err = serverBus.Request(reqCtx, bus.LiveSnapshotSubject("thread"), nil)
	require.ErrorIs(t, err, nats.ErrNoResponders)

	// Direct Publish (e.g., tool lifecycle) delivers on bus.LiveSubject.
	require.NoError(t, pub.Publish(ctx, agentloop.LiveChunk{ChatID: "thread", TurnID: "turn-1", Step: 2, Kind: agentloop.LiveToolStarted, ToolName: "lookup"}))
	require.NoError(t, workerBus.Flush(ctx))
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.ContainsFunc(frames, func(c agentloop.LiveChunk) bool {
			return c.Kind == agentloop.LiveToolStarted && c.ToolName == "lookup"
		})
	}, 2*time.Second, 10*time.Millisecond)
}

func TestCrossWorkerNATSTurnStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	workerBusA, natsURL := bustest.Start(t)
	workerBusB, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(workerBusB.Close)

	stopsA := NewStopRegistry()
	sub, err := SubscribeTurnStops(workerBusA, stopsA)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })

	stopPubB := NewNATSStopPublisher(workerBusB)

	// 1. Active watched turn on worker A is cancelled by worker B over Core NATS.
	watchCh, release := stopsA.Watch("turn-remote-1")
	defer release()
	require.NoError(t, stopPubB.Stop(ctx, "turn-remote-1"))
	require.NoError(t, workerBusB.Flush(ctx))
	select {
	case <-watchCh:
	case <-time.After(2 * time.Second):
		t.Fatal("cross-worker NATS turn stop did not cancel watched turn")
	}

	// 2. Early stop published before Watch is remembered until expiry.
	require.NoError(t, stopPubB.Stop(ctx, "turn-early"))
	require.NoError(t, workerBusB.Flush(ctx))
	require.Eventually(t, func() bool {
		ch, rel := stopsA.Watch("turn-early")
		defer rel()
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}, 2*time.Second, 10*time.Millisecond)

	// 3. Empty payload falls back to the subject suffix after "guild.stop.".
	fallbackCh, relFallback := stopsA.Watch("turn-subject-fallback")
	defer relFallback()
	require.NoError(t, workerBusB.Publish(bus.TurnStopSubject("turn-subject-fallback"), nil))
	require.NoError(t, workerBusB.Flush(ctx))
	select {
	case <-fallbackCh:
	case <-time.After(2 * time.Second):
		t.Fatal("subject-fallback turn stop did not cancel watched turn")
	}

	// 4. InternalHandler only serves /healthz; /internal/turn-stop is gone.
	srv := httptest.NewServer(InternalHandler())
	defer srv.Close()
	resp, err := srv.Client().Get(srv.URL + "/healthz")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	_ = resp.Body.Close()
	resp, err = srv.Client().Post(srv.URL+"/internal/turn-stop", "application/json", strings.NewReader(`{"turn_id":"x"}`))
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
	_ = resp.Body.Close()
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

type offloadSandboxManager struct {
	ensured     bool
	ensureCalls int
	resumed     bool
	actorName   string
	path        string
	content     string
	idempotency string
}

func (s *offloadSandboxManager) Ensure(_ context.Context, _ TurnInput, current SandboxRef) (SandboxRef, error) {
	s.ensured = true
	s.ensureCalls++
	if s.resumed {
		return current, nil
	}
	if current.ActorName == "" {
		s.actorName = "sandbox-actor"
		return SandboxRef{ActorName: s.actorName, ActorUID: "uid-1"}, nil
	}
	return current, nil
}

func (s *offloadSandboxManager) Execute(context.Context, SubmitRequest, SandboxRef, agentloop.ToolCall, string) (agentloop.ToolResult, error) {
	return agentloop.ToolResult{}, nil
}

func (s *offloadSandboxManager) Suspend(context.Context, SandboxRef) error { return nil }
func (s *offloadSandboxManager) Delete(context.Context, SandboxRef) error  { return nil }

func (s *offloadSandboxManager) WriteWorkspaceFile(_ context.Context, ref SandboxRef, relativePath, content, idempotencyKey string) error {
	if ref.ActorName == "" {
		return fmt.Errorf("missing sandbox actor")
	}
	if !s.ensured {
		return fmt.Errorf("sandbox actor is suspended")
	}
	s.path = relativePath
	s.content = content
	s.idempotency = idempotencyKey
	return nil
}

func TestBoundOutputOffloadsLargeMCPResultToSandboxFile(t *testing.T) {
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

	sandbox := &offloadSandboxManager{}
	wf := &TurnWorkflow{deps: Deps{Sandbox: sandbox}}
	exec, err := wf.boundOutput(t.Context(), TurnInput{SubmitRequest: SubmitRequest{MessageID: "turn-1", ChatID: "chat-1"}}, 1,
		agentloop.ToolCall{ID: "call-1", Name: "docs__dump"}, SandboxRef{}, raw, nil)
	require.NoError(t, err)
	require.True(t, sandbox.ensured)
	require.Equal(t, "sandbox-actor", exec.Sandbox.ActorName)
	require.Equal(t, large, sandbox.content)
	require.NotEmpty(t, sandbox.idempotency)
	require.Equal(t, ".guild/tool-outputs/"+sandbox.idempotency+".txt", sandbox.path)
	require.Empty(t, exec.Result.Attachments)
	require.LessOrEqual(t, len(exec.Result.Content), 64*1024)
	require.Contains(t, exec.Result.Content, "tool output truncated")
	require.Contains(t, exec.Result.Content, sandbox.path)
	require.Contains(t, exec.Result.Content, "exec")
}

func TestBoundOutputResumesExistingSuspendedSandboxBeforeOffload(t *testing.T) {
	large := strings.Repeat("r", 64*1024+2048)
	sandbox := &offloadSandboxManager{resumed: true}
	wf := &TurnWorkflow{deps: Deps{Sandbox: sandbox}}
	existing := SandboxRef{ActorName: "sandbox-actor", ActorUID: "uid-1"}
	exec, err := wf.boundOutput(t.Context(), TurnInput{SubmitRequest: SubmitRequest{MessageID: "turn-1", ChatID: "chat-1"}}, 1,
		agentloop.ToolCall{ID: "call-1", Name: "docs__dump"},
		SandboxRef{ActorName: existing.ActorName, ActorUID: existing.ActorUID},
		agentloop.ToolResult{Content: large}, nil)
	require.NoError(t, err)
	require.True(t, sandbox.ensured)
	require.Equal(t, 1, sandbox.ensureCalls)
	require.Equal(t, existing, exec.Sandbox)
	require.Equal(t, large, sandbox.content)
	require.NotEmpty(t, sandbox.idempotency)
	require.Contains(t, exec.Result.Content, sandbox.path)
}

func TestNormalizeQuestionsAlwaysEmitsChoicesAndMultiple(t *testing.T) {
	qs, err := normalizeQuestions(`{"questions":[{"question":"Continue?"}]}`)
	require.NoError(t, err)
	raw, err := json.Marshal(qs)
	require.NoError(t, err)
	require.JSONEq(t, `[{"question":"Continue?","choices":[],"multiple":false}]`, string(raw))
}

type wrappedNotFoundManager struct {
	*subtest.MockManager
	getErr error
}

func (m *wrappedNotFoundManager) GetActor(ctx context.Context, atespace, name string) (*substrate.ActorInfo, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	return m.MockManager.GetActor(ctx, atespace, name)
}

func TestSandboxEnsureRecoversFromWrappedNotFound(t *testing.T) {
	ctx := t.Context()
	mock := subtest.NewMockManager()
	t.Cleanup(func() { require.NoError(t, mock.Close()) })
	const space = "notfound-test"
	require.NoError(t, mock.EnsureAtespace(ctx, space))
	wrapped := &wrappedNotFoundManager{
		MockManager: mock,
		getErr:      fmt.Errorf("get actor %s/missing: %w", space, status.Error(codes.NotFound, "not found")),
	}
	manager := SubstrateSandboxManager{
		Manager: wrapped,
		Template: substrate.TemplateSpec{
			Atespace: space, HarnessName: "sandbox", CPUMillicores: 500, MemoryBytes: 512 << 20,
			Image: "example.test/sandbox@sha256:" + strings.Repeat("b", 64), DisableGoldenSnapshot: true,
		},
	}
	first, err := manager.Ensure(ctx, TurnInput{}, SandboxRef{})
	require.NoError(t, err)
	replaced, err := manager.Ensure(ctx, TurnInput{}, first)
	require.NoError(t, err)
	require.NotEmpty(t, replaced.ActorName)
	require.NotEqual(t, first.ActorUID, replaced.ActorUID)
}

func TestIngressClientResolveMachineResultUsesHeadersAndRetries(t *testing.T) {
	var attempts atomic.Int32
	var seenHeader atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeader.Store(r.Header.Get("Authorization"))
		if attempts.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewIngressClient(srv.URL)
	client.HTTPClient = srv.Client()
	client.Headers.Set("Authorization", "Bearer fixture-token")
	require.NoError(t, client.ResolveMachineResult(t.Context(), "awake-1", agentloop.ToolResult{Content: "ok"}))
	require.EqualValues(t, 3, attempts.Load())
	require.Equal(t, "Bearer fixture-token", seenHeader.Load())
}

func TestWorkerCallbacksDecodesToolApprovalRequirement(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, GuildToolApprovalPath, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"required":true,"always_ask":true}`))
	}))
	defer srv.Close()
	cb := WorkerCallbacks{URL: srv.URL, InternalKey: "k"}
	req, err := cb.RequiresToolApproval(t.Context(), SubmitRequest{}, agentloop.ToolCall{Name: "app_call_function"})
	require.NoError(t, err)
	require.True(t, req.Required)
	require.True(t, req.AlwaysAsk)
}

func TestFillMissingToolResultsPreventsDanglingCalls(t *testing.T) {
	res := &TurnResult{
		Messages: []agentloop.ModelMessage{
			{Role: "assistant", ToolCalls: []agentloop.ToolCall{{ID: "c1", Name: "t1"}, {ID: "c2", Name: "t2"}}},
			{Role: "tool", ToolCallID: "c1", Name: "t1", Text: "ok"},
		},
	}
	fillMissingToolResults(res, []agentloop.ToolCall{{ID: "c1", Name: "t1"}, {ID: "c2", Name: "t2"}}, "turn cancelled")
	require.Len(t, res.Messages, 3)
	require.Equal(t, "tool", res.Messages[2].Role)
	require.Equal(t, "c2", res.Messages[2].ToolCallID)
	require.True(t, res.Messages[2].IsError)
	require.Contains(t, res.Messages[2].Text, "turn cancelled")
}

type hardeningStore struct {
	testStore
	mu         sync.Mutex
	settingsFn func(SubmitRequest) TurnSettings
}

func (s *hardeningStore) Settings(ctx context.Context, in SubmitRequest) (TurnSettings, error) {
	if s.settingsFn != nil {
		return s.settingsFn(in), nil
	}
	return s.testStore.Settings(ctx, in)
}

type alwaysAskGuildTools struct {
	req ToolApprovalRequirement
}

func (g alwaysAskGuildTools) Execute(_ context.Context, _ SubmitRequest, call agentloop.ToolCall) (agentloop.ToolResult, error) {
	return agentloop.ToolResult{Content: "executed:" + call.Name}, nil
}
func (g alwaysAskGuildTools) RequiresToolApproval(context.Context, SubmitRequest, agentloop.ToolCall) (ToolApprovalRequirement, error) {
	return g.req, nil
}

type recordingMachineBridge struct {
	ingress *IngressClient
}

func (m *recordingMachineBridge) Dispatch(ctx context.Context, req MachineDispatch) error {
	go func() {
		_ = m.ingress.ResolveMachineResult(context.Background(), req.AwakeableID, agentloop.ToolResult{Content: "machine:" + req.Call.Name})
	}()
	return nil
}

func TestRestateHardeningBehaviors(t *testing.T) {
	store := &hardeningStore{testStore: *newTestStore()}
	routineStore := &testRoutines{outcomes: make(map[string]TurnResult), store: &store.testStore}
	var liveMu sync.Mutex
	var liveChunks []agentloop.LiveChunk
	live := DirectLivePublisher(func(_ context.Context, c agentloop.LiveChunk) error {
		liveMu.Lock()
		liveChunks = append(liveChunks, c)
		liveMu.Unlock()
		return nil
	})
	var stepCount sync.Map
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		runID := r.Header.Get("X-Guild-Run-Id")
		n := 1
		if v, ok := stepCount.Load(runID); ok {
			n = v.(int) + 1
		}
		stepCount.Store(runID, n)
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(v any) {
			raw, _ := json.Marshal(v)
			fmt.Fprintf(w, "data: %s\n\n", raw)
		}
		tool := func(callID, name, args string) {
			send(map[string]any{"model": "fixture", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{
				"tool_calls": []any{map[string]any{"index": 0, "id": callID, "type": "function", "function": map[string]string{"name": name, "arguments": args}}},
			}}}})
			send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}})
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
		done := func(text string) {
			send(map[string]any{"model": "fixture", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": text}}}})
			send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}})
			fmt.Fprint(w, "data: [DONE]\n\n")
		}
		switch {
		case runID == "live-tool-turn" && n == 1:
			tool("call-ro", "project_read", `{"path":"README.md"}`)
		case runID == "always-ask-turn" && n == 1:
			tool("call-app", "app_call_function", `{"app":"crm","fn":"delete"}`)
		case runID == "judge-deny-turn" && n == 1:
			tool("call-app", "app_call_function", `{"app":"crm","fn":"delete"}`)
		case runID == "override-ask-turn" && n == 1:
			tool("call-ro", "project_read", `{"path":"README.md"}`)
		default:
			done("ok")
		}
	}))
	defer gateway.Close()

	machineBridge := &recordingMachineBridge{}
	store.settingsFn = func(in SubmitRequest) TurnSettings {
		s := TurnSettings{
			Model: "fixture", Protocol: agentloop.OpenAIChat, ContextLimit: 0,
			Tools: []agentloop.ToolDef{
				toolDefinition("project_read", "read", `{"type":"object"}`),
				toolDefinition("app_call_function", "app", `{"type":"object"}`),
			},
		}
		switch in.MessageID {
		case "always-ask-turn":
			s.Approval.ChatMode = "full_access"
		case "judge-deny-turn":
			s.Approval.UserOverrides = map[string]string{"app_call_function": "deny"}
		case "override-ask-turn":
			s.Approval.UserOverrides = map[string]string{"project_read": "deny"}
		}
		return s
	}

	env := restatetest.StartWithOptions(t, NewRestateServer(Deps{
		Store:      store,
		Routines:   routineStore,
		LLM:        agentloop.NewLLMClient(gateway.URL),
		GuildTools: alwaysAskGuildTools{req: ToolApprovalRequirement{Required: true, AlwaysAsk: true}},
		Machine:    machineBridge,
		Live:       live,
	}, Config{MaxSteps: 4, StopGrace: 300 * time.Millisecond, InteractionTimeout: 3 * time.Second}).WithLogger(slog.NewTextHandler(io.Discard, nil), true),
		restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"),
		restatetest.WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0m"}),
		restatetest.DisableRestateLogs)

	client := NewIngressClient(fmt.Sprintf("http://127.0.0.1:%d", env.IngressPort()))
	client.client = env.Ingress()
	machineBridge.ingress = client

	waitTurn := func(id string) TurnResult {
		var res TurnResult
		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			out, err := ingress.WorkflowHandle[TurnResult](env.Ingress(), turnService, id).Attach(ctx)
			if err != nil {
				return false
			}
			res = out
			return true
		}, 10*time.Second, 25*time.Millisecond)
		return res
	}

	// 1. Manual /compact on empty thread returns noop without turn_error and settles ChatSession state cleanly.
	cmd, err := ingress.Object[SubmitRequest, threads.TurnCommand](env.Ingress(), chatService, "empty-compact-chat", "StartCompaction").Request(t.Context(), SubmitRequest{MessageID: "empty-compact"})
	require.NoError(t, err)
	require.Equal(t, "empty-compact", cmd.ID)
	compRes := attachWorkflowEventually[threads.CompactionResult](t, env.Ingress(), compactService, "empty-compact", 10*time.Second)
	require.True(t, compRes.OK)
	require.Equal(t, "noop", compRes.Status)
	require.False(t, compRes.Compacted)
	st, err := client.State(t.Context(), "empty-compact-chat")
	require.NoError(t, err)
	require.Empty(t, st.ActiveTurnID)
	require.False(t, st.Compacting)

	// 2. Read-only project_read executes without approval AND emits LiveToolStarted/LiveToolCompleted (P0 #7, P1 #1).
	_, err = client.Submit(t.Context(), "live-tool-chat", SubmitRequest{MessageID: "live-tool-turn", Text: "read"})
	require.NoError(t, err)
	require.Equal(t, "completed", waitTurn("live-tool-turn").Status)
	liveMu.Lock()
	hasStart := slices.ContainsFunc(liveChunks, func(c agentloop.LiveChunk) bool {
		return c.Kind == agentloop.LiveToolStarted && c.ToolName == "project_read" && c.ToolCallID == "call-ro"
	})
	hasDone := slices.ContainsFunc(liveChunks, func(c agentloop.LiveChunk) bool {
		return c.Kind == agentloop.LiveToolCompleted && c.ToolName == "project_read" && c.ToolCallID == "call-ro" && !c.IsError
	})
	liveMu.Unlock()
	require.True(t, hasStart, "expected LiveToolStarted for project_read")
	require.True(t, hasDone, "expected LiveToolCompleted for project_read")

	// 3. AlwaysAsk forces human approval even in full_access, and cancelling writes expired:true & cancels cleanly (P0 #5, P2 #3).
	_, err = client.Submit(t.Context(), "always-ask-chat", SubmitRequest{MessageID: "always-ask-turn", Text: "delete"})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		store.testStore.mu.Lock()
		defer store.testStore.mu.Unlock()
		return slices.ContainsFunc(store.history["always-ask-chat"], func(e agentloop.ThreadEvent) bool {
			return strings.Contains(string(e.Event), `"approval_request"`)
		})
	}, 5*time.Second, 20*time.Millisecond)
	// Verify approval_request payload has no undeclared args_hash or tool_call_id (P1 #7).
	store.testStore.mu.Lock()
	for _, ev := range store.history["always-ask-chat"] {
		if strings.Contains(string(ev.Event), `"approval_request"`) {
			require.NotContains(t, string(ev.Event), `"args_hash"`)
			require.NotContains(t, string(ev.Event), `"tool_call_id"`)
			require.NotContains(t, string(ev.Event), `"run_id"`)
		}
	}
	store.testStore.mu.Unlock()
	require.NoError(t, objectCommand(t.Context(), client, chatService, "always-ask-chat", "RequestStop", "always-ask-turn"))
	cancelledRes := waitTurn("always-ask-turn")
	require.Equal(t, "cancelled", cancelledRes.Status)
	store.testStore.mu.Lock()
	hasExpired := slices.ContainsFunc(store.history["always-ask-chat"], func(e agentloop.ThreadEvent) bool {
		return strings.Contains(string(e.Event), `"approval_decision"`) && strings.Contains(string(e.Event), `"expired":true`)
	})
	store.testStore.mu.Unlock()
	require.True(t, hasExpired, "cancelled approval must persist expired:true")

	// 4. judge_or_deny does not overwrite deny override (P0 #7), and UserOverrides deny blocks read-only project_read (P2 #2).
	_, err = client.Submit(t.Context(), "judge-deny-chat", SubmitRequest{MessageID: "judge-deny-turn", Text: "delete", Unattended: true, SubagentApprovalMode: "judge_or_deny"})
	require.NoError(t, err)
	require.Equal(t, "completed", waitTurn("judge-deny-turn").Status)
	store.testStore.mu.Lock()
	require.True(t, slices.ContainsFunc(store.history["judge-deny-chat"], func(e agentloop.ThreadEvent) bool {
		return strings.Contains(string(e.Event), "tool approval denied")
	}))
	store.testStore.mu.Unlock()

	_, err = client.Submit(t.Context(), "override-ask-chat", SubmitRequest{MessageID: "override-ask-turn", Text: "read"})
	require.NoError(t, err)
	require.Equal(t, "completed", waitTurn("override-ask-turn").Status)
	store.testStore.mu.Lock()
	require.True(t, slices.ContainsFunc(store.history["override-ask-chat"], func(e agentloop.ThreadEvent) bool {
		return strings.Contains(string(e.Event), "tool approval denied")
	}))
	store.testStore.mu.Unlock()

	// 5. subagent_result wakeup persists an idempotent system_message (not user_message) so cold hydration preserves it.
	_, err = client.Submit(t.Context(), "wakeup-chat", SubmitRequest{MessageID: "wakeup-turn", Kind: "subagent_result", Text: "Subagent finished"})
	require.NoError(t, err)
	require.Equal(t, "completed", waitTurn("wakeup-turn").Status)
	store.testStore.mu.Lock()
	wakeupHistory := slices.Clone(store.history["wakeup-chat"])
	store.testStore.mu.Unlock()
	hasUserMsg := slices.ContainsFunc(wakeupHistory, func(e agentloop.ThreadEvent) bool {
		return strings.Contains(string(e.Event), `"user_message"`)
	})
	hasSystemMsg := slices.ContainsFunc(wakeupHistory, func(e agentloop.ThreadEvent) bool {
		return strings.Contains(string(e.Event), `"system_message"`) && strings.Contains(string(e.Event), `"Subagent finished"`)
	})
	require.False(t, hasUserMsg, "subagent_result must not persist user_message")
	require.True(t, hasSystemMsg, "subagent_result must persist a hydratable system_message")
	hydratedWakeup, err := agentloop.BuildColdHydrationMessages(wakeupHistory)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(hydratedWakeup, func(m agentloop.ModelMessage) bool {
		return m.Role == "system" && strings.Contains(m.Text, "Subagent finished")
	}), "cold hydration must preserve async subagent result")

	// 6. BootstrapSchedule preserves overdue NextRunAt and does not reset an existing live generation (P1 #20).
	overdue := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	overdueStr := overdue.Format(time.RFC3339)
	bootCfg := routines.Routine{ID: "boot-routine", Enabled: true, Schedule: "0 0 * * *", Timezone: "UTC", NextRunAt: &overdueStr}
	require.NoError(t, objectCommand(t.Context(), client, schedulerService, bootCfg.ID, "BootstrapSchedule", bootCfg))
	bootState, err := ingress.Object[restate.Void, RoutineScheduleState](env.Ingress(), schedulerService, bootCfg.ID, "GetSchedule").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.NotEmpty(t, bootState.Generation)
	// Second bootstrap call must preserve existing live generation.
	require.NoError(t, objectCommand(t.Context(), client, schedulerService, bootCfg.ID, "BootstrapSchedule", bootCfg))
	bootState2, err := ingress.Object[restate.Void, RoutineScheduleState](env.Ingress(), schedulerService, bootCfg.ID, "GetSchedule").Request(t.Context(), restate.Void{})
	require.NoError(t, err)
	require.Equal(t, bootState.Generation, bootState2.Generation)
}

func TestSandboxWriteAndEditIdempotencyReplay(t *testing.T) {
	ctx := t.Context()
	mock := subtest.NewMockManager()
	t.Cleanup(func() { require.NoError(t, mock.Close()) })
	const space = "sandbox-idem-test"
	require.NoError(t, mock.EnsureAtespace(ctx, space))

	dataDir := t.TempDir()
	daemon, err := sandboxd.New(dataDir, "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, daemon.Close()) })

	manager := SubstrateSandboxManager{
		Manager: sandboxFixture{mock, daemon},
		Template: substrate.TemplateSpec{
			Atespace:              space,
			HarnessName:           "sandbox",
			CPUMillicores:         500,
			MemoryBytes:           512 << 20,
			Image:                 "example.test/sandbox@sha256:" + strings.Repeat("b", 64),
			DisableGoldenSnapshot: true,
		},
	}
	in := SubmitRequest{MessageID: "turn-idem-1"}
	ref, err := manager.Ensure(ctx, TurnInput{SubmitRequest: in}, SandboxRef{})
	require.NoError(t, err)

	// Initial write.
	_, err = manager.Execute(ctx, in, ref, agentloop.ToolCall{
		Name:      "write",
		Arguments: `{"path":"work.txt","content":"start\n"}`,
	}, "turn-idem-1:1:init")
	require.NoError(t, err)

	// Replay write with append=true using same key -> appends once and returns identical result.
	// Also verify any model-supplied idempotency_key in JSON is overridden by the server's key.
	appendCall := agentloop.ToolCall{
		Name:      "write",
		Arguments: `{"path":"work.txt","content":"chunk\n","append":true,"idempotency_key":"spoofed-1"}`,
	}
	appendFirst, err := manager.Execute(ctx, in, ref, appendCall, "turn-idem-1:2:append-1")
	require.NoError(t, err)
	appendCall.Arguments = `{"path":"work.txt","content":"chunk\n","append":true,"idempotency_key":"spoofed-2"}`
	appendReplay, err := manager.Execute(ctx, in, ref, appendCall, "turn-idem-1:2:append-1")
	require.NoError(t, err)
	require.Equal(t, appendFirst, appendReplay)

	contents, err := os.ReadFile(filepath.Join(dataDir, "workspace", "work.txt"))
	require.NoError(t, err)
	require.Equal(t, "start\nchunk\n", string(contents))
	require.NoError(t, manager.WriteWorkspaceFile(ctx, ref, ".guild/tool-outputs/out.txt", "full output", "idem-offload-1"))
	require.NoError(t, manager.WriteWorkspaceFile(ctx, ref, ".guild/tool-outputs/out.txt", "full output", "idem-offload-1"))
	offloaded, err := os.ReadFile(filepath.Join(dataDir, "workspace", ".guild", "tool-outputs", "out.txt"))
	require.NoError(t, err)
	require.Equal(t, "full output", string(offloaded))

	// Distinct key appends normally.
	_, err = manager.Execute(ctx, in, ref, agentloop.ToolCall{
		Name:      "write",
		Arguments: `{"path":"work.txt","content":"next\n","append":true}`,
	}, "turn-idem-1:3:append-2")
	require.NoError(t, err)
	contents, err = os.ReadFile(filepath.Join(dataDir, "workspace", "work.txt"))
	require.NoError(t, err)
	require.Equal(t, "start\nchunk\nnext\n", string(contents))

	// Replay edit using same key -> succeeds with identical result instead of FailedPrecondition.
	editCall := agentloop.ToolCall{
		Name:      "edit",
		Arguments: `{"path":"work.txt","old_text":"chunk","new_text":"CHUNK"}`,
	}
	editFirst, err := manager.Execute(ctx, in, ref, editCall, "turn-idem-1:4:edit-1")
	require.NoError(t, err)
	editReplay, err := manager.Execute(ctx, in, ref, editCall, "turn-idem-1:4:edit-1")
	require.NoError(t, err)
	require.Equal(t, editFirst, editReplay)

	contents, err = os.ReadFile(filepath.Join(dataDir, "workspace", "work.txt"))
	require.NoError(t, err)
	require.Equal(t, "start\nCHUNK\nnext\n", string(contents))

	// Distinct edit key executes normally.
	_, err = manager.Execute(ctx, in, ref, agentloop.ToolCall{
		Name:      "edit",
		Arguments: `{"path":"work.txt","old_text":"next","new_text":"NEXT"}`,
	}, "turn-idem-1:5:edit-2")
	require.NoError(t, err)
	contents, err = os.ReadFile(filepath.Join(dataDir, "workspace", "work.txt"))
	require.NoError(t, err)
	require.Equal(t, "start\nCHUNK\nNEXT\n", string(contents))
}

type spyTraceTelemetry struct {
	mu     sync.Mutex
	turns  []PostTurnInput
	models []ModelStepTrace
	tools  []ToolCallTrace
}

func (s *spyTraceTelemetry) TurnEnded(_ context.Context, in SubmitRequest, res TurnResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.turns = append(s.turns, PostTurnInput{Turn: in, Result: res})
}

func (s *spyTraceTelemetry) Traceparent(rootTraceID, spanID string) string {
	return telemetry.Traceparent(rootTraceID, spanID)
}

func (s *spyTraceTelemetry) ModelStepEnded(_ context.Context, trace ModelStepTrace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.models = append(s.models, trace)
}

func (s *spyTraceTelemetry) ToolCallEnded(_ context.Context, trace ToolCallTrace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tools = append(s.tools, trace)
}

func TestUnifiedTracingPropagationAndSubagentTree(t *testing.T) {
	store := &hardeningStore{testStore: *newTestStore()}
	store.settingsFn = func(in SubmitRequest) TurnSettings {
		return TurnSettings{
			Model:              "example-model",
			Protocol:           agentloop.OpenAIChat,
			ContextLimit:       4096,
			ProfileID:          "prof-trace",
			ProfileSlug:        "general",
			PricePerMTokInUSD:  2.0,
			PricePerMTokOutUSD: 6.0,
			Tools: append(slices.Clone(subagentTools),
				toolDefinition("app_call_function", "Call an App function", `{"type":"object"}`),
			),
		}
	}

	var hdrMu sync.Mutex
	llmTraceparents := map[string]string{}
	var mcpCallTraceparent string
	var compactTraceparent string

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		tp := r.Header.Get("Traceparent")
		switch {
		case strings.HasPrefix(r.URL.Path, "/mcp"):
			var rpc struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			_ = json.Unmarshal(body, &rpc)
			if len(rpc.ID) == 0 {
				rpc.ID = json.RawMessage("1")
			}
			w.Header().Set("Content-Type", "application/json")
			switch rpc.Method {
			case "initialize":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"%s","capabilities":{},"serverInfo":{"name":"fixture","version":"1"}}}`, rpc.ID, mcp.ProtocolVersion)
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
				return
			case "tools/list":
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"docs__read","description":"Read docs","inputSchema":{"type":"object","properties":{"id":{"type":"string"}}},"annotations":{"guildIntegration":"docs","guildTool":"read"}}]}}`, rpc.ID)
			case "tools/call":
				hdrMu.Lock()
				mcpCallTraceparent = tp
				hdrMu.Unlock()
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"doc body"}]}}`, rpc.ID)
			default:
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, rpc.ID)
			}
		case r.URL.Path == "/v1/chat/completions":
			bodyStr := string(body)
			w.Header().Set("Content-Type", "text/event-stream")
			switch {
			case strings.Contains(bodyStr, "Evaluate one proposed tool call"):
				hdrMu.Lock()
				llmTraceparents["judge"] = tp
				hdrMu.Unlock()
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", `{"model":"judge-model","choices":[{"delta":{"content":"{\"approve\":true,\"reason\":\"safe read\"}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens":10}}`)
			case strings.Contains(bodyStr, "You are now acting as a compaction engine"):
				hdrMu.Lock()
				compactTraceparent = tp
				hdrMu.Unlock()
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", `{"model":"example-model","choices":[{"delta":{"content":"Compacted trace summary"},"finish_reason":"stop"}],"usage":{"prompt_tokens":80,"completion_tokens":20}}`)
			case strings.Contains(bodyStr, `"content":"child"`):
				hdrMu.Lock()
				llmTraceparents["child"] = tp
				hdrMu.Unlock()
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", `{"model":"example-model","choices":[{"delta":{"content":"child done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":60,"completion_tokens":15}}`)
			case strings.Contains(bodyStr, "doc body") && strings.Contains(bodyStr, "child done") && strings.Contains(bodyStr, "executed:app_call_function"):
				hdrMu.Lock()
				llmTraceparents["root-step-2"] = tp
				hdrMu.Unlock()
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", `{"model":"example-model","choices":[{"delta":{"content":"all finished"},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":30}}`)
			default:
				hdrMu.Lock()
				llmTraceparents["root-step-1"] = tp
				hdrMu.Unlock()
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", `{"model":"example-model","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call-app","function":{"name":"app_call_function","arguments":"{\"fn\":\"ping\"}"}},{"index":1,"id":"call-mcp","function":{"name":"docs__read","arguments":"{\"id\":\"42\"}"}},{"index":2,"id":"call-sub","function":{"name":"spawn_subagent","arguments":"{\"prompt\":\"child\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":100,"completion_tokens":25}}`)
			}
		default:
			t.Errorf("unexpected gateway path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gateway.Close()

	spy := &spyTraceTelemetry{}
	env := restatetest.StartWithOptions(t, NewRestateServer(Deps{
		Store:      store,
		Subagents:  testChildren{},
		GuildTools: alwaysAskGuildTools{req: ToolApprovalRequirement{Required: true, AlwaysAsk: false}},
		LLM:        agentloop.NewLLMClient(gateway.URL),
		MCP:        agentloop.NewMCPBridge(gateway.URL, nil, 0),
		Telemetry:  spy,
	}, Config{MaxSteps: 4, StopGrace: 300 * time.Millisecond, InteractionTimeout: 5 * time.Second}).WithLogger(slog.NewTextHandler(io.Discard, nil), true),
		restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"),
		restatetest.WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0m"}),
		restatetest.DisableRestateLogs)

	client := NewIngressClient(fmt.Sprintf("http://127.0.0.1:%d", env.IngressPort()))
	client.client = env.Ingress()

	const rootTurnID = "trace-root-turn"
	const childTurnID = "trace-root-turn-call-sub"
	_, err := client.Submit(t.Context(), "trace-chat", SubmitRequest{
		MessageID: rootTurnID,
		OrgID:     "org-1",
		UserID:    "user-1",
		Text:      "Run traced turn",
	})
	require.NoError(t, err)

	var rootRes TurnResult
	require.Eventually(t, func() bool {
		out, err := ingress.WorkflowHandle[TurnResult](env.Ingress(), turnService, rootTurnID).Attach(t.Context())
		if err != nil {
			return false
		}
		rootRes = out
		return true
	}, 10*time.Second, 25*time.Millisecond)
	require.Equal(t, "completed", rootRes.Status)
	require.Equal(t, "all finished", rootRes.Text)
	require.Equal(t, 1, rootRes.ApprovalsOK)
	require.Equal(t, 0, rootRes.ApprovalsDenied)

	// The judge-approved call records its request and decision together in one
	// coalesced batch, so no pending approval card or blocked state is ever visible.
	store.testStore.mu.Lock()
	settledTogether := false
	for _, batch := range store.eventBatches {
		for idx := 0; idx+1 < len(batch.events); idx++ {
			if batch.events[idx].Type == "approval_request" && batch.events[idx+1].Type == "approval_decision" {
				settledTogether = true
			}
		}
	}
	store.testStore.mu.Unlock()
	require.True(t, settledTogether, "judge-approved approval request and decision must be persisted in one batch")

	// Wait for post-turn hooks on both child and root turns.
	require.Eventually(t, func() bool {
		spy.mu.Lock()
		defer spy.mu.Unlock()
		return len(spy.turns) >= 2
	}, 5*time.Second, 25*time.Millisecond)

	// Verify W3C Traceparent headers on LLM step 1, judge, MCP tool, child LLM, and LLM step 2.
	appToolSpanID := eventID(rootTurnID, 1, "call-app", "tool")
	judgeSpanID := eventID(rootTurnID, 1, "call-app", "judge")
	mcpToolSpanID := eventID(rootTurnID, 1, "call-mcp", "tool")
	subToolSpanID := eventID(rootTurnID, 1, "call-sub", "tool")
	hdrMu.Lock()
	require.Equal(t, telemetry.Traceparent(rootTurnID, eventID(rootTurnID, 1, "llm")), llmTraceparents["root-step-1"])
	require.Equal(t, telemetry.Traceparent(rootTurnID, judgeSpanID), llmTraceparents["judge"])
	require.Equal(t, telemetry.Traceparent(rootTurnID, mcpToolSpanID), mcpCallTraceparent)
	require.Equal(t, telemetry.Traceparent(rootTurnID, eventID(childTurnID, 1, "llm")), llmTraceparents["child"])
	require.Equal(t, telemetry.Traceparent(rootTurnID, eventID(rootTurnID, 2, "llm")), llmTraceparents["root-step-2"])
	hdrMu.Unlock()

	// Verify all recorded spans form ONE connected tree under rootTurnID.
	spy.mu.Lock()
	turnsByID := map[string]PostTurnInput{}
	for _, tr := range spy.turns {
		turnsByID[tr.Turn.MessageID] = tr
	}
	models := slices.Clone(spy.models)
	tools := slices.Clone(spy.tools)
	spy.mu.Unlock()

	rootPost, ok := turnsByID[rootTurnID]
	require.True(t, ok)
	require.Equal(t, "prof-trace", *rootPost.Turn.ProfileID)
	require.Equal(t, "general", rootPost.Turn.ProfileSlug)
	require.Equal(t, 1, rootPost.Result.ApprovalsOK)
	require.Empty(t, rootPost.Turn.ParentSpanID)

	childPost, ok := turnsByID[childTurnID]
	require.True(t, ok)
	require.Equal(t, rootTurnID, childPost.Turn.RootTraceID)
	require.Equal(t, subToolSpanID, childPost.Turn.ParentSpanID)

	spanParent := map[string]string{
		rootTurnID:  "",
		childTurnID: childPost.Turn.ParentSpanID,
	}
	for _, m := range models {
		require.Equal(t, rootTurnID, RootTraceID(m.Turn))
		require.Equal(t, "chat", m.Operation)
		spanParent[m.SpanID] = m.ParentSpanID
		if m.SpanID == eventID(rootTurnID, 1, "llm") {
			require.Greater(t, m.CostUSD, 0.0)
		}
		if m.SpanID == judgeSpanID {
			require.Equal(t, appToolSpanID, m.ParentSpanID)
		}
	}
	for _, tc := range tools {
		require.Equal(t, rootTurnID, RootTraceID(tc.Turn))
		require.Equal(t, rootTurnID, tc.ParentSpanID)
		spanParent[tc.SpanID] = tc.ParentSpanID
		if tc.Call.ID == "call-app" {
			require.Equal(t, "server", tc.Executor)
		}
		if tc.Call.ID == "call-mcp" {
			require.Equal(t, "mcp", tc.Executor)
		}
		if tc.Call.ID == "call-sub" {
			require.Equal(t, "subagent", tc.Executor)
		}
	}
	for id, parent := range spanParent {
		if id == rootTurnID {
			require.Empty(t, parent)
			continue
		}
		_, exists := spanParent[parent]
		require.True(t, exists, "span %s references missing parent %s", id, parent)
	}

	// Now verify manual compaction propagates Traceparent and emits chat + turn spans.
	const compactID = "compact-trace-1"
	cmd, err := ingress.Object[SubmitRequest, threads.TurnCommand](env.Ingress(), chatService, "trace-chat", "StartCompaction").Request(t.Context(), SubmitRequest{MessageID: compactID})
	require.NoError(t, err)
	require.Equal(t, compactID, cmd.ID)
	compRes := attachWorkflowEventually[threads.CompactionResult](t, env.Ingress(), compactService, compactID, 10*time.Second)
	require.True(t, compRes.Compacted)

	compactSpanID := eventID(compactID, "compact-llm")
	hdrMu.Lock()
	require.Equal(t, telemetry.Traceparent(compactID, compactSpanID), compactTraceparent)
	hdrMu.Unlock()

	spy.mu.Lock()
	hasCompactModel := slices.ContainsFunc(spy.models, func(m ModelStepTrace) bool {
		return m.SpanID == compactSpanID && m.ParentSpanID == compactID && m.Operation == "chat"
	})
	hasCompactTurn := slices.ContainsFunc(spy.turns, func(tr PostTurnInput) bool {
		return tr.Turn.MessageID == compactID && tr.Result.Text == "Compacted trace summary"
	})
	spy.mu.Unlock()
	require.True(t, hasCompactModel, "expected compaction chat span")
	require.True(t, hasCompactTurn, "expected compaction turn span")
}

func TestBuildRoutineGuidanceAndPromptAssembly(t *testing.T) {
	startedAt := time.Date(2026, 12, 17, 5, 0, 0, 0, time.UTC)

	guidance := buildRoutineGuidance(SubmitRequest{
		Kind:            "routine",
		RoutineName:     "Morning Digest",
		RoutineTimezone: "Asia/Dubai",
		RoutineDelivery: "thread",
	}, startedAt)
	prompt := agentloop.AssembleSystemPrompt("Base system prompt.", agentloop.PromptSections{
		RoutineGuidance: guidance,
	})
	require.Contains(t, prompt, "Base system prompt.")
	require.Contains(t, prompt, "## Routine execution")
	require.Contains(t, prompt, "Routine: Morning Digest")
	require.Contains(t, prompt, "Delivery mode: thread")
	require.Contains(t, prompt, "Thursday, 2026-12-17 09:00 +04 (Asia/Dubai)")
	require.Contains(t, prompt, "automatically delivered to the user's Guild thread")
	require.Contains(t, prompt, "NO_REPLY")

	fallback := buildRoutineGuidance(SubmitRequest{
		Kind:            "routine",
		RoutineName:     "Alert Watch",
		RoutineTimezone: "Invalid/Zone",
		RoutineDelivery: "new_chat",
	}, startedAt)
	require.Contains(t, fallback, "Delivery mode: new_chat")
	require.Contains(t, fallback, "Thursday, 2026-12-17 05:00 UTC")
	require.NotContains(t, fallback, "Invalid/Zone")
}

func TestApplyHistoryGuidanceRespectsPolicy(t *testing.T) {
	// Enabled by default when history tools are permitted.
	var enabled agentloop.PromptSections
	applyHistoryGuidance(&enabled, agentloop.ToolPolicy{})
	require.Equal(t, agentloop.DefaultHistoryGuidance, enabled.HistoryGuidance)

	// Omitted (and cleared) when DisableHistoryTools is set directly or inherited.
	disabled := agentloop.PromptSections{HistoryGuidance: "stale"}
	applyHistoryGuidance(&disabled, agentloop.ToolPolicy{DisableHistoryTools: true})
	require.Empty(t, disabled.HistoryGuidance)

	inheritedDisabled := agentloop.PromptSections{}
	applyHistoryGuidance(&inheritedDisabled, agentloop.ToolPolicy{
		Inherited: []agentloop.ToolPolicy{{DisableHistoryTools: true}},
	})
	require.Empty(t, inheritedDisabled.HistoryGuidance)

	// Omitted when tool policy mode is none.
	var noneMode agentloop.PromptSections
	applyHistoryGuidance(&noneMode, agentloop.ToolPolicy{Mode: "none"})
	require.Empty(t, noneMode.HistoryGuidance)
}

func TestClearingContextBlocksOnEmptySource(t *testing.T) {
	messages := []agentloop.ModelMessage{
		agentloop.ContextModelMessage("project_instructions", "digest-old", "Old AGENTS.md"),
	}
	blocks := clearingContextBlocks(messages, map[string]bool{})
	require.Len(t, blocks, 1)
	require.Equal(t, "project_instructions", blocks[0].source)
	require.Contains(t, blocks[0].content, "No project_instructions context is available")
	// After the clearing block is in history, the same empty state is a no-op.
	messages = append(messages, agentloop.ContextModelMessage(blocks[0].source, agentloop.ContextDigest(blocks[0].content), blocks[0].content))
	require.Empty(t, clearingContextBlocks(messages, map[string]bool{}))
	// A later non-empty value is allowed to return.
	require.Empty(t, clearingContextBlocks(messages, map[string]bool{"project_instructions": true}))
}

func TestBuildTurnSystemPromptDefaultPersonaAndTrailingStyle(t *testing.T) {
	// Empty Profile system_prompt falls back to DefaultSystemPrompt and places
	// DefaultCommunicationGuidance at the end after technical capability sections.
	settings := TurnSettings{
		Sections: agentloop.PromptSections{
			SpacesCatalog:  "## Spaces & Project Workspace\n- **Handbook**",
			OpenUIGuidance: "Default to concise Markdown.",
		},
	}
	defaultPrompt := buildTurnSystemPrompt(settings, true, nil)
	require.True(t, strings.HasPrefix(defaultPrompt, agentloop.DefaultSystemPrompt))
	require.True(t, strings.HasSuffix(defaultPrompt, agentloop.DefaultCommunicationGuidance))
	require.Contains(t, defaultPrompt, "A private workspace at `/data/workspace` is available")
	require.NotContains(t, defaultPrompt, "## Spaces & Project Workspace", "dynamic Spaces catalog belongs in context messages")
	require.Contains(t, dynamicContextBlocks(TurnInput{}, settings, agentloop.ToolCatalog{}, time.Time{})[0].content, "## Spaces & Project Workspace")

	disabled := settings
	disabled.Policy.DisableSpaceTools = true
	for _, block := range dynamicContextBlocks(TurnInput{}, disabled, agentloop.ToolCatalog{}, time.Time{}) {
		require.NotEqual(t, "spaces", block.source)
	}

	// Custom Profile system_prompt is preserved without injecting DefaultSystemPrompt.
	customPrompt := buildTurnSystemPrompt(TurnSettings{
		SystemPrompt: "You are a finance analyst.",
		Sections: agentloop.PromptSections{
			SpacesCatalog: "## Spaces & Project Workspace",
		},
	}, false, nil)
	require.True(t, strings.HasPrefix(customPrompt, "You are a finance analyst."))
	require.NotContains(t, customPrompt, agentloop.DefaultSystemPrompt)
	require.True(t, strings.HasSuffix(customPrompt, agentloop.DefaultCommunicationGuidance))
}

type spyPushNotifier struct {
	mu    sync.Mutex
	calls []PostTurnInput
}

func (s *spyPushNotifier) OnTurnEnded(_ context.Context, in SubmitRequest, res TurnResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, PostTurnInput{Turn: in, Result: res})
}

type routinePreambleStore struct {
	deliveryChat string
	prompt       string
	mu           sync.Mutex
	outcomes     map[string]TurnResult
}

func (s *routinePreambleStore) UpdateSchedule(context.Context, string, time.Time, bool) error {
	return nil
}

func (s *routinePreambleStore) BeginRoutine(_ context.Context, in RoutineInput, id string) (SubmitRequest, error) {
	return SubmitRequest{
		ChatID:          "run-" + in.OccurrenceID,
		DeliveryChatID:  s.deliveryChat,
		MessageID:       id,
		Kind:            "routine",
		RoutineID:       in.RoutineID,
		RoutineName:     "Alert Watch",
		RoutineTimezone: "Asia/Dubai",
		RoutineDelivery: "thread",
		Text:            s.prompt,
		Unattended:      true,
		Ephemeral:       true,
	}, nil
}

func (s *routinePreambleStore) FinishRoutine(_ context.Context, in RoutineInput, out TurnResult) (string, error) {
	s.mu.Lock()
	s.outcomes[in.OccurrenceID] = out
	s.mu.Unlock()
	if out.Status == "completed" && isSilentRoutineReply(out.Text) {
		return "", nil
	}
	return s.deliveryChat, nil
}

func (s *routinePreambleStore) ActiveRoutines(context.Context) ([]routines.Routine, error) {
	return nil, nil
}

func TestRoutineRunWorkflowPreambleAndSilentPushGate(t *testing.T) {
	store := newTestStore()
	push := &spyPushNotifier{}
	const rawPrompt = "Check service health and stay silent if everything is healthy."
	routineStore := &routinePreambleStore{
		deliveryChat: "delivery-chat-1",
		prompt:       rawPrompt,
		outcomes:     map[string]TurnResult{},
	}

	var reqMu sync.Mutex
	var capturedSystem []string
	var capturedUser []string
	var replyText atomic.Value
	replyText.Store("NO_REPLY")

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(body, &req)
		reqMu.Lock()
		for _, m := range req.Messages {
			switch m.Role {
			case "system":
				capturedSystem = append(capturedSystem, m.Content)
			case "user":
				capturedUser = append(capturedUser, m.Content)
			}
		}
		reqMu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		delta, _ := json.Marshal(replyText.Load().(string))
		fmt.Fprintf(w, "data: {\"model\":\"example-model\",\"choices\":[{\"delta\":{\"content\":%s},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", delta)
	}))
	defer gateway.Close()

	env := restatetest.StartWithOptions(t, NewRestateServer(Deps{
		Store:    store,
		Routines: routineStore,
		LLM:      agentloop.NewLLMClient(gateway.URL),
		Push:     push,
	}, Config{MaxSteps: 4, RoutineTimeout: 10 * time.Second}).WithLogger(slog.NewTextHandler(io.Discard, nil), true),
		restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"),
		restatetest.WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0m"}),
		restatetest.DisableRestateLogs)

	// 1. Silent NO_REPLY run: preamble is injected, user prompt is unmutated, and Push.OnTurnEnded is skipped.
	silentRes, err := ingress.Workflow[RoutineInput, TurnResult](env.Ingress(), routineService, "occ-silent-1", "Run").Request(t.Context(), RoutineInput{
		RoutineID:    "routine-watch-1",
		OccurrenceID: "occ-silent-1",
		Scheduled:    true,
		ScheduledFor: time.Now().UTC(),
	})
	require.NoError(t, err)
	require.Equal(t, "completed", silentRes.Status)
	require.Equal(t, "NO_REPLY", silentRes.Text)

	reqMu.Lock()
	require.Len(t, capturedSystem, 1)
	require.Contains(t, capturedUser, rawPrompt)
	joinedUser := strings.Join(capturedUser, "\n")
	require.Contains(t, joinedUser, "## Routine execution")
	require.Contains(t, joinedUser, "Routine: Alert Watch")
	require.Contains(t, joinedUser, "(Asia/Dubai)")
	require.Contains(t, joinedUser, "NO_REPLY")
	reqMu.Unlock()

	push.mu.Lock()
	require.Empty(t, push.calls, "silent NO_REPLY routine run must not trigger Push.OnTurnEnded")
	push.mu.Unlock()

	// 2. Non-silent run delivers to delivery-chat-1 and invokes Push.OnTurnEnded with ChatID = deliveredChat.
	replyText.Store("Service latency is elevated")
	alertRes, err := ingress.Workflow[RoutineInput, TurnResult](env.Ingress(), routineService, "occ-alert-2", "Run").Request(t.Context(), RoutineInput{
		RoutineID:    "routine-watch-1",
		OccurrenceID: "occ-alert-2",
		Scheduled:    true,
		ScheduledFor: time.Now().UTC().Add(time.Minute),
	})
	require.NoError(t, err)
	require.Equal(t, "completed", alertRes.Status)
	require.Equal(t, "Service latency is elevated", alertRes.Text)

	push.mu.Lock()
	require.Len(t, push.calls, 1)
	require.Equal(t, "delivery-chat-1", push.calls[0].Turn.ChatID)
	require.Equal(t, "Service latency is elevated", push.calls[0].Result.Text)
	push.mu.Unlock()
}

// attachWorkflowEventually attaches to an asynchronously dispatched Restate workflow,
// retrying transient 404 / InvocationNotFoundError responses until the workflow record
// becomes visible on the ingress router.
func attachWorkflowEventually[T any](t *testing.T, client *ingress.Client, service, id string, timeout time.Duration) T {
	t.Helper()
	var res T
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		out, err := ingress.WorkflowHandle[T](client, service, id).Attach(ctx)
		if err != nil {
			var notFound *ingress.InvocationNotFoundError
			var ierr ingress.Error
			if errors.As(err, &notFound) || (errors.As(err, &ierr) && ierr.Code() == 404) {
				return false
			}
			require.NoError(t, err)
		}
		res = out
		return true
	}, timeout, 25*time.Millisecond)
	return res
}

func TestSandboxResultFormatting(t *testing.T) {
	readReq := &sandboxpb.ReadFileRequest{Path: "notes/a.txt", StartLine: 2}
	readRes, err := sandboxResult(readReq, &sandboxpb.ReadFileResponse{Content: "b\nc\n", TotalLines: 4}, nil)
	if err != nil || readRes.IsError {
		t.Fatalf("read format: %+v %v", readRes, err)
	}
	for _, want := range []string{"notes/a.txt", "2: b", "3: c", "Showing lines 2-3 of 4", `start_line=4`} {
		if !strings.Contains(readRes.Content, want) {
			t.Fatalf("read output missing %q: %s", want, readRes.Content)
		}
	}
	execRes, err := sandboxResult(&sandboxpb.ExecRequest{}, &sandboxpb.ExecResponse{Stdout: "ok\n", Stderr: "warn", ExitCode: 2}, nil)
	if err != nil || !execRes.IsError {
		t.Fatalf("exec format status: %+v %v", execRes, err)
	}
	for _, want := range []string{"ok", "[stderr]\nwarn", "[exit code: 2]"} {
		if !strings.Contains(execRes.Content, want) {
			t.Fatalf("exec output missing %q: %s", want, execRes.Content)
		}
	}
}

func TestBuildTurnSystemPromptInjectsRuntimeInstanceHandle(t *testing.T) {
	in := TurnInput{
		SubmitRequest: SubmitRequest{
			Kind:       "headless_run",
			Unattended: true,
			Metadata: map[string]string{
				"source":              "task_swarm_lead",
				"swarm_instance_slug": "research-swarm-1",
			},
		},
	}
	settings := TurnSettings{
		SystemPrompt: "Coordinate research workers.",
		ChatTitle:    "research-swarm-1",
	}
	got := buildTurnSystemPromptForTurn(in, settings, false, nil)
	require.Contains(t, got, `You are running as instance "research-swarm-1".`)

	// Fallback to swarm_handle metadata when ChatTitle is empty.
	inWorker := TurnInput{
		SubmitRequest: SubmitRequest{
			Kind: "headless_run",
			Metadata: map[string]string{
				"source":       "swarm_worker",
				"swarm_handle": "factory-verifier-2",
			},
		},
	}
	gotWorker := buildTurnSystemPromptForTurn(inWorker, TurnSettings{SystemPrompt: "Verify changes."}, false, nil)
	require.Contains(t, gotWorker, `You are running as instance "factory-verifier-2".`)
}
