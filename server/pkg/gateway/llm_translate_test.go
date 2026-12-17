package gateway

import (
	"encoding/json"
	"io"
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

	// Verify tool_choice: "none" translates explicitly to Anthropic {"type": "none"} instead of omitting it.
	nonePayload := map[string]any{
		"model":       "ignored",
		"messages":    []any{map[string]any{"role": "user", "content": "Answer without calling tools"}},
		"tools":       payload["tools"],
		"tool_choice": "none",
	}
	noneRaw, err := translateOpenAIChatToAnthropicRequest(nonePayload, "claude-sonnet-4")
	if err != nil {
		t.Fatalf("translateOpenAIChatToAnthropicRequest(none): %v", err)
	}
	var noneOut map[string]any
	if err := json.Unmarshal(noneRaw, &noneOut); err != nil {
		t.Fatalf("unmarshal(none): %v", err)
	}
	if tc, _ := noneOut["tool_choice"].(map[string]any); tc == nil || tc["type"] != "none" {
		t.Fatalf("expected tool_choice type=none, got %+v (raw=%s)", noneOut["tool_choice"], string(noneRaw))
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

func TestStreamOpenAIChatToAnthropicSSEInterleavedParallelToolCalls(t *testing.T) {
	// OpenAI upstream declares both parallel tool calls first, then interleaves
	// argument deltas between tool index 0 and tool index 1.
	sseIn := strings.Join([]string{
		`data: {"id":"chatcmpl-par1","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"search","arguments":""}},{"index":1,"id":"call_2","type":"function","function":{"name":"fetch","arguments":""}}]}}]}`,
		``,
		`data: {"id":"chatcmpl-par1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":"}}]}}]}`,
		``,
		`data: {"id":"chatcmpl-par1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"url\":"}}]}}]}`,
		``,
		`data: {"id":"chatcmpl-par1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"guild\"}"}}]}}]}`,
		``,
		`data: {"id":"chatcmpl-par1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"https://example.com\"}"}}]}}]}`,
		``,
		`data: {"id":"chatcmpl-par1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")

	rec := httptest.NewRecorder()
	streamOpenAIChatToAnthropicSSE(strings.NewReader(sseIn), rec, rec, "deepseek-v4.1-flash")
	outSSE := rec.Body.String()

	type parsedBlock struct {
		id      string
		name    string
		started bool
		stopped bool
		args    strings.Builder
	}
	blocks := map[int]*parsedBlock{}
	openIdx := -1
	var stopReason string
	var sawMessageStop bool

	for _, frame := range strings.Split(outSSE, "\n\n") {
		frame = strings.TrimSpace(frame)
		if frame == "" {
			continue
		}
		var evName, dataLine string
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "event:") {
				evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			} else if strings.HasPrefix(line, "data:") {
				dataLine = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
		if dataLine == "" {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(dataLine), &doc); err != nil {
			t.Fatalf("invalid JSON in event %q: %v (%s)", evName, err, dataLine)
		}
		switch evName {
		case "content_block_start":
			idx := int(doc["index"].(float64))
			if openIdx != -1 {
				t.Fatalf("block %d started while block %d was still open:\n%s", idx, openIdx, outSSE)
			}
			if _, exists := blocks[idx]; exists {
				t.Fatalf("duplicate content_block_start for index %d:\n%s", idx, outSSE)
			}
			cb := doc["content_block"].(map[string]any)
			blocks[idx] = &parsedBlock{
				id:      cb["id"].(string),
				name:    cb["name"].(string),
				started: true,
			}
			openIdx = idx

		case "content_block_delta":
			idx := int(doc["index"].(float64))
			blk := blocks[idx]
			if blk == nil || !blk.started {
				t.Fatalf("content_block_delta for unstarted block %d:\n%s", idx, outSSE)
			}
			if blk.stopped {
				t.Fatalf("content_block_delta emitted for already-stopped block %d:\n%s", idx, outSSE)
			}
			if openIdx != idx {
				t.Fatalf("content_block_delta for block %d while active open block is %d:\n%s", idx, openIdx, outSSE)
			}
			delta := doc["delta"].(map[string]any)
			if delta["type"] == "input_json_delta" {
				blk.args.WriteString(delta["partial_json"].(string))
			}

		case "content_block_stop":
			idx := int(doc["index"].(float64))
			blk := blocks[idx]
			if blk == nil || !blk.started || blk.stopped || openIdx != idx {
				t.Fatalf("unexpected content_block_stop for block %d (openIdx=%d):\n%s", idx, openIdx, outSSE)
			}
			blk.stopped = true
			openIdx = -1

		case "message_delta":
			if delta, ok := doc["delta"].(map[string]any); ok {
				stopReason, _ = delta["stop_reason"].(string)
			}

		case "message_stop":
			sawMessageStop = true
		}
	}

	if openIdx != -1 {
		t.Fatalf("block %d was never closed:\n%s", openIdx, outSSE)
	}
	if len(blocks) != 2 {
		t.Fatalf("expected 2 tool_use blocks, got %d:\n%s", len(blocks), outSSE)
	}
	if !blocks[0].stopped || blocks[0].id != "call_1" || blocks[0].name != "search" || blocks[0].args.String() != `{"q":"guild"}` {
		t.Fatalf("unexpected block 0: id=%q name=%q stopped=%v args=%q", blocks[0].id, blocks[0].name, blocks[0].stopped, blocks[0].args.String())
	}
	if !blocks[1].stopped || blocks[1].id != "call_2" || blocks[1].name != "fetch" || blocks[1].args.String() != `{"url":"https://example.com"}` {
		t.Fatalf("unexpected block 1: id=%q name=%q stopped=%v args=%q", blocks[1].id, blocks[1].name, blocks[1].stopped, blocks[1].args.String())
	}
	if stopReason != "tool_use" || !sawMessageStop {
		t.Fatalf("expected stop_reason=tool_use and message_stop, got stopReason=%q sawMessageStop=%v", stopReason, sawMessageStop)
	}
}

func TestStreamAnthropicToOpenAIChatSSEErrorPropagation(t *testing.T) {
	t.Run("overloaded_error_event", func(t *testing.T) {
		sseIn := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_err1","model":"claude-sonnet-4","usage":{"input_tokens":50,"output_tokens":1}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Partial "}}`,
			``,
			`event: error`,
			`data: {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`,
			``,
		}, "\n")

		rec := httptest.NewRecorder()
		streamAnthropicToOpenAIChatSSE(strings.NewReader(sseIn), rec, rec, "org-claude")
		outSSE := rec.Body.String()

		if !strings.Contains(outSSE, `"overloaded_error"`) || !strings.Contains(outSSE, `"Overloaded"`) {
			t.Fatalf("expected overloaded_error payload in SSE output:\n%s", outSSE)
		}
		if strings.Contains(outSSE, `"finish_reason":"stop"`) {
			t.Fatalf("must not emit synthetic finish_reason=stop on overloaded_error:\n%s", outSSE)
		}
		if strings.Contains(outSSE, "data: [DONE]") {
			t.Fatalf("must not emit data: [DONE] after SSE error:\n%s", outSSE)
		}
	})

	t.Run("abnormal_eof_without_message_stop", func(t *testing.T) {
		sseIn := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_trunc1","model":"claude-sonnet-4","usage":{"input_tokens":20,"output_tokens":1}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Truncated"}}`,
			``,
		}, "\n")

		rec := httptest.NewRecorder()
		streamAnthropicToOpenAIChatSSE(strings.NewReader(sseIn), rec, rec, "org-claude")
		outSSE := rec.Body.String()

		if !strings.Contains(outSSE, `"error"`) {
			t.Fatalf("expected error payload on abnormal stream truncation:\n%s", outSSE)
		}
		if strings.Contains(outSSE, `"finish_reason":"stop"`) {
			t.Fatalf("must not emit synthetic finish_reason=stop on abnormal truncation:\n%s", outSSE)
		}
		if strings.Contains(outSSE, "data: [DONE]") {
			t.Fatalf("must not emit data: [DONE] on abnormal truncation:\n%s", outSSE)
		}
	})

	t.Run("clean_message_delta_stop_reason_without_message_stop", func(t *testing.T) {
		sseIn := strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_ok1","model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":1}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"All done"}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
			``,
		}, "\n")

		rec := httptest.NewRecorder()
		streamAnthropicToOpenAIChatSSE(strings.NewReader(sseIn), rec, rec, "org-claude")
		outSSE := rec.Body.String()

		if strings.Contains(outSSE, `"error"`) {
			t.Fatalf("unexpected error payload on clean message_delta completion:\n%s", outSSE)
		}
		if !strings.Contains(outSSE, `"finish_reason":"stop"`) || !strings.Contains(outSSE, "data: [DONE]") {
			t.Fatalf("expected normal finish_reason=stop and [DONE] on clean message_delta:\n%s", outSSE)
		}
	})
}

type failAfterReader struct {
	data []byte
	pos  int
	err  error
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

func TestStreamOpenAIChatToAnthropicSSERejectsTruncatedStreams(t *testing.T) {
	t.Run("premature_eof_without_finish_reason", func(t *testing.T) {
		sseIn := strings.Join([]string{
			`data: {"id":"chatcmpl-trunc1","choices":[{"index":0,"delta":{"role":"assistant","content":"Partial answer"}}]}`,
			``,
		}, "\n")

		rec := httptest.NewRecorder()
		streamOpenAIChatToAnthropicSSE(strings.NewReader(sseIn), rec, rec, "gpt-5")
		outSSE := rec.Body.String()

		if !strings.Contains(outSSE, "event: error") || !strings.Contains(outSSE, `"api_error"`) {
			t.Fatalf("expected Anthropic error event on premature EOF:\n%s", outSSE)
		}
		if strings.Contains(outSSE, "event: message_stop") || strings.Contains(outSSE, `"end_turn"`) {
			t.Fatalf("must not synthesize message_stop/end_turn on premature EOF:\n%s", outSSE)
		}
	})

	t.Run("mid_stream_read_error", func(t *testing.T) {
		sseIn := strings.Join([]string{
			`data: {"id":"chatcmpl-trunc2","choices":[{"index":0,"delta":{"role":"assistant","content":"Partial"}}]}`,
			``,
		}, "\n")

		rec := httptest.NewRecorder()
		r := &failAfterReader{data: []byte(sseIn), err: io.ErrUnexpectedEOF}
		streamOpenAIChatToAnthropicSSE(r, rec, rec, "gpt-5")
		outSSE := rec.Body.String()

		if !strings.Contains(outSSE, "event: error") || !strings.Contains(outSSE, `"api_error"`) {
			t.Fatalf("expected Anthropic error event on mid-stream read error:\n%s", outSSE)
		}
		if strings.Contains(outSSE, "event: message_stop") || strings.Contains(outSSE, `"end_turn"`) {
			t.Fatalf("must not synthesize message_stop/end_turn on mid-stream read error:\n%s", outSSE)
		}
	})

	t.Run("normal_completion_with_finish_reason_stop", func(t *testing.T) {
		sseIn := strings.Join([]string{
			`data: {"id":"chatcmpl-ok1","choices":[{"index":0,"delta":{"role":"assistant","content":"Complete answer"}}]}`,
			``,
			`data: {"id":"chatcmpl-ok1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			``,
			`data: [DONE]`,
			``,
		}, "\n")

		rec := httptest.NewRecorder()
		streamOpenAIChatToAnthropicSSE(strings.NewReader(sseIn), rec, rec, "gpt-5")
		outSSE := rec.Body.String()

		if strings.Contains(outSSE, "event: error") {
			t.Fatalf("unexpected error event on normal completion:\n%s", outSSE)
		}
		if !strings.Contains(outSSE, "event: message_delta") || !strings.Contains(outSSE, `"stop_reason":"end_turn"`) || !strings.Contains(outSSE, "event: message_stop") {
			t.Fatalf("expected normal message_delta + message_stop on clean completion:\n%s", outSSE)
		}
	})
}

func TestTranslateAnthropicToolResultPreservesImages(t *testing.T) {
	const tinyPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	wantDataURL := "data:image/png;base64," + tinyPNGBase64

	payload := map[string]any{
		"model": "claude-sonnet-4-6",
		"messages": []any{
			map[string]any{"role": "user", "content": "Take a screenshot"},
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": "toolu_img1", "name": "screenshot", "input": map[string]any{}},
				},
			},
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_img1",
						"content": []any{
							map[string]any{"type": "text", "text": "Captured viewport 1280x720"},
							map[string]any{
								"type": "image",
								"source": map[string]any{
									"type":       "base64",
									"media_type": "image/png",
									"data":       tinyPNGBase64,
								},
							},
						},
					},
				},
			},
		},
	}

	raw, err := translateAnthropicToOpenAIChatRequest(payload, "gpt-5")
	if err != nil {
		t.Fatalf("translateAnthropicToOpenAIChatRequest: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	msgs, _ := out["messages"].([]any)
	// user + assistant(tool_use) + tool(text) + user(multimodal image_url) = 4 messages.
	if len(msgs) != 4 {
		t.Fatalf("expected 4 OpenAI messages, got %d: %s", len(msgs), string(raw))
	}
	toolMsg, _ := msgs[2].(map[string]any)
	if toolMsg["role"] != "tool" || toolMsg["tool_call_id"] != "toolu_img1" {
		t.Fatalf("unexpected tool message: %+v", toolMsg)
	}
	toolContent, _ := toolMsg["content"].(string)
	if toolContent != "Captured viewport 1280x720" {
		t.Fatalf("expected text-only tool content without flattened base64 JSON, got %q", toolContent)
	}

	userImgMsg, _ := msgs[3].(map[string]any)
	if userImgMsg["role"] != "user" {
		t.Fatalf("expected follow-up role=user message for tool_result image, got %+v", userImgMsg)
	}
	parts, _ := userImgMsg["content"].([]any)
	foundImg := false
	for _, rawPart := range parts {
		pm, _ := rawPart.(map[string]any)
		if pm != nil && pm["type"] == "image_url" {
			if iu, _ := pm["image_url"].(map[string]any); iu != nil && iu["url"] == wantDataURL {
				foundImg = true
			}
		}
	}
	if !foundImg {
		t.Fatalf("expected follow-up user message to contain image_url %q, got %s", wantDataURL, string(raw))
	}
}

func TestTranslatePDFBetweenChatAndMessages(t *testing.T) {
	const dataURL = "data:application/pdf;base64,AQID"
	var payload map[string]any
	if err := json.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"type":"file","file":{"filename":"report.pdf","file_data":"`+dataURL+`"}}]}]}`), &payload); err != nil {
		t.Fatal(err)
	}
	anthropic, err := translateOpenAIChatToAnthropicRequest(payload, "anthropic-model")
	if err != nil {
		t.Fatal(err)
	}
	var messages map[string]any
	if err := json.Unmarshal(anthropic, &messages); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(anthropic), `"media_type":"application/pdf"`) ||
		!strings.Contains(string(anthropic), `"type":"document"`) {
		t.Fatalf("Anthropic request lost PDF: %s", anthropic)
	}
	openai, err := translateAnthropicToOpenAIChatRequest(messages, "openai-model")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(openai), dataURL) || !strings.Contains(string(openai), `"filename":"report.pdf"`) {
		t.Fatalf("OpenAI request lost PDF: %s", openai)
	}
}
