// Package agentloop provides the operations used to execute a hosted turn.
package agentloop

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"guild.dev/server/pkg/gateway"
)

type ModelMessage struct {
	Role       string        `json:"role"`
	Name       string        `json:"name,omitempty"`
	Text       string        `json:"text,omitempty"`
	Thinking   string        `json:"thinking,omitempty"`
	Parts      []ContentPart `json:"parts,omitempty"`
	ToolCalls  []ToolCall    `json:"tool_calls,omitempty"`
	ToolCallID string        `json:"tool_call_id,omitempty"`
	IsError    bool          `json:"is_error,omitempty"`
}

type ContentPart struct {
	Type       string         `json:"type"`
	Text       string         `json:"text,omitempty"`
	Attachment *AttachmentRef `json:"attachment,omitempty"`
}

type AttachmentRef struct {
	ID          string `json:"id"`
	Filename    string `json:"filename,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	Modality    string `json:"modality,omitempty"`
	TextExcerpt string `json:"text_excerpt,omitempty"`
}

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type ContextOccupancy struct {
	Tokens       int64     `json:"tokens"`
	ContextLimit int64     `json:"context_limit"`
	Model        string    `json:"model"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type Usage struct {
	InputTokens      int64  `json:"input_tokens"`
	OutputTokens     int64  `json:"output_tokens"`
	ReasoningTokens  int64  `json:"reasoning_tokens"`
	CachedTokens     int64  `json:"cached_tokens"`
	CacheWriteTokens int64  `json:"cache_write_tokens,omitempty"`
	TotalTokens      int64  `json:"total_tokens"`
	Model            string `json:"model,omitempty"`
}

type LLMProtocol string

const (
	OpenAIChat        LLMProtocol = "chat/completions"
	OpenAIResponses   LLMProtocol = "responses"
	AnthropicMessages LLMProtocol = "messages"
)

type LLMStepRequest struct {
	ChatID          string
	TurnID          string
	Step            int
	Model           string
	Modalities      []string
	Protocol        LLMProtocol
	Messages        []ModelMessage
	Tools           []ToolDef
	MaxOutputTokens int
	Traceparent     string
}

type LLMStepResult struct {
	Text          string
	Thinking      string
	ToolCalls     []ToolCall
	Usage         Usage
	ContextTokens int64
	FinishReason  string
	Model         string
	Overflow      bool
	Interrupted   bool
	Truncated     bool
}

type CallerAuth struct {
	gateway.CallerIdentity
	InternalKey string `json:"-"`
	RunID       string
	Unattended  bool
}

func (a CallerAuth) stamp(h http.Header, traceparent string) {
	gateway.StampCallerHeaders(h, a.InternalKey, a.CallerIdentity, a.RunID)
	if traceparent != "" {
		h.Set("Traceparent", traceparent)
	}
}

// gatewayHTTPClient refuses redirects to keep internal credentials on the configured origin.
func gatewayHTTPClient(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copy
}

type AttachmentHydrator func(ctx context.Context, attachmentID string) (data []byte, contentType string, err error)

type LiveKind string

const (
	LiveReset         LiveKind = "reset"
	LiveDelta         LiveKind = "delta"
	LiveThinkingDelta LiveKind = "thinking_delta"
	LivePhase         LiveKind = "phase"
	LiveToolStarted   LiveKind = "tool_started"
	LiveToolCompleted LiveKind = "tool_completed"
	LiveSnapshot      LiveKind = "snapshot"
	LiveDone          LiveKind = "done"
)

type LiveChunk struct {
	ChatID     string   `json:"chat_id"`
	TurnID     string   `json:"turn_id"`
	Step       int      `json:"step"`
	Seq        uint64   `json:"seq"`
	Kind       LiveKind `json:"kind"`
	Content    string   `json:"content,omitempty"`
	Thinking   string   `json:"thinking,omitempty"`
	Phase      string   `json:"phase,omitempty"`
	ToolCallID string   `json:"tool_call_id,omitempty"`
	ToolName   string   `json:"tool_name,omitempty"`
	ToolArgs   string   `json:"tool_args,omitempty"`
	Executor   string   `json:"executor,omitempty"`
	IsError    bool     `json:"is_error,omitempty"`
}

// DeltaText returns the text carried by a text or thinking delta.
func (c LiveChunk) DeltaText() string {
	if c.Kind == LiveThinkingDelta && c.Thinking != "" {
		return c.Thinking
	}
	return c.Content
}

type LivePublisher interface {
	Publish(ctx context.Context, chunk LiveChunk) error
}

type NoopLivePublisher struct{}

func (NoopLivePublisher) Publish(context.Context, LiveChunk) error { return nil }
