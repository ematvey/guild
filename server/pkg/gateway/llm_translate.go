package gateway

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

type llmUsageCounts struct {
	InputTokens     *int64
	OutputTokens    *int64
	ReasoningTokens *int64
	CachedTokens    *int64
}

func (u *llmUsageCounts) merge(next llmUsageCounts) {
	if next.InputTokens != nil && (*next.InputTokens > 0 || u.InputTokens == nil) {
		v := *next.InputTokens
		u.InputTokens = &v
	}
	if next.OutputTokens != nil && (*next.OutputTokens > 0 || u.OutputTokens == nil) {
		v := *next.OutputTokens
		u.OutputTokens = &v
	}
	if next.ReasoningTokens != nil && (*next.ReasoningTokens > 0 || u.ReasoningTokens == nil) {
		v := *next.ReasoningTokens
		u.ReasoningTokens = &v
	}
	if next.CachedTokens != nil && (*next.CachedTokens > 0 || u.CachedTokens == nil) {
		v := *next.CachedTokens
		u.CachedTokens = &v
	}
}

func extractUsageFromJSON(raw []byte) llmUsageCounts {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return llmUsageCounts{}
	}
	return extractUsageFromMap(doc)
}

func extractUsageFromMap(doc map[string]any) llmUsageCounts {
	var out llmUsageCounts
	if doc == nil {
		return out
	}
	u, ok := doc["usage"].(map[string]any)
	if !ok {
		if msg, ok := doc["message"].(map[string]any); ok {
			u, _ = msg["usage"].(map[string]any)
		} else if resp, ok := doc["response"].(map[string]any); ok {
			u, _ = resp["usage"].(map[string]any)
		}
	}
	if u == nil {
		return out
	}

	if v, ok := numToInt64(u["prompt_tokens"]); ok {
		out.InputTokens = &v
	} else if v, ok := numToInt64(u["input_tokens"]); ok {
		if cc, ok := numToInt64(u["cache_creation_input_tokens"]); ok {
			v += cc
		}
		if cr, ok := numToInt64(u["cache_read_input_tokens"]); ok {
			v += cr
		}
		out.InputTokens = &v
	} else if v, ok := numToInt64(u["total_tokens"]); ok {
		out.InputTokens = &v
	}

	if v, ok := numToInt64(u["completion_tokens"]); ok {
		out.OutputTokens = &v
	} else if v, ok := numToInt64(u["output_tokens"]); ok {
		out.OutputTokens = &v
	}

	if details, ok := u["completion_tokens_details"].(map[string]any); ok {
		if v, ok := numToInt64(details["reasoning_tokens"]); ok {
			out.ReasoningTokens = &v
		}
	} else if details, ok := u["output_tokens_details"].(map[string]any); ok {
		if v, ok := numToInt64(details["reasoning_tokens"]); ok {
			out.ReasoningTokens = &v
		}
	} else if v, ok := numToInt64(u["reasoning_tokens"]); ok {
		out.ReasoningTokens = &v
	}

	if details, ok := u["prompt_tokens_details"].(map[string]any); ok {
		if v, ok := numToInt64(details["cached_tokens"]); ok {
			out.CachedTokens = &v
		}
	} else if details, ok := u["input_tokens_details"].(map[string]any); ok {
		if v, ok := numToInt64(details["cached_tokens"]); ok {
			out.CachedTokens = &v
		}
	} else if v, ok := numToInt64(u["cache_read_input_tokens"]); ok {
		out.CachedTokens = &v
	} else if v, ok := numToInt64(u["cached_tokens"]); ok {
		out.CachedTokens = &v
	}

	return out
}

func numToInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		return int64(n), true
	case int64:
		return n, true
	case int:
		return int64(n), true
	default:
		return 0, false
	}
}

func applyRouteDefaults(payload map[string]any, endpointPath string, route *LLMModelRouteRow) bool {
	if payload == nil || route == nil {
		return false
	}
	changed := false
	if route.Temperature != nil {
		if cur, exists := payload["temperature"]; !exists || cur == nil {
			payload["temperature"] = *route.Temperature
			changed = true
		}
	}
	if route.MaxOutputTokens != nil && *route.MaxOutputTokens > 0 {
		switch endpointPath {
		case "/responses":
			if cur, exists := payload["max_output_tokens"]; !exists || cur == nil {
				payload["max_output_tokens"] = *route.MaxOutputTokens
				changed = true
			}
		case "/messages":
			if cur, exists := payload["max_tokens"]; !exists || cur == nil {
				payload["max_tokens"] = *route.MaxOutputTokens
				changed = true
			}
		default: // /chat/completions
			_, hasMax := payload["max_tokens"]
			_, hasMaxComp := payload["max_completion_tokens"]
			if (!hasMax || payload["max_tokens"] == nil) && (!hasMaxComp || payload["max_completion_tokens"] == nil) {
				payload["max_tokens"] = *route.MaxOutputTokens
				changed = true
			}
		}
	}
	return changed
}

// --- OpenAI Chat Completions -> Anthropic Messages ---

func translateOpenAIChatToAnthropicRequest(payload map[string]any, upstreamModel string) ([]byte, error) {
	out := map[string]any{
		"model": upstreamModel,
	}

	var sysParts []string
	type anthMsg struct {
		role   string
		blocks []map[string]any
	}
	var rawMsgs []anthMsg

	if msgs, ok := payload["messages"].([]any); ok {
		for idx, raw := range msgs {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			switch role {
			case "system", "developer":
				if txt := extractPlainText(m["content"]); txt != "" {
					sysParts = append(sysParts, txt)
				}
			case "user":
				blocks := openAIContentToAnthropicBlocks(m["content"])
				if len(blocks) == 0 {
					blocks = []map[string]any{{"type": "text", "text": ""}}
				}
				rawMsgs = append(rawMsgs, anthMsg{role: "user", blocks: blocks})
			case "assistant":
				var blocks []map[string]any
				if m["content"] != nil {
					for _, b := range openAIContentToAnthropicBlocks(m["content"]) {
						if b["type"] == "text" {
							if txt, _ := b["text"].(string); txt == "" {
								continue
							}
						}
						blocks = append(blocks, b)
					}
				}
				if tcs, ok := m["tool_calls"].([]any); ok {
					for tcIdx, rawTC := range tcs {
						tc, ok := rawTC.(map[string]any)
						if !ok {
							continue
						}
						tcID, _ := tc["id"].(string)
						if tcID == "" {
							tcID = fmt.Sprintf("toolu_%d_%d", idx, tcIdx)
						}
						fn, _ := tc["function"].(map[string]any)
						fnName, _ := fn["name"].(string)
						fnArgs, _ := fn["arguments"].(string)
						inputObj := parseToolArgsToObject(fnArgs)
						blocks = append(blocks, map[string]any{
							"type":  "tool_use",
							"id":    tcID,
							"name":  fnName,
							"input": inputObj,
						})
					}
				}
				if len(blocks) == 0 {
					blocks = []map[string]any{{"type": "text", "text": ""}}
				}
				rawMsgs = append(rawMsgs, anthMsg{role: "assistant", blocks: blocks})
			case "tool":
				callID, _ := m["tool_call_id"].(string)
				block := map[string]any{
					"type":        "tool_result",
					"tool_use_id": callID,
					"content":     openAIToolContentToAnthropic(m["content"]),
				}
				rawMsgs = append(rawMsgs, anthMsg{role: "user", blocks: []map[string]any{block}})
			}
		}
	}

	// Coalesce adjacent same-role messages (e.g. consecutive tool results) so roles strictly alternate.
	merged := make([]map[string]any, 0, len(rawMsgs))
	for _, m := range rawMsgs {
		if n := len(merged); n > 0 && merged[n-1]["role"] == m.role {
			prevBlocks := merged[n-1]["content"].([]map[string]any)
			merged[n-1]["content"] = append(prevBlocks, m.blocks...)
			continue
		}
		merged = append(merged, map[string]any{
			"role":    m.role,
			"content": m.blocks,
		})
	}

	if len(sysParts) > 0 {
		out["system"] = strings.Join(sysParts, "\n\n")
	}
	out["messages"] = merged

	maxTokens := int64(4096)
	if v, ok := numToInt64(payload["max_tokens"]); ok && v > 0 {
		maxTokens = v
	} else if v, ok := numToInt64(payload["max_completion_tokens"]); ok && v > 0 {
		maxTokens = v
	}
	out["max_tokens"] = maxTokens

	if v, exists := payload["temperature"]; exists && v != nil {
		out["temperature"] = v
	}
	if v, exists := payload["top_p"]; exists && v != nil {
		out["top_p"] = v
	}
	if stop := convertOpenAIStopToAnthropic(payload["stop"]); len(stop) > 0 {
		out["stop_sequences"] = stop
	}
	if stream, ok := payload["stream"].(bool); ok && stream {
		out["stream"] = true
	}

	if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
		anthTools := make([]map[string]any, 0, len(tools))
		for _, raw := range tools {
			t, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			fn, ok := t["function"].(map[string]any)
			if !ok {
				continue
			}
			name, _ := fn["name"].(string)
			if name == "" {
				continue
			}
			schema := fn["parameters"]
			if schema == nil {
				schema = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			item := map[string]any{
				"name":         name,
				"input_schema": schema,
			}
			if desc, _ := fn["description"].(string); desc != "" {
				item["description"] = desc
			}
			anthTools = append(anthTools, item)
		}
		if len(anthTools) > 0 {
			out["tools"] = anthTools
			if tc := convertOpenAIToolChoiceToAnthropic(payload["tool_choice"]); tc != nil {
				out["tool_choice"] = tc
			}
		}
	}

	return json.Marshal(out)
}

func openAIContentToAnthropicBlocks(content any) []map[string]any {
	switch c := content.(type) {
	case string:
		return []map[string]any{{"type": "text", "text": c}}
	case []any:
		blocks := make([]map[string]any, 0, len(c))
		for _, raw := range c {
			p, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			pt, _ := p["type"].(string)
			switch pt {
			case "text", "input_text":
				if txt, ok := p["text"].(string); ok {
					blocks = append(blocks, map[string]any{"type": "text", "text": txt})
				}
			case "file":
				file, _ := p["file"].(map[string]any)
				dataURL, _ := file["file_data"].(string)
				const prefix = "data:application/pdf;base64,"
				if data, ok := strings.CutPrefix(dataURL, prefix); ok && data != "" {
					block := map[string]any{"type": "document", "source": map[string]any{
						"type": "base64", "media_type": "application/pdf", "data": data,
					}}
					if name, _ := file["filename"].(string); name != "" {
						block["title"] = name
					}
					blocks = append(blocks, block)
				}
			case "image_url":
				var urlStr string
				switch img := p["image_url"].(type) {
				case string:
					urlStr = img
				case map[string]any:
					urlStr, _ = img["url"].(string)
				}
				if b := imageURLToAnthropicBlock(urlStr); b != nil {
					blocks = append(blocks, b)
				}
			}
		}
		return blocks
	default:
		return nil
	}
}

func openAIToolContentToAnthropic(content any) any {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		blocks := openAIContentToAnthropicBlocks(c)
		if len(blocks) > 0 {
			return blocks
		}
		raw, _ := json.Marshal(c)
		return string(raw)
	case nil:
		return ""
	default:
		raw, _ := json.Marshal(c)
		return string(raw)
	}
}

func imageURLToAnthropicBlock(rawURL string) map[string]any {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	if strings.HasPrefix(rawURL, "data:") {
		rest := strings.TrimPrefix(rawURL, "data:")
		semi := strings.Index(rest, ";base64,")
		if semi > 0 {
			mediaType := rest[:semi]
			data := rest[semi+len(";base64,"):]
			return map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": mediaType,
					"data":       data,
				},
			}
		}
	}
	return map[string]any{
		"type": "image",
		"source": map[string]any{
			"type": "url",
			"url":  rawURL,
		},
	}
}

func convertOpenAIStopToAnthropic(stop any) []string {
	switch s := stop.(type) {
	case string:
		if s != "" {
			return []string{s}
		}
	case []any:
		var out []string
		for _, item := range s {
			if str, ok := item.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

func convertOpenAIToolChoiceToAnthropic(tc any) map[string]any {
	switch v := tc.(type) {
	case string:
		switch v {
		case "auto":
			return map[string]any{"type": "auto"}
		case "required":
			return map[string]any{"type": "any"}
		case "none":
			return map[string]any{"type": "none"}
		}
	case map[string]any:
		if fn, ok := v["function"].(map[string]any); ok {
			if name, _ := fn["name"].(string); name != "" {
				return map[string]any{"type": "tool", "name": name}
			}
		}
	}
	return nil
}

func translateAnthropicToOpenAIChatResponse(raw []byte, requestedModel string) ([]byte, llmUsageCounts, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, llmUsageCounts{}, err
	}
	usageCounts := extractUsageFromMap(doc)

	id, _ := doc["id"].(string)
	if id == "" {
		id = "chatcmpl-" + uuid.NewString()
	} else if !strings.HasPrefix(id, "chatcmpl-") {
		id = "chatcmpl-" + strings.TrimPrefix(id, "msg_")
	}
	model := requestedModel
	if model == "" {
		model, _ = doc["model"].(string)
	}

	var textParts []string
	var thinkingParts []string
	var toolCalls []map[string]any
	if blocks, ok := doc["content"].([]any); ok {
		for idx, rawBlk := range blocks {
			blk, ok := rawBlk.(map[string]any)
			if !ok {
				continue
			}
			bt, _ := blk["type"].(string)
			switch bt {
			case "text":
				if txt, _ := blk["text"].(string); txt != "" {
					textParts = append(textParts, txt)
				}
			case "thinking":
				if th, _ := blk["thinking"].(string); th != "" {
					thinkingParts = append(thinkingParts, th)
				}
			case "tool_use":
				tcID, _ := blk["id"].(string)
				if tcID == "" {
					tcID = fmt.Sprintf("call_%d", idx+1)
				}
				name, _ := blk["name"].(string)
				argsJSON := marshalToolInputToString(blk["input"])
				toolCalls = append(toolCalls, map[string]any{
					"id":   tcID,
					"type": "function",
					"function": map[string]any{
						"name":      name,
						"arguments": argsJSON,
					},
				})
			}
		}
	}

	msg := map[string]any{
		"role": "assistant",
	}
	textStr := strings.Join(textParts, "")
	if textStr == "" && len(toolCalls) > 0 {
		msg["content"] = nil
	} else {
		msg["content"] = textStr
	}
	if len(thinkingParts) > 0 {
		msg["reasoning_content"] = strings.Join(thinkingParts, "")
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
	}

	stopReason, _ := doc["stop_reason"].(string)
	finishReason := mapAnthropicStopReasonToOpenAI(stopReason, len(toolCalls) > 0)

	resp := map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{
			{
				"index":         0,
				"message":       msg,
				"finish_reason": finishReason,
			},
		},
	}
	if u := buildOpenAIUsageMap(usageCounts); u != nil {
		resp["usage"] = u
	}

	outBytes, err := json.Marshal(resp)
	return outBytes, usageCounts, err
}

func streamAnthropicToOpenAIChatSSE(body io.Reader, w io.Writer, flusher http.Flusher, requestedModel string) llmUsageCounts {
	var (
		usage           llmUsageCounts
		chunkID         = "chatcmpl-" + uuid.NewString()
		model           = requestedModel
		created         = time.Now().Unix()
		sentRole        bool
		sentFinish      bool
		sentDone        bool
		gotMessageStop  bool
		streamFailed    bool
		hasToolCalls    bool
		nextToolCallIdx int
		toolCallIndices = map[int]int{}
		eventName       string
	)

	emitError := func(errType, errMsg string) {
		if errType == "" {
			errType = "api_error"
		}
		if errMsg == "" {
			errMsg = "upstream stream error"
		}
		b, err := json.Marshal(map[string]any{
			"error": map[string]any{
				"message": errMsg,
				"type":    errType,
			},
		})
		if err != nil {
			return
		}
		_, _ = io.WriteString(w, "data: "+string(b)+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}

	emitChunk := func(choices []map[string]any, u map[string]any) {
		chunk := map[string]any{
			"id":      chunkID,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": choices,
		}
		if u != nil {
			chunk["usage"] = u
		}
		b, err := json.Marshal(chunk)
		if err != nil {
			return
		}
		_, _ = io.WriteString(w, "data: "+string(b)+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}

	emitFinishAndDone := func() {
		if sentDone {
			return
		}
		sentDone = true
		if !sentFinish {
			sentFinish = true
			fr := "stop"
			if hasToolCalls {
				fr = "tool_calls"
			}
			emitChunk([]map[string]any{
				{"index": 0, "delta": map[string]any{}, "finish_reason": fr},
			}, nil)
		}
		if u := buildOpenAIUsageMap(usage); u != nil {
			emitChunk([]map[string]any{}, u)
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}

	ensureRoleChunk := func() {
		if sentRole {
			return
		}
		sentRole = true
		emitChunk([]map[string]any{
			{"index": 0, "delta": map[string]any{"role": "assistant"}, "finish_reason": nil},
		}, nil)
	}

	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if raw == "" {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			continue
		}
		usage.merge(extractUsageFromMap(doc))

		evType, _ := doc["type"].(string)
		if evType == "" || eventName == "error" {
			if eventName != "" {
				evType = eventName
			}
		}

		switch evType {
		case "message_start":
			if msg, ok := doc["message"].(map[string]any); ok {
				if id, _ := msg["id"].(string); id != "" {
					chunkID = "chatcmpl-" + strings.TrimPrefix(id, "msg_")
				}
				if model == "" {
					if m, _ := msg["model"].(string); m != "" {
						model = m
					}
				}
			}
			ensureRoleChunk()

		case "content_block_start":
			ensureRoleChunk()
			idx64, _ := numToInt64(doc["index"])
			idx := int(idx64)
			blk, _ := doc["content_block"].(map[string]any)
			bt, _ := blk["type"].(string)
			switch bt {
			case "tool_use":
				hasToolCalls = true
				tcIdx := nextToolCallIdx
				nextToolCallIdx++
				toolCallIndices[idx] = tcIdx
				tcID, _ := blk["id"].(string)
				if tcID == "" {
					tcID = fmt.Sprintf("call_%d", tcIdx+1)
				}
				name, _ := blk["name"].(string)
				emitChunk([]map[string]any{
					{
						"index": 0,
						"delta": map[string]any{
							"tool_calls": []map[string]any{
								{
									"index": tcIdx,
									"id":    tcID,
									"type":  "function",
									"function": map[string]any{
										"name":      name,
										"arguments": "",
									},
								},
							},
						},
						"finish_reason": nil,
					},
				}, nil)
			case "text":
				if txt, _ := blk["text"].(string); txt != "" {
					emitChunk([]map[string]any{
						{"index": 0, "delta": map[string]any{"content": txt}, "finish_reason": nil},
					}, nil)
				}
			case "thinking":
				if th, _ := blk["thinking"].(string); th != "" {
					emitChunk([]map[string]any{
						{"index": 0, "delta": map[string]any{"reasoning_content": th}, "finish_reason": nil},
					}, nil)
				}
			}

		case "content_block_delta":
			ensureRoleChunk()
			idx64, _ := numToInt64(doc["index"])
			idx := int(idx64)
			delta, _ := doc["delta"].(map[string]any)
			dt, _ := delta["type"].(string)
			switch dt {
			case "text_delta":
				if txt, _ := delta["text"].(string); txt != "" {
					emitChunk([]map[string]any{
						{"index": 0, "delta": map[string]any{"content": txt}, "finish_reason": nil},
					}, nil)
				}
			case "thinking_delta":
				if th, _ := delta["thinking"].(string); th != "" {
					emitChunk([]map[string]any{
						{"index": 0, "delta": map[string]any{"reasoning_content": th}, "finish_reason": nil},
					}, nil)
				}
			case "input_json_delta":
				if pj, _ := delta["partial_json"].(string); pj != "" {
					tcIdx, ok := toolCallIndices[idx]
					if !ok {
						tcIdx = nextToolCallIdx
						nextToolCallIdx++
						toolCallIndices[idx] = tcIdx
					}
					hasToolCalls = true
					emitChunk([]map[string]any{
						{
							"index": 0,
							"delta": map[string]any{
								"tool_calls": []map[string]any{
									{
										"index": tcIdx,
										"function": map[string]any{
											"arguments": pj,
										},
									},
								},
							},
							"finish_reason": nil,
						},
					}, nil)
				}
			}

		case "message_delta":
			if delta, ok := doc["delta"].(map[string]any); ok {
				if sr, _ := delta["stop_reason"].(string); sr != "" {
					sentFinish = true
					fr := mapAnthropicStopReasonToOpenAI(sr, hasToolCalls)
					emitChunk([]map[string]any{
						{"index": 0, "delta": map[string]any{}, "finish_reason": fr},
					}, nil)
				}
			}

		case "error":
			streamFailed = true
			var errType, errMsg string
			if errObj, ok := doc["error"].(map[string]any); ok {
				errType, _ = errObj["type"].(string)
				errMsg, _ = errObj["message"].(string)
			} else {
				if t, _ := doc["type"].(string); t != "" && t != "error" {
					errType = t
				}
				errMsg, _ = doc["message"].(string)
			}
			emitError(errType, errMsg)
			return usage

		case "message_stop":
			gotMessageStop = true
			emitFinishAndDone()
		}
	}

	if !streamFailed {
		if err := scanner.Err(); err != nil {
			emitError("api_error", fmt.Sprintf("upstream stream read error: %v", err))
		} else if gotMessageStop || sentFinish {
			emitFinishAndDone()
		} else {
			emitError("api_error", "upstream stream terminated before completion")
		}
	}
	return usage
}

// --- Anthropic Messages -> OpenAI Chat Completions ---

func translateAnthropicToOpenAIChatRequest(payload map[string]any, upstreamModel string) ([]byte, error) {
	out := map[string]any{
		"model": upstreamModel,
	}

	var openAIMsgs []map[string]any
	if sysTxt := extractPlainText(payload["system"]); sysTxt != "" {
		openAIMsgs = append(openAIMsgs, map[string]any{
			"role":    "system",
			"content": sysTxt,
		})
	}

	if msgs, ok := payload["messages"].([]any); ok {
		for idx, raw := range msgs {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			role, _ := m["role"].(string)
			switch role {
			case "user":
				switch c := m["content"].(type) {
				case string:
					openAIMsgs = append(openAIMsgs, map[string]any{
						"role":    "user",
						"content": c,
					})
				case []any:
					var textParts []string
					var mixedParts []map[string]any
					hasNonText := false
					for _, rawBlk := range c {
						blk, ok := rawBlk.(map[string]any)
						if !ok {
							continue
						}
						bt, _ := blk["type"].(string)
						switch bt {
						case "tool_result":
							callID, _ := blk["tool_use_id"].(string)
							toolText, toolImages := extractAnthropicToolResultContent(blk["content"])
							openAIMsgs = append(openAIMsgs, map[string]any{
								"role":         "tool",
								"tool_call_id": callID,
								"content":      toolText,
							})
							if len(toolImages) > 0 {
								hasNonText = true
								if len(mixedParts) == 0 {
									mixedParts = append(mixedParts, map[string]any{
										"type": "text",
										"text": "Image(s) returned by tool result:",
									})
								}
								mixedParts = append(mixedParts, toolImages...)
							}
						case "text":
							txt, _ := blk["text"].(string)
							textParts = append(textParts, txt)
							mixedParts = append(mixedParts, map[string]any{"type": "text", "text": txt})
						case "image":
							if imgPart := anthropicImageBlockToOpenAI(blk); imgPart != nil {
								hasNonText = true
								mixedParts = append(mixedParts, imgPart)
							}
						case "document":
							if file := anthropicPDFToOpenAI(blk); file != nil {
								hasNonText = true
								mixedParts = append(mixedParts, file)
							}
						}
					}
					if len(mixedParts) > 0 {
						if hasNonText {
							openAIMsgs = append(openAIMsgs, map[string]any{
								"role":    "user",
								"content": mixedParts,
							})
						} else {
							openAIMsgs = append(openAIMsgs, map[string]any{
								"role":    "user",
								"content": strings.Join(textParts, "\n"),
							})
						}
					}
				}

			case "assistant":
				switch c := m["content"].(type) {
				case string:
					openAIMsgs = append(openAIMsgs, map[string]any{
						"role":    "assistant",
						"content": c,
					})
				case []any:
					var textParts []string
					var toolCalls []map[string]any
					for blkIdx, rawBlk := range c {
						blk, ok := rawBlk.(map[string]any)
						if !ok {
							continue
						}
						bt, _ := blk["type"].(string)
						switch bt {
						case "text":
							if txt, _ := blk["text"].(string); txt != "" {
								textParts = append(textParts, txt)
							}
						case "tool_use":
							tcID, _ := blk["id"].(string)
							if tcID == "" {
								tcID = fmt.Sprintf("call_%d_%d", idx, blkIdx)
							}
							name, _ := blk["name"].(string)
							argsJSON := marshalToolInputToString(blk["input"])
							toolCalls = append(toolCalls, map[string]any{
								"id":   tcID,
								"type": "function",
								"function": map[string]any{
									"name":      name,
									"arguments": argsJSON,
								},
							})
						}
					}
					assistantMsg := map[string]any{
						"role":    "assistant",
						"content": strings.Join(textParts, ""),
					}
					if len(toolCalls) > 0 {
						assistantMsg["tool_calls"] = toolCalls
					}
					openAIMsgs = append(openAIMsgs, assistantMsg)
				}
			}
		}
	}
	out["messages"] = openAIMsgs

	if v, ok := numToInt64(payload["max_tokens"]); ok && v > 0 {
		out["max_tokens"] = v
	}
	if v, exists := payload["temperature"]; exists && v != nil {
		out["temperature"] = v
	}
	if v, exists := payload["top_p"]; exists && v != nil {
		out["top_p"] = v
	}
	if stop, ok := payload["stop_sequences"].([]any); ok && len(stop) > 0 {
		out["stop"] = stop
	}
	if stream, ok := payload["stream"].(bool); ok && stream {
		out["stream"] = true
		out["stream_options"] = map[string]any{"include_usage": true}
	}

	if tools, ok := payload["tools"].([]any); ok && len(tools) > 0 {
		oaTools := make([]map[string]any, 0, len(tools))
		for _, raw := range tools {
			t, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name, _ := t["name"].(string)
			if name == "" {
				continue
			}
			params := t["input_schema"]
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			fn := map[string]any{
				"name":       name,
				"parameters": params,
			}
			if desc, _ := t["description"].(string); desc != "" {
				fn["description"] = desc
			}
			oaTools = append(oaTools, map[string]any{
				"type":     "function",
				"function": fn,
			})
		}
		if len(oaTools) > 0 {
			out["tools"] = oaTools
			if tc := convertAnthropicToolChoiceToOpenAI(payload["tool_choice"]); tc != nil {
				out["tool_choice"] = tc
			}
		}
	}

	return json.Marshal(out)
}

func extractAnthropicToolResultContent(content any) (string, []map[string]any) {
	items, ok := content.([]any)
	if !ok {
		return extractPlainTextOrJSON(content), nil
	}
	var texts []string
	var images []map[string]any
	for _, raw := range items {
		blk, ok := raw.(map[string]any)
		if !ok {
			if txt := extractPlainTextOrJSON(raw); txt != "" {
				texts = append(texts, txt)
			}
			continue
		}
		bt, _ := blk["type"].(string)
		switch bt {
		case "image":
			if imgPart := anthropicImageBlockToOpenAI(blk); imgPart != nil {
				images = append(images, imgPart)
			}
		case "text":
			if txt, _ := blk["text"].(string); txt != "" {
				texts = append(texts, txt)
			}
		default:
			if txt := extractPlainTextOrJSON(blk); txt != "" {
				texts = append(texts, txt)
			}
		}
	}
	joined := strings.Join(texts, "\n")
	if joined == "" && len(images) > 0 {
		joined = "[image attached below]"
	}
	return joined, images
}

func anthropicPDFToOpenAI(block map[string]any) map[string]any {
	source, _ := block["source"].(map[string]any)
	data, _ := source["data"].(string)
	if source["type"] != "base64" || source["media_type"] != "application/pdf" || data == "" {
		return nil
	}
	name, _ := block["title"].(string)
	if name == "" {
		name = "document.pdf"
	}
	return map[string]any{"type": "file", "file": map[string]any{
		"filename": name, "file_data": "data:application/pdf;base64," + data,
	}}
}

func anthropicImageBlockToOpenAI(blk map[string]any) map[string]any {
	src, ok := blk["source"].(map[string]any)
	if !ok {
		return nil
	}
	st, _ := src["type"].(string)
	switch st {
	case "base64":
		mediaType, _ := src["media_type"].(string)
		if mediaType == "" {
			mediaType = "image/png"
		}
		data, _ := src["data"].(string)
		if data == "" {
			return nil
		}
		return map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": fmt.Sprintf("data:%s;base64,%s", mediaType, data)},
		}
	case "url":
		urlStr, _ := src["url"].(string)
		if urlStr == "" {
			return nil
		}
		return map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": urlStr},
		}
	default:
		return nil
	}
}

func convertAnthropicToolChoiceToOpenAI(tc any) any {
	m, ok := tc.(map[string]any)
	if !ok {
		return nil
	}
	t, _ := m["type"].(string)
	switch t {
	case "auto":
		return "auto"
	case "any":
		return "required"
	case "none":
		return "none"
	case "tool":
		if name, _ := m["name"].(string); name != "" {
			return map[string]any{
				"type":     "function",
				"function": map[string]any{"name": name},
			}
		}
	}
	return nil
}

func translateOpenAIChatToAnthropicResponse(raw []byte, requestedModel string) ([]byte, llmUsageCounts, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, llmUsageCounts{}, err
	}
	usageCounts := extractUsageFromMap(doc)

	id, _ := doc["id"].(string)
	if id == "" {
		id = "msg_" + uuid.NewString()
	} else if !strings.HasPrefix(id, "msg_") {
		id = "msg_" + strings.TrimPrefix(id, "chatcmpl-")
	}
	model := requestedModel
	if model == "" {
		model, _ = doc["model"].(string)
	}

	var blocks []map[string]any
	stopReason := "end_turn"
	if choices, ok := doc["choices"].([]any); ok && len(choices) > 0 {
		if ch, ok := choices[0].(map[string]any); ok {
			msg, _ := ch["message"].(map[string]any)
			if msg != nil {
				reasoning, _ := msg["reasoning_content"].(string)
				if reasoning == "" {
					reasoning, _ = msg["reasoning"].(string)
				}
				if reasoning != "" {
					blocks = append(blocks, map[string]any{
						"type":     "thinking",
						"thinking": reasoning,
					})
				}
				if txt, _ := msg["content"].(string); txt != "" {
					blocks = append(blocks, map[string]any{
						"type": "text",
						"text": txt,
					})
				}
				if tcs, ok := msg["tool_calls"].([]any); ok {
					for idx, rawTC := range tcs {
						tc, ok := rawTC.(map[string]any)
						if !ok {
							continue
						}
						tcID, _ := tc["id"].(string)
						if tcID == "" {
							tcID = fmt.Sprintf("toolu_%d", idx+1)
						}
						fn, _ := tc["function"].(map[string]any)
						name, _ := fn["name"].(string)
						argsStr, _ := fn["arguments"].(string)
						blocks = append(blocks, map[string]any{
							"type":  "tool_use",
							"id":    tcID,
							"name":  name,
							"input": parseToolArgsToObject(argsStr),
						})
					}
				}
			}
			fr, _ := ch["finish_reason"].(string)
			hasTools := msg != nil && lenSlice(msg["tool_calls"]) > 0
			stopReason = mapOpenAIFinishReasonToAnthropic(fr, hasTools)
		}
	}
	if len(blocks) == 0 {
		blocks = []map[string]any{{"type": "text", "text": ""}}
	}

	resp := map[string]any{
		"id":            id,
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"content":       blocks,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage":         buildAnthropicUsageMap(usageCounts),
	}

	outBytes, err := json.Marshal(resp)
	return outBytes, usageCounts, err
}

func streamOpenAIChatToAnthropicSSE(body io.Reader, w io.Writer, flusher http.Flusher, requestedModel string) llmUsageCounts {
	type toolBlockState struct {
		oaIdx       int
		blockIdx    int
		id          string
		name        string
		started     bool
		stopped     bool
		pendingArgs []string
	}
	var (
		usage           llmUsageCounts
		msgID           = "msg_" + uuid.NewString()
		model           = requestedModel
		started         bool
		finished        bool
		nextBlockIdx    int
		activeKind      string
		activeBlockIdx  int
		activeToolOAIdx = -1
		toolBlocks      = map[int]*toolBlockState{}
		stopReason      string
	)

	emitEvent := func(event string, payload map[string]any) {
		b, err := json.Marshal(payload)
		if err != nil {
			return
		}
		_, _ = io.WriteString(w, "event: "+event+"\ndata: "+string(b)+"\n\n")
		if flusher != nil {
			flusher.Flush()
		}
	}

	ensureMessageStart := func() {
		if started {
			return
		}
		started = true
		emitEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id":            msgID,
				"type":          "message",
				"role":          "assistant",
				"model":         model,
				"content":       []any{},
				"stop_reason":   nil,
				"stop_sequence": nil,
				"usage": map[string]any{
					"input_tokens":  0,
					"output_tokens": 0,
				},
			},
		})
	}

	closeActiveBlock := func() {
		if activeKind == "" {
			return
		}
		emitEvent("content_block_stop", map[string]any{
			"type":  "content_block_stop",
			"index": activeBlockIdx,
		})
		if activeKind == "tool_use" {
			if tb := toolBlocks[activeToolOAIdx]; tb != nil {
				tb.stopped = true
			}
		}
		activeKind = ""
		activeToolOAIdx = -1
	}

	// flushBufferedToolBlocks closes any active block and emits all buffered parallel tool calls
	// cleanly as complete start -> delta* -> stop sequences in deterministic OpenAI tool index order.
	flushBufferedToolBlocks := func() {
		closeActiveBlock()
		if len(toolBlocks) == 0 {
			return
		}
		oaIndices := make([]int, 0, len(toolBlocks))
		for oaIdx, tb := range toolBlocks {
			if !tb.started {
				oaIndices = append(oaIndices, oaIdx)
			}
		}
		sort.Ints(oaIndices)
		for _, oaIdx := range oaIndices {
			tb := toolBlocks[oaIdx]
			tb.blockIdx = nextBlockIdx
			nextBlockIdx++
			tb.started = true
			if tb.id == "" {
				tb.id = fmt.Sprintf("toolu_%d", tb.blockIdx+1)
			}
			emitEvent("content_block_start", map[string]any{
				"type":  "content_block_start",
				"index": tb.blockIdx,
				"content_block": map[string]any{
					"type":  "tool_use",
					"id":    tb.id,
					"name":  tb.name,
					"input": map[string]any{},
				},
			})
			for _, argsChunk := range tb.pendingArgs {
				if argsChunk == "" {
					continue
				}
				emitEvent("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": tb.blockIdx,
					"delta": map[string]any{
						"type":         "input_json_delta",
						"partial_json": argsChunk,
					},
				})
			}
			tb.pendingArgs = nil
			emitEvent("content_block_stop", map[string]any{
				"type":  "content_block_stop",
				"index": tb.blockIdx,
			})
			tb.stopped = true
		}
	}

	finishStream := func() {
		if finished {
			return
		}
		finished = true
		ensureMessageStart()
		flushBufferedToolBlocks()
		sr := stopReason
		if sr == "" {
			if len(toolBlocks) > 0 {
				sr = "tool_use"
			} else {
				sr = "end_turn"
			}
		}
		emitEvent("message_delta", map[string]any{
			"type": "message_delta",
			"delta": map[string]any{
				"stop_reason":   sr,
				"stop_sequence": nil,
			},
			"usage": buildAnthropicUsageMap(usage),
		})
		emitEvent("message_stop", map[string]any{
			"type": "message_stop",
		})
	}

	emitStreamError := func(msg string) {
		if finished {
			return
		}
		finished = true
		if started {
			closeActiveBlock()
		}
		if strings.TrimSpace(msg) == "" {
			msg = "upstream stream ended before completion"
		}
		emitEvent("error", map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "api_error",
				"message": msg,
			},
		})
	}

	sawFinishReason := false
	sawUpstreamError := false
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if raw == "" {
			continue
		}
		if raw == "[DONE]" {
			if sawFinishReason {
				finishStream()
			} else if !sawUpstreamError {
				emitStreamError("upstream stream ended before completion")
			}
			return usage
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			continue
		}
		usage.merge(extractUsageFromMap(doc))

		if id, _ := doc["id"].(string); id != "" && !started {
			msgID = "msg_" + strings.TrimPrefix(id, "chatcmpl-")
		}
		if m, _ := doc["model"].(string); m != "" && model == "" {
			model = m
		}

		if errBlk, ok := doc["error"].(map[string]any); ok {
			sawUpstreamError = true
			ensureMessageStart()
			closeActiveBlock()
			msg, _ := errBlk["message"].(string)
			if msg == "" {
				msg = "upstream model error"
			}
			emitEvent("error", map[string]any{
				"type": "error",
				"error": map[string]any{
					"type":    "api_error",
					"message": msg,
				},
			})
			continue
		}

		ensureMessageStart()

		choices, _ := doc["choices"].([]any)
		if len(choices) == 0 {
			continue
		}
		ch, ok := choices[0].(map[string]any)
		if !ok {
			continue
		}
		delta, _ := ch["delta"].(map[string]any)
		if delta != nil {
			reasoning, _ := delta["reasoning_content"].(string)
			if reasoning == "" {
				reasoning, _ = delta["reasoning"].(string)
			}
			if reasoning != "" {
				if activeKind != "thinking" {
					closeActiveBlock()
					activeBlockIdx = nextBlockIdx
					nextBlockIdx++
					activeKind = "thinking"
					emitEvent("content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": activeBlockIdx,
						"content_block": map[string]any{
							"type":     "thinking",
							"thinking": "",
						},
					})
				}
				emitEvent("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": activeBlockIdx,
					"delta": map[string]any{
						"type":     "thinking_delta",
						"thinking": reasoning,
					},
				})
			}

			if txt, _ := delta["content"].(string); txt != "" {
				if activeKind != "text" {
					closeActiveBlock()
					activeBlockIdx = nextBlockIdx
					nextBlockIdx++
					activeKind = "text"
					emitEvent("content_block_start", map[string]any{
						"type":  "content_block_start",
						"index": activeBlockIdx,
						"content_block": map[string]any{
							"type": "text",
							"text": "",
						},
					})
				}
				emitEvent("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": activeBlockIdx,
					"delta": map[string]any{
						"type": "text_delta",
						"text": txt,
					},
				})
			}

			if tcs, ok := delta["tool_calls"].([]any); ok {
				for pos, rawTC := range tcs {
					tc, ok := rawTC.(map[string]any)
					if !ok {
						continue
					}
					oaIdx := pos
					if v, ok := numToInt64(tc["index"]); ok {
						oaIdx = int(v)
					}
					tb := toolBlocks[oaIdx]
					if tb == nil {
						tb = &toolBlockState{oaIdx: oaIdx}
						toolBlocks[oaIdx] = tb
					}
					if id, _ := tc["id"].(string); id != "" {
						tb.id = id
					}
					fn, _ := tc["function"].(map[string]any)
					if name, _ := fn["name"].(string); name != "" {
						tb.name = name
					}
					argsChunk, _ := fn["arguments"].(string)

					if tb.started && !tb.stopped && activeKind == "tool_use" && activeToolOAIdx == oaIdx {
						// Active tool block: stream argument deltas immediately.
						if argsChunk != "" {
							emitEvent("content_block_delta", map[string]any{
								"type":  "content_block_delta",
								"index": tb.blockIdx,
								"delta": map[string]any{
									"type":         "input_json_delta",
									"partial_json": argsChunk,
								},
							})
						}
					} else if !tb.started && activeKind != "tool_use" && tb.name != "" {
						// No tool block currently open: open this tool block live.
						closeActiveBlock()
						tb.blockIdx = nextBlockIdx
						nextBlockIdx++
						tb.started = true
						if tb.id == "" {
							tb.id = fmt.Sprintf("toolu_%d", tb.blockIdx+1)
						}
						activeKind = "tool_use"
						activeBlockIdx = tb.blockIdx
						activeToolOAIdx = oaIdx
						emitEvent("content_block_start", map[string]any{
							"type":  "content_block_start",
							"index": tb.blockIdx,
							"content_block": map[string]any{
								"type":  "tool_use",
								"id":    tb.id,
								"name":  tb.name,
								"input": map[string]any{},
							},
						})
						for _, pending := range tb.pendingArgs {
							if pending == "" {
								continue
							}
							emitEvent("content_block_delta", map[string]any{
								"type":  "content_block_delta",
								"index": tb.blockIdx,
								"delta": map[string]any{
									"type":         "input_json_delta",
									"partial_json": pending,
								},
							})
						}
						tb.pendingArgs = nil
						if argsChunk != "" {
							emitEvent("content_block_delta", map[string]any{
								"type":  "content_block_delta",
								"index": tb.blockIdx,
								"delta": map[string]any{
									"type":         "input_json_delta",
									"partial_json": argsChunk,
								},
							})
						}
					} else if !tb.started {
						// Another tool block is still open (parallel interleaved tool calls) or name
						// has not arrived yet: buffer deltas instead of prematurely closing the active block.
						if argsChunk != "" {
							tb.pendingArgs = append(tb.pendingArgs, argsChunk)
						}
					}
					// If tb.stopped is already true, ignore late deltas rather than emitting
					// invalid content_block_delta events for a stopped Anthropic block index.
				}
			}
		}

		if fr, _ := ch["finish_reason"].(string); fr != "" {
			sawFinishReason = true
			stopReason = mapOpenAIFinishReasonToAnthropic(fr, len(toolBlocks) > 0)
			flushBufferedToolBlocks()
		}
	}

	if scanErr := scanner.Err(); scanErr != nil {
		emitStreamError(fmt.Sprintf("upstream stream interrupted: %v", scanErr))
		return usage
	}
	if sawUpstreamError {
		return usage
	}
	if !sawFinishReason {
		emitStreamError("upstream stream ended before completion")
		return usage
	}
	finishStream()
	return usage
}

// --- Shared translation helpers ---

func extractPlainText(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case []any:
		var parts []string
		for _, raw := range c {
			if m, ok := raw.(map[string]any); ok {
				if txt, _ := m["text"].(string); txt != "" {
					parts = append(parts, txt)
				}
			}
		}
		return strings.Join(parts, "\n\n")
	default:
		return ""
	}
}

func extractPlainTextOrJSON(content any) string {
	switch c := content.(type) {
	case string:
		return c
	case nil:
		return ""
	case []any:
		var parts []string
		allText := true
		for _, raw := range c {
			m, ok := raw.(map[string]any)
			if !ok {
				allText = false
				continue
			}
			if t, _ := m["type"].(string); t == "text" {
				if txt, ok := m["text"].(string); ok {
					parts = append(parts, txt)
					continue
				}
			}
			allText = false
		}
		if allText && len(parts) > 0 {
			return strings.Join(parts, "\n")
		}
		raw, _ := json.Marshal(c)
		return string(raw)
	default:
		raw, _ := json.Marshal(c)
		return string(raw)
	}
}

func parseToolArgsToObject(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && obj != nil {
		return obj
	}
	return map[string]any{"raw": raw}
}

func marshalToolInputToString(input any) string {
	if input == nil {
		return "{}"
	}
	if s, ok := input.(string); ok {
		if strings.TrimSpace(s) == "" {
			return "{}"
		}
		return s
	}
	b, err := json.Marshal(input)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return "{}"
	}
	return string(b)
}

func mapAnthropicStopReasonToOpenAI(stopReason string, hasTools bool) string {
	switch stopReason {
	case "end_turn", "stop_sequence", "pause_turn":
		return "stop"
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default:
		if hasTools {
			return "tool_calls"
		}
		return "stop"
	}
}

func mapOpenAIFinishReasonToAnthropic(finishReason string, hasTools bool) string {
	switch finishReason {
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	case "content_filter":
		return "refusal"
	default:
		if hasTools {
			return "tool_use"
		}
		return "end_turn"
	}
}

func buildOpenAIUsageMap(u llmUsageCounts) map[string]any {
	if u.InputTokens == nil && u.OutputTokens == nil && u.ReasoningTokens == nil && u.CachedTokens == nil {
		return nil
	}
	var inVal, outVal int64
	if u.InputTokens != nil {
		inVal = *u.InputTokens
	}
	if u.OutputTokens != nil {
		outVal = *u.OutputTokens
	}
	res := map[string]any{
		"prompt_tokens":     inVal,
		"completion_tokens": outVal,
		"total_tokens":      inVal + outVal,
	}
	if u.CachedTokens != nil && *u.CachedTokens > 0 {
		res["prompt_tokens_details"] = map[string]any{
			"cached_tokens": *u.CachedTokens,
		}
	}
	if u.ReasoningTokens != nil && *u.ReasoningTokens > 0 {
		res["completion_tokens_details"] = map[string]any{
			"reasoning_tokens": *u.ReasoningTokens,
		}
	}
	return res
}

func buildAnthropicUsageMap(u llmUsageCounts) map[string]any {
	var inVal, outVal int64
	if u.InputTokens != nil {
		inVal = *u.InputTokens
	}
	if u.OutputTokens != nil {
		outVal = *u.OutputTokens
	}
	var cachedVal int64
	if u.CachedTokens != nil && *u.CachedTokens > 0 {
		cachedVal = *u.CachedTokens
		if inVal >= cachedVal {
			inVal -= cachedVal
		}
	}
	res := map[string]any{
		"input_tokens":  inVal,
		"output_tokens": outVal,
	}
	if cachedVal > 0 {
		res["cache_read_input_tokens"] = cachedVal
	}
	return res
}

func lenSlice(v any) int {
	if s, ok := v.([]any); ok {
		return len(s)
	}
	return 0
}
