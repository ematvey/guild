package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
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

	maxSingleHookRecallRunes = 16_000
	maxTotalHookRecallRunes  = 32_000
	maxHookBoundedTextRunes  = 16_000
)

// LifecycleHook configures one swappable MCP tool invoked by Guild Runtime at a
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
		if h.Event == event && strings.TrimSpace(h.MCPURL) != "" && strings.TrimSpace(h.ToolName) != "" {
			out = append(out, h)
		}
	}
	return out
}

// HookInput carries verified turn, thread, profile, and principal context for hook execution.
type HookInput struct {
	OrgID         string
	ThreadID      string
	TurnID        string
	ProfileSlug   string
	SubagentRunID string
	Role          string
	Principal     PrincipalInfo
	UserText      string
	FinalText     string
	Status        string
	ErrorMessage  string
	Metadata      map[string]string
}

// HookRunner executes swappable MCP lifecycle hooks directly from Guild Runtime
// using server/pkg/mcp.Client and stamping Guild-verified principal headers.
type HookRunner struct {
	client *mcp.Client
	logger *slog.Logger
	wg     sync.WaitGroup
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

// Wait blocks until all in-flight asynchronous retain hooks have completed.
func (r *HookRunner) Wait() {
	if r == nil {
		return
	}
	r.wg.Wait()
}

// RunRecallHooks executes all configured recall hooks for event (typically on_session_start
// or before_turn) and returns concatenated, bounded memory context blocks ready to inject
// into StartTurn.turn_instructions.
func (r *HookRunner) RunRecallHooks(
	ctx context.Context,
	cfg *HooksConfig,
	event HookEvent,
	input HookInput,
) (string, error) {
	if r == nil || cfg == nil {
		return "", nil
	}
	hooks := cfg.HooksForEvent(event)
	if len(hooks) == 0 {
		return "", nil
	}

	var sections []string
	totalRunes := 0
	for _, hook := range hooks {
		res, err := r.invokeHook(ctx, hook, event, input)
		if err != nil {
			if hook.IsFailOpen() {
				r.logger.Warn("lifecycle recall hook failed (fail-open)",
					"event", event,
					"hook_id", hook.ID,
					"tool", hook.ToolName,
					"thread_id", input.ThreadID,
					"err", err,
				)
				continue
			}
			return "", fmt.Errorf("lifecycle hook %q (%s) failed: %w", hook.ToolName, event, err)
		}
		if res == nil || res.IsError || !hook.ShouldInjectInstructions() {
			if res != nil && res.IsError {
				if !hook.IsFailOpen() {
					return "", fmt.Errorf("lifecycle hook %q (%s) returned tool error: %s", hook.ToolName, event, strings.TrimSpace(res.Content))
				}
				r.logger.Warn("lifecycle recall hook returned error result (fail-open)",
					"event", event, "hook_id", hook.ID, "tool", hook.ToolName)
			}
			continue
		}
		text := strings.TrimSpace(res.Content)
		if text == "" {
			continue
		}
		text = truncateRunes(text, maxSingleHookRecallRunes)
		rem := maxTotalHookRecallRunes - totalRunes
		if rem <= 0 {
			// Recall text budget is exhausted, but continue executing remaining hooks
			// so fail_open: false compliance/DLP or admission-rejecting hooks still run.
			continue
		}
		if utf8.RuneCountInString(text) > rem {
			text = truncateRunes(text, rem)
		}
		totalRunes += utf8.RuneCountInString(text)

		label := hook.ID
		if strings.TrimSpace(label) == "" {
			label = hook.ToolName
		}
		sections = append(sections, fmt.Sprintf("<recalled_context source=%q>\n%s\n</recalled_context>", label, text))
	}
	return strings.Join(sections, "\n\n"), nil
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

// RunRetainHooks executes all configured post-commit hooks for event asynchronously
// with bounded timeouts so foreground Turn settlement is never blocked.
func (r *HookRunner) RunRetainHooks(
	ctx context.Context,
	cfg *HooksConfig,
	event HookEvent,
	input HookInput,
) {
	if r == nil || cfg == nil {
		return
	}
	hooks := cfg.HooksForEvent(event)
	if len(hooks) == 0 {
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		baseCtx := context.WithoutCancel(ctx)
		_ = r.RunRetainHooksSync(baseCtx, cfg, event, input)
	}()
}

func (r *HookRunner) invokeHook(
	ctx context.Context,
	hook LifecycleHook,
	event HookEvent,
	input HookInput,
) (*mcp.ToolCallResult, error) {
	hookCtx, cancel := context.WithTimeout(ctx, hook.EffectiveTimeout())
	defer cancel()

	vars := hookTemplateVars(event, input)
	headers := buildHookHeaders(hook, input, vars)
	args := buildHookArguments(hook, event, input, vars)

	return r.client.CallTool(hookCtx, hook.MCPURL, headers, hook.ToolName, args)
}

func buildHookHeaders(hook LifecycleHook, input HookInput, vars map[string]string) map[string]string {
	headers := make(map[string]string, len(hook.Headers)+len(hook.PrincipalHeaders)+8)
	for k, v := range hook.Headers {
		if strings.TrimSpace(k) != "" {
			headers[k] = renderTemplateString(v, vars)
		}
	}
	for k, v := range hook.PrincipalHeaders {
		if strings.TrimSpace(k) != "" {
			headers[k] = renderTemplateString(v, vars)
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
	headers["X-Verified-Principal"] = canonical
	headers["X-Verified-Principal-Kind"] = principalKind
	headers["X-Verified-Email"] = input.Principal.Email
	headers["X-Verified-Teams"] = strings.Join(input.Principal.Teams, ",")
	headers["X-Guild-Org-ID"] = input.OrgID
	headers["X-Guild-Thread-ID"] = input.ThreadID
	if input.ProfileSlug != "" {
		headers["X-Guild-Profile"] = input.ProfileSlug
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

func renderTemplateString(s string, vars map[string]string) string {
	if !strings.Contains(s, "{{") {
		return s
	}
	out := s
	for k, v := range vars {
		out = strings.ReplaceAll(out, "{{"+k+"}}", v)
	}
	return out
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
