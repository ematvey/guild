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

	restatetest "github.com/restatedev/sdk-go/testing"
	"github.com/stretchr/testify/require"

	"guild.dev/server/pkg/agentloop"
)

func TestTurnSettingsEffectiveCaps(t *testing.T) {
	// Defaults when both TurnSettings and Config are unset.
	s := TurnSettings{}
	require.Equal(t, DefaultTurnMaxSteps, s.EffectiveMaxSteps(0))
	require.InDelta(t, DefaultTurnMaxCostUSD, s.EffectiveMaxCostUSD(), 1e-9)

	// Config.MaxSteps applies when TurnSettings.MaxSteps is unset.
	require.Equal(t, 12, s.EffectiveMaxSteps(12))

	// TurnSettings.MaxSteps takes precedence over Config.MaxSteps.
	s.MaxSteps = 7
	require.Equal(t, 7, s.EffectiveMaxSteps(12))

	// Explicit positive MaxCostUSD overrides default.
	s.MaxCostUSD = 1.25
	require.InDelta(t, 1.25, s.EffectiveMaxCostUSD(), 1e-9)

	// Negative MaxCostUSD disables the cost cap.
	s.MaxCostUSD = -1
	require.Zero(t, s.EffectiveMaxCostUSD())
}

func TestExtractStepToolResults(t *testing.T) {
	calls := []agentloop.ToolCall{
		{ID: "call-1", Name: "read", Arguments: `{"path":"a.go"}`},
		{ID: "call-2", Name: "exec", Arguments: `{"cmd":"test"}`},
	}
	msgs := []agentloop.ModelMessage{
		{Role: "user", Text: "run"},
		{Role: "assistant", ToolCalls: calls},
		{Role: "tool", ToolCallID: "call-2", Name: "exec", Text: "failed", IsError: true},
		{Role: "tool", ToolCallID: "call-1", Name: "read", Text: "ok", IsError: false},
	}
	got := extractStepToolResults(msgs, calls)
	require.Len(t, got, 2)
	require.Equal(t, agentloop.ToolResult{Content: "ok", IsError: false}, got[0])
	require.Equal(t, agentloop.ToolResult{Content: "failed", IsError: true}, got[1])
}

type circuitBreakerStore struct {
	*testStore
	settingsByTurn map[string]TurnSettings
}

func (s *circuitBreakerStore) Settings(_ context.Context, in SubmitRequest) (TurnSettings, error) {
	if cfg, ok := s.settingsByTurn[in.MessageID]; ok {
		return cfg, nil
	}
	return TurnSettings{
		Model:        "example-model",
		ContextLimit: 4096,
		Protocol:     agentloop.OpenAIChat,
	}, nil
}

type circuitBreakerTools struct {
	okCalls atomic.Int32
}

func (t *circuitBreakerTools) ToolDefinitions(context.Context, SubmitRequest) ([]agentloop.ToolDef, error) {
	return []agentloop.ToolDef{
		toolDefinition("cb_ok", "Always succeeds", `{"type":"object"}`),
		toolDefinition("cb_fail", "Always fails", `{"type":"object"}`),
		toolDefinition("cb_read", "Reads static content", `{"type":"object"}`),
		toolDefinition("cb_check", "Checks static state", `{"type":"object"}`),
	}, nil
}

func (t *circuitBreakerTools) Execute(_ context.Context, _ SubmitRequest, call agentloop.ToolCall) (agentloop.ToolResult, error) {
	switch call.Name {
	case "cb_ok":
		t.okCalls.Add(1)
		return agentloop.ToolResult{Content: "ok"}, nil
	case "cb_fail":
		return agentloop.ToolResult{Content: "Error: file not found", IsError: true}, nil
	case "cb_read":
		return agentloop.ToolResult{Content: "unchanged content"}, nil
	case "cb_check":
		return agentloop.ToolResult{Content: "Error: check failed", IsError: true}, nil
	default:
		return agentloop.ToolResult{Content: "unknown tool", IsError: true}, nil
	}
}

func TestTurnCircuitBreakers(t *testing.T) {
	store := &circuitBreakerStore{
		testStore: newTestStore(),
		settingsByTurn: map[string]TurnSettings{
			"cb-max-steps": {
				Model:        "example-model",
				ContextLimit: 4096,
				Protocol:     agentloop.OpenAIChat,
				MaxSteps:     3,
			},
			"cb-budget": {
				Model:              "example-model",
				ContextLimit:       4096,
				Protocol:           agentloop.OpenAIChat,
				MaxSteps:           10,
				MaxCostUSD:         0.05,
				PricePerMTokInUSD:  100.0,
				PricePerMTokOutUSD: 200.0,
			},
			"cb-stuck-fail": {
				Model:        "example-model",
				ContextLimit: 4096,
				Protocol:     agentloop.OpenAIChat,
				MaxSteps:     10,
			},
			"cb-stuck-osc": {
				Model:        "example-model",
				ContextLimit: 4096,
				Protocol:     agentloop.OpenAIChat,
				MaxSteps:     10,
			},
		},
	}

	var mu sync.Mutex
	seen := map[string]int{}
	tools := &circuitBreakerTools{}

	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Guild-Run-ID")
		mu.Lock()
		seen[id]++
		attempt := seen[id]
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		send := func(v any) {
			raw, _ := json.Marshal(v)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		}
		tool := func(callID, name, args string) {
			send(map[string]any{
				"choices": []any{map[string]any{
					"index": 0,
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index": 0,
							"id":    callID,
							"type":  "function",
							"function": map[string]string{
								"name":      name,
								"arguments": args,
							},
						}},
					},
				}},
			})
		}

		switch id {
		case "cb-max-steps":
			tool(fmt.Sprintf("ok-%d", attempt), "cb_ok", fmt.Sprintf(`{"step":%d}`, attempt))
		case "cb-budget":
			// 200 in * $100/M = $0.02; 100 out * $200/M = $0.02 => $0.04 per step.
			// Step 1: $0.04 <= $0.05 (continues). Step 2: $0.08 > $0.05 (trips budget_exceeded).
			send(map[string]any{
				"choices": []any{},
				"usage":   map[string]int{"prompt_tokens": 200, "completion_tokens": 100, "total_tokens": 300},
			})
			tool(fmt.Sprintf("budget-%d", attempt), "cb_ok", fmt.Sprintf(`{"step":%d}`, attempt))
		case "cb-stuck-fail":
			tool(fmt.Sprintf("fail-%d", attempt), "cb_fail", `{"path":"missing.txt"}`)
		case "cb-stuck-osc":
			if attempt%2 == 1 {
				tool(fmt.Sprintf("read-%d", attempt), "cb_read", `{"file":"app.go"}`)
			} else {
				tool(fmt.Sprintf("check-%d", attempt), "cb_check", `{"file":"app.go"}`)
			}
		default:
			send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "done"}}}})
		}
		send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}})
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(gateway.Close)

	env := restatetest.StartWithOptions(t,
		NewRestateServer(Deps{
			Store:      store,
			LLM:        agentloop.NewLLMClient(gateway.URL),
			GuildTools: tools,
		}, Config{InteractionTimeout: 5 * time.Second}).WithLogger(slog.NewTextHandler(io.Discard, nil), true),
		restatetest.WithRestateImage("docker.restate.dev/restatedev/restate:1.8.1"),
		restatetest.WithRestateEnv(map[string]string{"RESTATE_WORKER__INVOKER__INACTIVITY_TIMEOUT": "0m"}),
		restatetest.DisableRestateLogs,
	)
	client := &IngressClient{client: env.Ingress()}

	runTurn := func(t *testing.T, chat, id string) TurnResult {
		t.Helper()
		_, err := client.Submit(t.Context(), chat, SubmitRequest{MessageID: id, Text: "run"})
		require.NoError(t, err)
		return attachWorkflowEventually[TurnResult](t, env.Ingress(), turnService, id, 15*time.Second)
	}

	t.Run("max_steps_exceeded terminates cleanly", func(t *testing.T) {
		res := runTurn(t, "cb-chat-steps", "cb-max-steps")
		require.Equal(t, "failed", res.Status)
		require.Contains(t, res.Error, "max_steps_exceeded")
		require.Contains(t, res.Error, "model step limit")
		require.Contains(t, res.Text, "Stopped early (max_steps_exceeded)")

		mu.Lock()
		require.Equal(t, 3, seen["cb-max-steps"])
		mu.Unlock()

		state, err := client.State(t.Context(), "cb-chat-steps")
		require.NoError(t, err)
		require.Empty(t, state.ActiveTurnID)
		require.True(t, slices.ContainsFunc(state.Messages, func(m agentloop.ModelMessage) bool {
			return m.Role == "assistant" && strings.Contains(m.Text, "max_steps_exceeded")
		}))
	})

	t.Run("budget_exceeded terminates before executing over-budget tools", func(t *testing.T) {
		beforeOK := tools.okCalls.Load()
		res := runTurn(t, "cb-chat-budget", "cb-budget")
		require.Equal(t, "failed", res.Status)
		require.Contains(t, res.Error, "budget_exceeded")
		require.Contains(t, res.Text, "Stopped early (budget_exceeded)")

		mu.Lock()
		require.Equal(t, 2, seen["cb-budget"])
		mu.Unlock()
		// Step 1's tool ran; step 2's tool was skipped because cost exceeded MaxCostUSD.
		require.Equal(t, int32(1), tools.okCalls.Load()-beforeOK)

		state, err := client.State(t.Context(), "cb-chat-budget")
		require.NoError(t, err)
		require.Empty(t, state.ActiveTurnID)
		require.True(t, slices.ContainsFunc(state.Messages, func(m agentloop.ModelMessage) bool {
			return m.Role == "tool" && m.IsError && strings.Contains(m.Text, "cost budget was exceeded")
		}))
		require.True(t, slices.ContainsFunc(state.Messages, func(m agentloop.ModelMessage) bool {
			return m.Role == "assistant" && strings.Contains(m.Text, "budget_exceeded")
		}))
	})

	t.Run("stuck_loop terminates on repeated identical failing call", func(t *testing.T) {
		res := runTurn(t, "cb-chat-stuck-fail", "cb-stuck-fail")
		require.Equal(t, "failed", res.Status)
		require.Contains(t, res.Error, "stuck_loop")
		require.Contains(t, res.Error, "cb_fail")
		require.Contains(t, res.Text, "Stopped early (stuck_loop)")

		mu.Lock()
		require.Equal(t, 3, seen["cb-stuck-fail"])
		mu.Unlock()

		state, err := client.State(t.Context(), "cb-chat-stuck-fail")
		require.NoError(t, err)
		require.Empty(t, state.ActiveTurnID)
	})

	t.Run("stuck_loop terminates on alternating oscillation loop", func(t *testing.T) {
		res := runTurn(t, "cb-chat-stuck-osc", "cb-stuck-osc")
		require.Equal(t, "failed", res.Status)
		require.Contains(t, res.Error, "stuck_loop")
		require.Contains(t, res.Error, "oscillation")
		require.Contains(t, res.Text, "Stopped early (stuck_loop)")

		mu.Lock()
		require.Equal(t, 4, seen["cb-stuck-osc"])
		mu.Unlock()

		state, err := client.State(t.Context(), "cb-chat-stuck-osc")
		require.NoError(t, err)
		require.Empty(t, state.ActiveTurnID)
	})
}
