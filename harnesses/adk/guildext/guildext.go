// Package guildext defines the Guild A2A extension wire contracts implemented
// by Guild-compatible kagent Harnesses:
//
//   - Dynamic per-Turn system instructions (turn-instructions/v1)
//   - Manual session compaction (manual-compaction/v1)
//   - Session context occupancy reporting (context-occupancy/v1)
package guildext

import (
	"encoding/json"
	"strconv"
	"strings"
	"sync"
)

const (
	// TurnInstructionsExtensionURI carries per-Turn dynamic system instructions
	// on inbound A2A Message.Metadata and declares support on the AgentCard.
	TurnInstructionsExtensionURI = "https://guild.dev/extensions/turn-instructions/v1"

	// ManualCompactionExtensionURI carries manual compaction requests on inbound
	// A2A Message.Metadata and structured confirmation results on outbound
	// Artifact and terminal Task/TaskStatusUpdateEvent metadata.
	ManualCompactionExtensionURI = "https://guild.dev/extensions/manual-compaction/v1"

	// ContextOccupancyExtensionURI carries the latest single-request prompt
	// occupancy snapshot on outbound Artifact and terminal Task/Status metadata.
	ContextOccupancyExtensionURI = "https://guild.dev/extensions/context-occupancy/v1"

	// ThinkingExtensionURI carries streamed and finalized model thinking parts
	// on outbound A2A Artifacts and declares support on the AgentCard.
	ThinkingExtensionURI = "https://guild.dev/extensions/thinking/v1"

	// CompactionCommandAnnotation is the Kubernetes Harness annotation naming the
	// verified headless compaction command (for example, "/compact").
	CompactionCommandAnnotation = "guild.dev/compaction-command"

	// ThinkingLabel is the Kubernetes Harness label/annotation advertising
	// streamed thinking support ("true" / "false").
	ThinkingLabel = "guild.dev/thinking"

	// TurnPhaseMetadataKey carries fine-grained runtime turn phase on A2A
	// TaskStatusUpdateEvent metadata.
	TurnPhaseMetadataKey     = "guild.dev/phase"
	TurnPhaseStarting        = "starting"
	TurnPhaseRecallingMemory = "recalling_memory"
	TurnPhaseWorking         = "working"

	// GuildInstructionsPlaceholder is the AgentTemplate system prompt token
	// replaced per Turn with dynamic Guild instructions.
	GuildInstructionsPlaceholder = "{{GUILD_INSTRUCTIONS}}"

	// EscapedInstructionsPlaceholder is the brace-free sentinel used internally
	// when a runtime's template processor would otherwise interpret single/double
	// braces as session state keys.
	EscapedInstructionsPlaceholder = "<<<GUILD_INSTRUCTIONS>>>"

	// EnvCompactionCommand configures the headless compaction command recognized
	// by the Harness runtime (for example, "/compact").
	EnvCompactionCommand = "GUILD_COMPACTION_COMMAND"

	// EnvModelContextWindow configures the model's context window size in tokens.
	EnvModelContextWindow = "GUILD_MODEL_CONTEXT_WINDOW"
)

// CompactionRequest is the inbound A2A metadata payload under
// ManualCompactionExtensionURI.
type CompactionRequest struct {
	Command string `json:"command"`
}

// CompactionResult is the outbound confirmation payload emitted under
// ManualCompactionExtensionURI on terminal Task/Status and Artifact metadata.
type CompactionResult struct {
	Compacted    bool   `json:"compacted"`
	BeforeTokens int    `json:"before_tokens,omitempty"`
	AfterTokens  int    `json:"after_tokens,omitempty"`
	Summary      string `json:"summary,omitempty"`
	Reason       string `json:"reason,omitempty"`
}

// ContextOccupancy is the outbound snapshot emitted under
// ContextOccupancyExtensionURI after each model call and after compaction.
type ContextOccupancy struct {
	SessionID      string `json:"session_id"`
	OccupiedTokens int    `json:"occupied_tokens"`
	ContextLimit   int    `json:"context_limit,omitempty"`
	Model          string `json:"model,omitempty"`
}

// ExtractTurnInstructions reads per-Turn dynamic system instructions from
// inbound A2A Message.Metadata. It accepts either a raw string or an object
// containing an "instructions" string field.
func ExtractTurnInstructions(metadata map[string]any) (string, bool) {
	if len(metadata) == 0 {
		return "", false
	}
	raw, ok := metadata[TurnInstructionsExtensionURI]
	if !ok || raw == nil {
		return "", false
	}
	switch v := raw.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		return trimmed, trimmed != ""
	case map[string]any:
		if text, ok := v["instructions"].(string); ok {
			trimmed := strings.TrimSpace(text)
			return trimmed, trimmed != ""
		}
		return "", false
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return "", false
		}
		var obj struct {
			Instructions string `json:"instructions"`
		}
		if err := json.Unmarshal(encoded, &obj); err != nil {
			return "", false
		}
		trimmed := strings.TrimSpace(obj.Instructions)
		return trimmed, trimmed != ""
	}
}

// EscapePlaceholder replaces GuildInstructionsPlaceholder with the brace-free
// sentinel so template engines that interpret braces do not reject it.
func EscapePlaceholder(template string) string {
	return strings.ReplaceAll(template, GuildInstructionsPlaceholder, EscapedInstructionsPlaceholder)
}

// HasInstructionsPlaceholder reports whether text contains either the literal
// or escaped Guild instructions placeholder.
func HasInstructionsPlaceholder(text string) bool {
	return strings.Contains(text, GuildInstructionsPlaceholder) ||
		strings.Contains(text, EscapedInstructionsPlaceholder)
}

// ApplyTurnInstructions renders a Turn's effective system instruction without
// mutating any shared state.
//
// When base contains {{GUILD_INSTRUCTIONS}} (or its escaped sentinel), every
// occurrence is replaced with turnInstructions, or cleanly removed when
// turnInstructions is empty so the raw placeholder never reaches the model.
// When no placeholder is present and turnInstructions is non-empty,
// turnInstructions is appended to base.
func ApplyTurnInstructions(base, turnInstructions string) string {
	trimmed := strings.TrimSpace(turnInstructions)
	if HasInstructionsPlaceholder(base) {
		out := strings.ReplaceAll(base, GuildInstructionsPlaceholder, trimmed)
		out = strings.ReplaceAll(out, EscapedInstructionsPlaceholder, trimmed)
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

// ExtractCompactionRequest extracts a ManualCompactionExtensionURI payload from
// inbound A2A Message.Metadata.
func ExtractCompactionRequest(metadata map[string]any) (CompactionRequest, bool) {
	if len(metadata) == 0 {
		return CompactionRequest{}, false
	}
	raw, ok := metadata[ManualCompactionExtensionURI]
	if !ok || raw == nil {
		return CompactionRequest{}, false
	}
	switch v := raw.(type) {
	case string:
		cmd := strings.TrimSpace(v)
		if cmd == "" {
			return CompactionRequest{}, false
		}
		return CompactionRequest{Command: cmd}, true
	case map[string]any:
		cmd, _ := v["command"].(string)
		cmd = strings.TrimSpace(cmd)
		if cmd == "" {
			return CompactionRequest{}, false
		}
		return CompactionRequest{Command: cmd}, true
	case CompactionRequest:
		v.Command = strings.TrimSpace(v.Command)
		return v, v.Command != ""
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return CompactionRequest{}, false
		}
		var req CompactionRequest
		if err := json.Unmarshal(encoded, &req); err != nil {
			return CompactionRequest{}, false
		}
		req.Command = strings.TrimSpace(req.Command)
		return req, req.Command != ""
	}
}

// MatchManualCompaction determines whether an inbound Turn is a manual
// compaction command.
//
// Returns (true, "") when compaction should execute, (true, reason) when a
// compaction extension request was sent with an unrecognized command and must
// return compacted=false, and (false, "") for ordinary conversation Turns.
func MatchManualCompaction(configuredCommand, messageText string, metadata map[string]any) (matched bool, rejectReason string) {
	configured := strings.TrimSpace(configuredCommand)
	text := strings.TrimSpace(messageText)
	req, hasMeta := ExtractCompactionRequest(metadata)

	if hasMeta {
		if configured != "" && req.Command != configured {
			return true, "unrecognized compaction command"
		}
		if text != "" && text != req.Command {
			return true, "message text does not match compaction command"
		}
		return true, ""
	}
	if configured != "" && text == configured {
		return true, ""
	}
	return false, ""
}

// CompactionResultMetadata converts CompactionResult into a JSON-compatible map
// for A2A Task/Status/Artifact metadata.
func CompactionResultMetadata(res CompactionResult) map[string]any {
	out := map[string]any{
		"compacted": res.Compacted,
	}
	if res.Compacted {
		out["before_tokens"] = res.BeforeTokens
		out["after_tokens"] = res.AfterTokens
		if res.Summary != "" {
			out["summary"] = res.Summary
		}
	} else if res.Reason != "" {
		out["reason"] = res.Reason
	}
	return out
}

// ContextOccupancyMetadata converts ContextOccupancy into a JSON-compatible map
// for A2A Task/Status/Artifact metadata. ContextLimit is omitted when <= 0.
func ContextOccupancyMetadata(occ ContextOccupancy) map[string]any {
	out := map[string]any{
		"session_id":      occ.SessionID,
		"occupied_tokens": occ.OccupiedTokens,
	}
	if occ.ContextLimit > 0 {
		out["context_limit"] = occ.ContextLimit
	}
	if occ.Model != "" {
		out["model"] = occ.Model
	}
	return out
}

// ThinkingPartMetadata returns the A2A Part metadata value marking a part as
// streamed or finalized model thinking under ThinkingExtensionURI.
func ThinkingPartMetadata(kind string) map[string]any {
	if strings.TrimSpace(kind) == "" {
		kind = "thinking"
	}
	return map[string]any{"kind": strings.TrimSpace(kind)}
}

// ParsePositiveInt parses a positive decimal integer from an environment value,
// returning 0 when empty or invalid.
func ParsePositiveInt(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// SessionOccupancyTracker tracks the latest single-request context occupancy
// per public Session ID. Values represent the last completed LLM request's
// input + output tokens, never cumulative Task totals.
type SessionOccupancyTracker struct {
	mu           sync.RWMutex
	contextLimit int
	defaultModel string
	bySession    map[string]ContextOccupancy
}

// NewSessionOccupancyTracker creates a tracker with an optional configured
// context window limit and fallback model name.
func NewSessionOccupancyTracker(contextLimit int, defaultModel string) *SessionOccupancyTracker {
	return &SessionOccupancyTracker{
		contextLimit: max(contextLimit, 0),
		defaultModel: strings.TrimSpace(defaultModel),
		bySession:    make(map[string]ContextOccupancy),
	}
}

// Record stores the occupancy of the latest completed LLM request for sessionID.
func (t *SessionOccupancyTracker) Record(sessionID string, inputTokens, outputTokens int, model string) ContextOccupancy {
	occupied := max(inputTokens, 0) + max(outputTokens, 0)
	resolvedModel := strings.TrimSpace(model)
	if resolvedModel == "" {
		resolvedModel = t.defaultModel
	}
	occ := ContextOccupancy{
		SessionID:      sessionID,
		OccupiedTokens: occupied,
		ContextLimit:   t.contextLimit,
		Model:          resolvedModel,
	}
	t.mu.Lock()
	t.bySession[sessionID] = occ
	t.mu.Unlock()
	return occ
}

// Reset updates sessionID's occupancy after compaction or reset.
func (t *SessionOccupancyTracker) Reset(sessionID string, occupiedTokens int, model string) ContextOccupancy {
	resolvedModel := strings.TrimSpace(model)
	t.mu.Lock()
	defer t.mu.Unlock()
	if resolvedModel == "" {
		if prev, ok := t.bySession[sessionID]; ok && prev.Model != "" {
			resolvedModel = prev.Model
		} else {
			resolvedModel = t.defaultModel
		}
	}
	occ := ContextOccupancy{
		SessionID:      sessionID,
		OccupiedTokens: max(occupiedTokens, 0),
		ContextLimit:   t.contextLimit,
		Model:          resolvedModel,
	}
	t.bySession[sessionID] = occ
	return occ
}

// Get returns the latest recorded occupancy for sessionID.
func (t *SessionOccupancyTracker) Get(sessionID string) (ContextOccupancy, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	occ, ok := t.bySession[sessionID]
	return occ, ok
}
