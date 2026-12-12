package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const maxModelBody = 32 << 20

type modelTurn struct {
	span             trace.SpanContext
	turnInstructions string
	quoted           string
	mu               sync.Mutex
	lastModel        trace.Span
	finalAnswer      string
	closed           bool
	lastInputTokens  int
	lastOutputTokens int
	lastModelName    string
	hasUsage         bool
}

func (turn *modelTurn) recordUsage(inputTokens, outputTokens int, model string) {
	if turn == nil {
		return
	}
	turn.mu.Lock()
	defer turn.mu.Unlock()
	turn.lastInputTokens = max(inputTokens, 0)
	turn.lastOutputTokens = max(outputTokens, 0)
	if trimmed := strings.TrimSpace(model); trimmed != "" {
		turn.lastModelName = trimmed
	}
	turn.hasUsage = true
}

func (turn *modelTurn) latestUsage() (inputTokens, outputTokens, occupiedTokens int, model string, ok bool) {
	if turn == nil {
		return 0, 0, 0, "", false
	}
	turn.mu.Lock()
	defer turn.mu.Unlock()
	if !turn.hasUsage {
		return 0, 0, 0, "", false
	}
	return turn.lastInputTokens, turn.lastOutputTokens, turn.lastInputTokens + turn.lastOutputTokens, turn.lastModelName, true
}

func (turn *modelTurn) finishModel(answer string, limit int) {
	turn.mu.Lock()
	defer turn.mu.Unlock()
	if answer != "" {
		turn.finalAnswer = answer
	}
	turn.flushModel(answer, limit)
}

func (turn *modelTurn) closeModel() {
	turn.mu.Lock()
	defer turn.mu.Unlock()
	turn.closed = true
	turn.flushModel("", 0)
}

func (turn *modelTurn) flushModel(answer string, limit int) {
	if turn.lastModel == nil {
		return
	}
	span := turn.lastModel
	if answer != "" {
		setTurnTrace(span, "output", "assistant", answer, limit)
		setTraceJSON(span, "langfuse.observation.output", []traceMessage{
			{"assistant", []map[string]any{{"type": "text", "content": answer}}},
		}, limit)
	}
	span.End()
	turn.lastModel = nil
}

func (turn *modelTurn) awaitModelOutput(span trace.Span, limit int) {
	turn.mu.Lock()
	defer turn.mu.Unlock()
	turn.flushModel("", 0)
	turn.lastModel = span
	if turn.closed || turn.finalAnswer != "" {
		turn.flushModel(turn.finalAnswer, limit)
	}
}

type modelContextProxy struct {
	address string
	turn    atomic.Pointer[modelTurn]
}

func startModelContextProxy(upstream, api string, captureBytes int) (*modelContextProxy, error) {
	target, err := url.Parse(upstream)
	if err != nil || target.Hostname() == "" || target.User != nil || target.RawQuery != "" || target.ForceQuery ||
		target.Fragment != "" || (target.Scheme != "http" && target.Scheme != "https") {
		return nil, fmt.Errorf("model context proxy requires a direct HTTP(S) base URL")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	local := &modelContextProxy{address: "http://" + listener.Addr().String()}
	bridge := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			otel.GetTextMapPropagator().Inject(r.Out.Context(), propagation.HeaderCarrier(r.Out.Header))
		},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn := local.turn.Load()
		if turn != nil {
			r = r.WithContext(trace.ContextWithSpanContext(r.Context(), turn.span))
			if r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				rewriteModelRequest(r, api, turn.turnInstructions, turn.quoted)
			}
		}
		if api == "openai-completions" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions") {
			if captureBytes > 0 {
				traceChatRequest(w, r, bridge, captureBytes, turn)
			} else {
				observeModelUsage(w, r, bridge, api, turn)
			}
			return
		}
		if r.Method == http.MethodPost && supportsModelContext(api) && turn != nil {
			observeModelUsage(w, r, bridge, api, turn)
			return
		}
		bridge.ServeHTTP(w, r)
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return local, nil
}

func rewriteModelRequest(r *http.Request, api, turnInstructions, quoted string) {
	original := r.Body
	data, err := io.ReadAll(io.LimitReader(original, maxModelBody+1))
	if err != nil || len(data) > maxModelBody {
		r.Body = &prefixedBody{Reader: io.MultiReader(bytes.NewReader(data), original), Closer: original}
		return
	}
	original.Close()
	if rewritten, ok := applyModelSystemInstructions(data, api, turnInstructions, quoted); ok {
		data = rewritten
		r.ContentLength = int64(len(data))
		r.Header.Del("Content-Length")
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
}

type prefixedBody struct {
	io.Reader
	io.Closer
}

func systemContext(data []byte, api, quoted string) ([]byte, bool) {
	return applyModelSystemInstructions(data, api, "", quoted)
}

func applyModelSystemInstructions(data []byte, api, turnInstructions, quoted string) ([]byte, bool) {
	trimmedTurn := strings.TrimSpace(turnInstructions)
	trimmedQuoted := strings.TrimSpace(quoted)
	if trimmedTurn == "" && trimmedQuoted == "" && !bytes.Contains(data, []byte(GuildInstructionsPlaceholder)) {
		return nil, false
	}
	request := make(map[string]json.RawMessage)
	if json.Unmarshal(data, &request) != nil || request == nil {
		return nil, false
	}
	var updated bool
	switch api {
	case "openai-responses":
		updated = updateSystemStringField(request, "instructions", trimmedTurn, trimmedQuoted)
	case "openai-completions":
		var messages []map[string]json.RawMessage
		if json.Unmarshal(request["messages"], &messages) != nil {
			return nil, false
		}
		for _, item := range messages {
			if string(item["role"]) == `"system"` || string(item["role"]) == `"developer"` {
				updated = updateOpenAIMessageContent(item, trimmedTurn, trimmedQuoted)
				break
			}
		}
		if !updated && (trimmedTurn != "" || trimmedQuoted != "") {
			message := map[string]json.RawMessage{"role": []byte(`"system"`)}
			updateSystemStringField(message, "content", trimmedTurn, trimmedQuoted)
			messages = append([]map[string]json.RawMessage{message}, messages...)
			updated = true
		}
		if updated {
			request["messages"], _ = json.Marshal(messages)
		}
	case "anthropic-messages":
		updated = updateAnthropicSystemField(request, trimmedTurn, trimmedQuoted)
	}
	if !updated {
		return nil, false
	}
	output, err := json.Marshal(request)
	return output, err == nil
}

func updateSystemStringField(doc map[string]json.RawMessage, key, turnInstructions, quoted string) bool {
	var prior string
	if raw := doc[key]; len(raw) != 0 && json.Unmarshal(raw, &prior) != nil {
		return false
	}
	next := applyTurnInstructionsText(prior, turnInstructions)
	if quoted != "" {
		if strings.TrimSpace(next) != "" {
			next = strings.TrimRight(next, "\n") + "\n\n" + quoted
		} else {
			next = quoted
		}
	}
	if next == prior && len(doc[key]) != 0 {
		return false
	}
	doc[key], _ = json.Marshal(next)
	return true
}

func updateOpenAIMessageContent(item map[string]json.RawMessage, turnInstructions, quoted string) bool {
	if updateSystemStringField(item, "content", turnInstructions, quoted) {
		return true
	}
	var parts []map[string]any
	if json.Unmarshal(item["content"], &parts) != nil {
		return false
	}
	replaced := false
	changed := false
	for _, part := range parts {
		if text, ok := part["text"].(string); ok && strings.Contains(text, GuildInstructionsPlaceholder) {
			part["text"] = applyTurnInstructionsText(text, turnInstructions)
			replaced = true
			changed = true
		}
	}
	if !replaced && turnInstructions != "" {
		parts = append(parts, map[string]any{"type": "text", "text": turnInstructions})
		changed = true
	}
	if quoted != "" {
		parts = append(parts, map[string]any{"type": "text", "text": quoted})
		changed = true
	}
	if !changed {
		return false
	}
	item["content"], _ = json.Marshal(parts)
	return true
}

func updateAnthropicSystemField(request map[string]json.RawMessage, turnInstructions, quoted string) bool {
	if updateSystemStringField(request, "system", turnInstructions, quoted) {
		return true
	}
	var blocks []map[string]any
	if json.Unmarshal(request["system"], &blocks) != nil {
		return false
	}
	replaced := false
	changed := false
	out := make([]map[string]any, 0, len(blocks)+2)
	for _, block := range blocks {
		if text, ok := block["text"].(string); ok && strings.Contains(text, GuildInstructionsPlaceholder) {
			next := applyTurnInstructionsText(text, turnInstructions)
			replaced = true
			changed = true
			if next == "" {
				continue
			}
			block["text"] = next
		}
		out = append(out, block)
	}
	if !replaced && turnInstructions != "" {
		out = append(out, map[string]any{"type": "text", "text": turnInstructions})
		changed = true
	}
	if quoted != "" {
		out = append(out, map[string]any{"type": "text", "text": quoted})
		changed = true
	}
	if !changed {
		return false
	}
	request["system"], _ = json.Marshal(out)
	return true
}

func supportsModelContext(api string) bool {
	return api == "openai-completions" || api == "openai-responses" || api == "anthropic-messages"
}
