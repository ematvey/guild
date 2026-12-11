package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// OpenAIToolDef is an OpenAI function-calling tool schema entry.
type OpenAIToolDef struct {
	Type     string            `json:"type"`
	Function OpenAIFunctionDef `json:"function"`
}

// OpenAIFunctionDef describes one callable tool function.
type OpenAIFunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// LLMUsage captures normalized token usage reported by an OpenAI-compatible response.
type LLMUsage struct {
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	CachedTokens     int64
	ReasoningTokens  int64
}

// LLMResponse is the assembled result of a single /chat/completions call.
type LLMResponse struct {
	Model        string
	Text         string
	Thinking     string
	ToolCalls    []LLMToolCall
	Usage        *LLMUsage
	FinishReason string
}

// LLMStreamCallbacks receives streaming deltas as they arrive from the LLM endpoint.
type LLMStreamCallbacks struct {
	OnTextDelta     func(delta string)
	OnThinkingDelta func(delta string)
}

// LLMError describes an HTTP-level or upstream model failure.
type LLMError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *LLMError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("LLM HTTP %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("LLM error (%s): %s", e.Code, e.Message)
}

// LLMClient speaks OpenAI-compatible streaming /chat/completions against guild-gateway.
type LLMClient struct {
	HTTPClient *http.Client
	AuthHeader string
}

// NewLLMClient creates an LLMClient with sensible streaming HTTP timeouts.
func NewLLMClient(authHeader string) *LLMClient {
	if strings.TrimSpace(authHeader) == "" {
		authHeader = "placeholder"
	}
	return &LLMClient{
		HTTPClient: &http.Client{
			// No overall client Timeout so long reasoning/streaming responses can run;
			// per-turn cancellation is enforced via request context.
			Transport: &http.Transport{
				Proxy:                 http.ProxyFromEnvironment,
				MaxIdleConns:          32,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   15 * time.Second,
				ResponseHeaderTimeout: 120 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
			},
		},
		AuthHeader: authHeader,
	}
}

func chatCompletionsURL(baseURL string) string {
	trimmed := strings.TrimSpace(baseURL)
	if strings.HasSuffix(trimmed, "/chat/completions") {
		return trimmed
	}
	return strings.TrimRight(trimmed, "/") + "/chat/completions"
}

// StreamChatCompletion invokes POST <baseURL>/chat/completions with stream=true and
// stream_options.include_usage=true, invoking callbacks as deltas arrive.
func (c *LLMClient) StreamChatCompletion(
	ctx context.Context,
	baseURL string,
	model string,
	messages []ChatMessage,
	tools []OpenAIToolDef,
	traceHeaders map[string]string,
	cb LLMStreamCallbacks,
) (*LLMResponse, error) {
	if strings.TrimSpace(baseURL) == "" {
		return nil, &LLMError{Code: "invalid_config", Message: "gateway_base_url is not configured"}
	}

	wireMessages := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		wireMessages = append(wireMessages, m.ToWireMap())
	}

	reqBody := map[string]any{
		"model":    model,
		"messages": wireMessages,
		"stream":   true,
		"stream_options": map[string]any{
			"include_usage": true,
		},
	}
	if len(tools) > 0 {
		reqBody["tools"] = tools
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal chat completion request: %w", err)
	}

	endpoint := chatCompletionsURL(baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("build LLM request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	if c.AuthHeader != "" {
		req.Header.Set("Authorization", c.AuthHeader)
	}
	for k, v := range traceHeaders {
		if v != "" {
			req.Header.Set(k, v)
		}
	}

	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, classifyLLMHTTPError(resp.StatusCode, strings.TrimSpace(string(rawErr)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") && !strings.Contains(ct, "text/event-stream") {
		return decodeNonStreamingCompletion(resp.Body, model, cb)
	}
	return decodeStreamingCompletion(resp.Body, model, cb)
}

func classifyLLMHTTPError(statusCode int, body string) *LLMError {
	code := "model_error"
	lower := strings.ToLower(body)
	switch {
	case statusCode == http.StatusTooManyRequests:
		code = "rate_limited"
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		code = "auth_error"
	case strings.Contains(lower, "context_length") || strings.Contains(lower, "maximum context") || strings.Contains(lower, "context window"):
		code = "context_exceeded"
	}
	msg := body
	if msg == "" {
		msg = http.StatusText(statusCode)
	}
	return &LLMError{
		StatusCode: statusCode,
		Code:       code,
		Message:    msg,
	}
}

type sseChunk struct {
	Type    string          `json:"type"`
	Model   string          `json:"model"`
	Choices []sseChoice     `json:"choices"`
	Delta   *sseAnthropicDelta `json:"delta"`
	Usage   *wireUsage      `json:"usage"`
	Error   *wireErrorBlock `json:"error"`
}

type sseAnthropicDelta struct {
	StopReason string `json:"stop_reason"`
}

type wireErrorBlock struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

type sseChoice struct {
	Index        int          `json:"index"`
	Delta        sseDelta     `json:"delta"`
	Message      *sseDelta    `json:"message"`
	FinishReason string       `json:"finish_reason"`
}

type sseDelta struct {
	Role             string           `json:"role"`
	Content          string           `json:"content"`
	ReasoningContent string           `json:"reasoning_content"`
	Reasoning        string           `json:"reasoning"`
	ToolCalls        []sseToolCallRef `json:"tool_calls"`
}

type sseToolCallRef struct {
	Index    *int                `json:"index"`
	ID       string              `json:"id"`
	Type     string              `json:"type"`
	Function sseToolCallFunction `json:"function"`
}

type sseToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireUsage struct {
	PromptTokens            int64 `json:"prompt_tokens"`
	CompletionTokens        int64 `json:"completion_tokens"`
	TotalTokens             int64 `json:"total_tokens"`
	PromptTokensDetails     *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *wireUsage) normalize() *LLMUsage {
	if u == nil {
		return nil
	}
	res := &LLMUsage{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}
	if u.PromptTokensDetails != nil {
		res.CachedTokens = u.PromptTokensDetails.CachedTokens
	}
	if u.CompletionTokensDetails != nil {
		res.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}
	if res.TotalTokens == 0 {
		res.TotalTokens = res.PromptTokens + res.CompletionTokens
	}
	return res
}

type partialToolCall struct {
	index int
	id    string
	typ   string
	name  strings.Builder
	args  strings.Builder
}

func decodeNonStreamingCompletion(r io.Reader, fallbackModel string, cb LLMStreamCallbacks) (*LLMResponse, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 16*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("read LLM JSON response: %w", err)
	}
	var chunk sseChunk
	if err := json.Unmarshal(raw, &chunk); err != nil {
		return nil, fmt.Errorf("decode LLM JSON response: %w", err)
	}
	if chunk.Error != nil && chunk.Error.Message != "" {
		return nil, &LLMError{Code: "model_error", Message: chunk.Error.Message}
	}
	out := &LLMResponse{
		Model: chunk.Model,
		Usage: chunk.Usage.normalize(),
	}
	if out.Model == "" {
		out.Model = fallbackModel
	}
	if len(chunk.Choices) > 0 {
		ch := chunk.Choices[0]
		out.FinishReason = ch.FinishReason
		msg := ch.Message
		if msg == nil {
			msg = &ch.Delta
		}
		reasoning := msg.ReasoningContent
		if reasoning == "" {
			reasoning = msg.Reasoning
		}
		if reasoning != "" {
			out.Thinking = reasoning
			if cb.OnThinkingDelta != nil {
				cb.OnThinkingDelta(reasoning)
			}
		}
		if msg.Content != "" {
			out.Text = msg.Content
			if cb.OnTextDelta != nil {
				cb.OnTextDelta(msg.Content)
			}
		}
		for i, tc := range msg.ToolCalls {
			id := tc.ID
			if id == "" {
				id = fmt.Sprintf("call_%d", i+1)
			}
			typ := tc.Type
			if typ == "" {
				typ = "function"
			}
			out.ToolCalls = append(out.ToolCalls, LLMToolCall{
				ID:   id,
				Type: typ,
				Function: LLMFunctionCall{
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				},
			})
		}
	}
	return out, nil
}

func decodeStreamingCompletion(r io.Reader, fallbackModel string, cb LLMStreamCallbacks) (*LLMResponse, error) {
	reader := bufio.NewReaderSize(r, 64*1024)
	out := &LLMResponse{
		Model: fallbackModel,
	}
	var textBuf strings.Builder
	var thinkingBuf strings.Builder
	toolMap := make(map[int]*partialToolCall)
	nextFallbackIndex := 0

	var dataLines []string
	sawDone := false
	processEvent := func() (done bool, err error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		joined := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if joined == "" {
			return false, nil
		}
		if joined == "[DONE]" {
			sawDone = true
			return true, nil
		}
		var chunk sseChunk
		if err := json.Unmarshal([]byte(joined), &chunk); err != nil {
			return false, fmt.Errorf("decode SSE chunk: %w", err)
		}
		if chunk.Error != nil && chunk.Error.Message != "" {
			return false, &LLMError{Code: "model_error", Message: chunk.Error.Message}
		}
		if chunk.Type == "message_stop" {
			sawDone = true
			return true, nil
		}
		if chunk.Delta != nil && chunk.Delta.StopReason != "" {
			out.FinishReason = chunk.Delta.StopReason
		}
		if chunk.Model != "" {
			out.Model = chunk.Model
		}
		if chunk.Usage != nil {
			out.Usage = chunk.Usage.normalize()
		}
		for _, ch := range chunk.Choices {
			if ch.FinishReason != "" {
				out.FinishReason = ch.FinishReason
			}
			delta := ch.Delta
			reasoning := delta.ReasoningContent
			if reasoning == "" {
				reasoning = delta.Reasoning
			}
			if reasoning != "" {
				thinkingBuf.WriteString(reasoning)
				if cb.OnThinkingDelta != nil {
					cb.OnThinkingDelta(reasoning)
				}
			}
			if delta.Content != "" {
				textBuf.WriteString(delta.Content)
				if cb.OnTextDelta != nil {
					cb.OnTextDelta(delta.Content)
				}
			}
			for _, tc := range delta.ToolCalls {
				idx := nextFallbackIndex
				if tc.Index != nil {
					idx = *tc.Index
				} else if tc.ID != "" {
					nextFallbackIndex++
				} else if len(toolMap) > 0 {
					idx = len(toolMap) - 1
				}
				p, ok := toolMap[idx]
				if !ok {
					p = &partialToolCall{index: idx, typ: "function"}
					toolMap[idx] = p
				}
				if tc.ID != "" {
					p.id = tc.ID
				}
				if tc.Type != "" {
					p.typ = tc.Type
				}
				if tc.Function.Name != "" {
					p.name.WriteString(tc.Function.Name)
				}
				if tc.Function.Arguments != "" {
					p.args.WriteString(tc.Function.Arguments)
				}
			}
		}
		return false, nil
	}

	for {
		line, err := reader.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			done, perr := processEvent()
			if perr != nil {
				return nil, perr
			}
			if done {
				break
			}
		} else if strings.HasPrefix(trimmed, "data:") {
			val := strings.TrimPrefix(trimmed, "data:")
			if strings.HasPrefix(val, " ") {
				val = val[1:]
			}
			dataLines = append(dataLines, val)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if _, perr := processEvent(); perr != nil {
					return nil, perr
				}
				if !sawDone && out.FinishReason == "" {
					return nil, &LLMError{
						Code:    "stream_truncated",
						Message: "unexpected EOF before stream completion",
					}
				}
				break
			}
			return nil, err
		}
	}

	out.Text = textBuf.String()
	out.Thinking = thinkingBuf.String()
	if len(toolMap) > 0 {
		indices := make([]int, 0, len(toolMap))
		for idx := range toolMap {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			p := toolMap[idx]
			id := p.id
			if id == "" {
				id = fmt.Sprintf("call_%d", idx+1)
			}
			args := p.args.String()
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			out.ToolCalls = append(out.ToolCalls, LLMToolCall{
				ID:   id,
				Type: p.typ,
				Function: LLMFunctionCall{
					Name:      p.name.String(),
					Arguments: args,
				},
			})
		}
	}
	return out, nil
}
