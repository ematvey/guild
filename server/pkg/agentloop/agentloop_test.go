package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/mcp"
)

type testPublisher func(context.Context, LiveChunk) error

func (f testPublisher) Publish(ctx context.Context, c LiveChunk) error { return f(ctx, c) }

func streamEvents(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range events {
		fmt.Fprintf(w, "data: %s\r\n\r\n", event)
	}
}

func TestProviderStreamsAndAttachmentHydration(t *testing.T) {
	const trace = "00-0123456789abcdef0123456789abcdef-0123456789abcdef-01"
	cases := []struct {
		protocol LLMProtocol
		part     string
		pdf      string
		events   []string
	}{
		{OpenAIChat, `"type":"image_url"`, `"type":"file"`, []string{
			`{"model":"upstream","choices":[{"delta":{"reasoning_content":"think","content":"hello","tool_calls":[{"index":0,"id":"call-1","function":{"name":"lookup","arguments":"{"}}]}}]}`,
			`{"choices":[{"delta":{"content":" world","tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"length"}],"usage":{"prompt_tokens":13,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":3}}}`,
			`[DONE]`,
		}},
		{OpenAIResponses, `"type":"input_image"`, `"type":"input_file"`, []string{
			`{"type":"response.created","response":{"model":"upstream"}}`,
			`{"type":"response.reasoning_summary_text.delta","delta":"think"}`,
			`{"type":"response.output_text.delta","delta":"hello"}`,
			`{"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc-1","call_id":"call-1","name":"lookup","arguments":""}}`,
			`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"{}"}`,
			`{"type":"response.output_text.delta","delta":" world"}`,
			`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":13,"output_tokens":5,"input_tokens_details":{"cached_tokens":3}}}}`,
		}},
		{AnthropicMessages, `"type":"image"`, `"type":"document"`, []string{
			`{"type":"message_start","message":{"model":"upstream","usage":{"input_tokens":9,"cache_read_input_tokens":3,"cache_creation_input_tokens":1}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think"}}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"hello"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" world"}}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call-1","name":"lookup","input":{}}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{}"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":5}}`,
			`{"type":"message_stop"}`,
		}},
	}
	for _, tc := range cases {
		t.Run(string(tc.protocol), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/"+string(tc.protocol) || r.Header.Get("Traceparent") != trace ||
					r.Header.Get("X-Guild-Is-Bot") != "true" || r.Header.Get("X-Guild-Gateway-Sig") == "" ||
					r.Header.Get("X-Guild-Run-Id") != "run-1" || r.Header.Get("Authorization") != "" {
					t.Error("incorrect endpoint or hosted request headers")
				}
				payload, err := io.ReadAll(r.Body)
				if err != nil || !strings.Contains(string(payload), tc.part) || !strings.Contains(string(payload), tc.pdf) ||
					!strings.Contains(string(payload), "AQID") || !strings.Contains(string(payload), "BAUG") {
					t.Errorf("request attachments missing: %s (%v)", payload, err)
				}
				streamEvents(w, tc.events...)
			}))
			defer srv.Close()
			client := NewLLMClient(srv.URL)
			var hydrated []string
			client.Hydrate = func(_ context.Context, id string) ([]byte, string, error) {
				hydrated = append(hydrated, id)
				if id == "pdf" {
					return []byte{4, 5, 6}, "application/pdf", nil
				}
				return []byte{1, 2, 3}, "image/png", nil
			}
			var frames []LiveChunk
			live := NewBatchingLivePublisher(testPublisher(func(_ context.Context, c LiveChunk) error {
				frames = append(frames, c)
				return nil
			}), time.Hour)
			req := LLMStepRequest{Step: 3, ChatID: "chat-1", TurnID: "turn-1", Model: "alias", Modalities: []string{"image", "pdf"}, Protocol: tc.protocol, Traceparent: trace, Messages: []ModelMessage{
				{Role: "system", Text: "system instructions"},
				{Role: "user", Text: "review", Parts: []ContentPart{
					{Type: "attachment", Attachment: &AttachmentRef{ID: "img", ContentType: "image/png"}},
					{Type: "attachment", Attachment: &AttachmentRef{ID: "pdf", Filename: "sample.pdf", ContentType: "application/pdf"}},
				}},
			}}
			auth := CallerAuth{InternalKey: "test-key", RunID: "run-1", CallerIdentity: gateway.CallerIdentity{OrgID: "org", UserID: "alice", Role: "member", IsBot: true}}
			got, err := client.Step(context.Background(), req, auth, live, nil)
			if err != nil || got.Text != "hello world" || got.Thinking != "think" || got.Model != "upstream" ||
				got.ContextTokens != 18 || got.Usage.InputTokens != 13 || got.Usage.OutputTokens != 5 || got.Usage.CachedTokens != 3 || !got.Truncated {
				t.Fatalf("unexpected result: %+v, %v", got, err)
			}
			if !slices.Equal(got.ToolCalls, []ToolCall{{ID: "call-1", Name: "lookup", Arguments: "{}"}}) {
				t.Fatalf("tool assembly: %+v", got.ToolCalls)
			}
			if !slices.Equal(hydrated, []string{"img", "pdf"}) {
				t.Fatalf("hydration calls: %v", hydrated)
			}
			persisted, _ := json.Marshal(req.Messages)
			if strings.Contains(string(persisted), "base64") || strings.Contains(string(persisted), "AQID") {
				t.Fatal("attachment bytes leaked into model history")
			}
			if err := live.Snapshot(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(frames) != 4 || frames[0].Kind != LiveReset || frames[1].Kind != LiveThinkingDelta ||
				frames[2].Kind != LiveDelta || frames[3].Kind != LiveSnapshot ||
				frames[3].Content != got.Text || frames[3].Thinking != got.Thinking {
				t.Fatalf("unexpected live frames: %+v", frames)
			}
			for i, c := range frames {
				if c.Seq != uint64(i+1) || c.Step != 3 || c.TurnID != "turn-1" {
					t.Fatalf("bad live sequence: %+v", frames)
				}
			}
		})
	}
}

func TestBatchingPublisherTimerAndRetryReset(t *testing.T) {
	frames := make(chan LiveChunk, 10)
	live := NewBatchingLivePublisher(testPublisher(func(_ context.Context, chunk LiveChunk) error {
		frames <- chunk
		return nil
	}), 5*time.Millisecond)
	ctx := context.Background()
	_ = live.Publish(ctx, LiveChunk{Kind: LiveReset, Step: 1})
	_ = live.Publish(ctx, LiveChunk{Kind: LiveDelta, Step: 1, Content: "first"})
	if reset := <-frames; reset.Kind != LiveReset || reset.Seq != 1 {
		t.Fatal(reset)
	}
	select {
	case delta := <-frames:
		if delta.Kind != LiveDelta || delta.Content != "first" || delta.Seq != 2 {
			t.Fatal(delta)
		}
	case <-time.After(time.Second):
		t.Fatal("batch timer did not publish delta")
	}
	_ = live.Publish(ctx, LiveChunk{Kind: LiveReset, Step: 1})
	_ = live.Snapshot(ctx)
	if reset, snapshot := <-frames, <-frames; reset.Seq != 1 || snapshot.Seq != 2 || snapshot.Content != "" {
		t.Fatalf("retry did not clear prefix: %+v %+v", reset, snapshot)
	}
}

func TestCooperativeStopPreservesPartial(t *testing.T) {
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		streamEvents(w, `{"choices":[{"delta":{"content":"partial","reasoning":"thinking","tool_calls":[{"id":"unsafe","function":{"name":"unfinished","arguments":"{"}}]}}]}`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	client := NewLLMClient(srv.URL)
	var once sync.Once
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := client.Step(ctx, LLMStepRequest{Model: "test"}, CallerAuth{}, testPublisher(func(_ context.Context, c LiveChunk) error {
		if c.Kind == LiveDelta {
			once.Do(func() { close(stop) })
		}
		return nil
	}), stop)
	if err != nil || !out.Interrupted || out.Text != "partial" || out.Thinking != "thinking" || len(out.ToolCalls) != 0 {
		t.Fatalf("stop result: %+v, %v", out, err)
	}
}

func TestStopDropsBufferedTail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		streamEvents(w,
			`{"choices":[{"delta":{"content":"keep"}}]}`,
			`{"choices":[{"delta":{"content":"discard"},"finish_reason":"stop"}]}`,
			`[DONE]`,
		)
	}))
	defer srv.Close()
	stop := make(chan struct{})
	result, err := NewLLMClient(srv.URL).Step(context.Background(), LLMStepRequest{Model: "test"}, CallerAuth{},
		testPublisher(func(_ context.Context, chunk LiveChunk) error {
			if chunk.Kind == LiveDelta && chunk.Content == "keep" {
				close(stop)
			}
			return nil
		}), stop)
	if err != nil || !result.Interrupted || result.Text != "keep" {
		t.Fatalf("stop consumed a buffered tail: %+v %v", result, err)
	}
}

func TestModelErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name                string
		status              int
		body                string
		overflow, permanent bool
	}{
		{"chat overflow", 400, `{"error":{"code":"context_length_exceeded","message":"limit"}}`, true, false},
		{"anthropic overflow", 400, `{"error":{"type":"invalid_request_error","message":"prompt is too long"}}`, true, false},
		{"stream overflow", 200, `{"type":"error","error":{"code":"context_window_exceeded","message":"limit"}}`, true, false},
		{"oversized", 413, "Payload Too Large", true, false},
		{"rate limit", 429, "retry later", false, false},
		{"spend limit", 429, `{"error":{"code":"spend_limit_exceeded","message":"quota"}}`, false, true},
		{"unavailable", 503, "retry later", false, false},
		{"bad request", 400, "bad parameters", false, true},
		{"unauthorized", 401, "unauthorized", false, true},
		{"premature EOF", 200, `{"choices":[{"delta":{"content":"partial"}}]}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 200 {
					streamEvents(w, tc.body)
				} else {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				}
			}))
			defer srv.Close()
			out, err := NewLLMClient(srv.URL).Step(context.Background(), LLMStepRequest{Model: "test"}, CallerAuth{}, nil, nil)
			var permanent *PermanentError
			if out.Overflow != tc.overflow || errors.As(err, &permanent) != tc.permanent || (err == nil) != tc.overflow {
				t.Fatalf("classification: %+v, %v", out, err)
			}
		})
	}
}

func TestCompactionAndColdHydration(t *testing.T) {
	row := func(seq int64, raw string) ThreadEvent { return ThreadEvent{Seq: seq, Event: json.RawMessage(raw)} }
	history, err := BuildColdHydrationMessages([]ThreadEvent{
		row(8, `{"type":"user_message","content":"continue","attachments":[{"id":"attachment","filename":"paper.pdf","content_type":"application/pdf"}]}`),
		row(1, `{"type":"user_message","content":"replaced by summary"}`),
		row(2, `{"type":"compaction","summary":"retained facts"}`),
		row(3, `{"type":"user_message","content":"look up both"}`),
		row(4, `{"type":"assistant_message","turn":1,"step":1,"blocks":[{"type":"text","text":"looking"},{"type":"reasoning","text":"thinking"}]}`),
		row(5, `{"type":"assistant_message","turn":1,"step":1,"blocks":[{"type":"tool_call","id":"call-a","name":"lookup","arguments":"{}"}]}`),
		row(6, `{"type":"assistant_message","turn":1,"step":1,"blocks":[{"type":"tool_call","id":"call-b","name":"lookup","arguments":{"value":1}}]}`),
		row(7, `{"type":"tool_result","call_id":"call-b","content":"found"}`),
		row(9, `{"type":"tool_result","call_id":"orphan","content":"ignored"}`),
	})
	if err != nil || len(history) != 6 {
		t.Fatalf("hydrate: %+v, %v", history, err)
	}
	if !strings.Contains(history[0].Text, "retained facts") || history[2].Thinking != "thinking" ||
		len(history[2].ToolCalls) != 2 || history[3].ToolCallID != "call-a" || !history[3].IsError ||
		history[4].ToolCallID != "call-b" || history[5].Parts[0].Attachment.ID != "attachment" {
		t.Fatalf("incorrect hydrated history: %+v", history)
	}
	prefix, tail := SplitHistoryForCompaction(history, 80, true, false)
	if len(prefix) != 1 || tail[0].Role != "user" {
		t.Fatalf("split crossed tool group: %+v %+v", prefix, tail)
	}
	prefix, tail = SplitHistoryForCompaction(history, 1, true, true)
	if len(prefix) != 5 || len(tail) != 1 || tail[0].Text != "continue" {
		t.Fatalf("overflow split: %+v %+v", prefix, tail)
	}
	req := CompactionRequest{History: history, Mode: CompactOverflow, Occupancy: ContextOccupancy{ContextLimit: 1000},
		SystemPrompt: "stable system prompt",
		Step:         LLMStepRequest{Model: "route", Tools: []ToolDef{{Name: "read"}}}}
	out, err := Compact(context.Background(), req, func(_ context.Context, step LLMStepRequest) (LLMStepResult, error) {
		if len(step.Messages) < 3 || step.Messages[0].Role != "system" || step.Messages[0].Text != "stable system prompt" {
			t.Fatalf("compaction must replay the prior system prompt: %+v", step.Messages)
		}
		if !slices.ContainsFunc(step.Messages[:len(step.Messages)-1], func(m ModelMessage) bool { return strings.Contains(m.Text, "looking") }) {
			t.Fatal(step.Messages)
		}
		last := step.Messages[len(step.Messages)-1]
		if last.Role != "user" || !strings.Contains(last.Text, "compaction engine") {
			t.Fatalf("compaction instruction must be the final user message: %+v", last)
		}
		if len(step.Tools) != 1 || step.Tools[0].Name != "read" {
			t.Fatalf("compaction must replay the prior tools: %+v", step.Tools)
		}
		return LLMStepResult{Text: "updated summary", Model: "upstream", Usage: Usage{InputTokens: 32}}, nil
	})
	if err != nil || !out.Compacted || out.Summary != "updated summary" || len(out.Messages) != 2 || len(out.Usage) != 1 {
		t.Fatalf("compaction: %+v, %v", out, err)
	}
	for _, bad := range []struct {
		result LLMStepResult
		want   error
	}{
		{LLMStepResult{Text: "partial", Truncated: true}, ErrTruncatedCompactionSummary},
		{LLMStepResult{Text: " "}, ErrEmptyCompactionSummary},
	} {
		out, err = Compact(context.Background(), req, func(context.Context, LLMStepRequest) (LLMStepResult, error) { return bad.result, nil })
		if !errors.Is(err, bad.want) || out.Compacted || len(out.Messages) > 0 {
			t.Fatalf("bad summary was committed: %+v, %v", out, err)
		}
	}
	req.Mode = CompactManual
	req.Occupancy.ContextLimit = 20000
	req.History = []ModelMessage{{Role: "user", Text: strings.Repeat("abc ", 1200)}, {Role: "assistant", Text: strings.Repeat("def ", 1200)}}
	calls := 0
	_, err = Compact(context.Background(), req, func(_ context.Context, step LLMStepRequest) (LLMStepResult, error) {
		calls++
		if len(step.Messages) != len(req.History)+2 {
			t.Fatalf("summarizer did not replay the exact prefix: %d messages", len(step.Messages))
		}
		for i, original := range req.History {
			got := step.Messages[i+1]
			if got.Role != original.Role || got.Text != original.Text {
				t.Fatalf("prefix message %d changed: got %+v want %+v", i, got, original)
			}
		}
		last := step.Messages[len(step.Messages)-1]
		if last.Role != "user" || !strings.Contains(last.Text, "## Primary Request and Intent") {
			t.Fatalf("final instruction missing: %+v", last)
		}
		return LLMStepResult{Text: "running summary"}, nil
	})
	if err != nil || calls != 1 {
		t.Fatalf("single-pass summary calls: %d, %v", calls, err)
	}
	req.Mode = CompactProactive
	req.Occupancy.Tokens = 100
	req.Occupancy.ContextLimit = 5000
	out, err = Compact(context.Background(), req, nil)
	if err != nil || out.Compacted || len(out.Messages) != 2 || !ShouldCompact(ContextOccupancy{Tokens: 850, ContextLimit: 1000}, nil) {
		t.Fatalf("proactive threshold: %+v %v", out, err)
	}
}

func TestCompactionFallbackForOversizedHistory(t *testing.T) {
	const limit = int64(1200)
	bigSchema := json.RawMessage(`{"type":"object","properties":{"payload":{"type":"string","description":"` + strings.Repeat("schema detail ", 500) + `"}}}`)
	largeTools := []ToolDef{{Name: "exec", Description: strings.Repeat("tool description ", 400), InputSchema: bigSchema}}
	cases := []struct {
		name    string
		history []ModelMessage
		system  string
		tools   []ToolDef
	}{
		{
			name:    "oversized single user turn",
			history: []ModelMessage{{Role: "user", Text: strings.Repeat("single long request detail ", 4000)}},
			system:  "stable system prompt",
			tools:   largeTools,
		},
		{
			name: "oversized assistant message",
			history: []ModelMessage{
				{Role: "user", Text: "start"},
				{Role: "assistant", Text: strings.Repeat("large assistant output ", 5000)},
				{Role: "user", Text: "continue"},
			},
			system: "system " + strings.Repeat("guidance ", 600),
			tools:  largeTools,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := CompactionRequest{
				History:      tc.history,
				Mode:         CompactOverflow,
				Occupancy:    ContextOccupancy{ContextLimit: limit},
				SystemPrompt: tc.system,
				Step:         LLMStepRequest{Model: "compact-model", Tools: tc.tools},
			}
			calls, successful := 0, 0
			out, err := Compact(context.Background(), req, func(_ context.Context, step LLMStepRequest) (LLMStepResult, error) {
				calls++
				if got := EstimateHistoryTokens(step.Messages) + estimateToolDefsTokens(step.Tools); got > limit {
					t.Fatalf("fallback request exceeds context window: %d > %d", got, limit)
				}
				last := step.Messages[len(step.Messages)-1]
				if last.Role != "user" || !strings.Contains(last.Text, "compaction engine") {
					t.Fatalf("compaction instruction must be the final user message: %+v", last)
				}
				successful++
				return LLMStepResult{Text: "## Primary Request and Intent\nRecovered summary", Model: "compact-model"}, nil
			})
			if err != nil || !out.Compacted || !strings.Contains(out.Summary, "Recovered summary") {
				t.Fatalf("compaction did not recover: out=%+v err=%v", out, err)
			}
			if calls < 2 || successful != calls {
				t.Fatalf("expected bounded segmented calls: calls=%d successful=%d", calls, successful)
			}
		})
	}
}

func TestCompactionFallbackAfterOverflowResponse(t *testing.T) {
	const limit = int64(4000)
	req := CompactionRequest{
		History:      []ModelMessage{{Role: "user", Text: strings.Repeat("moderate request ", 400)}},
		Mode:         CompactOverflow,
		Occupancy:    ContextOccupancy{ContextLimit: limit},
		SystemPrompt: "stable system prompt",
		Step:         LLMStepRequest{Model: "compact-model"},
	}
	calls := 0
	out, err := Compact(context.Background(), req, func(_ context.Context, step LLMStepRequest) (LLMStepResult, error) {
		calls++
		if calls == 1 {
			return LLMStepResult{Overflow: true}, nil
		}
		if got := EstimateHistoryTokens(step.Messages); got > limit {
			t.Fatalf("fallback request exceeds context window: %d > %d", got, limit)
		}
		return LLMStepResult{Text: "## Primary Request and Intent\nOverflow recovered", Model: "compact-model"}, nil
	})
	if err != nil || !out.Compacted || !strings.Contains(out.Summary, "Overflow recovered") {
		t.Fatalf("overflow fallback failed: out=%+v err=%v", out, err)
	}
	if calls != 2 {
		t.Fatalf("expected one exact attempt then one bounded fallback call, got %d", calls)
	}
}

func TestCompactionFallbackReSummarizesOversizedCheckpoint(t *testing.T) {
	const limit = int64(1200)
	req := CompactionRequest{
		History:      []ModelMessage{{Role: "user", Text: "ORIGINAL_MARKER " + strings.Repeat("history detail ", 1000)}},
		Mode:         CompactOverflow,
		Occupancy:    ContextOccupancy{ContextLimit: limit},
		SystemPrompt: "stable system prompt",
		Step:         LLMStepRequest{Model: "compact-model"},
	}
	oversized := "## Primary Request and Intent\n" + strings.Repeat("checkpoint detail ", 300) +
		"\n## Critical Context\nCRITICAL_TAIL_MARKER"
	reduceCalls := 0
	out, err := Compact(context.Background(), req, func(_ context.Context, step LLMStepRequest) (LLMStepResult, error) {
		if got := EstimateHistoryTokens(step.Messages) + estimateToolDefsTokens(step.Tools); got > limit {
			t.Fatalf("fallback request exceeds context window: %d > %d", got, limit)
		}
		content := step.Messages[len(step.Messages)-2].Text
		if strings.Contains(content, "[clipped]") {
			t.Fatalf("oversized checkpoint was clipped: %s", content)
		}
		switch {
		case strings.Contains(content, "ORIGINAL_MARKER"):
			return LLMStepResult{Text: oversized, Model: "compact-model"}, nil
		case strings.Contains(content, "CRITICAL_TAIL_MARKER"):
			reduceCalls++
			return LLMStepResult{Text: "## Critical Context\nCRITICAL_TAIL_MARKER", Model: "compact-model"}, nil
		default:
			return LLMStepResult{Text: "## Primary Request and Intent\nshort checkpoint", Model: "compact-model"}, nil
		}
	})
	if err != nil || !out.Compacted {
		t.Fatalf("compaction failed: out=%+v err=%v", out, err)
	}
	if !strings.Contains(out.Summary, "CRITICAL_TAIL_MARKER") {
		t.Fatalf("oversized checkpoint lost its trailing sections: %q", out.Summary)
	}
	if reduceCalls == 0 {
		t.Fatal("expected bounded re-summarization of the oversized checkpoint")
	}
}

func TestCompactionFallbackAccumulatesUsageAcrossAttempts(t *testing.T) {
	const limit = int64(1200)
	req := CompactionRequest{
		History:      []ModelMessage{{Role: "user", Text: strings.Repeat("usage history ", 2000)}},
		Mode:         CompactOverflow,
		Occupancy:    ContextOccupancy{ContextLimit: limit},
		SystemPrompt: "stable system prompt",
		Step:         LLMStepRequest{Model: "compact-model"},
	}
	calls := 0
	sawOverflow := false
	var wantTokens int64
	out, err := Compact(context.Background(), req, func(_ context.Context, step LLMStepRequest) (LLMStepResult, error) {
		calls++
		if got := EstimateHistoryTokens(step.Messages) + estimateToolDefsTokens(step.Tools); got > limit {
			t.Fatalf("fallback request exceeds context window: %d > %d", got, limit)
		}
		tokens := int64(3)
		if calls == 2 {
			sawOverflow = true
			tokens = 7
			wantTokens += tokens
			return LLMStepResult{Overflow: true, Usage: Usage{InputTokens: tokens}}, nil
		}
		wantTokens += tokens
		return LLMStepResult{Text: "## Primary Request and Intent\nsummary", Model: "compact-model", Usage: Usage{InputTokens: tokens}}, nil
	})
	if err != nil || !out.Compacted {
		t.Fatalf("compaction failed: out=%+v err=%v", out, err)
	}
	if !sawOverflow {
		t.Fatal("test did not trigger a fallback retry")
	}
	if len(out.Usage) != calls {
		t.Fatalf("usage was dropped across attempts: got %d entries for %d calls", len(out.Usage), calls)
	}
	var gotTokens int64
	for _, usage := range out.Usage {
		gotTokens += usage.InputTokens
	}
	if gotTokens != wantTokens {
		t.Fatalf("usage tokens: got %d want %d", gotTokens, wantTokens)
	}
}

func TestCompactionFallbackPlannerReservesTranscriptBudget(t *testing.T) {
	const limit = int64(1200)
	system := "system " + strings.Repeat("guidance ", 2000)
	tools := []ToolDef{{Name: "exec", Description: strings.Repeat("tool description ", 500)}}
	plan := planCompactionFallback(limit, system, tools, compactionInstruction, 0)
	if plan.contentBudget < limit/8 {
		t.Fatalf("planner left too little transcript budget: %d tokens for limit %d", plan.contentBudget, limit)
	}
	if plan.system == system || plan.system == "" {
		t.Fatalf("expected oversized system prompt to be truncated, got %d bytes", len(plan.system))
	}
	if plan.contentBudget*4 <= 512 {
		t.Fatalf("transcript chunks are too small: %d bytes", plan.contentBudget*4)
	}
}

func TestCompactionFallbackBoundsUnsetOutputTokens(t *testing.T) {
	const limit = int64(4000)
	system := "system " + strings.Repeat("guidance ", 2000)
	plan := planCompactionFallback(limit, system, nil, compactionInstruction, 0)
	if plan.maxOutput <= 0 {
		t.Fatalf("unset max output must receive an explicit bound, got %d", plan.maxOutput)
	}
	if int64(plan.maxOutput) > limit/4 {
		t.Fatalf("fallback output bound %d exceeds reserved headroom %d", plan.maxOutput, limit/4)
	}
	req := CompactionRequest{
		History:      []ModelMessage{{Role: "user", Text: strings.Repeat("history ", 1000)}},
		Mode:         CompactOverflow,
		Occupancy:    ContextOccupancy{ContextLimit: limit},
		SystemPrompt: system,
		Step:         LLMStepRequest{Model: "compact-model"},
	}
	calls := 0
	out, err := Compact(context.Background(), req, func(_ context.Context, step LLMStepRequest) (LLMStepResult, error) {
		calls++
		if step.MaxOutputTokens <= 0 {
			t.Fatalf("fallback call %d omitted its output bound", calls)
		}
		effectiveLimit := limit
		if calls > 1 {
			effectiveLimit = limit / 2
		}
		if got := EstimateHistoryTokens(step.Messages) + estimateToolDefsTokens(step.Tools) + int64(step.MaxOutputTokens); got > effectiveLimit {
			t.Fatalf("fallback call %d input plus output exceeds window: %d > %d", calls, got, effectiveLimit)
		}
		if calls == 1 {
			return LLMStepResult{Overflow: true}, nil
		}
		return LLMStepResult{Text: "## Primary Request and Intent\nbounded fallback", Model: "compact-model"}, nil
	})
	if err != nil || !out.Compacted || calls < 2 {
		t.Fatalf("compaction fallback retry failed: calls=%d out=%+v err=%v", calls, out, err)
	}
}

func TestCompactionMergeContinuesWhenCheckpointCountUnchanged(t *testing.T) {
	first := "FIRST_MARKER " + strings.Repeat("a ", 598)
	second := "SECOND_MARKER " + strings.Repeat("b ", 596)
	doCall := func(group string) (string, bool, error) {
		switch {
		case strings.Contains(group, "FIRST_MARKER") && strings.Contains(group, "SECOND_MARKER"):
			partOne := "PART_ONE " + strings.Repeat("c ", 850)
			partTwo := "PART_TWO " + strings.Repeat("d ", 145)
			return partOne + "\n" + partTwo, false, nil
		case strings.Contains(group, "PART_ONE"):
			return "R1 " + strings.Repeat("e ", 398), false, nil
		case strings.Contains(group, "PART_TWO"):
			return "R2 " + strings.Repeat("f ", 398), false, nil
		case strings.Contains(group, "R1") && strings.Contains(group, "R2"):
			return "FINAL_MERGED", false, nil
		default:
			return "", false, fmt.Errorf("unexpected merge input: %q", group)
		}
	}
	got, overflow, err := mergeCompactionSummaries([]string{first, second}, 1000, doCall)
	if err != nil || overflow || got != "FINAL_MERGED" {
		t.Fatalf("merge did not continue after content shrank: got=%q overflow=%v err=%v", got, overflow, err)
	}
}

func TestCompactionFallbackRendersAttachmentIDs(t *testing.T) {
	msg := ModelMessage{
		Role: "user",
		Parts: []ContentPart{{
			Type: "attachment",
			Attachment: &AttachmentRef{
				ID:          "att-123",
				Filename:    "report.pdf",
				ContentType: "application/pdf",
				TextExcerpt: "excerpt",
			},
		}},
	}
	rendered := renderCompactionMessage(msg)
	if !strings.Contains(rendered, "attachment_id: att-123") || !strings.Contains(rendered, "report.pdf") {
		t.Fatalf("rendered transcript missing attachment ID: %s", rendered)
	}
	chunks := buildCompactionTextChunks([]ModelMessage{msg}, 200)
	if len(chunks) == 0 || !strings.Contains(chunks[0], "attachment_id: att-123") {
		t.Fatalf("fallback transcript chunks missing attachment ID: %+v", chunks)
	}
}

func TestDeferredMCPPolicyAndValidation(t *testing.T) {
	var calls atomic.Int32
	schema := json.RawMessage(`{"type":"object","properties":{"key":{"$ref":"#/$defs/key"}},"required":["key"],"additionalProperties":false,"$defs":{"key":{"type":"string","minLength":2}}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Guild-Gateway-Sig") == "" || r.Header.Get("X-Guild-Run-Id") != "run" || r.Header.Get("Authorization") != "" {
			t.Error("missing internal MCP auth")
		}
		var rpc struct {
			ID     json.RawMessage
			Method string
			Params struct {
				Name      string
				Arguments map[string]any
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		var result any
		switch rpc.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": mcp.ProtocolVersion}
			w.Header().Set("Mcp-Session-Id", "session-1")
		case "notifications/initialized":
			w.WriteHeader(202)
			return
		case "tools/list":
			if r.URL.Path != "/mcp" || r.Header.Get("Mcp-Session-Id") != "session-1" {
				t.Error("MCP list session was lost")
			}
			result = map[string]any{"tools": []mcp.Tool{
				{Name: "docs__lookup", Description: "Look up a document", InputSchema: schema, Annotations: map[string]any{"guildIntegration": "docs", "guildTool": "lookup"}},
				{Name: "docs__list", Description: "List documents"},
				{Name: "docs__delete", Description: "Delete a document"},
				{Name: "private__lookup", Description: "Private lookup"},
			}}
		case "tools/call":
			if r.URL.Path != "/mcp/docs" || rpc.Params.Name != "lookup" || rpc.Params.Arguments["key"] != "valid" {
				t.Errorf("wrong dispatch: %s %+v", r.URL.Path, rpc.Params)
			}
			calls.Add(1)
			result = map[string]any{"content": []mcp.ContentBlock{{Type: "text", Text: "found"}, {Type: "image", Data: "AQID", Mime: "image/png"}}}
		default:
			t.Errorf("unexpected method: %s", rpc.Method)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		encoded, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": rpc.ID, "result": result})
		fmt.Fprintf(w, "data: %s\n\n", encoded)
	}))
	defer srv.Close()
	bridge := NewMCPBridge(srv.URL, srv.Client(), 1)
	policy := ToolPolicy{Mode: "selected", Integrations: []string{"docs"}, ToolAllowlist: []string{"docs__lookup", "docs/list", "delete"},
		ToolDenylist: []string{"docs__delete"}, ApprovalRequiredTools: []string{"docs/lookup"}}
	auth := CallerAuth{InternalKey: "key", RunID: "run"}
	ctx := context.Background()
	catalog, err := bridge.Discover(ctx, auth, policy, "")
	if err != nil || len(catalog.Routes) != 2 || !catalog.Deferred || len(catalog.ToolDefs()) != 2 {
		t.Fatalf("catalog: %+v, %v", catalog, err)
	}
	search, err := catalog.Prepare(ToolCall{Name: "search_tools", Arguments: `{"query":"lookup","limit":1}`})
	if err != nil || search.Immediate == nil || !strings.Contains(search.Immediate.Content, `"name":"docs__lookup"`) ||
		!strings.Contains(search.Immediate.Content, `"input_schema"`) {
		t.Fatalf("search: %+v %v", search, err)
	}
	for _, call := range []ToolCall{
		{Name: "docs__lookup", Arguments: `{"key":"a"}`},
		{Name: "call_tool", Arguments: `{"tool":"docs__lookup","arguments":{"key":"a"}}`},
		{Name: "call_tool", Arguments: `{"tool":"docs__delete","arguments":{}}`},
		{Name: "call_tool", Arguments: `{"tool":"private__lookup","arguments":{}}`},
	} {
		if _, err := catalog.Prepare(call); err == nil {
			t.Fatalf("accepted invalid call %+v", call)
		}
	}
	directPrepared, err := catalog.Prepare(ToolCall{Name: "docs__lookup", Arguments: `{"key":"valid"}`})
	if err != nil || !directPrepared.Route.RequiresApproval || directPrepared.Route.ExposedName != "docs__lookup" {
		t.Fatalf("direct deferred prepare: %+v, %v", directPrepared, err)
	}
	prepared, err := catalog.Prepare(ToolCall{Name: "call_tool", Arguments: `{"tool":"docs__lookup","arguments":{"key":"valid"}}`})
	if err != nil || !prepared.Route.RequiresApproval {
		t.Fatalf("prepare: %+v, %v", prepared, err)
	}
	if _, err := bridge.Execute(ctx, prepared, auth, ToolExecutionOptions{}); err == nil || calls.Load() != 0 {
		t.Fatal("unapproved tool reached upstream")
	}
	out, err := bridge.Execute(ctx, prepared, auth, ToolExecutionOptions{Approved: true, StageAttachment: func(_ context.Context, b mcp.ContentBlock) (AttachmentRef, error) {
		if b.Data != "AQID" {
			t.Fatal(b)
		}
		return AttachmentRef{ID: "stored-image", ContentType: b.Mime}, nil
	}})
	if err != nil || out.IsError || !strings.Contains(out.Content, "found") || len(out.Attachments) != 1 ||
		out.Attachments[0].ID != "stored-image" || strings.Contains(out.Content, "AQID") || calls.Load() != 1 {
		t.Fatalf("execute: %+v, %v", out, err)
	}
}

func TestAssembleSystemPrompt(t *testing.T) {
	sections := PromptSections{SkillsCatalog: "skills", OpenUIGuidance: "openui", MachineInstructions: "machine", DeferredTools: "deferred"}
	if got := AssembleSystemPrompt("before\n\n{{GUILD_INSTRUCTIONS}}\n\nafter", sections); got != "before\n\nskills\n\nopenui\n\nmachine\n\ndeferred\n\nafter" {
		t.Fatal(got)
	}
	if got := AssembleSystemPrompt("before", sections); !strings.HasSuffix(got, "\n\ndeferred") {
		t.Fatal(got)
	}
	if got := AssembleSystemPrompt("before\n\n{{GUILD_INSTRUCTIONS}}\n \n\nafter", PromptSections{}); got != "before\n\nafter" {
		t.Fatal(got)
	}
}

func TestApprovalJudgeRejectsIncompleteVerdict(t *testing.T) {
	req := LLMStepRequest{Model: "test"}
	for _, tc := range []struct {
		result      LLMStepResult
		want        bool
		wantSummary string
	}{
		{LLMStepResult{FinishReason: "stop", Text: `{"approve":true,"summary":"Read a record.","reason":"Routine read"}`}, true, "Read a record."},
		{LLMStepResult{FinishReason: "stop", Text: "```json\n{\"approve\":true,\"summary\":\"List items.\",\"reason\":\"Safe probe\"}\n```"}, true, "List items."},
		{LLMStepResult{FinishReason: "stop", Text: `{"approve":true,"reason":"Routine read"}`, Truncated: true}, false, ""},
		{LLMStepResult{FinishReason: "stop", Text: `{"approve":true}`}, false, ""},
		{LLMStepResult{FinishReason: "content_filter", Text: `{"approve":true,"reason":"Routine read"}`}, false, ""},
	} {
		got, err := JudgeToolApproval(context.Background(), func(_ context.Context, llmReq LLMStepRequest) (LLMStepResult, error) {
			if llmReq.MaxOutputTokens != 1024 || len(llmReq.Tools) != 0 || len(llmReq.Messages) != 2 {
				t.Fatalf("judge received unexpected controls: %+v", llmReq)
			}
			return tc.result, nil
		}, req, "lookup", `{"key":"value"}`, "")
		if err != nil || (got != nil && got.Approve) != tc.want {
			t.Fatalf("unexpected verdict: %+v, %v", got, err)
		}
		if tc.wantSummary != "" && (got == nil || got.Summary != tc.wantSummary) {
			t.Fatalf("expected summary %q, got %+v", tc.wantSummary, got)
		}
	}

	explained := ExplainToolApproval(context.Background(), func(_ context.Context, llmReq LLMStepRequest) (LLMStepResult, error) {
		if len(llmReq.Tools) != 0 || len(llmReq.Messages) != 2 {
			t.Fatalf("explainer received unexpected controls: %+v", llmReq)
		}
		return LLMStepResult{FinishReason: "stop", Text: "```json\n{\"summary\":\"Update deal stage to Closed Won in HubSpot.\"}\n```"}, nil
	}, req, "hubspot__update_deal", `{"id":"123","stage":"closedwon"}`)
	if explained != "Update deal stage to Closed Won in HubSpot." {
		t.Fatalf("unexpected ExplainToolApproval summary: %q", explained)
	}
}

func TestBuildColdHydrationScopesReusedCallIDsByTurnAndStep(t *testing.T) {
	events := []ThreadEvent{
		{Seq: 1, Event: json.RawMessage(`{"type":"user_message","content":"turn 1"}`)},
		{Seq: 2, Event: json.RawMessage(`{"type":"assistant_message","turn":1,"step":1,"blocks":[{"type":"tool_call","id":"call_1","name":"lookup","arguments":{"q":"a"}}]}`)},
		// Turn 1 call_1 was interrupted (no tool_result for turn 1 step 1).
		{Seq: 3, Event: json.RawMessage(`{"type":"user_message","content":"turn 2"}`)},
		{Seq: 4, Event: json.RawMessage(`{"type":"assistant_message","turn":2,"step":1,"blocks":[{"type":"tool_call","id":"call_1","name":"lookup","arguments":{"q":"b"}}]}`)},
		{Seq: 5, Event: json.RawMessage(`{"type":"tool_result","turn":2,"step":1,"call_id":"call_1","name":"lookup","content":"result-b"}`)},
	}
	msgs, err := BuildColdHydrationMessages(events)
	if err != nil {
		t.Fatalf("BuildColdHydrationMessages: %v", err)
	}
	var toolMsgs []ModelMessage
	for _, m := range msgs {
		if m.Role == "tool" {
			toolMsgs = append(toolMsgs, m)
		}
	}
	if len(toolMsgs) != 2 {
		t.Fatalf("expected 2 tool messages, got %d: %+v", len(toolMsgs), toolMsgs)
	}
	if !toolMsgs[0].IsError || !strings.Contains(toolMsgs[0].Text, "interrupted") {
		t.Fatalf("expected turn 1 tool call to stay interrupted, got %+v", toolMsgs[0])
	}
	if toolMsgs[1].IsError || toolMsgs[1].Text != "result-b" {
		t.Fatalf("expected turn 2 tool call to get result-b, got %+v", toolMsgs[1])
	}
}

func TestValidateSchemaPrefixItemsWithItemsFalse(t *testing.T) {
	schema := json.RawMessage(`{
		"type": "object",
		"properties": {
			"point": {
				"type": "array",
				"prefixItems": [{"type": "number"}, {"type": "number"}],
				"items": false
			}
		},
		"required": ["point"]
	}`)
	if err := validateJSONSchema(schema, map[string]any{"point": []any{float64(1), float64(2)}}); err != nil {
		t.Fatalf("valid 2-tuple rejected: %v", err)
	}
	if err := validateJSONSchema(schema, map[string]any{"point": []any{float64(1), float64(2), float64(3)}}); err == nil {
		t.Fatal("expected extra element beyond prefixItems to be rejected when items=false")
	}
}

func TestMCPBridgeDefaultDeferral(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage
			Method string
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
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
		case "tools/list":
			var tools []mcp.Tool
			for i := range count.Load() {
				tools = append(tools, mcp.Tool{Name: fmt.Sprintf("fixture__tool_%d", i)})
			}
			result = map[string]any{"tools": tools}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer server.Close()
	for _, tc := range []struct {
		threshold, count, definitions int
		deferred                      bool
	}{
		{0, 24, 24, false},
		{0, 25, 2, true},
		{-1, 25, 25, false},
		{2, 3, 2, true},
	} {
		count.Store(int32(tc.count))
		catalog, err := NewMCPBridge(server.URL, nil, tc.threshold).Discover(t.Context(), CallerAuth{}, ToolPolicy{}, "")
		if err != nil || catalog.Deferred != tc.deferred || len(catalog.ToolDefs()) != tc.definitions {
			t.Fatalf("threshold %d with %d tools: got %d definitions, deferred=%v, err=%v", tc.threshold, tc.count, len(catalog.ToolDefs()), catalog.Deferred, err)
		}
		if tc.deferred && (catalog.ToolDefs()[0].Name != "search_tools" || catalog.ToolDefs()[1].Name != "call_tool") {
			t.Fatalf("unexpected deferred tool definitions: %v", catalog.ToolDefs())
		}
	}
}

func TestPersonalMCPCatalogPolicy(t *testing.T) {
	tool := func(name string, alwaysAsk bool) mcp.Tool {
		return mcp.Tool{
			Name: "docs__private__" + name,
			Annotations: map[string]any{
				"guildIntegration": "docs__private", "guildTool": name, "always_ask": alwaysAsk,
			},
		}
	}
	policy := ToolPolicy{Mode: "selected", Integrations: []string{"docs__private"},
		ToolAllowlist: []string{"docs__private/*"}, ToolDenylist: []string{"docs__private/delete"}}
	catalog := buildCombinedToolCatalog(nil, []mcp.Tool{tool("read", true), tool("delete", false)}, policy, 24)
	if len(catalog.Routes) != 1 {
		t.Fatalf("unexpected personal routes: %+v", catalog.Routes)
	}
	call, err := catalog.Prepare(ToolCall{Name: "docs__private__read", Arguments: "{}"})
	if err != nil || !call.Route.Personal || !call.Route.RequiresApproval || call.Route.IntegrationScoped {
		t.Fatalf("unexpected personal route: %+v, %v", call, err)
	}
	bridge := NewMCPBridge("https://gateway.example.test", nil, 0).WithPersonalMCP("https://guild.example.test/internal/worker/personal-mcp", "fixture")
	if _, err := bridge.Execute(t.Context(), call, CallerAuth{}, ToolExecutionOptions{}); err == nil || !strings.Contains(err.Error(), "requires approval") {
		t.Fatalf("unapproved personal tool call returned %v", err)
	}
}

func TestHydrateAssistantAttachmentsAndEncodeAcrossProtocols(t *testing.T) {
	row := func(seq int64, raw string) ThreadEvent { return ThreadEvent{Seq: seq, Event: json.RawMessage(raw)} }
	history, err := BuildColdHydrationMessages([]ThreadEvent{
		row(1, `{"type":"assistant_message","turn":0,"step":0,"blocks":[{"type":"text","text":"Routine report"}],"attachments":[{"id":"att-text","filename":"report.txt","content_type":"text/plain","text_excerpt":"summary line"},{"id":"att-img","filename":"chart.png","content_type":"image/png","size_bytes":4}]}`),
		row(2, `{"type":"assistant_message","turn":0,"step":0,"attachments":[{"id":"att-img","filename":"chart.png","content_type":"image/png","size_bytes":4}]}`),
		row(3, `{"type":"user_message","content":"What does the chart show?"}`),
	})
	if err != nil {
		t.Fatalf("hydrate: %v", err)
	}
	if len(history) != 2 || history[0].Role != "assistant" || len(history[0].Parts) != 2 {
		t.Fatalf("expected assistant message with 2 deduplicated attachments, got %+v", history)
	}
	if history[0].Parts[0].Attachment.ID != "att-text" || history[0].Parts[1].Attachment.ID != "att-img" {
		t.Fatalf("unexpected assistant attachment parts: %+v", history[0].Parts)
	}

	client := NewLLMClient("https://gateway.example.test")
	client.Hydrate = func(_ context.Context, id string) ([]byte, string, error) {
		if id == "att-img" {
			return []byte{1, 2, 3, 4}, "image/png", nil
		}
		return nil, "", errors.New("unexpected hydration id " + id)
	}

	for _, proto := range []LLMProtocol{OpenAIChat, OpenAIResponses, AnthropicMessages} {
		t.Run(string(proto), func(t *testing.T) {
			raw, err := client.buildRequest(t.Context(), LLMStepRequest{Model: "test", Modalities: []string{"image"}, Protocol: proto, Messages: history})
			if err != nil {
				t.Fatalf("buildRequest(%s): %v", proto, err)
			}
			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			listKey := "messages"
			if proto == OpenAIResponses {
				listKey = "input"
			}
			msgs, _ := payload[listKey].([]any)
			if len(msgs) < 2 {
				t.Fatalf("expected encoded messages, got %s", raw)
			}
			// Assistant message must contain only text/output_text blocks (never binary image/file blocks).
			first := msgs[0].(map[string]any)
			if first["role"] != "assistant" {
				t.Fatalf("expected first message to be assistant, got %+v", first)
			}
			for _, b := range first["content"].([]any) {
				bt := b.(map[string]any)["type"].(string)
				if bt != "text" && bt != "output_text" {
					t.Fatalf("protocol %s placed non-text block %q on assistant message: %s", proto, bt, raw)
				}
			}
			// Hydrated image must still be delivered on a user message, and Anthropic must not emit adjacent user messages.
			foundImage := false
			for i, item := range msgs {
				m := item.(map[string]any)
				if proto == AnthropicMessages && i > 0 && msgs[i-1].(map[string]any)["role"] == m["role"] {
					t.Fatalf("anthropic emitted adjacent %v messages: %s", m["role"], raw)
				}
				if m["role"] != "user" {
					continue
				}
				blocks, _ := m["content"].([]any)
				for _, b := range blocks {
					bt := b.(map[string]any)["type"].(string)
					if bt == "image_url" || bt == "input_image" || bt == "image" {
						foundImage = true
					}
				}
			}
			if !foundImage {
				t.Fatalf("protocol %s dropped assistant image attachment: %s", proto, raw)
			}
		})
	}
}

func TestMCPBridgeExecutePreservesLargeOutputForArtifactSpill(t *testing.T) {
	large := strings.Repeat("x", maxToolResultHistoryBytes+4096)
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

	bridge := NewMCPBridge(srv.URL, srv.Client(), 0)
	out, err := bridge.Execute(t.Context(), PreparedToolCall{
		Route: MCPToolRoute{GatewayName: "docs__dump", RawToolName: "dump", ServerName: "docs"},
	}, CallerAuth{InternalKey: "key", RunID: "run"}, ToolExecutionOptions{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(out.Content) != len(large) {
		t.Fatalf("expected full %d-byte MCP output before artifact spill, got %d bytes", len(large), len(out.Content))
	}
}

func TestIDOnlyAttachmentsHydrateBinaryAndText(t *testing.T) {
	client := NewLLMClient("https://gateway.example.test")
	client.Hydrate = func(_ context.Context, id string) ([]byte, string, error) {
		switch id {
		case "img-1":
			return []byte{1, 2, 3, 4}, "image/png", nil
		case "txt-1":
			return []byte("secret fixture text"), "text/plain; charset=utf-8", nil
		default:
			return nil, "", errors.New("unknown " + id)
		}
	}
	raw, err := client.buildRequest(t.Context(), LLMStepRequest{
		Model:      "test",
		Modalities: []string{"image"},
		Protocol:   OpenAIChat,
		Messages: []ModelMessage{{
			Role: "user",
			Text: "inspect these",
			Parts: []ContentPart{
				{Type: "attachment", Attachment: &AttachmentRef{ID: "img-1"}},
				{Type: "attachment", Attachment: &AttachmentRef{ID: "txt-1"}},
			},
		}},
	})
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	body := string(raw)
	if !strings.Contains(body, `"type":"image_url"`) || !strings.Contains(body, `data:image/png;base64,AQIDBA==`) {
		t.Fatalf("expected hydrated image_url block for ID-only attachment: %s", body)
	}
	if !strings.Contains(body, "secret fixture text") {
		t.Fatalf("expected hydrated text excerpt for ID-only attachment: %s", body)
	}
	if !strings.Contains(body, "attachment_id: img-1") || !strings.Contains(body, "attachment_id: txt-1") {
		t.Fatalf("expected attachment_id annotations for model staging: %s", body)
	}
}

func TestAttachmentModalitiesLimitMediaParts(t *testing.T) {
	client := NewLLMClient("https://gateway.example.test")
	var hydrated []string
	client.Hydrate = func(_ context.Context, id string) ([]byte, string, error) {
		hydrated = append(hydrated, id)
		if id == "pdf-1" {
			return []byte("%PDF"), "application/pdf", nil
		}
		return []byte{1, 2, 3}, "image/png", nil
	}
	messages := []ModelMessage{{
		Role: "user",
		Text: "inspect",
		Parts: []ContentPart{
			{Type: "attachment", Attachment: &AttachmentRef{ID: "img-1", Filename: "chart.png", ContentType: "image/png"}},
			{Type: "attachment", Attachment: &AttachmentRef{ID: "pdf-1", Filename: "report.pdf", ContentType: "application/pdf"}},
		},
	}}
	for _, tc := range []struct {
		name         string
		modalities   []string
		wantImage    bool
		wantHydrated []string
	}{
		{"image only", []string{"image"}, true, []string{"img-1"}},
		{"no modalities", nil, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hydrated = nil
			raw, err := client.buildRequest(t.Context(), LLMStepRequest{Model: "test", Protocol: OpenAIChat, Modalities: tc.modalities, Messages: messages})
			if err != nil {
				t.Fatalf("buildRequest: %v", err)
			}
			body := string(raw)
			if got := strings.Contains(body, `"type":"image_url"`); got != tc.wantImage {
				t.Fatalf("image_url presence = %v, want %v: %s", got, tc.wantImage, body)
			}
			if strings.Contains(body, `"type":"file"`) || strings.Contains(body, "data:application/pdf") || strings.Contains(body, "JVBERg==") {
				t.Fatalf("PDF file block reached model request: %s", body)
			}
			if !strings.Contains(body, "does not accept pdf input") {
				t.Fatalf("missing omitted-PDF note: %s", body)
			}
			if !slices.Equal(hydrated, tc.wantHydrated) {
				t.Fatalf("hydration calls = %v, want %v", hydrated, tc.wantHydrated)
			}
		})
	}
}

func TestBatchingLivePublisherSnapshotIncludesPhase(t *testing.T) {
	var frames []LiveChunk
	batch := NewBatchingLivePublisher(testPublisher(func(_ context.Context, c LiveChunk) error {
		frames = append(frames, c)
		return nil
	}), time.Hour)
	ctx := t.Context()
	if err := batch.Publish(ctx, LiveChunk{Kind: LiveReset, ChatID: "c1", TurnID: "t1", Step: 1}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Publish(ctx, LiveChunk{Kind: LivePhase, ChatID: "c1", TurnID: "t1", Step: 1, Phase: "working"}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Publish(ctx, LiveChunk{Kind: LiveDelta, ChatID: "c1", TurnID: "t1", Step: 1, Content: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	last := frames[len(frames)-1]
	if last.Kind != LiveSnapshot || last.Phase != "working" || last.Content != "hello" {
		t.Fatalf("snapshot missing phase or content: %+v", last)
	}
}

func TestUsageJSONSnakeCaseAndBoundedArtifactNotice(t *testing.T) {
	raw, err := json.Marshal(Usage{InputTokens: 10, OutputTokens: 20, ReasoningTokens: 3, CachedTokens: 4, TotalTokens: 30, Model: "gpt"})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"input_tokens", "output_tokens", "reasoning_tokens", "cached_tokens", "total_tokens", "model"} {
		if _, ok := got[key]; !ok {
			t.Fatalf("expected snake_case key %q in %s", key, string(raw))
		}
	}

	large := strings.Repeat("x", 70*1024)
	bounded := BoundToolResultWithFile(large, ".guild/tool-outputs/artifact-uuid-123.txt")
	if len(bounded) > maxToolResultHistoryBytes {
		t.Fatalf("bounded file output exceeded 64 KiB: %d", len(bounded))
	}
	if !strings.Contains(bounded, ".guild/tool-outputs/artifact-uuid-123.txt") {
		t.Fatalf("bounded output missing workspace file path: %s", bounded[len(bounded)-200:])
	}
	if again := BoundToolResultForHistory(bounded); again != bounded {
		t.Fatal("BoundToolResultForHistory must be idempotent on BoundToolResultWithFile output")
	}
}

func TestValidateJSONSchemaDeterministicMapOrder(t *testing.T) {
	schema := json.RawMessage(`{
		"type":"object",
		"properties":{"a":{"type":"integer"},"b":{"type":"integer"},"c":{"type":"integer"}},
		"patternProperties":{"^x":{"type":"integer"},"^y":{"type":"integer"}}
	}`)
	args := map[string]any{"c": "bad", "a": "bad", "b": "bad"}
	first := validateJSONSchema(schema, args)
	if first == nil || !strings.Contains(first.Error(), "$.a") {
		t.Fatalf("expected deterministic error on $.a, got %v", first)
	}
	for range 25 {
		if err := validateJSONSchema(schema, args); err == nil || err.Error() != first.Error() {
			t.Fatalf("non-deterministic validation error: got %v, want %v", err, first)
		}
	}
	patArgs := map[string]any{"y1": "bad", "x1": "bad"}
	patFirst := validateJSONSchema(schema, patArgs)
	if patFirst == nil || !strings.Contains(patFirst.Error(), "$.x1") {
		t.Fatalf("expected deterministic error on $.x1, got %v", patFirst)
	}
	for range 25 {
		if err := validateJSONSchema(schema, patArgs); err == nil || err.Error() != patFirst.Error() {
			t.Fatalf("non-deterministic pattern validation error: got %v, want %v", err, patFirst)
		}
	}
}

func TestAssembleSystemPromptIncludesSandboxGuidance(t *testing.T) {
	got := AssembleSystemPrompt("base", PromptSections{SandboxGuidance: "sandbox at /data/workspace"})
	if !strings.Contains(got, "sandbox at /data/workspace") {
		t.Fatalf("missing sandbox guidance: %s", got)
	}
}

func TestAssembleSystemPromptIncludesRoutineGuidance(t *testing.T) {
	guidance := "## Routine execution\n- Routine: Daily Digest\n- Delivery rule: Reply with `NO_REPLY` when there is nothing to report."
	got := AssembleSystemPrompt("base", PromptSections{RoutineGuidance: guidance})
	if !strings.Contains(got, guidance) {
		t.Fatalf("missing routine guidance: %s", got)
	}
	withToken := AssembleSystemPrompt("before\n\n{{GUILD_INSTRUCTIONS}}\n\nafter", PromptSections{RoutineGuidance: guidance})
	if withToken != "before\n\n"+guidance+"\n\nafter" {
		t.Fatalf("unexpected token assembly: %s", withToken)
	}
}

func TestAssembleSystemPromptIncludesHistoryGuidanceAndDisableHistoryTools(t *testing.T) {
	got := AssembleSystemPrompt("base", PromptSections{HistoryGuidance: DefaultHistoryGuidance})
	for _, want := range []string{"recent_threads", "thread_search", "thread_history"} {
		if !strings.Contains(got, want) {
			t.Fatalf("HistoryGuidance missing %q: %s", want, got)
		}
	}
	policy := ToolPolicy{DisableHistoryTools: true}
	for _, tool := range []string{"recent_threads", "thread_search", "thread_history"} {
		if policy.Allows("guild-tools", tool) {
			t.Fatalf("DisableHistoryTools must block guild-tools/%s", tool)
		}
	}
	if !policy.Allows("guild-tools", "skill_search") {
		t.Fatal("DisableHistoryTools must not block non-history guild-tools")
	}
}

func TestAssembleSystemPromptIncludesSpacesCatalogAndDisableSpaceTools(t *testing.T) {
	catalog := "## Spaces & Project Workspace (RAG)\nAccessible spaces:\n- **Engineering Docs** (`space-1`, 4 documents)"
	got := AssembleSystemPrompt("base", PromptSections{SpacesCatalog: catalog})
	if !strings.Contains(got, catalog) {
		t.Fatalf("SpacesCatalog missing from assembled prompt: %s", got)
	}
	withToken := AssembleSystemPrompt("before\n\n{{GUILD_INSTRUCTIONS}}\n\nafter", PromptSections{
		SkillsCatalog: "skills",
		SpacesCatalog: catalog,
	})
	if withToken != "before\n\nskills\n\n"+catalog+"\n\nafter" {
		t.Fatalf("unexpected token assembly: %s", withToken)
	}

	policy := ToolPolicy{DisableSpaceTools: true}
	if !policy.SpaceToolsDisabled() {
		t.Fatal("expected SpaceToolsDisabled() to be true")
	}
	for _, tool := range []string{"spaces_list", "spaces_search", "space_list_documents", "space_read_document", "space_create_document", "space_update_document"} {
		if policy.Allows("guild-tools", tool) {
			t.Fatalf("DisableSpaceTools must block guild-tools/%s", tool)
		}
	}
	if !policy.Allows("guild-tools", "skill_search") {
		t.Fatal("DisableSpaceTools must not block non-space guild-tools")
	}

	inherited := ToolPolicy{Inherited: []ToolPolicy{{DisableSpaceTools: true}}}
	if !inherited.SpaceToolsDisabled() {
		t.Fatal("expected inherited SpaceToolsDisabled() to be true")
	}
	if inherited.Allows("guild-tools", "spaces_search") {
		t.Fatal("inherited DisableSpaceTools must block guild-tools/spaces_search")
	}
}

func TestAssembleSystemPromptIncludesCommunicationGuidance(t *testing.T) {
	got := AssembleSystemPrompt(DefaultSystemPrompt, PromptSections{
		CommunicationGuidance: DefaultCommunicationGuidance,
		SpacesCatalog:         "## Spaces",
		OpenUIGuidance:        "## OpenUI",
		DeferredTools:         "## Deferred Tools",
	})
	if !strings.HasPrefix(got, DefaultSystemPrompt) {
		t.Fatalf("DefaultSystemPrompt missing at start of assembled prompt: %s", got)
	}
	if !strings.Contains(got, "Lead with the direct answer or outcome") {
		t.Fatalf("DefaultSystemPrompt missing conciseness/clarity rule: %s", got)
	}
	if !strings.Contains(got, "If a technical discussion is required") {
		t.Fatalf("DefaultSystemPrompt missing conditional technical depth rule: %s", got)
	}
	if !strings.Contains(got, "Keep internal platform mechanics out of user-facing replies") {
		t.Fatalf("CommunicationGuidance missing platform hygiene rule: %s", got)
	}
	if !strings.HasSuffix(got, DefaultCommunicationGuidance) {
		t.Fatalf("expected CommunicationGuidance at the end of assembled prompt: %s", got)
	}
	if strings.Index(got, "## Platform hygiene") < strings.Index(got, "## Deferred Tools") {
		t.Fatalf("expected CommunicationGuidance after DeferredTools: %s", got)
	}
}

func TestBuildColdHydrationMessagesPreservesCleanUserTextWithSpaceRefs(t *testing.T) {
	events := []ThreadEvent{
		{
			Seq: 1,
			Event: json.RawMessage(`{
				"type": "user_message",
				"content": "Summarize the onboarding guide",
				"attachments": [],
				"space_refs": [{"kind": "space", "id": "01950000-0000-7000-8000-000000000001", "label": "Handbook"}]
			}`),
		},
	}
	msgs, err := BuildColdHydrationMessages(events)
	if err != nil {
		t.Fatalf("BuildColdHydrationMessages: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Role != "user" || msgs[0].Text != "Summarize the onboarding guide" {
		t.Fatalf("unexpected hydrated messages: %+v", msgs)
	}
}

func TestBatchingLivePublisherCurrentSnapshot(t *testing.T) {
	var mu sync.Mutex
	var frames []LiveChunk
	batch := NewBatchingLivePublisher(testPublisher(func(_ context.Context, c LiveChunk) error {
		mu.Lock()
		frames = append(frames, c)
		mu.Unlock()
		return nil
	}), 50*time.Millisecond).SetStep("chat-1", "turn-1", 2)

	// Seeded metadata is returned even before any chunk is published.
	initial := batch.CurrentSnapshot()
	if initial.ChatID != "chat-1" || initial.TurnID != "turn-1" || initial.Step != 2 ||
		initial.Kind != LiveSnapshot || initial.Seq != 0 || initial.Content != "" || initial.Thinking != "" || initial.Phase != "" {
		t.Fatalf("unexpected initial snapshot: %+v", initial)
	}

	ctx := t.Context()
	if err := batch.Publish(ctx, LiveChunk{Kind: LiveReset, ChatID: "chat-1", TurnID: "turn-1", Step: 2}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Publish(ctx, LiveChunk{Kind: LivePhase, ChatID: "chat-1", TurnID: "turn-1", Step: 2, Phase: "working"}); err != nil {
		t.Fatal(err)
	}
	// Already flushed thinking + text.
	if err := batch.Publish(ctx, LiveChunk{Kind: LiveThinkingDelta, ChatID: "chat-1", TurnID: "turn-1", Step: 2, Thinking: "plan "}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Publish(ctx, LiveChunk{Kind: LiveDelta, ChatID: "chat-1", TurnID: "turn-1", Step: 2, Content: "hello "}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	// Buffered (pending) thinking + text not yet flushed by the timer.
	if err := batch.Publish(ctx, LiveChunk{Kind: LiveThinkingDelta, ChatID: "chat-1", TurnID: "turn-1", Step: 2, Thinking: "more"}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Publish(ctx, LiveChunk{Kind: LiveDelta, ChatID: "chat-1", TurnID: "turn-1", Step: 2, Content: "world"}); err != nil {
		t.Fatal(err)
	}

	snap := batch.CurrentSnapshot()
	if snap.ChatID != "chat-1" || snap.TurnID != "turn-1" || snap.Step != 2 || snap.Kind != LiveSnapshot {
		t.Fatalf("unexpected snapshot metadata: %+v", snap)
	}
	if snap.Content != "hello world" || snap.Thinking != "plan more" || snap.Phase != "working" {
		t.Fatalf("snapshot missing accumulated+pending state: %+v", snap)
	}
	if snap.Seq != 6 {
		t.Fatalf("expected snapshot seq 6, got %d", snap.Seq)
	}

	mu.Lock()
	countAfterSnap := len(frames)
	mu.Unlock()

	// Waiting past the batch interval and explicitly flushing must not double-send the pending bytes.
	time.Sleep(80 * time.Millisecond)
	if err := batch.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	countAfterFlush := len(frames)
	mu.Unlock()
	if countAfterFlush != countAfterSnap {
		t.Fatalf("double-delivery after CurrentSnapshot: before=%d after=%d frames=%+v", countAfterSnap, countAfterFlush, frames)
	}

	// Subsequent deltas only deliver the new bytes with Seq > snap.Seq.
	if err := batch.Publish(ctx, LiveChunk{Kind: LiveDelta, ChatID: "chat-1", TurnID: "turn-1", Step: 2, Content: "!"}); err != nil {
		t.Fatal(err)
	}
	if err := batch.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	newFrames := append([]LiveChunk(nil), frames[countAfterFlush:]...)
	mu.Unlock()
	if len(newFrames) != 1 || newFrames[0].Kind != LiveDelta || newFrames[0].Content != "!" || newFrames[0].Seq <= snap.Seq {
		t.Fatalf("unexpected post-snapshot frames: %+v (snap seq=%d)", newFrames, snap.Seq)
	}
	finalSnap := batch.CurrentSnapshot()
	if finalSnap.Content != "hello world!" || finalSnap.Thinking != "plan more" || finalSnap.Seq != newFrames[0].Seq {
		t.Fatalf("unexpected final snapshot: %+v", finalSnap)
	}
}

func TestTraceparentPropagationInJudgeCompactionAndPersonalMCP(t *testing.T) {
	const judgeTP = "00-11111111111111111111111111111111-2222222222222222-01"
	const compactTP = "00-33333333333333333333333333333333-4444444444444444-01"
	const personalTP = "00-55555555555555555555555555555555-6666666666666666-01"

	var gotJudgeTP, gotCompactTP string
	verdict, err := JudgeToolApproval(t.Context(), func(_ context.Context, step LLMStepRequest) (LLMStepResult, error) {
		gotJudgeTP = step.Traceparent
		return LLMStepResult{Text: `{"approve":true,"reason":"safe read"}`, FinishReason: "stop"}, nil
	}, LLMStepRequest{Model: "judge-model", Traceparent: judgeTP}, "docs_read", `{"id":"1"}`, "")
	if err != nil || verdict == nil || !verdict.Approve || gotJudgeTP != judgeTP {
		t.Fatalf("unexpected judge result/traceparent: verdict=%+v err=%v tp=%q", verdict, err, gotJudgeTP)
	}

	compacted, err := Compact(t.Context(), CompactionRequest{
		Mode:    CompactManual,
		History: []ModelMessage{{Role: "user", Text: "hello"}, {Role: "assistant", Text: "world"}},
		Step:    LLMStepRequest{Model: "compact-model", Traceparent: compactTP},
	}, func(_ context.Context, step LLMStepRequest) (LLMStepResult, error) {
		gotCompactTP = step.Traceparent
		return LLMStepResult{Text: "summary", FinishReason: "stop", Model: "compact-model"}, nil
	})
	if err != nil || !compacted.Compacted || gotCompactTP != compactTP {
		t.Fatalf("unexpected compact result/traceparent: res=%+v err=%v tp=%q", compacted, err, gotCompactTP)
	}

	var gotPersonalTP string
	personalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPersonalTP = r.Header.Get("Traceparent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"ok"}]}}`)
	}))
	defer personalSrv.Close()

	bridge := NewMCPBridge("http://127.0.0.1:1", nil, 0).WithPersonalMCP(personalSrv.URL, "secret")
	res, err := bridge.Execute(t.Context(), PreparedToolCall{
		Route: MCPToolRoute{Personal: true, ExposedName: "notes", GatewayName: "notes", ServerName: "personal"},
	}, CallerAuth{CallerIdentity: gateway.CallerIdentity{OrgID: "org-1", UserID: "user-1", ChatID: "chat-1"}, RunID: "run-1"}, ToolExecutionOptions{
		Traceparent: personalTP,
	})
	if err != nil || res.Content != "ok" || gotPersonalTP != personalTP {
		t.Fatalf("unexpected personal MCP result/traceparent: res=%+v err=%v tp=%q", res, err, gotPersonalTP)
	}
}

func TestContextMessageHydrationAndDedupe(t *testing.T) {
	events := []ThreadEvent{{Seq: 1, Event: json.RawMessage(`{"type":"context_message","source":"skills","digest":"abc","content":"Skill catalog"}`)}}
	messages, err := BuildColdHydrationMessages(events)
	if err != nil || len(messages) != 1 || messages[0].Role != "user" || !strings.Contains(messages[0].Text, `<guild_context source="skills" digest="abc">`) || !strings.Contains(messages[0].Text, "Skill catalog") {
		t.Fatalf("context hydration: %+v %v", messages, err)
	}
	if !HasContextMessage(messages, "skills", "abc") || HasContextMessage(messages, "skills", "other") {
		t.Fatal("context digest detection failed")
	}
}

func TestContextMessageUsesLatestDigest(t *testing.T) {
	messages := []ModelMessage{
		ContextModelMessage("skills", "digest-a", "catalog A"),
		ContextModelMessage("skills", "digest-b", "catalog B"),
	}
	if HasContextMessage(messages, "skills", "digest-a") {
		t.Fatal("older digest must not suppress an A to B update")
	}
	if !HasContextMessage(messages, "skills", "digest-b") {
		t.Fatal("latest digest must match")
	}
	messages = append(messages, ContextModelMessage("skills", "digest-a", "catalog A"))
	if !HasContextMessage(messages, "skills", "digest-a") {
		t.Fatal("reverting B back to A must append a new block")
	}
	if HasContextMessage(messages, "skills", "digest-b") {
		t.Fatal("superseded digest must not match")
	}
}

func TestRepeatedToolCallStreakSkipsContextBlocks(t *testing.T) {
	call := ToolCall{ID: "c", Name: "read", Arguments: `{"path":"same.txt"}`}
	step := func(i int) []ModelMessage {
		return []ModelMessage{
			{Role: "assistant", ToolCalls: []ToolCall{call}},
			{Role: "tool", ToolCallID: "c", Name: "read", Text: "ok"},
			ContextModelMessage("repeat_tool_reminder", fmt.Sprintf("r%d", i), "reminder"),
		}
	}
	var messages []ModelMessage
	messages = append(messages, ModelMessage{Role: "user", Text: "real request"})
	for i := 0; i < 8; i++ {
		messages = append(messages, step(i)...)
	}
	if _, count := RepeatedToolCallStreak(messages); count != 8 {
		t.Fatalf("context reminders broke streak: got %d want 8", count)
	}
	messages = append(messages, ModelMessage{Role: "user", Text: "new real request"})
	// A real user turn after the next assistant call stops the streak.
	messages = append(messages, step(8)...)
	if _, count := RepeatedToolCallStreak(messages); count != 1 {
		t.Fatalf("real user turn must break streak: got %d want 1", count)
	}
}

func TestCompactionCutRejectsContextBlock(t *testing.T) {
	messages := []ModelMessage{
		{Role: "user", Text: "old request"},
		{Role: "assistant", Text: "ok"},
		ContextModelMessage("skills", "digest", "catalog"),
		{Role: "assistant", Text: "answer"},
	}
	if isSafeCompactionCut(messages, 2) {
		t.Fatal("context block must not be a compaction cut")
	}
}

func TestBoundToolResultKeepsHeadAndTail(t *testing.T) {
	head := "HEAD-MARKER " + strings.Repeat("a", 60*1024)
	tail := strings.Repeat("z", 10*1024) + " TAIL-MARKER"
	bounded := BoundToolResultWithFile(head+tail, ".guild/tool-outputs/artifact-1.txt")
	if len(bounded) > maxToolResultHistoryBytes {
		t.Fatalf("bounded output exceeded limit: %d", len(bounded))
	}
	if !strings.Contains(bounded, "HEAD-MARKER") || !strings.Contains(bounded, "TAIL-MARKER") {
		t.Fatalf("head or tail missing: %q", bounded[len(bounded)-160:])
	}
	if !strings.Contains(bounded, "exec") || !strings.Contains(bounded, ".guild/tool-outputs/artifact-1.txt") {
		t.Fatalf("workspace file recovery notice missing")
	}
	if again := BoundToolResultForHistory(bounded); again != bounded {
		t.Fatal("bounding must be idempotent")
	}
}

func TestPruneLargeToolResults(t *testing.T) {
	msgs := []ModelMessage{
		{Role: "user", Text: "ask"},
		{Role: "tool", ToolCallID: "c1", Text: "HEAD " + strings.Repeat("x", 10*1024) + " TAIL"},
		{Role: "assistant", Text: "done"},
	}
	pruned := PruneLargeToolResults(msgs, 1024)
	if len(pruned[1].Text) > 1024 || !strings.Contains(pruned[1].Text, "HEAD") || !strings.Contains(pruned[1].Text, "TAIL") || !strings.Contains(pruned[1].Text, "pruned") {
		t.Fatalf("prune failed: %q", pruned[1].Text)
	}
	if pruned[0].Text != "ask" || pruned[2].Text != "done" || pruned[1].ToolCallID != "c1" {
		t.Fatal("prune changed non-tool fields")
	}
	path := ".guild/tool-outputs/artifact-1.txt"
	bounded := BoundToolResultWithFile("HEAD "+strings.Repeat("x", 70*1024)+" TAIL", path)
	msgs[1].Text = bounded
	pruned = PruneLargeToolResults(msgs, 1024)
	if len(pruned[1].Text) > 1024 || !strings.Contains(pruned[1].Text, path) || !strings.Contains(pruned[1].Text, "pruned") {
		t.Fatalf("prune dropped workspace file path or exceeded limit: len=%d text=%q", len(pruned[1].Text), pruned[1].Text[len(pruned[1].Text)-200:])
	}
}

func TestRepeatedToolCallStreakCanonicalArguments(t *testing.T) {
	call := ToolCall{ID: "c1", Name: "read", Arguments: `{"b":2,"a":1}`}
	other := ToolCall{ID: "c1", Name: "read", Arguments: `{"a":1,"b":2}`}
	msgs := []ModelMessage{
		{Role: "user", Text: "inspect"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c0", Name: "read", Arguments: `{"a":1,"b":2}`}}},
		{Role: "tool", ToolCallID: "c0", Text: "ok"},
		{Role: "assistant", ToolCalls: []ToolCall{other}},
		{Role: "tool", ToolCallID: "c1", Text: "ok"},
		{Role: "assistant", ToolCalls: []ToolCall{call}},
		{Role: "tool", ToolCallID: "c1", Text: "ok"},
	}
	got, count := RepeatedToolCallStreak(msgs)
	if count != 3 || got.Name != "read" {
		t.Fatalf("streak = %+v %d, want 3", got, count)
	}
	msgs[len(msgs)-2] = ModelMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Name: "read", Arguments: `{"a":2}`}}}
	if _, count := RepeatedToolCallStreak(msgs); count != 1 {
		t.Fatalf("different arguments must break streak, got %d", count)
	}
}

func TestToolGuidanceForVisibleFamilies(t *testing.T) {
	guidance := ToolGuidance([]ToolDef{{Name: "read"}, {Name: "exec"}, {Name: "machine_read"}})
	for _, want := range []string{"## Sandbox tools", "## Paired Machine tools"} {
		if !strings.Contains(guidance, want) {
			t.Fatalf("guidance missing %q: %s", want, guidance)
		}
	}
}
