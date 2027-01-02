package runtime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/threads"
)

const (
	// DefaultWorkerPool is the default Substrate worker pool for Harnesses.
	DefaultWorkerPool = "guild-default"
	// DefaultSnapshotFidelity is the default Substrate suspension fidelity for Thread Actors.
	DefaultSnapshotFidelity = "volumes"
	// DefaultIdleTimeoutSeconds is the default Substrate idle timeout before suspension.
	DefaultIdleTimeoutSeconds = 600
	// DefaultMaxSubagentDepth is the default max nesting depth for Thread-scoped subagents.
	DefaultMaxSubagentDepth = 2
	// HardMaxSubagentDepth is the system-wide maximum subagent nesting depth enforced by DB and runtime.
	HardMaxSubagentDepth = 3
	// DefaultMaxConcurrentSubagents is the default concurrent active subagents per parent Thread.
	DefaultMaxConcurrentSubagents = 4
	// DefaultMaxTotalSubagentsPerTurn is the default total subagent spawns per parent Turn.
	DefaultMaxTotalSubagentsPerTurn = 12
	// DefaultSubagentTimeoutSeconds is the default execution timeout for a child subagent.
	DefaultSubagentTimeoutSeconds = 300
	// DefaultMaxSubagentTimeoutSeconds is the maximum allowed child subagent execution timeout.
	DefaultMaxSubagentTimeoutSeconds = 900
)

// APIError is a structured HTTP error for runtime control-plane and headless run routes.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }

func ErrBadRequest(msg string) *APIError { return &APIError{http.StatusBadRequest, "bad_request", msg} }
func ErrUnauthorized(msg string) *APIError {
	return &APIError{http.StatusUnauthorized, "unauthorized", msg}
}
func ErrForbidden(msg string) *APIError { return &APIError{http.StatusForbidden, "forbidden", msg} }
func ErrNotFound(msg string) *APIError  { return &APIError{http.StatusNotFound, "not_found", msg} }
func ErrConflict(code, msg string) *APIError {
	return &APIError{http.StatusConflict, code, msg}
}
func ErrInternal(msg string) *APIError {
	return &APIError{http.StatusInternalServerError, "internal", msg}
}

// RuntimeEventID derives a deterministic UUIDv8-shaped identifier for runtime-projected thread_events.
func RuntimeEventID(key string) string {
	sum := sha256.Sum256([]byte("runtime:" + key))
	h := hex.EncodeToString(sum[:])
	return fmt.Sprintf("%s-%s-8%s-a%s-%s", h[0:8], h[8:12], h[13:16], h[17:20], h[20:32])
}

// HarnessCapabilities caches the verified capabilities reported by a Harness image.
type HarnessCapabilities struct {
	HarnessID           string   `json:"harness_id,omitempty"`
	HarnessVersion      string   `json:"harness_version,omitempty"`
	SupportsThinking    bool     `json:"supports_thinking"`
	SupportsCompaction  bool     `json:"supports_compaction"`
	CompactionCommand   string   `json:"compaction_command,omitempty"`
	SupportsSteering    bool     `json:"supports_steering"`
	SupportsApprovals   bool     `json:"supports_approvals"`
	SupportsAskUser     bool     `json:"supports_ask_user"`
	SupportsSubagents   bool     `json:"supports_subagents"`
	ContextWindowTokens int32    `json:"context_window_tokens,omitempty"`
	SupportedProtocols  []string `json:"supported_protocols,omitempty"`
}

// HarnessRow maps directly to the PostgreSQL harnesses table (migration 0164).
type HarnessRow struct {
	ID                   string              `json:"id"`
	OrgID                *string             `json:"org_id,omitempty"`
	Slug                 string              `json:"slug"`
	Label                string              `json:"label"`
	Description          string              `json:"description"`
	ImageRef             string              `json:"image_ref"`
	Capabilities         HarnessCapabilities `json:"capabilities"`
	DefaultCPUMillicores int                 `json:"default_cpu_millicores"`
	DefaultMemoryBytes   int64               `json:"default_memory_bytes"`
	SnapshotFidelity     string              `json:"snapshot_fidelity"`
	WakeupProbePort      int                 `json:"wakeup_probe_port"`
	WakeupProbePath      string              `json:"wakeup_probe_path"`
	WorkerPool           string              `json:"worker_pool"`
	IdleTimeoutSeconds   int                 `json:"idle_timeout_seconds"`
	DefaultEnv           map[string]string   `json:"default_env"`
	Builtin              bool                `json:"builtin"`
	Enabled              bool                `json:"enabled"`
	CreatedAt            time.Time           `json:"created_at"`
	UpdatedAt            time.Time           `json:"updated_at"`
}

// MCPPolicy narrows which MCP integrations and tools are exposed to a Profile.
type MCPPolicy struct {
	Mode                     string   `json:"mode,omitempty"`
	Integrations             []string `json:"integrations,omitempty"`
	ToolAllowlist            []string `json:"tool_allowlist,omitempty"`
	ToolDenylist             []string `json:"tool_denylist,omitempty"`
	ApprovalRequiredTools    []string `json:"approval_required_tools,omitempty"`
	IncludeGuildHistoryTools *bool    `json:"include_guild_history_tools,omitempty"`
	IncludeMachineTools      *bool    `json:"include_machine_tools,omitempty"`
	IncludeAppTools          *bool    `json:"include_app_tools,omitempty"`
	IncludeSpaceTools        *bool    `json:"include_space_tools,omitempty"`
}

// ValidateMCPPolicy verifies that MCPPolicy.Mode is a recognized policy mode.
func ValidateMCPPolicy(p MCPPolicy) error {
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	switch mode {
	case "", "all", "all_allowed", "allowlist", "selected", "denylist", "none":
		return nil
	default:
		return ErrBadRequest(fmt.Sprintf("invalid mcp_policy.mode %q: must be one of all_allowed, all, allowlist, selected, denylist, none", p.Mode))
	}
}

func integrationPatterns(integrations []string) []string {
	var out []string
	for _, raw := range integrations {
		slug := strings.TrimSpace(raw)
		if slug == "" {
			continue
		}
		if slug == "*" ||
			strings.HasSuffix(slug, ":*") ||
			strings.HasSuffix(slug, ".*") ||
			strings.HasSuffix(slug, "_*") ||
			strings.HasSuffix(slug, "__*") {
			out = append(out, slug)
			continue
		}
		out = append(out, slug+":*")
	}
	return dedupeSorted(out)
}

// effectiveMCPToolPolicy translates a Profile's MCPPolicy (Mode, Integrations, ToolAllowlist,
// ToolDenylist) into effective gateway & harness allowlist/denylist pattern slices.
func effectiveMCPToolPolicy(p MCPPolicy) (allowlist []string, denylist []string) {
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	intPatterns := integrationPatterns(p.Integrations)
	denylist = mergeToolDenylist(p.ToolDenylist)

	switch mode {
	case "none":
		return []string{mcp.DenyAllToolAllowlistSentinel}, denylist
	case "allowlist", "selected":
		if len(intPatterns) == 0 {
			return []string{mcp.DenyAllToolAllowlistSentinel}, denylist
		}
		return narrowToolAllowlist(intPatterns, p.ToolAllowlist), denylist
	case "denylist":
		denylist = mergeToolDenylist(p.ToolDenylist, intPatterns)
		return narrowToolAllowlist(p.ToolAllowlist), denylist
	default:
		// "", "all", "all_allowed": if explicit integrations were specified, enforce them
		// as an integration allowlist intersected with ToolAllowlist.
		if len(intPatterns) > 0 {
			return narrowToolAllowlist(intPatterns, p.ToolAllowlist), denylist
		}
		return narrowToolAllowlist(p.ToolAllowlist), denylist
	}
}

// EgressProfileConfig describes outbound network rules applied to an Actor's Substrate EgressPolicy.
type EgressProfileConfig struct {
	Name            string   `json:"name,omitempty"`
	HTTPSAllowlist  []string `json:"https_allowlist,omitempty"`
	TLSAllowlist    []string `json:"tls_allowlist,omitempty"`
	IncludeMITMCert bool     `json:"include_mitm_cert,omitempty"`
}

// UnmarshalJSON accepts either a JSON object or a plain profile name string (e.g. "guild-gateway-only").
func (e *EgressProfileConfig) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*e = EgressProfileConfig{}
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var name string
		if err := json.Unmarshal(data, &name); err != nil {
			return err
		}
		*e = EgressProfileConfig{Name: name}
		return nil
	}
	type alias EgressProfileConfig
	var a alias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*e = EgressProfileConfig(a)
	return nil
}

// SubagentPolicy governs Thread-scoped Native Subagent limits and approval behavior.
type SubagentPolicy struct {
	Enabled               bool     `json:"enabled"`
	MaxDepth              int      `json:"max_depth,omitempty"`
	MaxConcurrent         int      `json:"max_concurrent,omitempty"`
	MaxTotalPerTurn       int      `json:"max_total_per_turn,omitempty"`
	AllowedProfiles       []string `json:"allowed_profiles,omitempty"`
	DefaultModelRoute     string   `json:"default_model_route,omitempty"`
	DefaultTimeoutSeconds int      `json:"default_timeout_seconds,omitempty"`
	MaxTimeoutSeconds     int      `json:"max_timeout_seconds,omitempty"`
	SyncApprovalMode      string   `json:"sync_approval_mode,omitempty"`
	AsyncApprovalMode     string   `json:"async_approval_mode,omitempty"`
}

// Normalized returns a copy of SubagentPolicy with safe v0.9 defaults applied.
func (p SubagentPolicy) Normalized() SubagentPolicy {
	out := p
	if out.MaxDepth <= 0 {
		out.MaxDepth = DefaultMaxSubagentDepth
	}
	if out.MaxDepth > HardMaxSubagentDepth {
		out.MaxDepth = HardMaxSubagentDepth
	}
	if out.MaxConcurrent <= 0 {
		out.MaxConcurrent = DefaultMaxConcurrentSubagents
	}
	if out.MaxTotalPerTurn <= 0 {
		out.MaxTotalPerTurn = DefaultMaxTotalSubagentsPerTurn
	}
	if out.DefaultTimeoutSeconds <= 0 {
		out.DefaultTimeoutSeconds = DefaultSubagentTimeoutSeconds
	}
	if out.MaxTimeoutSeconds <= 0 {
		out.MaxTimeoutSeconds = DefaultMaxSubagentTimeoutSeconds
	}
	if out.DefaultTimeoutSeconds > out.MaxTimeoutSeconds {
		out.DefaultTimeoutSeconds = out.MaxTimeoutSeconds
	}
	if strings.TrimSpace(out.SyncApprovalMode) == "" {
		out.SyncApprovalMode = "bubble_to_parent"
	}
	if strings.TrimSpace(out.AsyncApprovalMode) == "" {
		out.AsyncApprovalMode = "judge_or_deny"
	}
	return out
}

// ProfileRow maps directly to the PostgreSQL profiles table (migration 0164).
type ProfileRow struct {
	SwarmID         *string `json:"swarm_id,omitempty"`
	SwarmInstanceID *string `json:"swarm_instance_id,omitempty"`
	SponsorID       *string `json:"sponsor_id,omitempty"`
	SponsorName string `json:"sponsor_name,omitempty"`
	ID                string              `json:"id"`
	OrgID             string              `json:"org_id"`
	Slug              string              `json:"slug"`
	Label             string              `json:"label"`
	Description       string              `json:"description"`
	HarnessID         string              `json:"harness_id"`
	ModelRoute        string              `json:"model_route"`
	SystemPrompt      string              `json:"system_prompt"`
	MCPPolicy         MCPPolicy           `json:"mcp_policy"`
	EgressProfile     EgressProfileConfig `json:"egress_profile"`
	SubagentPolicy    SubagentPolicy      `json:"subagent_policy"`
	AllowedTeams      []string            `json:"allowed_teams"`
	DefaultSpaceIDs   []string            `json:"default_space_ids,omitempty"`
	RuntimeKind       string              `json:"runtime_kind,omitempty"`       // "guild" | "external_harness"
	SessionMode       string              `json:"session_mode,omitempty"`       // "per_task" | "singleton" (Model B vs Model A)
	SingletonChatID   *string             `json:"singleton_chat_id,omitempty"`  // Persistent Unified Brain thread for Model A
	CanInvoke         []string            `json:"can_invoke,omitempty"`         // Agent Graph allowed target profile slugs
	ExternalHarness    string              `json:"external_harness,omitempty"`   // e.g. "agy", "claude", "codex", "pi"
	MachinePool        string              `json:"machine_pool,omitempty"`       // Team Machine pool or machine_id
	CuratorSpaceID     *string             `json:"curator_space_id,omitempty"`   // Legacy nullable column
	DreamEnabled       bool                `json:"dream_enabled"`                // Automatic background memory consolidation
	DreamIntervalHours int                 `json:"dream_interval_hours"`         // Minimum hours between automatic dream runs
	DreamMinEvents     int                 `json:"dream_min_events"`             // Minimum new activity events before auto-dream
	LastDreamAt        *time.Time          `json:"last_dream_at,omitempty"`
	LastDreamCursor    *time.Time          `json:"last_dream_cursor,omitempty"`
	AvailableInWork    bool                `json:"available_in_work"`
	IsDefaultThread   bool                `json:"is_default_thread"`
	IsDefaultRoutine  bool                `json:"is_default_routine"`
	Revision          int                 `json:"revision"`
	CreatedAt         time.Time           `json:"created_at"`
	UpdatedAt         time.Time           `json:"updated_at"`
}

// MemberProfileView is the redacted member-facing projection of ProfileRow
// returned by GET /api/v1/profiles. It omits internal policy fields such as
// system_prompt, mcp_policy, egress_profile, and subagent_policy.
type MemberProfileView struct {
	SponsorID *string `json:"sponsor_id,omitempty"`
	SponsorName string `json:"sponsor_name,omitempty"`
	ID                string    `json:"id"`
	OrgID             string    `json:"org_id"`
	Slug              string    `json:"slug"`
	Label             string    `json:"label"`
	Description       string    `json:"description"`
	HarnessID         string    `json:"harness_id"`
	ModelRoute        string    `json:"model_route"`
	DefaultSpaceIDs   []string  `json:"default_space_ids,omitempty"`
	RuntimeKind       string    `json:"runtime_kind,omitempty"`
	SessionMode       string    `json:"session_mode,omitempty"`
	SingletonChatID   *string   `json:"singleton_chat_id,omitempty"`
	CanInvoke         []string  `json:"can_invoke,omitempty"`
	ExternalHarness    string    `json:"external_harness,omitempty"`
	MachinePool        string    `json:"machine_pool,omitempty"`
	DreamEnabled       bool      `json:"dream_enabled"`
	DreamIntervalHours int       `json:"dream_interval_hours"`
	LastDreamAt        *time.Time `json:"last_dream_at,omitempty"`
	AvailableInWork    bool      `json:"available_in_work"`
	IsDefaultThread   bool      `json:"is_default_thread"`
	IsDefaultRoutine  bool      `json:"is_default_routine"`
	Revision          int       `json:"revision"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// MemberView returns the safe member-facing projection of a ProfileRow.
func (p ProfileRow) MemberView() MemberProfileView {
	return MemberProfileView{
		SponsorID:         p.SponsorID,
		SponsorName:       p.SponsorName,
		ID:                p.ID,
		OrgID:             p.OrgID,
		Slug:              p.Slug,
		Label:             p.Label,
		Description:       p.Description,
		HarnessID:         p.HarnessID,
		ModelRoute:        p.ModelRoute,
		DefaultSpaceIDs:   p.DefaultSpaceIDs,
		RuntimeKind:       p.RuntimeKind,
		SessionMode:       p.SessionMode,
		SingletonChatID:   p.SingletonChatID,
		CanInvoke:         p.CanInvoke,
		ExternalHarness:    p.ExternalHarness,
		MachinePool:        p.MachinePool,
		DreamEnabled:       p.DreamEnabled,
		DreamIntervalHours: p.DreamIntervalHours,
		LastDreamAt:        p.LastDreamAt,
		AvailableInWork:    p.AvailableInWork,
		IsDefaultThread:   p.IsDefaultThread,
		IsDefaultRoutine:  p.IsDefaultRoutine,
		Revision:          p.Revision,
		CreatedAt:         p.CreatedAt,
		UpdatedAt:         p.UpdatedAt,
	}
}

// ActorBindingRow maps directly to the PostgreSQL actor_bindings table (migration 0164).
type ActorBindingRow struct {
	ActorUID         string     `json:"actor_uid"`
	Atespace         string     `json:"atespace"`
	ActorName        string     `json:"actor_name"`
	OrgID            string     `json:"org_id"`
	UserID           *string    `json:"user_id,omitempty"`
	PrincipalKind    string     `json:"principal_kind"`
	Email            string     `json:"email"`
	Role             string     `json:"role"`
	OIDCRoles        []string   `json:"oidc_roles"`
	ChatID           *string    `json:"chat_id,omitempty"`
	SubagentRunID    *string    `json:"subagent_run_id,omitempty"`
	ProfileID        *string    `json:"profile_id,omitempty"`
	ToolAllowlist    []string   `json:"tool_allowlist,omitempty"`
	ToolDenylist     []string   `json:"tool_denylist,omitempty"`
	EgressPolicyHash string     `json:"egress_policy_hash,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	LastSeenAt       time.Time  `json:"last_seen_at"`
	RevokedAt        *time.Time `json:"revoked_at,omitempty"`
}

// SubagentRunRow maps directly to the PostgreSQL subagent_runs table (migration 0164).
type SubagentRunRow struct {
	ID               string          `json:"id"`
	OrgID            string          `json:"org_id"`
	ParentChatID     string          `json:"parent_chat_id"`
	ParentTurnID     *string         `json:"parent_turn_id,omitempty"`
	ChildChatID      *string         `json:"child_chat_id,omitempty"`
	ParentSubagentID *string         `json:"parent_subagent_id,omitempty"`
	ProfileID        *string         `json:"profile_id,omitempty"`
	ActorUID         *string         `json:"actor_uid,omitempty"`
	ActorName        *string         `json:"actor_name,omitempty"`
	RequestID        *string         `json:"request_id,omitempty"`
	Role             string          `json:"role"`
	Prompt           string          `json:"prompt"`
	Mode             string          `json:"mode"`
	Depth            int             `json:"depth"`
	Status           string          `json:"status"`
	ModelRoute       string          `json:"model_route"`
	ToolAllowlist    []string        `json:"tool_allowlist,omitempty"`
	ToolDenylist     []string        `json:"tool_denylist,omitempty"`
	ResultText       *string         `json:"result_text,omitempty"`
	ErrorText        *string         `json:"error_text,omitempty"`
	UsageJSON        json.RawMessage `json:"usage,omitempty"`
	StartedAt        *time.Time      `json:"started_at,omitempty"`
	CompletedAt      *time.Time      `json:"completed_at,omitempty"`
	DeliveredAt      *time.Time      `json:"delivered_at,omitempty"`
	CreatedAt        time.Time       `json:"created_at"`
	UpdatedAt        time.Time       `json:"updated_at"`
}

// DispatchApprovalRow maps directly to the PostgreSQL dispatch_approvals table (migration 0164).
type DispatchApprovalRow struct {
	RequestEventID  string     `json:"request_event_id"`
	OrgID           *string    `json:"org_id,omitempty"`
	ChatID          *string    `json:"chat_id,omitempty"`
	RuntimeRunID    *string    `json:"runtime_run_id,omitempty"`
	ActorUID        *string    `json:"actor_uid,omitempty"`
	SubagentRunID   *string    `json:"subagent_run_id,omitempty"`
	ToolName        string     `json:"tool_name"`
	ArgumentsHash   string     `json:"arguments_hash"`
	Approved        bool       `json:"approved"`
	DecidedByUserID *string    `json:"decided_by_user_id,omitempty"`
	Reason          string     `json:"reason"`
	CreatedAt       time.Time  `json:"created_at"`
	ConsumedAt      *time.Time `json:"consumed_at,omitempty"`
}

// PrincipalInfo carries the Guild-verified caller identity stamped onto Actor bindings.
type PrincipalInfo struct {
	OrgID         string
	UserID        string
	PrincipalKind string // "human" | "bot" | "workload"
	Email         string
	Role          string // "admin" | "member" | "bot"
	OIDCRoles     []string
	Teams         []string
	CanonicalID   string
	IsBot         bool
}

// ChatBinding describes a Thread's v0.9 Profile and Substrate Actor binding.
type ChatBinding struct {
	ChatID          string
	OrgID           string
	UserID          string
	Type            string
	Title           *string
	ProfileID       *string
	ActiveActorUID  *string
	ActiveActorName *string
	ParentChatID    *string
	SubagentRunID   *string
	ProjectID       *string
	MachineID       *string
	MachineLabel    *string
	Generating      bool
	ArchivedAt      *time.Time
	DeletedAt       *time.Time
}

// RuntimeTurnInput describes a new Turn command accepted into turn_commands.
type RuntimeTurnInput struct {
	CommandID           string
	OrgID               string
	UserID              string
	ChatID              string
	Kind                string // "user_message" | "subagent_result" | "compaction" | "headless_run"
	ProfileID           *string
	SubagentRunID       *string
	UserText            string
	AttachmentIDs       []string
	ProjectID           *string
	Unattended          bool
	StopAndSend         bool
	SendMode            string
	Request             any
	Principal           *PrincipalInfo
	Metadata            map[string]string
	PrincipalKind       string
	PrincipalRole       string
	PrincipalEmail      string
	OIDCRoles           []string
	SuppressQueueNotify bool
}

// UsageCheckpoint persists accumulated harness usage alongside turn_commands replay checkpoints
// so recovering a multi-step turn retains token and cost totals from prior tool rounds.
type UsageCheckpoint struct {
	InputTokens     int64  `json:"input_tokens,omitempty"`
	OutputTokens    int64  `json:"output_tokens,omitempty"`
	CachedTokens    int64  `json:"cached_tokens,omitempty"`
	ReasoningTokens int64  `json:"reasoning_tokens,omitempty"`
	CostMicros      int64  `json:"cost_micros,omitempty"`
	Model           string `json:"model,omitempty"`
	Known           bool   `json:"known,omitempty"`
	UsageSeq        uint64 `json:"usage_seq,omitempty"`
}

// AdmittedTurn represents one claimed running Turn command from turn_commands.
type AdmittedTurn struct {
	ID             string
	ChatID         string
	OrgID          string
	UserID         string
	InvocationID   string
	RuntimeRunID   string
	Kind           string
	ProfileID      *string
	SubagentRunID  *string
	LastHarnessSeq uint64
	StopRequested  bool
	CreatedAt      time.Time
	Position       int64
	StopAndSend    bool
	MemberText     string
	AttachmentIDs  []string
	Unattended     bool
	SendMode       string
	Metadata       map[string]string
	ProjectContext *threads.ProjectContext
	PrincipalKind  string
	PrincipalRole  string
	PrincipalEmail string
	OIDCRoles      []string
	TurnNum        int
	Usage          *UsageCheckpoint
}

// SubagentEvent carries structured Thread-scoped subagent lifecycle updates for Hub/UI projection.
type SubagentEvent struct {
	Type             string         `json:"type"` // subagent_started | subagent_progress | subagent_delta | subagent_completed
	ParentChatID     string         `json:"parent_chat_id"`
	SubagentRunID    string         `json:"subagent_run_id"`
	ChildChatID      string         `json:"child_chat_id,omitempty"`
	ParentSubagentID string         `json:"parent_subagent_id,omitempty"`
	Role             string         `json:"role,omitempty"`
	Mode             string         `json:"mode,omitempty"`
	Depth            int            `json:"depth,omitempty"`
	Status           string         `json:"status,omitempty"`
	Phase            string         `json:"phase,omitempty"`
	ActiveTool       string         `json:"active_tool,omitempty"`
	DeltaKind        string         `json:"delta_kind,omitempty"`
	Delta            string         `json:"delta,omitempty"`
	Summary          string         `json:"summary,omitempty"`
	ErrorMessage     string         `json:"error_message,omitempty"`
	Usage            map[string]any `json:"usage,omitempty"`
}

// RunStreamEvent represents one Server-Sent Event emitted for a Headless Run stream.
type RunStreamEvent struct {
	Seq   uint64         `json:"seq"`
	Event string         `json:"event"`
	Data  map[string]any `json:"data"`
}

// HeadlessRunView is returned by GET /api/v1/runs/{id}.
type HeadlessRunView struct {
	RunID        string           `json:"run_id"`
	ThreadID     string           `json:"thread_id"`
	ProfileID    *string          `json:"profile_id,omitempty"`
	ProfileSlug  string           `json:"profile,omitempty"`
	Status       string           `json:"status"`
	FinalText    string           `json:"final_text,omitempty"`
	ErrorMessage string           `json:"error,omitempty"`
	Tokens       int64            `json:"tokens,omitempty"`
	Subagents    []SubagentRunRow `json:"subagents,omitempty"`
	StartedAt    *time.Time       `json:"started_at,omitempty"`
	FinishedAt   *time.Time       `json:"finished_at,omitempty"`
}

func dedupeSorted(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func mergeToolDenylist(layers ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, layer := range layers {
		for _, raw := range layer {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return out
}

func narrowToolAllowlist(layers ...[]string) []string {
	var result []string
	initialized := false
	for _, layer := range layers {
		clean := cleanNonEmpty(layer)
		if len(clean) == 0 {
			continue
		}
		if slices.Contains(clean, mcp.DenyAllToolAllowlistSentinel) {
			return []string{mcp.DenyAllToolAllowlistSentinel}
		}
		if !initialized {
			result = dedupeSorted(clean)
			initialized = true
			continue
		}
		var next []string
		for _, a := range result {
			for _, b := range clean {
				if inter, ok := intersectToolPatterns(a, b); ok {
					next = append(next, inter)
				}
			}
		}
		result = dedupeSorted(next)
	}
	if !initialized {
		return nil
	}
	if len(result) == 0 {
		return []string{mcp.DenyAllToolAllowlistSentinel}
	}
	return result
}

func cleanNonEmpty(in []string) []string {
	var out []string
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func parseSlugWildcardPattern(p string) (string, bool) {
	for _, suffix := range []string{":*", "__*", ".*", "_*", "/*"} {
		if strings.HasSuffix(p, suffix) {
			slug := strings.TrimSuffix(p, suffix)
			if slug != "" {
				return slug, true
			}
		}
	}
	return "", false
}

func parseExplicitQualifiedPattern(p string) (string, string, bool) {
	for _, sep := range []string{"__", ".", ":", "/"} {
		if idx := strings.Index(p, sep); idx > 0 {
			slug := p[:idx]
			tool := p[idx+len(sep):]
			if slug != "" && tool != "" && tool != "*" {
				return slug, tool, true
			}
		}
	}
	return "", "", false
}

func intersectToolPatterns(a, b string) (string, bool) {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == "" || b == "" {
		return "", false
	}
	if a == "*" {
		return b, true
	}
	if b == "*" {
		return a, true
	}
	if a == b {
		return a, true
	}

	wildA, isWildA := parseSlugWildcardPattern(a)
	wildB, isWildB := parseSlugWildcardPattern(b)
	if isWildA && isWildB {
		if wildA == wildB {
			return wildA + ":*", true
		}
		return "", false
	}
	if isWildA {
		return intersectSlugWildcardWithConcrete(wildA, b)
	}
	if isWildB {
		return intersectSlugWildcardWithConcrete(wildB, a)
	}

	slugA, toolA, isQualA := parseExplicitQualifiedPattern(a)
	slugB, toolB, isQualB := parseExplicitQualifiedPattern(b)
	if isQualA && isQualB {
		if slugA == slugB && toolA == toolB {
			return slugA + ":" + toolA, true
		}
		return "", false
	}
	if isQualA {
		if b == slugA+"_"+toolA || b == toolA {
			return slugA + ":" + toolA, true
		}
		return "", false
	}
	if isQualB {
		if a == slugB+"_"+toolB || a == toolB {
			return slugB + ":" + toolB, true
		}
		return "", false
	}

	// Both a and b have no explicit separator and no wildcard (e.g. "docs_list_items" vs "list_items").
	// Qualify with ":" so the intersection matches ONLY (<slug>, <tool>) and never a literal raw tool
	// named "<slug>_<tool>" on another integration (which the bare pattern did not authorize).
	if strings.HasSuffix(a, "_"+b) && len(a) > len(b)+1 {
		slug := strings.TrimSuffix(a, "_"+b)
		if slug != "" && !strings.HasSuffix(slug, "_") {
			return slug + ":" + b, true
		}
	}
	if strings.HasSuffix(b, "_"+a) && len(b) > len(a)+1 {
		slug := strings.TrimSuffix(b, "_"+a)
		if slug != "" && !strings.HasSuffix(slug, "_") {
			return slug + ":" + a, true
		}
	}
	return "", false
}

func intersectSlugWildcardWithConcrete(slugW, concrete string) (string, bool) {
	if slugQ, toolQ, isQual := parseExplicitQualifiedPattern(concrete); isQual {
		if slugW == slugQ {
			return slugQ + ":" + toolQ, true
		}
		return "", false
	}
	if strings.HasPrefix(concrete, slugW+"_") && len(concrete) > len(slugW)+1 {
		return slugW + ":" + strings.TrimPrefix(concrete, slugW+"_"), true
	}
	// Raw un-namespaced tool name narrowed under slugW wildcard -> bind strictly to slugW:concrete.
	return slugW + ":" + concrete, true
}
