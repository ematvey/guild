package agentloop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"syscall"
	"time"
)

// PermanentError identifies failures that should terminate a workflow operation.
type PermanentError struct{ Err error }

func (e *PermanentError) Error() string { return e.Err.Error() }
func (e *PermanentError) Unwrap() error { return e.Err }

type LLMError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *LLMError) Error() string {
	return fmt.Sprintf("model gateway error (status %d, code %q): %s", e.StatusCode, e.Code, e.Message)
}

type LLMClient struct {
	BaseURL    string
	HTTPClient *http.Client
	Hydrate    AttachmentHydrator
}

func NewLLMClient(baseURL string) *LLMClient {
	transport := http.DefaultTransport
	if base, ok := transport.(*http.Transport); ok {
		clone := base.Clone()
		clone.ResponseHeaderTimeout = 120 * time.Second
		transport = clone
	}
	return &LLMClient{BaseURL: baseURL, HTTPClient: &http.Client{Transport: transport}}
}

// Step streams one provider request. The caller owns the turn lifecycle and decides
// whether to compact, retry, or commit the result.
func (c *LLMClient) Step(ctx context.Context, req LLMStepRequest, auth CallerAuth, live LivePublisher, stopCh <-chan struct{}) (LLMStepResult, error) {
	if req.ChatID == "" {
		req.ChatID = auth.ChatID
	}
	state := streamState{result: LLMStepResult{Model: req.Model}, tools: make(map[int]ToolCall), stopCh: stopCh}
	frame := LiveChunk{ChatID: req.ChatID, TurnID: req.TurnID, Step: req.Step, Kind: LiveReset, Seq: 1}
	if live == nil {
		live = NoopLivePublisher{}
	}
	// Live delivery is ephemeral. A disconnected subscriber must not retry inference.
	_ = live.Publish(ctx, frame)
	if batch, ok := live.(*BatchingLivePublisher); ok {
		defer batch.Flush(ctx)
	}
	stepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if stopCh != nil {
		if stopped(stopCh) {
			state.result.Interrupted = true
			return state.result, nil
		}
		go func() {
			select {
			case <-stopCh:
				cancel()
			case <-stepCtx.Done():
			}
		}()
	}
	state.emit = func(kind LiveKind, value string) {
		frame.Kind = kind
		frame.Seq++
		frame.Content, frame.Thinking = "", ""
		if kind == LiveDelta {
			frame.Content = value
		} else {
			frame.Thinking = value
		}
		_ = live.Publish(stepCtx, frame)
	}
	if auth.ChatID == "" {
		auth.ChatID = req.ChatID
	}
	if req.ChatID != "" && auth.ChatID != req.ChatID {
		return LLMStepResult{}, &PermanentError{errors.New("LLM chat does not match caller scope")}
	}
	if req.Protocol == "" {
		req.Protocol = OpenAIChat
	}
	err := c.stream(stepCtx, req, auth, &state)
	result := state.finish()
	switch {
	case err == nil:
		return result, nil
	case stopped(stopCh) && ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(stepCtx.Err(), context.Canceled) || errors.Is(err, io.ErrUnexpectedEOF)):
		result.Interrupted = true
		result.ToolCalls = nil
		return result, nil
	case isContextOverflowError(err):
		return LLMStepResult{Model: result.Model, Overflow: true}, nil
	default:
		return LLMStepResult{}, classifyLLMError(err)
	}
}

func stopped(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func (c *LLMClient) stream(ctx context.Context, req LLMStepRequest, auth CallerAuth, state *streamState) error {
	payload, err := c.buildRequest(ctx, req)
	if err != nil {
		return err
	}
	base := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if base == "" {
		return &PermanentError{errors.New("gateway URL is required")}
	}
	path := "/" + string(req.Protocol)
	if !strings.HasSuffix(base, "/v1"+path) {
		if !strings.HasSuffix(base, "/v1") {
			base += "/v1"
		}
		base += path
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, base, bytes.NewReader(payload))
	if err != nil {
		return &PermanentError{err}
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "text/event-stream, application/json")
	if req.Protocol == AnthropicMessages {
		r.Header.Set("Anthropic-Version", "2023-06-01")
	}
	auth.stamp(r.Header, req.Traceparent)
	resp, err := gatewayHTTPClient(c.HTTPClient).Do(r)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8192))
		if err != nil {
			return err
		}
		modelErr := &LLMError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(body))}
		if modelErr.Message == "" {
			modelErr.Message = http.StatusText(resp.StatusCode)
		}
		var event streamEvent
		if json.Unmarshal(body, &event) == nil && event.Error != nil {
			modelErr.Code = event.Error.code()
			if event.Error.Message != "" {
				modelErr.Message = event.Error.Message
			}
		}
		return modelErr
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		raw, err := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
		if err != nil {
			return err
		}
		if len(raw) > 16<<20 {
			return &PermanentError{errors.New("model JSON response exceeds size limit")}
		}
		if !json.Valid(raw) {
			if len(bytes.TrimSpace(raw)) == 0 {
				return io.ErrUnexpectedEOF
			}
			var discarded json.RawMessage
			err := json.NewDecoder(bytes.NewReader(raw)).Decode(&discarded)
			if errors.Is(err, io.ErrUnexpectedEOF) {
				return err
			}
			return &PermanentError{errors.New("invalid model JSON response")}
		}
		return state.consume(raw)
	}
	return readModelSSE(resp.Body, state)
}

func classifyLLMError(err error) error {
	var permanent *PermanentError
	if errors.As(err, &permanent) {
		return err
	}
	var provider *LLMError
	if errors.As(err, &provider) {
		switch provider.StatusCode {
		case 429, 500, 502, 503, 504:
			if provider.Code != "spend_limit_exceeded" {
				return err
			}
		case 0:
			switch provider.Code {
			case "overloaded_error", "rate_limit_error", "rate_limited", "server_error", "internal_error", "api_error":
				return err
			}
		}
		return &PermanentError{err}
	}
	var network net.Error
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		(errors.As(err, &network) && network.Timeout()) {
		return err
	}
	return &PermanentError{err}
}

func readModelSSE(r io.Reader, state *streamState) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	var data []string
	var size int
	process := func() error {
		raw := strings.TrimSpace(strings.Join(data, "\n"))
		data = nil
		size = 0
		switch raw {
		case "":
			return nil
		case "[DONE]":
			state.done = true
			return nil
		default:
			return state.consume([]byte(raw))
		}
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := process(); err != nil {
				return err
			}
			if stopped(state.stopCh) {
				return context.Canceled
			}
			if state.done {
				return nil
			}
		} else if value, ok := strings.CutPrefix(line, "data:"); ok {
			size += len(value) + 1
			if size > 16<<20 {
				return &PermanentError{errors.New("model SSE event exceeds size limit")}
			}
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if err := process(); err != nil {
		return err
	}
	if stopped(state.stopCh) {
		return context.Canceled
	}
	if !state.done && !state.chatFinished {
		return io.ErrUnexpectedEOF
	}
	return nil
}

type streamState struct {
	stopCh       <-chan struct{}
	result       LLMStepResult
	text         strings.Builder
	thinking     strings.Builder
	tools        map[int]ToolCall
	lastTool     int
	nextTool     int
	chatFinished bool
	done         bool
	emit         func(LiveKind, string)
}

func (s *streamState) finish() LLMStepResult {
	s.result.Text, s.result.Thinking = s.text.String(), s.thinking.String()
	s.result.Usage.Model = s.result.Model
	s.result.ContextTokens = s.result.Usage.InputTokens + s.result.Usage.OutputTokens
	indices := make([]int, 0, len(s.tools))
	for i := range s.tools {
		indices = append(indices, i)
	}
	sort.Ints(indices)
	for _, i := range indices {
		call := s.tools[i]
		if call.ID == "" {
			call.ID = fmt.Sprintf("call_%d", i+1)
		}
		if strings.TrimSpace(call.Arguments) == "" {
			call.Arguments = "{}"
		}
		s.result.ToolCalls = append(s.result.ToolCalls, call)
	}
	return s.result
}

func (s *streamState) append(kind LiveKind, value string) {
	if value == "" {
		return
	}
	if kind == LiveDelta {
		s.text.WriteString(value)
	} else {
		s.thinking.WriteString(value)
	}
	s.emit(kind, value)
}
func isContextOverflowError(err error) bool {
	if err == nil {
		return false
	}
	var llmErr *LLMError
	if !errors.As(err, &llmErr) {
		return false
	}
	statusCode := llmErr.StatusCode
	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden ||
		statusCode == http.StatusTooManyRequests {
		return false
	}
	combined := strings.ToLower(llmErr.Code + " " + llmErr.Message)
	for _, needle := range []string{
		"context_length",
		"context_exceeded",
		"context_window_exceeded",
		"maximum context",
		"prompt is too long",
		"prompt too long",
		"input is too long",
		"too many tokens",
		"too many input tokens",
		"input token count",
		"exceeds the context window",
		"exceeds context window",
		"context window",
		"max_tokens_exceeded",
		"tokens_limit_reached",
		"token limit",
		"maximum token",
		"maximum number of tokens",
		"reduce the length",
		"request too large",
		"payload too large",
		"body size limit",
	} {
		if strings.Contains(combined, needle) {
			return true
		}
	}
	if statusCode == http.StatusRequestEntityTooLarge && (strings.Contains(combined, "token") || strings.Contains(combined, "length") || strings.Contains(combined, "size") || strings.Contains(combined, "large")) {
		return true
	}
	return false
}
