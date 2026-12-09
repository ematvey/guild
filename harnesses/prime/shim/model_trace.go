package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"sort"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

type traceMessage struct {
	Role  string           `json:"role"`
	Parts []map[string]any `json:"parts"`
}

func setTraceJSON(span trace.Span, key string, value any, limit int) bool {
	if limit <= 0 {
		return false
	}
	payload, err := json.Marshal(value)
	if err == nil && len(payload) <= limit {
		span.SetAttributes(attribute.String(key, string(payload)))
		return true
	}
	return false
}

func setTurnTrace(span trace.Span, direction, role, text string, limit int) {
	if text != "" {
		setTraceJSON(span, "gen_ai."+direction+".messages", []traceMessage{{role, []map[string]any{{"type": "text", "content": text}}}}, limit)
	}
}

type modelToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func (tool modelToolCall) part() map[string]any {
	return map[string]any{"type": "tool_call", "id": tool.ID, "name": tool.Function.Name, "arguments": tool.Function.Arguments}
}

func traceChatRequest(w http.ResponseWriter, r *http.Request, proxy *httputil.ReverseProxy, limit int, turn *modelTurn) {
	ctx, span := otel.Tracer("kagent.prime").Start(r.Context(), "chat",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("gen_ai.operation.name", "chat")))
	held := turn != nil && limit > 0 && span.IsRecording()
	if held {
		turn.awaitModelOutput(span, limit)
	} else {
		defer span.End()
	}
	r = r.WithContext(ctx)
	if limit <= 0 || !span.IsRecording() {
		observeModelUsage(w, r, proxy, "openai-completions", turn)
		return
	}

	original := r.Body
	readLimit := max(limit, 1<<20)
	data, err := io.ReadAll(io.LimitReader(original, int64(readLimit)+1))
	r.Body = &prefixedBody{Reader: io.MultiReader(bytes.NewReader(data), original), Closer: original}
	if err == nil && len(data) <= readLimit {
		traceChatInput(span, data, limit)
	}
	// Prime's HTTP client advertises gzip. Ask for an uncompressed stream
	// when observing it so the same bytes can be forwarded and parsed.
	r.Header.Set("Accept-Encoding", "identity")
	observed := *proxy
	var encoding string
	succeeded := false
	var capture cappedModelCapture
	capture.limit = max(limit, 256<<10)
	observed.ModifyResponse = func(response *http.Response) error {
		span.SetAttributes(attribute.Int("http.response.status_code", response.StatusCode))
		if response.StatusCode >= 400 {
			span.SetStatus(codes.Error, "model request failed")
		}
		if response.StatusCode == http.StatusOK {
			encoding = response.Header.Get("Content-Encoding")
			succeeded = true
			response.Body = &prefixedBody{Reader: io.TeeReader(response.Body, &capture), Closer: response.Body}
		}
		return nil
	}
	observed.ServeHTTP(w, r)
	data = capture.Bytes()
	if strings.EqualFold(encoding, "gzip") {
		data = decodeChatCapture(data, capture.limit)
	}
	hasOutput := traceChatOutputWithTurn(span, data, limit, turn)
	if held && (!succeeded || hasOutput) {
		turn.finishModel("", limit)
	}
}

func decodeChatCapture(data []byte, limit int) []byte {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	defer reader.Close()
	// A capped capture may end mid-stream. Keep complete SSE frames from
	// its decoded prefix, including when the footer was outside the cap.
	decoded, _ := io.ReadAll(io.LimitReader(reader, int64(limit)))
	return decoded
}

func traceChatInput(span trace.Span, data []byte, limit int) {
	var request struct {
		Model    string `json:"model"`
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCalls  []modelToolCall `json:"tool_calls"`
			ToolCallID string          `json:"tool_call_id"`
		} `json:"messages"`
		Tools []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(data, &request) != nil {
		return
	}
	span.SetName("chat " + request.Model)
	span.SetAttributes(attribute.String("gen_ai.request.model", request.Model))
	messages := make([]traceMessage, 0, len(request.Messages))
	var system []map[string]any
	for _, message := range request.Messages {
		parts := make([]map[string]any, 0, 1+len(message.ToolCalls))
		var text string
		switch {
		case json.Unmarshal(message.Content, &text) == nil && text != "":
			if message.Role == "tool" {
				parts = append(parts, map[string]any{"type": "tool_call_response", "id": message.ToolCallID, "response": text})
			} else {
				parts = append(parts, map[string]any{"type": "text", "content": text})
			}
		case len(message.Content) > 0:
			var content []struct{ Type, Text string }
			if json.Unmarshal(message.Content, &content) == nil {
				for _, part := range content {
					if part.Type == "text" && part.Text != "" {
						parts = append(parts, map[string]any{"type": "text", "content": part.Text})
					}
				}
			}
		}
		for _, tool := range message.ToolCalls {
			parts = append(parts, tool.part())
		}
		if message.Role == "system" || message.Role == "developer" {
			system = append(system, parts...)
		}
		if len(parts) > 0 {
			messages = append(messages, traceMessage{message.Role, parts})
		}
	}
	// Preserve the recent turn when system instructions or tool history
	// exceed the configured attribute budget. Capture them separately below.
	visible := map[string]any{"messages": messages, "tools": request.Tools}
	for len(messages) > 0 {
		payload, _ := json.Marshal(visible)
		if len(payload) <= limit {
			break
		}
		if _, hasTools := visible["tools"]; hasTools {
			delete(visible, "tools")
		} else {
			messages = messages[1:]
			visible["messages"] = messages
		}
	}
	setTraceJSON(span, "gen_ai.input.messages", messages, limit)
	setTraceJSON(span, "langfuse.observation.input", visible, limit)
	if len(system) > 0 {
		setTraceJSON(span, "gen_ai.system_instructions", system, limit)
	}
	if len(request.Tools) > 0 {
		setTraceJSON(span, "gen_ai.tool.definitions", request.Tools, limit)
	}
}

type cappedModelCapture struct {
	bytes.Buffer
	limit int
}

func (b *cappedModelCapture) Write(p []byte) (int, error) {
	n := min(len(p), b.limit-b.Len())
	_, _ = b.Buffer.Write(p[:n])
	return len(p), nil
}

func traceChatOutput(span trace.Span, data []byte, limit int) bool {
	return traceChatOutputWithTurn(span, data, limit, nil)
}

func traceChatOutputWithTurn(span trace.Span, data []byte, limit int, turn *modelTurn) bool {
	var text strings.Builder
	var lastModel string
	tools := map[int]modelToolCall{}
	consume := func(payload []byte) {
		var chunk struct {
			Model   string `json:"model"`
			Choices []struct {
				Index int `json:"index"`
				Delta struct {
					Content   string          `json:"content"`
					ToolCalls []modelToolCall `json:"tool_calls"`
				} `json:"delta"`
				Message struct {
					Content   string          `json:"content"`
					ToolCalls []modelToolCall `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
			Usage *struct {
				Input  int `json:"prompt_tokens"`
				Output int `json:"completion_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(payload, &chunk) != nil {
			return
		}
		if chunk.Model != "" {
			lastModel = chunk.Model
			span.SetAttributes(attribute.String("gen_ai.response.model", chunk.Model))
		}
		if chunk.Usage != nil {
			span.SetAttributes(attribute.Int("gen_ai.usage.input_tokens", chunk.Usage.Input), attribute.Int("gen_ai.usage.output_tokens", chunk.Usage.Output))
			if turn != nil && (chunk.Usage.Input > 0 || chunk.Usage.Output > 0) {
				turn.recordUsage(chunk.Usage.Input, chunk.Usage.Output, lastModel)
			}
		}
		for _, choice := range chunk.Choices {
			if choice.Index != 0 {
				continue
			}
			text.WriteString(choice.Delta.Content)
			text.WriteString(choice.Message.Content)
			for _, delta := range append(choice.Delta.ToolCalls, choice.Message.ToolCalls...) {
				call := tools[delta.Index]
				if delta.ID != "" {
					call.ID = delta.ID
				}
				if call.Function.Name == "" && delta.Function.Name != "" {
					call.Function.Name = delta.Function.Name
				}
				call.Function.Arguments += delta.Function.Arguments
				tools[delta.Index] = call
			}
		}
	}
	if json.Valid(data) {
		consume(data)
	} else {
		scanner := bufio.NewScanner(bytes.NewReader(data))
		scanner.Buffer(make([]byte, 4096), len(data)+1)
		for scanner.Scan() {
			if frame, found := bytes.CutPrefix(scanner.Bytes(), []byte("data:")); found {
				consume(bytes.TrimSpace(frame))
			}
		}
	}
	parts := make([]map[string]any, 0, 1+len(tools))
	if text.Len() > 0 {
		parts = append(parts, map[string]any{"type": "text", "content": text.String()})
	}
	indexes := make([]int, 0, len(tools))
	for index := range tools {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		parts = append(parts, tools[index].part())
	}
	if len(parts) > 0 {
		messages := []traceMessage{{"assistant", parts}}
		setTraceJSON(span, "gen_ai.output.messages", messages, limit)
		return setTraceJSON(span, "langfuse.observation.output", messages, limit)
	}
	return false
}
