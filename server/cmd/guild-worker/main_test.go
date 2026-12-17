package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/telemetry"
)

type capturedOTLP struct {
	ResourceSpans []struct {
		ScopeSpans []struct {
			Scope struct {
				Name string `json:"name"`
			} `json:"scope"`
			Spans []struct {
				TraceID      string `json:"traceId"`
				SpanID       string `json:"spanId"`
				ParentSpanID string `json:"parentSpanId"`
				Name         string `json:"name"`
				Kind         int    `json:"kind"`
				Attributes   []struct {
					Key   string `json:"key"`
					Value struct {
						StringValue *string  `json:"stringValue"`
						IntValue    *string  `json:"intValue"`
						DoubleValue *float64 `json:"doubleValue"`
					} `json:"value"`
				} `json:"attributes"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

func TestTurnTelemetryUnifiedTraceTree(t *testing.T) {
	var mu sync.Mutex
	var exports []capturedOTLP
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload capturedOTLP
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		exports = append(exports, payload)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	emitter := telemetry.NewEmitter(srv.URL, true, true, nil)
	tt := &turnTelemetry{emitter: emitter}

	profileID := "prof-1"
	rootTurn := restateexec.SubmitRequest{
		MessageID:   "turn-root",
		OrgID:       "org-1",
		UserID:      "user-1",
		ChatID:      "chat-1",
		Text:        "Delegate a check",
		ProfileID:   &profileID,
		ProfileSlug: "general",
		Principal:   &runtime.PrincipalInfo{Email: "alice@example.com"},
	}
	now := time.Now().UTC()

	// Root LLM step.
	tt.ModelStepEnded(context.Background(), restateexec.ModelStepTrace{
		Turn:          rootTurn,
		SpanID:        "llm-root-1",
		ParentSpanID:  rootTurn.MessageID,
		Operation:     "chat",
		Model:         "example-model",
		ResponseModel: "example-model-v2",
		SystemPrompt:  "System prompt",
		RequestMessages: []agentloop.ModelMessage{
			{Role: "system", Text: "System prompt"},
			{Role: "user", Text: "Delegate a check"},
		},
		Tools: []agentloop.ToolDef{{Name: "spawn_subagent", Description: "Delegate"}},
		ToolCalls: []agentloop.ToolCall{{
			ID: "call-sub", Name: "spawn_subagent", Arguments: `{"prompt":"check"}`,
		}},
		Usage: agentloop.Usage{
			InputTokens:      100,
			OutputTokens:     25,
			CachedTokens:     20,
			CacheWriteTokens: 5,
			Model:            "example-model-v2",
		},
		CostUSD:    0.00125,
		StartedAt:  now.Add(-2 * time.Second),
		FinishedAt: now.Add(-1500 * time.Millisecond),
	})

	// Tool execution span for spawn_subagent.
	tt.ToolCallEnded(context.Background(), restateexec.ToolCallTrace{
		Turn:         rootTurn,
		SpanID:       "tool-sub-1",
		ParentSpanID: rootTurn.MessageID,
		Call:         agentloop.ToolCall{ID: "call-sub", Name: "spawn_subagent", Arguments: `{"prompt":"check"}`},
		Executor:     "subagent",
		Output:       agentloop.ToolResult{Content: "child verified"},
		StartedAt:    now.Add(-1500 * time.Millisecond),
		FinishedAt:   now.Add(-500 * time.Millisecond),
	})

	// Child subagent turn nested under tool-sub-1, sharing root trace ID.
	childTurn := restateexec.SubmitRequest{
		MessageID:    "turn-child",
		RootTraceID:  rootTurn.MessageID,
		ParentSpanID: "tool-sub-1",
		OrgID:        "org-1",
		UserID:       "user-1",
		ChatID:       "chat-child",
		SubagentID:   "sub-1",
		Text:         "check",
		ProfileID:    &profileID,
		ProfileSlug:  "specialist",
		Principal:    &runtime.PrincipalInfo{Email: "alice@example.com"},
	}
	tt.TurnEnded(context.Background(), childTurn, restateexec.TurnResult{
		TurnID:    childTurn.MessageID,
		Status:    "completed",
		Text:      "child verified",
		StartedAt: now.Add(-1400 * time.Millisecond),
	})

	// Root turn ended.
	tt.TurnEnded(context.Background(), rootTurn, restateexec.TurnResult{
		TurnID:          rootTurn.MessageID,
		Status:          "completed",
		Text:            "All checked",
		ApprovalsOK:     1,
		ApprovalsDenied: 0,
		StartedAt:       now.Add(-2 * time.Second),
	})

	emitter.Drain(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(exports) != 4 {
		t.Fatalf("expected 4 exported spans, got %d", len(exports))
	}

	type spanInfo struct {
		traceID, spanID, parentSpanID, name string
		attrs                               map[string]string
		costs                               map[string]float64
	}
	bySpan := make(map[string]spanInfo, 4)
	for _, ex := range exports {
		sp := ex.ResourceSpans[0].ScopeSpans[0].Spans[0]
		info := spanInfo{
			traceID: sp.TraceID, spanID: sp.SpanID, parentSpanID: sp.ParentSpanID, name: sp.Name,
			attrs: map[string]string{}, costs: map[string]float64{},
		}
		for _, kv := range sp.Attributes {
			if kv.Value.StringValue != nil {
				info.attrs[kv.Key] = *kv.Value.StringValue
			}
			if kv.Value.IntValue != nil {
				info.attrs[kv.Key] = *kv.Value.IntValue
			}
			if kv.Value.DoubleValue != nil {
				info.costs[kv.Key] = *kv.Value.DoubleValue
			}
		}
		bySpan[sp.SpanID] = info
	}

	// Verify traceparent matches root trace and llm span IDs.
	rootTP := tt.Traceparent(rootTurn.MessageID, "llm-root-1")
	parts := strings.Split(rootTP, "-")
	if len(parts) != 4 {
		t.Fatalf("unexpected traceparent: %q", rootTP)
	}
	wantTraceID, wantLLMSpanID := parts[1], parts[2]
	if _, ok := bySpan[wantLLMSpanID]; !ok {
		t.Fatalf("LLM span %s not found in exported spans", wantLLMSpanID)
	}

	// Verify all 4 spans share the exact same traceId and form a single rooted tree.
	roots := 0
	for _, sp := range bySpan {
		if sp.traceID != wantTraceID {
			t.Fatalf("span %q has traceId=%s want=%s", sp.name, sp.traceID, wantTraceID)
		}
		if sp.parentSpanID == "" {
			roots++
			if sp.attrs["guild.root_run.execution_role"] != "root" || sp.attrs["guild.root_run.trigger"] != "message" || sp.attrs["guild.approvals.approved"] != "1" {
				t.Fatalf("unexpected root attrs: %+v", sp.attrs)
			}
			continue
		}
		if _, ok := bySpan[sp.parentSpanID]; !ok {
			t.Fatalf("span %q has orphan parentSpanId=%s", sp.name, sp.parentSpanID)
		}
	}
	if roots != 1 {
		t.Fatalf("expected exactly 1 root span, got %d", roots)
	}

	llm := bySpan[wantLLMSpanID]
	if llm.costs["guild.model.cost_usd"] != 0.00125 || llm.attrs["langfuse.observation.input"] == "" || llm.attrs["langfuse.observation.output"] == "" {
		t.Fatalf("unexpected chat span attrs/costs: %+v %+v", llm.attrs, llm.costs)
	}
}
