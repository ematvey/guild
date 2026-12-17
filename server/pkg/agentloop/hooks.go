package agentloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"guild.dev/server/pkg/mcp"
)

// HookEvent identifies a Guild Runtime turn or session lifecycle boundary.
type HookEvent string

const (
	HookEventSessionStart     HookEvent = "on_session_start"
	HookEventBeforeTurn       HookEvent = "before_turn"
	HookEventAfterTurn        HookEvent = "after_turn"
	HookEventSubagentComplete HookEvent = "on_subagent_complete"
	HookEventSessionEnd       HookEvent = "on_session_end"

	maxSingleHookRecallBytes = 16 << 10
	maxTotalHookRecallBytes  = 32 << 10
	DefaultHookTimeoutMs     = 4000
	maxHookBoundedTextRunes  = 16_000
)

// LifecycleHook configures one swappable MCP tool invoked by the runtime at a
// verified lifecycle boundary (zero Hindsight coupling — any MCP server works).
type LifecycleHook struct {
	ID                   string            `json:"id,omitempty"`
	Event                HookEvent         `json:"event"`
	MCPURL               string            `json:"mcp_url"`
	ToolName             string            `json:"tool_name"`
	TimeoutMs            int               `json:"timeout_ms,omitempty"`
	FailOpen             *bool             `json:"fail_open,omitempty"`
	InjectAsInstructions *bool             `json:"inject_as_instructions,omitempty"`
	Headers              map[string]string `json:"headers,omitempty"`
	PrincipalHeaders     map[string]string `json:"principal_headers,omitempty"`
	Arguments            map[string]any    `json:"arguments,omitempty"`
	ArgumentsTemplate    map[string]any    `json:"arguments_template,omitempty"`
}

// EffectiveTimeout returns the bounded hook invocation duration (default 4000ms).
func (h LifecycleHook) EffectiveTimeout() time.Duration {
	ms := h.TimeoutMs
	if ms <= 0 {
		ms = DefaultHookTimeoutMs
	}
	if ms > 30_000 {
		ms = 30_000
	}
	return time.Duration(ms) * time.Millisecond
}

// IsFailOpen reports whether hook errors/timeouts are logged and ignored (default true).
func (h LifecycleHook) IsFailOpen() bool {
	if h.FailOpen == nil {
		return true
	}
	return *h.FailOpen
}

// ShouldInjectInstructions reports whether recalled text should be injected into turn_instructions (default true).
func (h LifecycleHook) ShouldInjectInstructions() bool {
	if h.InjectAsInstructions == nil {
		return true
	}
	return *h.InjectAsInstructions
}

// HooksConfig holds a list of configured LifecycleHooks.
// It unmarshals cleanly from either a JSON array `[...]` or an object `{"hooks": [...]}`.
type HooksConfig struct {
	Hooks []LifecycleHook `json:"hooks"`
}

// UnmarshalJSON accepts both JSON array `[...]` and object `{"hooks": [...]}` encodings.
func (c *HooksConfig) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		c.Hooks = nil
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []LifecycleHook
		if err := json.Unmarshal(data, &list); err != nil {
			return err
		}
		c.Hooks = list
		return nil
	}
	var obj struct {
		Hooks []LifecycleHook `json:"hooks"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	c.Hooks = obj.Hooks
	return nil
}

// MarshalJSON encodes HooksConfig as the canonical JSON array matching migration 0164.
func (c HooksConfig) MarshalJSON() ([]byte, error) {
	if c.Hooks == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(c.Hooks)
}

// HooksForEvent returns all hooks configured for event.
func (c *HooksConfig) HooksForEvent(event HookEvent) []LifecycleHook {
	if c == nil || len(c.Hooks) == 0 {
		return nil
	}
	var out []LifecycleHook
	for _, h := range c.Hooks {
		if h.Event == event {
			out = append(out, h)
		}
	}
	return out
}

// HookInput carries verified turn, thread, profile, and principal context for hook execution.
type HookPrincipal struct {
	UserID        string
	PrincipalKind string
	Email         string
	Role          string
	Teams         []string
	Roles         []string
	CanonicalID   string
}

type HookInput struct {
	OrgID         string
	ThreadID      string
	TurnID        string
	ProfileSlug   string
	SubagentRunID string
	Role          string
	Principal     HookPrincipal
	UserText      string
	FinalText     string
	Status        string
	ErrorMessage  string
	Metadata      map[string]string
}

// HookRunner executes swappable MCP lifecycle hooks directly from the runtime
// using server/pkg/mcp.Client and stamping Guild-verified principal headers.
type HookRunner struct {
	client *mcp.Client
	logger *slog.Logger
}

// NewHookRunner constructs a HookRunner backed by mcpClient.
func NewHookRunner(client *mcp.Client, logger *slog.Logger) *HookRunner {
	if client == nil {
		client = mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &HookRunner{
		client: client,
		logger: logger,
	}
}

// RunRecallHooks invokes the supplied lifecycle events in order with a shared
// recall budget, including the wrapper tags and separators.
func (r *HookRunner) RunRecallHooks(ctx context.Context, cfg *HooksConfig, input HookInput, events ...HookEvent) (string, error) {
	if r == nil || cfg == nil {
		return "", nil
	}
	var recall strings.Builder
	for _, event := range events {
		for _, hook := range cfg.HooksForEvent(event) {
			res, err := r.invokeHook(ctx, hook, event, input)
			if err == nil && res != nil && res.IsError {
				err = fmt.Errorf("tool returned an error: %s", strings.TrimSpace(res.Content))
			}
			if err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				if !hook.IsFailOpen() {
					return "", fmt.Errorf("lifecycle hook %q (%s) failed: %w", hook.ToolName, event, err)
				}
				r.logger.Warn("lifecycle recall hook failed", "event", event, "hook_id", hook.ID, "tool", hook.ToolName, "thread_id", input.ThreadID, "err", err)
				continue
			}
			if res == nil || !hook.ShouldInjectInstructions() {
				continue
			}
			label := hook.ID
			if strings.TrimSpace(label) == "" {
				label = hook.ToolName
			}
			prefix := fmt.Sprintf("<recalled_context source=%q>\n", label)
			if recall.Len() > 0 {
				prefix = "\n\n" + prefix
			}
			const suffix = "\n</recalled_context>"
			available := maxTotalHookRecallBytes - recall.Len() - len(prefix) - len(suffix)
			text, _ := truncateUTF8Bytes(strings.TrimSpace(res.Content), min(available, maxSingleHookRecallBytes))
			if text != "" {
				recall.WriteString(prefix)
				recall.WriteString(text)
				recall.WriteString(suffix)
			}
		}
	}
	return recall.String(), nil
}

// RunRetainHooksSync executes all configured post-commit hooks for event synchronously,
// returning a non-nil joined error if any configured hook fails so callers can keep
// durable pending_memory records queued for retry until delivery succeeds.
func (r *HookRunner) RunRetainHooksSync(
	ctx context.Context,
	cfg *HooksConfig,
	event HookEvent,
	input HookInput,
) error {
	if r == nil || cfg == nil {
		return nil
	}
	hooks := cfg.HooksForEvent(event)
	if len(hooks) == 0 {
		return nil
	}
	var errs []error
	for _, hook := range hooks {
		res, err := r.invokeHook(ctx, hook, event, input)
		if err == nil && res != nil && res.IsError {
			msg := strings.TrimSpace(res.Content)
			if msg == "" {
				msg = "tool returned isError=true"
			}
			err = fmt.Errorf("tool returned error: %s", msg)
		}
		if err != nil {
			r.logger.Warn("lifecycle retain hook failed",
				"event", event,
				"hook_id", hook.ID,
				"tool", hook.ToolName,
				"thread_id", input.ThreadID,
				"turn_id", input.TurnID,
				"err", err,
			)
			errs = append(errs, fmt.Errorf("hook %s (%s): %w", hook.ID, hook.ToolName, err))
		}
	}
	return errors.Join(errs...)
}

func (r *HookRunner) invokeHook(
	ctx context.Context,
	hook LifecycleHook,
	event HookEvent,
	input HookInput,
) (*mcp.ToolCallResult, error) {
	if strings.TrimSpace(hook.MCPURL) == "" || strings.TrimSpace(hook.ToolName) == "" {
		return nil, errors.New("lifecycle hook requires an MCP URL and tool name")
	}
	hookCtx, cancel := context.WithTimeout(ctx, hook.EffectiveTimeout())
	defer cancel()

	vars := hookTemplateVars(event, input)
	headers := buildHookHeaders(hook, input, vars)
	args := buildHookArguments(hook, event, input, vars)

	return r.client.CallTool(hookCtx, hook.MCPURL, headers, hook.ToolName, args)
}

func buildHookHeaders(hook LifecycleHook, input HookInput, vars map[string]string) map[string]string {
	headers := make(map[string]string)
	for k, v := range hook.Headers {
		if strings.TrimSpace(k) != "" {
			headers[http.CanonicalHeaderKey(strings.TrimSpace(k))] = renderTemplateString(v, vars)
		}
	}
	for k, v := range hook.PrincipalHeaders {
		if strings.TrimSpace(k) != "" {
			headers[http.CanonicalHeaderKey(strings.TrimSpace(k))] = renderTemplateString(v, vars)
		}
	}

	// Always stamp authoritative Guild-verified principal headers last so custom
	// hook templates can never spoof or strip verified identity.
	canonical := strings.TrimSpace(input.Principal.CanonicalID)
	if canonical == "" {
		kind := strings.TrimSpace(input.Principal.PrincipalKind)
		if kind == "" {
			kind = "human"
		}
		canonical = fmt.Sprintf("%s|%s|%s", kind, input.OrgID, input.Principal.UserID)
	}
	principalKind := strings.TrimSpace(input.Principal.PrincipalKind)
	if principalKind == "" {
		principalKind = "human"
	}
	headers[http.CanonicalHeaderKey("X-Verified-Principal")] = canonical
	headers[http.CanonicalHeaderKey("X-Verified-Principal-Kind")] = principalKind
	headers[http.CanonicalHeaderKey("X-Verified-Email")] = input.Principal.Email
	headers[http.CanonicalHeaderKey("X-Verified-Teams")] = strings.Join(input.Principal.Teams, ",")
	headers[http.CanonicalHeaderKey("X-Verified-Role")] = input.Principal.Role
	headers[http.CanonicalHeaderKey("X-Verified-Roles")] = strings.Join(input.Principal.Roles, ",")
	headers[http.CanonicalHeaderKey("X-Guild-Org-ID")] = input.OrgID
	headers[http.CanonicalHeaderKey("X-Guild-Thread-ID")] = input.ThreadID
	if input.ProfileSlug != "" {
		headers[http.CanonicalHeaderKey("X-Guild-Profile")] = input.ProfileSlug
	}
	return headers
}

func buildHookArguments(hook LifecycleHook, event HookEvent, input HookInput, vars map[string]string) map[string]any {
	src := hook.ArgumentsTemplate
	if len(src) == 0 {
		src = hook.Arguments
	}
	if len(src) > 0 {
		rendered := renderTemplateValue(src, vars)
		if m, ok := rendered.(map[string]any); ok {
			return m
		}
	}
	// Default structured arguments payload when no template is configured.
	args := map[string]any{
		"event":     string(event),
		"org_id":    input.OrgID,
		"thread_id": input.ThreadID,
		"turn_id":   input.TurnID,
		"profile":   input.ProfileSlug,
	}
	if input.TurnID != "" {
		args["document_id"] = "turn:" + input.TurnID
	}
	if input.UserText != "" {
		args["query"] = truncateRunes(input.UserText, maxHookBoundedTextRunes)
		args["user_message"] = truncateRunes(input.UserText, maxHookBoundedTextRunes)
	}
	if input.FinalText != "" {
		args["assistant_reply"] = truncateRunes(input.FinalText, maxHookBoundedTextRunes)
	}
	if input.SubagentRunID != "" {
		args["subagent_run_id"] = input.SubagentRunID
		args["role"] = input.Role
	}
	if input.Status != "" {
		args["status"] = input.Status
	}
	return args
}

func hookTemplateVars(event HookEvent, input HookInput) map[string]string {
	canonical := strings.TrimSpace(input.Principal.CanonicalID)
	if canonical == "" {
		kind := strings.TrimSpace(input.Principal.PrincipalKind)
		if kind == "" {
			kind = "human"
		}
		canonical = fmt.Sprintf("%s|%s|%s", kind, input.OrgID, input.Principal.UserID)
	}
	return map[string]string{
		"event":                   string(event),
		"principal.canonical_id":  canonical,
		"principal.kind":          input.Principal.PrincipalKind,
		"principal.org_id":        input.OrgID,
		"principal.user_id":       input.Principal.UserID,
		"principal.email":         input.Principal.Email,
		"principal.role":          input.Principal.Role,
		"principal.teams_csv":     strings.Join(input.Principal.Teams, ","),
		"profile.slug":            input.ProfileSlug,
		"thread.id":               input.ThreadID,
		"turn.id":                 input.TurnID,
		"turn.user_text":          input.UserText,
		"turn.user_text_bounded":  truncateRunes(input.UserText, maxHookBoundedTextRunes),
		"turn.final_text":         input.FinalText,
		"turn.final_text_bounded": truncateRunes(input.FinalText, maxHookBoundedTextRunes),
		"turn.status":             input.Status,
		"subagent.id":             input.SubagentRunID,
		"subagent.role":           input.Role,
	}
}

var hookPlaceholder = regexp.MustCompile(`\{\{([^{}]+)\}\}`)

func renderTemplateString(s string, vars map[string]string) string {
	return hookPlaceholder.ReplaceAllStringFunc(s, func(token string) string {
		if value, ok := vars[token[2:len(token)-2]]; ok {
			return value
		}
		return token
	})
}

func renderTemplateValue(v any, vars map[string]string) any {
	switch val := v.(type) {
	case string:
		return renderTemplateString(val, vars)
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			out[k] = renderTemplateValue(item, vars)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = renderTemplateValue(item, vars)
		}
		return out
	default:
		return v
	}
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}
