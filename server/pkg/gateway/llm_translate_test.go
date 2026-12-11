package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestNewLLMProxyTransportTimeouts(t *testing.T) {
	p := NewLLMProxy(nil)
	if p.httpClient == nil {
		t.Fatal("expected non-nil httpClient")
	}
	if p.httpClient.Timeout != 0 {
		t.Fatalf("expected httpClient.Timeout == 0 for long SSE streams, got %v", p.httpClient.Timeout)
	}
	tr, ok := p.httpClient.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("expected *http.Transport, got %T", p.httpClient.Transport)
	}
	if tr.TLSHandshakeTimeout != 15*time.Second {
		t.Fatalf("expected TLSHandshakeTimeout=15s, got %v", tr.TLSHandshakeTimeout)
	}
	if tr.ResponseHeaderTimeout != 120*time.Second {
		t.Fatalf("expected ResponseHeaderTimeout=120s, got %v", tr.ResponseHeaderTimeout)
	}
	if tr.IdleConnTimeout != 90*time.Second {
		t.Fatalf("expected IdleConnTimeout=90s, got %v", tr.IdleConnTimeout)
	}
	if tr.DialContext == nil {
		t.Fatal("expected non-nil DialContext")
	}
}

func TestApplyRouteDefaults(t *testing.T) {
	tempZero := 0.0
	maxOut := 2048
	rt := &LLMModelRouteRow{
		MaxOutputTokens: &maxOut,
		Temperature:     &tempZero,
	}

	payload := map[string]any{"model": "m1", "messages": []any{}}
	if !applyRouteDefaults(payload, "/chat/completions", rt) {
		t.Fatal("expected applyRouteDefaults to report modification")
	}
	if got, ok := payload["temperature"].(float64); !ok || got != 0.0 {
		t.Fatalf("expected temperature=0.0, got %#v", payload["temperature"])
	}
	if got, ok := payload["max_tokens"].(int); !ok || got != 2048 {
		t.Fatalf("expected max_tokens=2048, got %#v", payload["max_tokens"])
	}

	// Explicit caller values must not be overridden.
	explicit := map[string]any{
		"model":                 "m1",
		"temperature":           0.7,
		"max_completion_tokens": 512,
	}
	if applyRouteDefaults(explicit, "/chat/completions", rt) {
		t.Fatal("expected no modification when caller sets temperature and max_completion_tokens")
	}
	if explicit["temperature"] != 0.7 || explicit["max_completion_tokens"] != 512 {
		t.Fatalf("caller values unexpectedly changed: %+v", explicit)
	}
}

func TestTranslateOpenAIChatToAnthropicRequest(t *testing.T) {
	payload := map[string]any{
		"model":       "ignored",
		"temperature": 0.25,
		"stop":        "DONE",
		"stream":      true,
		"messages": []any{
			map[string]any{"role": "system", "content": "Be concise."},
			map[string]any{"role": "developer", "content": "Use tools."},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "text", "text": "Check weather"},
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
				},
			},
			map[string]any{
				"role":    "assistant",
				"content": "Checking...",
				"tool_calls": []any{
					map[string]any{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      "weather",
							"arguments": `{"city":"NYC"}`,
						},
					},
					map[string]any{
						"id":   "call_2",
						"type": "function",
						"function": map[string]any{
							"name":      "time",
							"arguments": "",
						},
					},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "72F"},
			map[string]any{"role": "tool", "tool_call_id": "call_2", "content": "12:00"},
		},
		"tools": []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        "weather",
					"description": "Get weather",
					"parameters":  map[string]any{"type": "object"},
				},
			},
		},
		"tool_choice": "required",
	}

	raw, err := translateOpenAIChatToAnthropicRequest(payload, "claude-sonnet-4")
	if err != nil {
		t.Fatalf("translateOpenAIChatToAnthropicRequest: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out["model"] != "claude-sonnet-4" {
		t.Fatalf("unexpected model: %v", out["model"])
	}
	if out["system"] != "Be concise.\n\nUse tools." {
		t.Fatalf("unexpected system: %v", out["system"])
	}
	if int(out["max_tokens"].(float64)) != 4096 {
		t.Fatalf("expected default max_tokens=4096, got %v", out["max_tokens"])
	}
	if tc, _ := out["tool_choice"].(map[string]any); tc["type"] != "any" {
		t.Fatalf("expected tool_choice type=any, got %+v", tc)
	}
	msgs := out["messages"].([]any)
	// Consecutive tool results must be coalesced into a single user message with 2 tool_result blocks.
	if len(msgs) != 3 {
		t.Fatalf("expected 3 coalesced messages (user, assistant, user), got %d: %s", len(msgs), string(raw))
	}
	lastMsg := msgs[2].(map[string]any)
	if lastMsg["role"] != "user" {
		t.Fatalf("expected coalesced tool results role=user, got %v", lastMsg["role"])
	}
	lastBlocks := lastMsg["content"].([]any)
	if len(lastBlocks) != 2 || lastBlocks[0].(map[string]any)["type"] != "tool_result" || lastBlocks[1].(map[string]any)["type"] != "tool_result" {
		t.Fatalf("expected 2 tool_result blocks, got %+v", lastBlocks)
	}
}

func TestTranslateAnthropicToOpenAIChatResponseAndSSE(t *testing.T) {
	anthResp := `{
		"id": "msg_abc123",
		"type": "message",
		"role": "assistant",
		"model": "claude-sonnet-4",
		"content": [
			{"type": "thinking", "thinking": "pondering"},
			{"type": "text", "text": "Calling tool now."},
			{"type": "tool_use", "id": "toolu_1", "name": "lookup", "input": {"q": "guild"}}
		],
		"stop_reason": "tool_use",
		"usage": {
			"input_tokens": 100,
			"cache_creation_input_tokens": 20,
			"cache_read_input_tokens": 30,
			"output_tokens": 45
		}
	}`
	outRaw, counts, err := translateAnthropicToOpenAIChatResponse([]byte(anthResp), "org-claude")
	if err != nil {
		t.Fatalf("translateAnthropicToOpenAIChatResponse: %v", err)
	}
	if counts.InputTokens == nil || *counts.InputTokens != 150 || counts.OutputTokens == nil || *counts.OutputTokens != 45 || counts.CachedTokens == nil || *counts.CachedTokens != 30 {
		t.Fatalf("unexpected counts: %+v", counts)
	}
	var doc map[string]any
	if err := json.Unmarshal(outRaw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc["object"] != "chat.completion" || doc["model"] != "org-claude" {
		t.Fatalf("unexpected top-level fields: %+v", doc)
	}
	ch := doc["choices"].([]any)[0].(map[string]any)
	if ch["finish_reason"] != "tool_calls" {
		t.Fatalf("expected finish_reason=tool_calls, got %v", ch["finish_reason"])
	}
	msg := ch["message"].(map[string]any)
	if msg["reasoning_content"] != "pondering" || msg["content"] != "Calling tool now." {
		t.Fatalf("unexpected message: %+v", msg)
	}
	tcs := msg["tool_calls"].([]any)
	if len(tcs) != 1 || tcs[0].(map[string]any)["id"] != "toolu_1" {
		t.Fatalf("unexpected tool_calls: %+v", tcs)
	}

	// Streaming SSE
	sseIn := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_s1","model":"claude-sonnet-4","usage":{"input_tokens":80,"cache_read_input_tokens":20,"output_tokens":1}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step 1"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hi "}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":1}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_9","name":"calc","input":{}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"x\":"}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"42}"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":2}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":33}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	sseUsage := streamAnthropicToOpenAIChatSSE(strings.NewReader(sseIn), rec, rec, "org-claude")
	outSSE := rec.Body.String()
	if !strings.Contains(outSSE, `"reasoning_content":"step 1"`) {
		t.Fatalf("missing reasoning_content delta in SSE:\n%s", outSSE)
	}
	if !strings.Contains(outSSE, `"content":"Hi "`) {
		t.Fatalf("missing text delta in SSE:\n%s", outSSE)
	}
	if !strings.Contains(outSSE, `"name":"calc"`) || !strings.Contains(outSSE, `"arguments":"{\"x\":"`) || !strings.Contains(outSSE, `"arguments":"42}"`) {
		t.Fatalf("missing tool call deltas in SSE:\n%s", outSSE)
	}
	if !strings.Contains(outSSE, `"finish_reason":"tool_calls"`) || !strings.Contains(outSSE, "data: [DONE]") {
		t.Fatalf("missing finish_reason or [DONE] in SSE:\n%s", outSSE)
	}
	if sseUsage.InputTokens == nil || *sseUsage.InputTokens != 100 || sseUsage.OutputTokens == nil || *sseUsage.OutputTokens != 33 || sseUsage.CachedTokens == nil || *sseUsage.CachedTokens != 20 {
		t.Fatalf("unexpected SSE usage: %+v", sseUsage)
	}
}

func TestTranslateAnthropicToOpenAIChatRequest(t *testing.T) {
	payload := map[string]any{
		"model":      "deepseek-v4.1-flash",
		"max_tokens": 1024,
		"stream":     true,
		"system": []any{
			map[string]any{"type": "text", "text": "You are helpful.", "cache_control": map[string]any{"type": "ephemeral"}},
		},
		"messages": []any{
			map[string]any{"role": "user", "content": "Run tool"},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "hidden"},
					map[string]any{"type": "text", "text": "Running"},
					map[string]any{"type": "tool_use", "id": "tu_1", "name": "bash", "input": map[string]any{"cmd": "ls"}},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": "file1.txt"},
					map[string]any{"type": "text", "text": "Now summarize."},
				},
			},
		},
		"tools": []any{
			map[string]any{
				"name":         "bash",
				"description":  "Run shell",
				"input_schema": map[string]any{"type": "object"},
			},
		},
		"tool_choice": map[string]any{"type": "tool", "name": "bash"},
	}

	raw, err := translateAnthropicToOpenAIChatRequest(payload, "deepseek-chat")
	if err != nil {
		t.Fatalf("translateAnthropicToOpenAIChatRequest: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out["model"] != "deepseek-chat" {
		t.Fatalf("unexpected model: %v", out["model"])
	}
	so, _ := out["stream_options"].(map[string]any)
	if so["include_usage"] != true {
		t.Fatalf("expected stream_options.include_usage=true, got %+v", out["stream_options"])
	}
	msgs := out["messages"].([]any)
	// system + user + assistant + tool + user = 5 messages
	if len(msgs) != 5 {
		t.Fatalf("expected 5 messages, got %d: %s", len(msgs), string(raw))
	}
	if msgs[0].(map[string]any)["role"] != "system" || msgs[3].(map[string]any)["role"] != "tool" || msgs[4].(map[string]any)["role"] != "user" {
		t.Fatalf("unexpected message roles: %s", string(raw))
	}
	asst := msgs[2].(map[string]any)
	if len(asst["tool_calls"].([]any)) != 1 {
		t.Fatalf("expected 1 tool_call on assistant, got %+v", asst)
	}
}

func TestTranslateOpenAIChatToAnthropicResponseAndSSE(t *testing.T) {
	oaResp := `{
		"id": "chatcmpl-999",
		"model": "deepseek-chat",
		"choices": [{
			"index": 0,
			"message": {
				"role": "assistant",
				"reasoning_content": "thinking...",
				"content": "Done.",
				"tool_calls": [
					{"id": "call_a", "type": "function", "function": {"name": "read", "arguments": "{\"path\":\"x.go\"}"}}
				]
			},
			"finish_reason": "tool_calls"
		}],
		"usage": {
			"prompt_tokens": 200,
			"completion_tokens": 60,
			"prompt_tokens_details": {"cached_tokens": 50},
			"completion_tokens_details": {"reasoning_tokens": 25}
		}
	}`
	outRaw, counts, err := translateOpenAIChatToAnthropicResponse([]byte(oaResp), "deepseek-v4.1-flash")
	if err != nil {
		t.Fatalf("translateOpenAIChatToAnthropicResponse: %v", err)
	}
	if *counts.InputTokens != 200 || *counts.OutputTokens != 60 || *counts.CachedTokens != 50 || *counts.ReasoningTokens != 25 {
		t.Fatalf("unexpected extracted counts: %+v", counts)
	}
	var msg map[string]any
	if err := json.Unmarshal(outRaw, &msg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if msg["type"] != "message" || msg["stop_reason"] != "tool_use" || msg["model"] != "deepseek-v4.1-flash" {
		t.Fatalf("unexpected anthropic response: %+v", msg)
	}
	blocks := msg["content"].([]any)
	if len(blocks) != 3 || blocks[0].(map[string]any)["type"] != "thinking" || blocks[1].(map[string]any)["type"] != "text" || blocks[2].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("unexpected content blocks: %+v", blocks)
	}

	// Streaming OpenAI SSE -> Anthropic SSE with reasoning, text, and 2 parallel tool calls
	sseIn := strings.Join([]string{
		`data: {"id":"chatcmpl-s1","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
		``,
		`data: {"id":"chatcmpl-s1","choices":[{"index":0,"delta":{"reasoning_content":"hmm"}}]}`,
		``,
		`data: {"id":"chatcmpl-s1","choices":[{"index":0,"delta":{"content":"Ok"}}]}`,
		``,
		`data: {"id":"chatcmpl-s1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"f1","arguments":"{\"a\":"}}]}}]}`,
		``,
		`data: {"id":"chatcmpl-s1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		``,
		`data: {"id":"chatcmpl-s1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_2","type":"function","function":{"name":"f2","arguments":"{}"}}]}}]}`,
		``,
		`data: {"id":"chatcmpl-s1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		``,
		`data: {"id":"chatcmpl-s1","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":40,"prompt_tokens_details":{"cached_tokens":30},"completion_tokens_details":{"reasoning_tokens":10}}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	sseUsage := streamOpenAIChatToAnthropicSSE(strings.NewReader(sseIn), rec, rec, "deepseek-v4.1-flash")
	outSSE := rec.Body.String()
	for _, want := range []string{
		"event: message_start",
		`"type":"thinking_delta"`,
		`"type":"text_delta"`,
		`"id":"call_1"`,
		`"name":"f1"`,
		`"type":"tool_use"`,
		`"partial_json":"{\"a\":"`,
		`"type":"input_json_delta"`,
		`"id":"call_2"`,
		`"name":"f2"`,
		"event: content_block_stop",
		"event: message_delta",
		`"stop_reason":"tool_use"`,
		"event: message_stop",
	} {
		if !strings.Contains(outSSE, want) {
			t.Fatalf("expected %q in Anthropic SSE output:\n%s", want, outSSE)
		}
	}
	if sseUsage.InputTokens == nil || *sseUsage.InputTokens != 120 ||
		sseUsage.OutputTokens == nil || *sseUsage.OutputTokens != 40 ||
		sseUsage.CachedTokens == nil || *sseUsage.CachedTokens != 30 ||
		sseUsage.ReasoningTokens == nil || *sseUsage.ReasoningTokens != 10 {
		t.Fatalf("unexpected SSE usage: %+v", sseUsage)
	}
}
