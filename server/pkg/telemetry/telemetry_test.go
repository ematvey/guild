package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestEmitterExportsOTLPJSON(t *testing.T) {
	var mu sync.Mutex
	var received []otlpExportRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req otlpExportRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, req)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	emitter := NewEmitter(srv.URL, false, false, nil)
	now := time.Now().UTC()
	emitter.RecordSpan(SpanInput{
		TraceID:    "run-1",
		OrgID:      "org-1",
		UserID:     "user-1",
		UserEmail:  "alice@example.com",
		Input:      "secret prompt",
		Output:     "secret answer",
		StartedAt:  now.Add(-time.Second),
		FinishedAt: now,
	})
	emitter.Drain(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("expected 1 OTLP export, got %d", len(received))
	}
	scope := received[0].ResourceSpans[0].ScopeSpans[0]
	if scope.Scope.Name != "guild.genai" {
		t.Fatalf("unexpected scope: %q", scope.Scope.Name)
	}
	for _, kv := range scope.Spans[0].Attributes {
		if kv.Key == "gen_ai.input.messages" || kv.Key == "gen_ai.output.messages" || kv.Key == "user.email" {
			t.Fatalf("expected %s to be redacted/omitted", kv.Key)
		}
	}
}

func TestFaroHandler(t *testing.T) {
	var gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer upstream.Close()

	h := FaroHandler(upstream.URL, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/faro/collect", strings.NewReader(`{"events":[]}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusAccepted || gotBody != `{"events":[]}` {
		t.Fatalf("unexpected faro forward: status=%d body=%q", rec.Code, gotBody)
	}

	// Disabled URL accepts and drops with 202.
	hDisabled := FaroHandler("", nil)
	rec2 := httptest.NewRecorder()
	hDisabled.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/faro/collect", bytes.NewReader([]byte(`{}`))))
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("expected 202 when disabled, got %d", rec2.Code)
	}
}

func TestEmitterExportsGenAIOperationsAndTraceTree(t *testing.T) {
	var mu sync.Mutex
	var received []otlpExportRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req otlpExportRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, req)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	emitter := NewEmitter(srv.URL, true, true, nil)
	now := time.Now().UTC()

	// Verify deterministic W3C traceparent format.
	tp := Traceparent("root-turn", "llm-span-1")
	wantTP := "00-" + otlpID("root-turn", 32) + "-" + otlpID("llm-span-1", 16) + "-01"
	if tp != wantTP || emitter.RunTraceparent("root-turn", "llm-span-1") != wantTP {
		t.Fatalf("unexpected traceparent: pkg=%q method=%q want=%q", tp, emitter.RunTraceparent("root-turn", "llm-span-1"), wantTP)
	}

	// 1. invoke_agent root span (plain text input/output wrapped as GenAI JSON arrays).
	emitter.RecordSpan(SpanInput{
		TraceID:           "root-turn",
		SpanID:            "root-turn",
		RunID:             "root-turn",
		OperationName:     "invoke_agent",
		Name:              "invoke_agent",
		OrgID:             "org-1",
		UserID:            "user-1",
		UserEmail:         "alice@example.com",
		AgentID:           "profile-1",
		AgentName:         "general",
		SessionID:         "chat-1",
		ThreadID:          "chat-1",
		Trigger:           "message",
		RootExecutionRole: "root",
		RootTrigger:       "message",
		Status:            "completed",
		Input:             "Summarize status",
		Output:            "All green",
		ApprovalsOK:       2,
		ApprovalsDenied:   1,
		StartedAt:         now.Add(-2 * time.Second),
		FinishedAt:        now,
	})

	// 2. chat span with tokens, cost_usd, and Langfuse input/output.
	emitter.RecordSpan(SpanInput{
		TraceID:            "root-turn",
		SpanID:             "llm-span-1",
		ParentSpanID:       "root-turn",
		RunID:              "child-turn",
		OperationName:      "chat",
		Name:               "chat example-model",
		RequestModel:       "example-model",
		ResponseModel:      "example-model-2026",
		InputTokens:        120,
		OutputTokens:       45,
		CacheReadTokens:    30,
		CacheWriteTokens:   10,
		CostUSD:            0.00425,
		Input:              `[{"role":"user","parts":[{"type":"text","content":"Summarize status"}]}]`,
		Output:             `[{"role":"assistant","parts":[{"type":"text","content":"All green"}]}]`,
		SystemInstructions: `[{"type":"text","content":"Be concise."}]`,
		ToolDefinitions:    `[{"type":"function","name":"bash"}]`,
		LangfuseInput:      `{"messages":[{"role":"user","parts":[{"type":"text","content":"Summarize status"}]}]}`,
		LangfuseOutput:     `[{"role":"assistant","parts":[{"type":"text","content":"All green"}]}]`,
		StartedAt:          now.Add(-time.Second),
		FinishedAt:         now,
	})

	// 3. execute_tool span with oversized result bounded to 64 KiB on UTF-8 boundary.
	oversized := strings.Repeat("é", 40000) // 80,000 bytes
	emitter.RecordSpan(SpanInput{
		TraceID:       "root-turn",
		SpanID:        "tool-span-1",
		ParentSpanID:  "root-turn",
		RunID:         "root-turn",
		OperationName: "execute_tool",
		Name:          "execute_tool bash",
		ToolName:      "bash",
		ToolCallID:    "call-1",
		ToolExecutor:  "sandbox",
		ToolArguments: `{"command":"echo ok"}`,
		ToolResult:    oversized,
		StartedAt:     now.Add(-500 * time.Millisecond),
		FinishedAt:    now,
	})

	emitter.Drain(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 3 {
		t.Fatalf("expected 3 OTLP exports, got %d", len(received))
	}

	byName := make(map[string]otlpSpan, 3)
	for _, req := range received {
		sp := req.ResourceSpans[0].ScopeSpans[0].Spans[0]
		byName[sp.Name] = sp
	}

	attrMap := func(sp otlpSpan) map[string]otlpVal {
		out := make(map[string]otlpVal, len(sp.Attributes))
		for _, kv := range sp.Attributes {
			out[kv.Key] = kv.Value
		}
		return out
	}

	rootSpan, ok := byName["invoke_agent"]
	if !ok {
		t.Fatalf("missing invoke_agent span: %+v", byName)
	}
	rootAttrs := attrMap(rootSpan)
	if rootAttrs["gen_ai.operation.name"].StringValue == nil || *rootAttrs["gen_ai.operation.name"].StringValue != "invoke_agent" {
		t.Fatalf("unexpected root operation: %+v", rootAttrs["gen_ai.operation.name"])
	}
	if rootAttrs["guild.root_run.execution_role"].StringValue == nil || *rootAttrs["guild.root_run.execution_role"].StringValue != "root" {
		t.Fatalf("missing execution_role: %+v", rootAttrs["guild.root_run.execution_role"])
	}
	if rootAttrs["guild.root_run.trigger"].StringValue == nil || *rootAttrs["guild.root_run.trigger"].StringValue != "message" {
		t.Fatalf("missing root trigger: %+v", rootAttrs["guild.root_run.trigger"])
	}
	if rootAttrs["guild.approvals.approved"].IntValue == nil || *rootAttrs["guild.approvals.approved"].IntValue != "2" {
		t.Fatalf("unexpected approvals.approved: %+v", rootAttrs["guild.approvals.approved"])
	}
	if rootAttrs["guild.approvals.denied"].IntValue == nil || *rootAttrs["guild.approvals.denied"].IntValue != "1" {
		t.Fatalf("unexpected approvals.denied: %+v", rootAttrs["guild.approvals.denied"])
	}
	if rootAttrs["gen_ai.input.messages"].StringValue == nil || *rootAttrs["gen_ai.input.messages"].StringValue != `[{"role":"user","parts":[{"type":"text","content":"Summarize status"}]}]` {
		t.Fatalf("unexpected formatted turn input: %+v", rootAttrs["gen_ai.input.messages"])
	}
	if rootAttrs["gen_ai.output.messages"].StringValue == nil || *rootAttrs["gen_ai.output.messages"].StringValue != `[{"role":"assistant","parts":[{"type":"text","content":"All green"}]}]` {
		t.Fatalf("unexpected formatted turn output: %+v", rootAttrs["gen_ai.output.messages"])
	}

	chatSpan, ok := byName["chat example-model"]
	if !ok {
		t.Fatalf("missing chat span: %+v", byName)
	}
	if chatSpan.TraceID != rootSpan.TraceID || chatSpan.ParentSpanID != rootSpan.SpanID || chatSpan.Kind != 3 {
		t.Fatalf("unexpected chat span linkage/kind: %+v", chatSpan)
	}
	chatAttrs := attrMap(chatSpan)
	if *chatAttrs["gen_ai.operation.name"].StringValue != "chat" ||
		*chatAttrs["gen_ai.request.model"].StringValue != "example-model" ||
		*chatAttrs["gen_ai.response.model"].StringValue != "example-model-2026" ||
		*chatAttrs["guild.run.id"].StringValue != "child-turn" ||
		*chatAttrs["gen_ai.usage.input_tokens"].IntValue != "120" ||
		*chatAttrs["gen_ai.usage.output_tokens"].IntValue != "45" ||
		*chatAttrs["gen_ai.usage.cache_read.input_tokens"].IntValue != "30" ||
		*chatAttrs["gen_ai.usage.cache_creation.input_tokens"].IntValue != "10" {
		t.Fatalf("unexpected chat attributes: %+v", chatAttrs)
	}
	if chatAttrs["guild.model.cost_usd"].DoubleValue == nil || *chatAttrs["guild.model.cost_usd"].DoubleValue != 0.00425 {
		t.Fatalf("unexpected cost_usd: %+v", chatAttrs["guild.model.cost_usd"])
	}
	if chatAttrs["langfuse.observation.input"].StringValue == nil || chatAttrs["langfuse.observation.output"].StringValue == nil ||
		chatAttrs["gen_ai.system_instructions"].StringValue == nil || chatAttrs["gen_ai.tool.definitions"].StringValue == nil {
		t.Fatalf("missing chat payload attributes: %+v", chatAttrs)
	}

	toolSpan, ok := byName["execute_tool bash"]
	if !ok {
		t.Fatalf("missing execute_tool span: %+v", byName)
	}
	if toolSpan.TraceID != rootSpan.TraceID || toolSpan.ParentSpanID != rootSpan.SpanID {
		t.Fatalf("unexpected tool span linkage: %+v", toolSpan)
	}
	toolAttrs := attrMap(toolSpan)
	if *toolAttrs["gen_ai.operation.name"].StringValue != "execute_tool" ||
		*toolAttrs["gen_ai.tool.name"].StringValue != "bash" ||
		*toolAttrs["gen_ai.tool.call.id"].StringValue != "call-1" ||
		*toolAttrs["guild.tool.executor"].StringValue != "sandbox" ||
		*toolAttrs["gen_ai.tool.call.arguments"].StringValue != `{"command":"echo ok"}` {
		t.Fatalf("unexpected tool attributes: %+v", toolAttrs)
	}
	if toolAttrs["gen_ai.tool.call.result"].StringValue == nil || len(*toolAttrs["gen_ai.tool.call.result"].StringValue) > maxTracePayloadBytes {
		t.Fatalf("expected tool result bounded to %d bytes, got %d", maxTracePayloadBytes, len(*toolAttrs["gen_ai.tool.call.result"].StringValue))
	}
}

func TestEmitterRedactsPayloadsWhenDisabled(t *testing.T) {
	var mu sync.Mutex
	var received []otlpExportRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req otlpExportRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
			mu.Lock()
			received = append(received, req)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	emitter := NewEmitter(srv.URL, false, false, nil)
	now := time.Now().UTC()
	emitter.RecordSpan(SpanInput{
		TraceID:            "t1",
		SpanID:             "c1",
		OperationName:      "chat",
		RequestModel:       "example-model",
		Input:              "secret",
		Output:             "secret",
		SystemInstructions: "secret",
		ToolDefinitions:    "secret",
		LangfuseInput:      "secret",
		LangfuseOutput:     "secret",
		StartedAt:          now,
		FinishedAt:         now,
	})
	emitter.RecordSpan(SpanInput{
		TraceID:       "t1",
		SpanID:        "tool1",
		OperationName: "execute_tool",
		ToolName:      "bash",
		ToolArguments: `{"secret":"1"}`,
		ToolResult:    "secret output",
		StartedAt:     now,
		FinishedAt:    now,
	})
	emitter.Drain(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("expected 2 spans, got %d", len(received))
	}
	forbidden := map[string]bool{
		"gen_ai.input.messages":      true,
		"gen_ai.output.messages":     true,
		"gen_ai.system_instructions": true,
		"gen_ai.tool.definitions":    true,
		"langfuse.observation.input": true,
		"langfuse.observation.output": true,
		"gen_ai.tool.call.arguments": true,
		"gen_ai.tool.call.result":    true,
	}
	for _, req := range received {
		for _, kv := range req.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes {
			if forbidden[kv.Key] {
				t.Fatalf("expected payload attribute %q to be omitted when tracePayloads=false", kv.Key)
			}
		}
	}
}
