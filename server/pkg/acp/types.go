package acp

import (
	"encoding/json"
)

// JSON-RPC 2.0 wire envelope for ACP stdio transport.
type rpcMessage struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *rpcError        `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// ClientInfo identifies the ACP client during initialize.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// ClientCapabilities declares ACP v1 client capabilities.
// Per Guild's ACP constraint, we do NOT advertise client fs or terminal execution:
// coding tools run inside the harness on the machine that owns the workspace.
type ClientCapabilities struct{}

type InitializeParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientInfo         ClientInfo         `json:"clientInfo"`
	ClientCapabilities ClientCapabilities `json:"clientCapabilities"`
}

type AgentCapabilities struct {
	LoadSession        bool `json:"loadSession,omitempty"`
	PromptCapabilities struct {
		Image           bool `json:"image,omitempty"`
		Audio           bool `json:"audio,omitempty"`
		EmbeddedContext bool `json:"embeddedContext,omitempty"`
	} `json:"promptCapabilities,omitempty"`
	MCPCapabilities struct {
		HTTP bool `json:"http,omitempty"`
		SSE  bool `json:"sse,omitempty"`
		ACP  bool `json:"acp,omitempty"`
	} `json:"mcpCapabilities,omitempty"`
}

type InitializeResult struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentInfo         *ClientInfo       `json:"agentInfo,omitempty"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities,omitempty"`
}

// HTTPHeader represents a name/value HTTP header in ACP McpServerHttp configuration.
type HTTPHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// MCPServerConfig describes an MCP server passed to session/new or session/load.
// Supports stdio, http, sse, or ACP-native ("type": "acp") servers.
type MCPServerConfig struct {
	Name    string            `json:"name"`
	Type    string            `json:"type,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers []HTTPHeader      `json:"headers,omitempty"`
}

type SessionNewParams struct {
	CWD        string            `json:"cwd"`
	MCPServers []MCPServerConfig `json:"mcpServers"`
}

type SessionLoadParams struct {
	SessionID  string            `json:"sessionId"`
	CWD        string            `json:"cwd"`
	MCPServers []MCPServerConfig `json:"mcpServers"`
}

// ConfigOptionValue is one selectable value for an ACP session config option.
type ConfigOptionValue struct {
	Value       string `json:"value"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
}

// ConfigOption is a configurable ACP session option (e.g. model, mode, thought_level).
type ConfigOption struct {
	ID           string              `json:"id"`
	Name         string              `json:"name,omitempty"`
	Category     string              `json:"category,omitempty"` // "model", "mode", "thought_level"
	CurrentValue string              `json:"currentValue,omitempty"`
	Options      []ConfigOptionValue `json:"options,omitempty"`
}

// SessionOptions captures the advertised options and current selections of an ACP session.
type SessionOptions struct {
	Model         string         `json:"model,omitempty"`
	Mode          string         `json:"mode,omitempty"`
	ThoughtLevel  string         `json:"thought_level,omitempty"`
	ConfigOptions []ConfigOption `json:"config_options,omitempty"`
}

type SessionNewResult struct {
	SessionID     string         `json:"sessionId"`
	ConfigOptions []ConfigOption `json:"configOptions,omitempty"`
	Modes         *struct {
		CurrentModeID  string `json:"currentModeId,omitempty"`
		AvailableModes []struct {
			ID          string `json:"id"`
			Name        string `json:"name,omitempty"`
			Description string `json:"description,omitempty"`
		} `json:"availableModes,omitempty"`
	} `json:"modes,omitempty"`
	Models *struct {
		CurrentModelID  string `json:"currentModelId,omitempty"`
		AvailableModels []struct {
			ModelID     string `json:"modelId"`
			Name        string `json:"name,omitempty"`
			Description string `json:"description,omitempty"`
		} `json:"availableModels,omitempty"`
	} `json:"models,omitempty"`
}

type SetConfigOptionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

type SetConfigOptionResult struct {
	ConfigOptions []ConfigOption `json:"configOptions,omitempty"`
}

type EmbeddedResource struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

type ContentBlock struct {
	Type     string            `json:"type"`
	Text     string            `json:"text,omitempty"`
	Data     string            `json:"data,omitempty"`
	MimeType string            `json:"mimeType,omitempty"`
	Resource *EmbeddedResource `json:"resource,omitempty"`
}

type PromptParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
}

// Usage captures token and cost telemetry advertised by ACP usage_update / token_usage / PromptResult.
type Usage struct {
	InputTokens      int64   `json:"input_tokens,omitempty"`
	OutputTokens     int64   `json:"output_tokens,omitempty"`
	CachedReadTokens int64   `json:"cached_read_tokens,omitempty"`
	CostUSD          float64 `json:"cost_usd,omitempty"`
}

type PromptResult struct {
	StopReason string `json:"stopReason,omitempty"`
	Usage      *Usage `json:"usage,omitempty"`
}

// PermissionOption is one choice offered by the agent in session/request_permission.
type PermissionOption struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name,omitempty"`
	Kind     string `json:"kind,omitempty"` // allow_once, allow_always, reject_once, reject_always
}

// PermissionToolCall identifies the exact tool call requesting permission.
type PermissionToolCall struct {
	ToolCallID string          `json:"toolCallId"`
	Title      string          `json:"title,omitempty"`
	Kind       string          `json:"kind,omitempty"` // execute, edit, read, delete, search, fetch, other
	Status     string          `json:"status,omitempty"`
	RawInput   json.RawMessage `json:"rawInput,omitempty"`
}

// PermissionRequest is the payload of an ACP session/request_permission server->client request.
type PermissionRequest struct {
	SessionID string             `json:"sessionId"`
	ToolCall  PermissionToolCall `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

// PermissionDecision is the Guild decision returned to the ACP agent for one exact call.
type PermissionDecision struct {
	Approved bool   `json:"approved"`
	OptionID string `json:"option_id,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// EventKind categorizes normalized streaming events emitted during an ACP prompt turn.
type EventKind string

const (
	EventSessionReady   EventKind = "session_ready"
	EventDelta          EventKind = "delta"
	EventThinkingDelta  EventKind = "thinking_delta"
	EventToolCall       EventKind = "tool_call"
	EventToolCallUpdate EventKind = "tool_call_update"
	EventUsage          EventKind = "usage"
	EventOptionsUpdate  EventKind = "options_update"
)

// Event is a normalized streaming frame emitted by Client.Prompt / SessionManager.
type Event struct {
	Kind       EventKind       `json:"kind"`
	SessionID  string          `json:"session_id,omitempty"`
	Text       string          `json:"text,omitempty"`
	Thinking   string          `json:"thinking,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolName   string          `json:"tool_name,omitempty"`
	ToolKind   string          `json:"tool_kind,omitempty"`
	ToolArgs   string          `json:"tool_args,omitempty"`
	Status     string          `json:"status,omitempty"` // pending, in_progress, completed, failed
	Content    string          `json:"content,omitempty"`
	IsError    bool            `json:"is_error,omitempty"`
	Usage      *Usage          `json:"usage,omitempty"`
	Options    *SessionOptions `json:"options,omitempty"`
}

// SessionOptionsFromResult extracts normalized SessionOptions from a session/new or session/load response.
func SessionOptionsFromResult(res SessionNewResult) SessionOptions {
	var opts SessionOptions
	opts.ConfigOptions = append(opts.ConfigOptions, res.ConfigOptions...)
	hasModelOption := false
	for _, co := range res.ConfigOptions {
		switch {
		case co.Category == "model" || co.ID == "model":
			hasModelOption = true
			if co.CurrentValue != "" {
				opts.Model = co.CurrentValue
			}
		case co.Category == "mode" || co.ID == "mode":
			if co.CurrentValue != "" {
				opts.Mode = co.CurrentValue
			}
		case co.Category == "thought_level" || co.ID == "thought_level" || co.ID == "reasoning_effort":
			if co.CurrentValue != "" {
				opts.ThoughtLevel = co.CurrentValue
			}
		}
	}
	if res.Models != nil {
		if opts.Model == "" {
			opts.Model = res.Models.CurrentModelID
		}
		if !hasModelOption && len(res.Models.AvailableModels) > 0 {
			values := make([]ConfigOptionValue, 0, len(res.Models.AvailableModels))
			for _, m := range res.Models.AvailableModels {
				if m.ModelID == "" {
					continue
				}
				values = append(values, ConfigOptionValue{
					Value:       m.ModelID,
					Name:        m.Name,
					Description: m.Description,
				})
			}
			if len(values) > 0 {
				opts.ConfigOptions = append(opts.ConfigOptions, ConfigOption{
					ID:           "model",
					Name:         "Model",
					Category:     "model",
					CurrentValue: res.Models.CurrentModelID,
					Options:      values,
				})
			}
		}
	}
	if opts.Mode == "" && res.Modes != nil {
		opts.Mode = res.Modes.CurrentModeID
	}
	return opts
}
