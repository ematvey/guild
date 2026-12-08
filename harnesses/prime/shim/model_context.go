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
	span         trace.SpanContext
	quoted       string
	mu           sync.Mutex
	lastModel    trace.Span
	finalAnswer  string
	closed       bool
	modelEndedAt time.Time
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
	span.End(trace.WithTimestamp(turn.modelEndedAt))
	turn.lastModel = nil
}

func (turn *modelTurn) awaitModelOutput(span trace.Span, limit int) {
	turn.mu.Lock()
	defer turn.mu.Unlock()
	turn.flushModel("", 0)
	turn.lastModel = span
	turn.modelEndedAt = time.Now()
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
		if turn := local.turn.Load(); turn != nil {
			r = r.WithContext(trace.ContextWithSpanContext(r.Context(), turn.span))
			if turn.quoted != "" && r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				rewriteModelRequest(r, api, turn.quoted)
			}
		}
		if api == "openai-completions" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions") {
			traceChatRequest(w, r, bridge, captureBytes, local.turn.Load())
			return
		}
		bridge.ServeHTTP(w, r)
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return local, nil
}

func rewriteModelRequest(r *http.Request, api, quoted string) {
	original := r.Body
	data, err := io.ReadAll(io.LimitReader(original, maxModelBody+1))
	if err != nil || len(data) > maxModelBody {
		r.Body = &prefixedBody{Reader: io.MultiReader(bytes.NewReader(data), original), Closer: original}
		return
	}
	original.Close()
	if rewritten, ok := systemContext(data, api, quoted); ok {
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
	request := make(map[string]json.RawMessage)
	if json.Unmarshal(data, &request) != nil || request == nil {
		return nil, false
	}
	var updated bool
	switch api {
	case "openai-responses":
		updated = appendSystemText(request, "instructions", quoted)
	case "openai-completions":
		var messages []map[string]json.RawMessage
		if json.Unmarshal(request["messages"], &messages) != nil {
			return nil, false
		}
		for _, item := range messages {
			if string(item["role"]) == `"system"` || string(item["role"]) == `"developer"` {
				updated = appendSystemText(item, "content", quoted)
				break
			}
		}
		if !updated {
			message := map[string]json.RawMessage{"role": []byte(`"system"`)}
			appendSystemText(message, "content", quoted)
			messages = append([]map[string]json.RawMessage{message}, messages...)
		}
		request["messages"], _ = json.Marshal(messages)
		updated = true
	case "anthropic-messages":
		updated = appendSystemText(request, "system", quoted)
		if !updated {
			var blocks []json.RawMessage
			if json.Unmarshal(request["system"], &blocks) == nil {
				block, _ := json.Marshal(map[string]string{"type": "text", "text": quoted})
				request["system"], _ = json.Marshal(append(blocks, block))
				updated = true
			}
		}
	}
	if !updated {
		return nil, false
	}
	output, err := json.Marshal(request)
	return output, err == nil
}

func appendSystemText(doc map[string]json.RawMessage, key, quoted string) bool {
	var prior string
	if raw := doc[key]; len(raw) != 0 && json.Unmarshal(raw, &prior) != nil {
		return false
	}
	if prior != "" {
		prior += "\n\n"
	}
	doc[key], _ = json.Marshal(prior + quoted)
	return true
}

func supportsModelContext(api string) bool {
	return api == "openai-completions" || api == "openai-responses" || api == "anthropic-messages"
}
