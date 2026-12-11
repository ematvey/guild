package main

import (
	"bytes"
	"compress/gzip"
	"context"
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
)

const (
	// GuildInstructionsPlaceholder is the base_system_prompt placeholder
	// substituted per Turn with StartTurn.turn_instructions.
	GuildInstructionsPlaceholder = "{{GUILD_INSTRUCTIONS}}"

	// DefaultEgressAuthHeader is the non-secret Authorization header value
	// replaced by Substrate atenet-egress with an ES256 ActorJWT.
	DefaultEgressAuthHeader = "placeholder"

	maxModelBodyBytes    = 32 << 20
	maxUsageCaptureBytes = 512 << 10
)

// modelUsage records token metrics observed from a single completed LLM call.
type modelUsage struct {
	InputTokens     int64
	OutputTokens    int64
	CachedTokens    int64
	ReasoningTokens int64
	OccupiedTokens  int32
	Model           string
}

// traceHeaders carries W3C trace context extracted from incoming gRPC metadata
// so outbound HTTP requests to guild-gateway and MCP servers stay linked.
type traceHeaders struct {
	Traceparent string
	Tracestate  string
	RunID       string
}

// modelTurn scopes dynamic per-turn instructions, W3C trace headers, and usage
// observation strictly to a single Turn execution.
type modelTurn struct {
	turnInstructions string
	trace            traceHeaders
	onUsage          func(modelUsage)

	mu        sync.Mutex
	lastUsage modelUsage
	hasUsage  bool
	inFlight  sync.WaitGroup
}

func (t *modelTurn) recordUsage(u modelUsage) {
	if t == nil {
		return
	}
	u.InputTokens = max(u.InputTokens, 0)
	u.OutputTokens = max(u.OutputTokens, 0)
	u.CachedTokens = max(u.CachedTokens, 0)
	u.ReasoningTokens = max(u.ReasoningTokens, 0)
	if u.OccupiedTokens <= 0 {
		u.OccupiedTokens = int32(u.InputTokens + u.OutputTokens)
	}
	u.Model = strings.TrimSpace(u.Model)

	t.mu.Lock()
	if u.Model == "" && t.lastUsage.Model != "" {
		u.Model = t.lastUsage.Model
	}
	t.lastUsage = u
	t.hasUsage = true
	cb := t.onUsage
	t.mu.Unlock()

	if cb != nil {
		cb(u)
	}
}

func (t *modelTurn) latestUsage() (modelUsage, bool) {
	if t == nil {
		return modelUsage{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.hasUsage {
		return modelUsage{}, false
	}
	return t.lastUsage, true
}

func (t *modelTurn) waitInFlight() {
	if t == nil {
		return
	}
	t.inFlight.Wait()
}

type modelProxyTarget struct {
	upstream *url.URL
	api      string
}

// modelContextProxy is a loopback HTTP reverse proxy between prime-agent and
// guild-gateway (/v1/*). It injects Authorization: placeholder, propagates W3C
// traceparent/tracestate, performs per-turn {{GUILD_INSTRUCTIONS}} substitution
// across OpenAI Chat/Responses and Anthropic Messages, and observes token usage
// on every model call.
type modelContextProxy struct {
	listener net.Listener
	server   *http.Server
	address  string

	targetMu sync.RWMutex
	target   modelProxyTarget

	turn atomic.Pointer[modelTurn]
}

func newModelContextProxy(upstream, api string) (*modelContextProxy, error) {
	p := &modelContextProxy{}
	if upstream != "" {
		if err := p.UpdateTarget(upstream, api); err != nil {
			return nil, err
		}
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen model proxy: %w", err)
	}
	p.listener = lis
	p.address = "http://" + lis.Addr().String()
	p.server = &http.Server{
		Handler:           http.HandlerFunc(p.serveHTTP),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = p.server.Serve(lis)
	}()
	return p, nil
}

func (p *modelContextProxy) Address() string {
	return p.address
}

func (p *modelContextProxy) UpdateTarget(upstream, api string) error {
	parsed, err := parseDirectHTTPURL(upstream)
	if err != nil {
		return fmt.Errorf("model proxy target: %w", err)
	}
	if api == "" {
		api = "openai-completions"
	}
	p.targetMu.Lock()
	p.target = modelProxyTarget{upstream: parsed, api: api}
	p.targetMu.Unlock()
	return nil
}

func (p *modelContextProxy) Close(ctx context.Context) error {
	if p == nil || p.server == nil {
		return nil
	}
	return p.server.Shutdown(ctx)
}

func (p *modelContextProxy) SetTurn(turn *modelTurn) {
	if p == nil {
		return
	}
	p.turn.Store(turn)
}

func (p *modelContextProxy) ClearTurn(expected *modelTurn) {
	if p == nil {
		return
	}
	p.turn.CompareAndSwap(expected, nil)
}

func (p *modelContextProxy) currentTarget() modelProxyTarget {
	p.targetMu.RLock()
	defer p.targetMu.RUnlock()
	return p.target
}

func (p *modelContextProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	target := p.currentTarget()
	if target.upstream == nil {
		http.Error(w, "model proxy upstream not configured", http.StatusServiceUnavailable)
		return
	}

	turn := p.turn.Load()
	if turn != nil {
		turn.inFlight.Add(1)
		defer turn.inFlight.Done()
	}

	api := target.api
	if r.Method == http.MethodPost && strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
		turnInstructions := ""
		if turn != nil {
			turnInstructions = turn.turnInstructions
		}
		rewriteModelRequest(r, api, turnInstructions)
	}

	bridge := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target.upstream)
			pr.Out.Host = target.upstream.Host
			// Inject non-secret placeholder Authorization header for Substrate
			// atenet-egress ActorJWT replacement.
			pr.Out.Header.Set("Authorization", DefaultEgressAuthHeader)
			if turn != nil {
				if turn.trace.Traceparent != "" {
					pr.Out.Header.Set("traceparent", turn.trace.Traceparent)
				}
				if turn.trace.Tracestate != "" {
					pr.Out.Header.Set("tracestate", turn.trace.Tracestate)
				}
				if turn.trace.RunID != "" {
					pr.Out.Header.Set("X-Guild-Run-Id", turn.trace.RunID)
				}
			}
		},
	}

	if r.Method == http.MethodPost && supportsModelContext(api) && turn != nil {
		observeModelUsage(w, r, bridge, api, turn)
		return
	}
	bridge.ServeHTTP(w, r)
}

func parseDirectHTTPURL(raw string) (*url.URL, error) {
	target, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || target.Hostname() == "" || target.User != nil ||
		target.RawQuery != "" || target.ForceQuery || target.Fragment != "" ||
		(target.Scheme != "http" && target.Scheme != "https") {
		return nil, fmt.Errorf("direct HTTP(S) base URL required, got %q", raw)
	}
	return target, nil
}

func supportsModelContext(api string) bool {
	return api == "openai-completions" || api == "openai-responses" || api == "anthropic-messages"
}

func rewriteModelRequest(r *http.Request, api, turnInstructions string) {
	original := r.Body
	data, err := io.ReadAll(io.LimitReader(original, maxModelBodyBytes+1))
	if err != nil || len(data) > maxModelBodyBytes {
		r.Body = &prefixedBody{Reader: io.MultiReader(bytes.NewReader(data), original), Closer: original}
		return
	}
	_ = original.Close()
	if rewritten, ok := applyModelSystemInstructions(data, api, turnInstructions); ok {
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

// applyTurnInstructionsText substitutes {{GUILD_INSTRUCTIONS}} or appends
// turnInstructions to base without leaking the raw placeholder.
func applyTurnInstructionsText(base, turnInstructions string) string {
	trimmed := strings.TrimSpace(turnInstructions)
	if strings.Contains(base, GuildInstructionsPlaceholder) {
		out := strings.ReplaceAll(base, GuildInstructionsPlaceholder, trimmed)
		if trimmed == "" {
			for strings.Contains(out, "\n\n\n") {
				out = strings.ReplaceAll(out, "\n\n\n", "\n\n")
			}
			out = strings.TrimSpace(out)
		}
		return out
	}
	if trimmed == "" {
		return base
	}
	if strings.TrimSpace(base) == "" {
		return trimmed
	}
	return strings.TrimRight(base, "\n") + "\n\n" + trimmed
}

// applyModelSystemInstructions rewrites system prompt fields in outbound OpenAI
// Chat Completions, OpenAI Responses, and Anthropic Messages JSON payloads
// strictly for the current turn, never mutating user messages.
func applyModelSystemInstructions(data []byte, api, turnInstructions string) ([]byte, bool) {
	trimmedTurn := strings.TrimSpace(turnInstructions)
	if trimmedTurn == "" && !bytes.Contains(data, []byte(GuildInstructionsPlaceholder)) {
		return nil, false
	}
	request := make(map[string]json.RawMessage)
	if json.Unmarshal(data, &request) != nil || request == nil {
		return nil, false
	}
	var updated bool
	switch api {
	case "openai-responses":
		updated = updateSystemStringField(request, "instructions", trimmedTurn)
	case "openai-completions":
		var messages []map[string]json.RawMessage
		if json.Unmarshal(request["messages"], &messages) != nil {
			return nil, false
		}
		for _, item := range messages {
			if string(item["role"]) == `"system"` || string(item["role"]) == `"developer"` {
				updated = updateOpenAIMessageContent(item, trimmedTurn)
				break
			}
		}
		if !updated && trimmedTurn != "" {
			message := map[string]json.RawMessage{"role": []byte(`"system"`)}
			updateSystemStringField(message, "content", trimmedTurn)
			messages = append([]map[string]json.RawMessage{message}, messages...)
			updated = true
		}
		if updated {
			request["messages"], _ = json.Marshal(messages)
		}
	case "anthropic-messages":
		updated = updateAnthropicSystemField(request, trimmedTurn)
	}
	if !updated {
		return nil, false
	}
	output, err := json.Marshal(request)
	return output, err == nil
}

func updateSystemStringField(doc map[string]json.RawMessage, key, turnInstructions string) bool {
	var prior string
	if raw := doc[key]; len(raw) != 0 && json.Unmarshal(raw, &prior) != nil {
		return false
	}
	next := applyTurnInstructionsText(prior, turnInstructions)
	if next == prior && len(doc[key]) != 0 {
		return false
	}
	doc[key], _ = json.Marshal(next)
	return true
}

func updateOpenAIMessageContent(item map[string]json.RawMessage, turnInstructions string) bool {
	if updateSystemStringField(item, "content", turnInstructions) {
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
	if !changed {
		return false
	}
	item["content"], _ = json.Marshal(parts)
	return true
}

func updateAnthropicSystemField(request map[string]json.RawMessage, turnInstructions string) bool {
	if updateSystemStringField(request, "system", turnInstructions) {
		return true
	}
	var blocks []map[string]any
	if json.Unmarshal(request["system"], &blocks) != nil {
		return false
	}
	const maxAnthropicSystemBlocks = 4096
	if len(blocks) > maxAnthropicSystemBlocks {
		return false
	}
	replaced := false
	changed := false
	out := make([]map[string]any, 0, len(blocks)+1)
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
	if !changed {
		return false
	}
	request["system"], _ = json.Marshal(out)
	return true
}

// providerUsageObserver incrementally parses SSE `data:` frames across the entire
// upstream response stream (even well beyond maxUsageCaptureBytes) with strictly
// bounded memory, while still capturing non-SSE JSON responses up to limit bytes.
type providerUsageObserver struct {
	mu      sync.Mutex
	api     string
	limit   int
	last    modelUsage
	found   bool
	sawSSE  bool
	lineBuf bytes.Buffer
	lineBad bool
	jsonBuf bytes.Buffer
	jsonBad bool
}

func newProviderUsageObserver(api string, limit int) *providerUsageObserver {
	if limit <= 0 {
		limit = maxUsageCaptureBytes
	}
	return &providerUsageObserver{
		api:   api,
		limit: limit,
	}
}

func (o *providerUsageObserver) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if !o.sawSSE && !o.jsonBad {
		if o.jsonBuf.Len()+len(p) <= o.limit {
			_, _ = o.jsonBuf.Write(p)
		} else {
			o.jsonBuf.Reset()
			o.jsonBad = true
		}
	}

	remaining := p
	for len(remaining) > 0 {
		nl := bytes.IndexByte(remaining, '\n')
		if nl < 0 {
			o.appendLineChunk(remaining)
			break
		}
		o.appendLineChunk(remaining[:nl])
		o.flushLineLocked()
		remaining = remaining[nl+1:]
	}
	return len(p), nil
}

func (o *providerUsageObserver) appendLineChunk(chunk []byte) {
	if o.lineBad || len(chunk) == 0 {
		return
	}
	if o.lineBuf.Len()+len(chunk) > o.limit {
		o.lineBuf.Reset()
		o.lineBad = true
		return
	}
	_, _ = o.lineBuf.Write(chunk)
}

func (o *providerUsageObserver) flushLineLocked() {
	if o.lineBad {
		o.lineBad = false
		o.lineBuf.Reset()
		return
	}
	line := bytes.TrimSuffix(o.lineBuf.Bytes(), []byte{'\r'})
	if frame, ok := bytes.CutPrefix(line, []byte("data:")); ok {
		o.sawSSE = true
		o.jsonBuf.Reset()
		o.jsonBad = true
		o.consumePayloadLocked(bytes.TrimSpace(frame))
	}
	o.lineBuf.Reset()
}

func (o *providerUsageObserver) Result() (modelUsage, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.lineBuf.Len() > 0 || o.lineBad {
		o.flushLineLocked()
	}
	if !o.sawSSE && !o.jsonBad && o.jsonBuf.Len() > 0 && json.Valid(o.jsonBuf.Bytes()) {
		o.consumePayloadLocked(o.jsonBuf.Bytes())
		o.jsonBuf.Reset()
	}
	return o.last, o.found
}

func (o *providerUsageObserver) consumePayloadLocked(payload []byte) {
	if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
		return
	}
	switch o.api {
	case "openai-completions":
		var chunk struct {
			Model string `json:"model"`
			Usage *struct {
				PromptTokens        int64 `json:"prompt_tokens"`
				CompletionTokens    int64 `json:"completion_tokens"`
				PromptTokensDetails *struct {
					CachedTokens int64 `json:"cached_tokens"`
				} `json:"prompt_tokens_details"`
				CompletionTokensDetails *struct {
					ReasoningTokens int64 `json:"reasoning_tokens"`
				} `json:"completion_tokens_details"`
			} `json:"usage"`
		}
		if json.Unmarshal(payload, &chunk) != nil {
			return
		}
		if chunk.Model != "" {
			o.last.Model = chunk.Model
		}
		if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0) {
			o.last.InputTokens = chunk.Usage.PromptTokens
			o.last.OutputTokens = chunk.Usage.CompletionTokens
			if chunk.Usage.PromptTokensDetails != nil {
				o.last.CachedTokens = chunk.Usage.PromptTokensDetails.CachedTokens
			}
			if chunk.Usage.CompletionTokensDetails != nil {
				o.last.ReasoningTokens = chunk.Usage.CompletionTokensDetails.ReasoningTokens
			}
			o.last.OccupiedTokens = int32(o.last.InputTokens + o.last.OutputTokens)
			o.found = true
		}

	case "openai-responses":
		type respUsage struct {
			InputTokens        int64 `json:"input_tokens"`
			OutputTokens       int64 `json:"output_tokens"`
			InputTokensDetails *struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
			OutputTokensDetails *struct {
				ReasoningTokens int64 `json:"reasoning_tokens"`
			} `json:"output_tokens_details"`
		}
		applyRespUsage := func(u *respUsage) {
			if u == nil || (u.InputTokens == 0 && u.OutputTokens == 0) {
				return
			}
			o.last.InputTokens = u.InputTokens
			o.last.OutputTokens = u.OutputTokens
			if u.InputTokensDetails != nil {
				o.last.CachedTokens = u.InputTokensDetails.CachedTokens
			}
			if u.OutputTokensDetails != nil {
				o.last.ReasoningTokens = u.OutputTokensDetails.ReasoningTokens
			}
			o.last.OccupiedTokens = int32(o.last.InputTokens + o.last.OutputTokens)
			o.found = true
		}
		var evt struct {
			Type     string     `json:"type"`
			Model    string     `json:"model"`
			Usage    *respUsage `json:"usage"`
			Response *struct {
				Model string     `json:"model"`
				Usage *respUsage `json:"usage"`
			} `json:"response"`
		}
		if json.Unmarshal(payload, &evt) != nil {
			return
		}
		if evt.Model != "" {
			o.last.Model = evt.Model
		}
		applyRespUsage(evt.Usage)
		if evt.Response != nil {
			if evt.Response.Model != "" {
				o.last.Model = evt.Response.Model
			}
			applyRespUsage(evt.Response.Usage)
		}

	case "anthropic-messages":
		type anthropicUsage struct {
			InputTokens              int64 `json:"input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
		}
		var evt struct {
			Type    string          `json:"type"`
			Model   string          `json:"model"`
			Usage   *anthropicUsage `json:"usage"`
			Message *struct {
				Model string          `json:"model"`
				Usage *anthropicUsage `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(payload, &evt) != nil {
			return
		}
		if evt.Model != "" {
			o.last.Model = evt.Model
		}
		if evt.Message != nil {
			if evt.Message.Model != "" {
				o.last.Model = evt.Message.Model
			}
			if evt.Message.Usage != nil {
				in := evt.Message.Usage.InputTokens + evt.Message.Usage.CacheCreationInputTokens + evt.Message.Usage.CacheReadInputTokens
				if in > 0 || evt.Message.Usage.OutputTokens > 0 {
					o.last.InputTokens = in
					o.last.OutputTokens = evt.Message.Usage.OutputTokens
					o.last.CachedTokens = evt.Message.Usage.CacheReadInputTokens
					o.last.OccupiedTokens = int32(o.last.InputTokens + o.last.OutputTokens)
					o.found = true
				}
			}
		}
		if evt.Usage != nil {
			in := evt.Usage.InputTokens + evt.Usage.CacheCreationInputTokens + evt.Usage.CacheReadInputTokens
			if in > 0 {
				o.last.InputTokens = in
				o.last.CachedTokens = evt.Usage.CacheReadInputTokens
				o.found = true
			}
			if evt.Usage.OutputTokens > 0 {
				o.last.OutputTokens = evt.Usage.OutputTokens
				o.found = true
			}
			if o.found {
				o.last.OccupiedTokens = int32(o.last.InputTokens + o.last.OutputTokens)
			}
		}
	}
}

type usageObserveBody struct {
	reader   io.Reader
	closer   io.Closer
	finalize func()
}

func (u *usageObserveBody) Read(p []byte) (int, error) {
	n, err := u.reader.Read(p)
	if err == io.EOF {
		u.finalize()
	}
	return n, err
}

func (u *usageObserveBody) Close() error {
	err := u.closer.Close()
	u.finalize()
	return err
}

func observeModelUsage(w http.ResponseWriter, r *http.Request, proxy *httputil.ReverseProxy, api string, turn *modelTurn) {
	// Ask upstream for an uncompressed stream so SSE and JSON usage chunks can
	// be parsed cleanly while forwarding bytes transparently.
	r.Header.Set("Accept-Encoding", "identity")
	observed := *proxy

	var (
		observer = newProviderUsageObserver(api, maxUsageCaptureBytes)
		gzPW     *io.PipeWriter
		gzDone   chan struct{}
		once     sync.Once
	)
	finalize := func() {
		once.Do(func() {
			if gzPW != nil {
				_ = gzPW.Close()
				<-gzDone
			}
			if usage, ok := observer.Result(); ok {
				turn.recordUsage(usage)
			}
		})
	}

	observed.ModifyResponse = func(response *http.Response) error {
		if response.StatusCode == http.StatusOK {
			var sink io.Writer = observer
			if strings.EqualFold(response.Header.Get("Content-Encoding"), "gzip") {
				pr, pw := io.Pipe()
				gzPW = pw
				gzDone = make(chan struct{})
				go func() {
					defer close(gzDone)
					defer pr.Close()
					gr, err := gzip.NewReader(pr)
					if err == nil {
						_, _ = io.Copy(observer, gr)
						_ = gr.Close()
					}
					// Drain any trailing bytes so TeeReader never blocks on pw.Write.
					_, _ = io.Copy(io.Discard, pr)
				}()
				sink = pw
			}
			response.Body = &usageObserveBody{
				reader:   io.TeeReader(response.Body, sink),
				closer:   response.Body,
				finalize: finalize,
			}
		}
		return nil
	}
	observed.ServeHTTP(w, r)
	finalize()
}

// extractProviderUsage parses token metrics from streaming SSE or non-streaming
// JSON responses across OpenAI Chat Completions, OpenAI Responses, and
// Anthropic Messages.
func extractProviderUsage(api string, data []byte) (modelUsage, bool) {
	if len(data) == 0 {
		return modelUsage{}, false
	}
	limit := maxUsageCaptureBytes
	if len(data) > limit {
		limit = len(data)
	}
	obs := newProviderUsageObserver(api, limit)
	_, _ = obs.Write(data)
	return obs.Result()
}
