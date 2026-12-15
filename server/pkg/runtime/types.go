package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/org"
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
	// DefaultHookTimeoutMs is the default MCP lifecycle hook invocation timeout.
	DefaultHookTimeoutMs = 4000
	// DefaultHooksKVKey is the org_kv key storing org-level default MCP lifecycle hooks JSON.
	DefaultHooksKVKey = "default_hooks_config"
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

// CapabilitiesFromProto converts a gRPC CapabilitiesResponse to HarnessCapabilities.
func CapabilitiesFromProto(pb *harnesspb.CapabilitiesResponse) HarnessCapabilities {
	if pb == nil {
		return HarnessCapabilities{}
	}
	return HarnessCapabilities{
		HarnessID:           pb.GetHarnessId(),
		HarnessVersion:      pb.GetHarnessVersion(),
		SupportsThinking:    pb.GetSupportsThinking(),
		SupportsCompaction:  pb.GetSupportsCompaction(),
		CompactionCommand:   pb.GetCompactionCommand(),
		SupportsSteering:    pb.GetSupportsSteering(),
		SupportsApprovals:   pb.GetSupportsApprovals(),
		SupportsAskUser:     pb.GetSupportsAskUser(),
		SupportsSubagents:   pb.GetSupportsSubagents(),
		ContextWindowTokens: pb.GetContextWindowTokens(),
		SupportedProtocols:  append([]string(nil), pb.GetSupportedProtocols()...),
	}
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
		return []string{DenyAllToolAllowlistSentinel}, denylist
	case "allowlist", "selected":
		if len(intPatterns) == 0 {
			return []string{DenyAllToolAllowlistSentinel}, denylist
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
	ID               string              `json:"id"`
	OrgID            string              `json:"org_id"`
	Slug             string              `json:"slug"`
	Label            string              `json:"label"`
	Description      string              `json:"description"`
	HarnessID        string              `json:"harness_id"`
	ModelRoute       string              `json:"model_route"`
	SystemPrompt     string              `json:"system_prompt"`
	MCPPolicy        MCPPolicy           `json:"mcp_policy"`
	EgressProfile    EgressProfileConfig `json:"egress_profile"`
	HooksConfig      *HooksConfig        `json:"hooks_config,omitempty"`
	SubagentPolicy   SubagentPolicy      `json:"subagent_policy"`
	AllowedRoles     []string            `json:"allowed_roles"`
	AvailableInWork  bool                `json:"available_in_work"`
	IsDefaultThread  bool                `json:"is_default_thread"`
	IsDefaultRoutine bool                `json:"is_default_routine"`
	Revision         int                 `json:"revision"`
	CreatedAt        time.Time           `json:"created_at"`
	UpdatedAt        time.Time           `json:"updated_at"`
}

// MemberProfileView is the redacted member-facing projection of ProfileRow
// returned by GET /api/v1/profiles. It omits internal policy and credential-bearing
// fields such as hooks_config, system_prompt, mcp_policy, egress_profile, and subagent_policy.
type MemberProfileView struct {
	ID               string    `json:"id"`
	OrgID            string    `json:"org_id"`
	Slug             string    `json:"slug"`
	Label            string    `json:"label"`
	Description      string    `json:"description"`
	HarnessID        string    `json:"harness_id"`
	ModelRoute       string    `json:"model_route"`
	AvailableInWork  bool      `json:"available_in_work"`
	IsDefaultThread  bool      `json:"is_default_thread"`
	IsDefaultRoutine bool      `json:"is_default_routine"`
	Revision         int       `json:"revision"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// MemberView returns the safe member-facing projection of a ProfileRow.
func (p ProfileRow) MemberView() MemberProfileView {
	return MemberProfileView{
		ID:               p.ID,
		OrgID:            p.OrgID,
		Slug:             p.Slug,
		Label:            p.Label,
		Description:      p.Description,
		HarnessID:        p.HarnessID,
		ModelRoute:       p.ModelRoute,
		AvailableInWork:  p.AvailableInWork,
		IsDefaultThread:  p.IsDefaultThread,
		IsDefaultRoutine: p.IsDefaultRoutine,
		Revision:         p.Revision,
		CreatedAt:        p.CreatedAt,
		UpdatedAt:        p.UpdatedAt,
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

// PrincipalInfo carries the Guild-verified caller identity stamped onto Actor bindings and MCP hooks.
type PrincipalInfo struct {
	OrgID         string
	UserID        string
	PrincipalKind string // "human" | "bot" | "workload"
	Email         string
	Role          string // "admin" | "member" | "bot"
	OIDCRoles     []string
	Teams         []string
	CanonicalID   string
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
	CommandID      string
	OrgID          string
	UserID         string
	ChatID         string
	Kind           string // "user_message" | "subagent_result" | "compaction" | "headless_run"
	ProfileID      *string
	SubagentRunID  *string
	UserText       string
	AttachmentIDs  []string
	ProjectID      *string
	Unattended     bool
	StopAndSend    bool
	SendMode       string
	Request        any
	Metadata       map[string]string
	PrincipalKind  string
	PrincipalRole  string
	PrincipalEmail string
	OIDCRoles      []string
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

// PendingMemoryRecord durably tracks a completed turn's after_turn retain payload inside
// turn_commands.payload.pending_memory (indexed by turn_commands_pending_memory) until
// retain hooks succeed, ensuring crashes or transient hook outages never drop memory retention.
type PendingMemoryRecord struct {
	CommandID   string    `json:"command_id,omitempty"`
	DocumentID  string    `json:"document_id"`
	Event       HookEvent `json:"event"`
	ProfileID   string    `json:"profile_id,omitempty"`
	ProfileSlug string    `json:"profile_slug,omitempty"`
	Input       HookInput `json:"input"`
	Attempts    int       `json:"attempts,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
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
	MachineBinding *threads.MachineBinding
	PrincipalKind  string
	PrincipalRole  string
	PrincipalEmail string
	OIDCRoles      []string
	HooksAdmitted  bool
	MemoryContext  string
	TurnNum        int
	Usage          *UsageCheckpoint
}

// TurnInstructionInput carries per-Turn context for dynamic system instruction assembly.
type TurnInstructionInput struct {
	OrgID          string
	UserID         string
	ChatID         string
	CommandID      string
	UserText       string
	ProjectContext *threads.ProjectContext
	Unattended     bool
}

// InstructionAssembler builds per-Turn dynamic system instructions (OpenUI + Skills + Project AGENTS.md).
type InstructionAssembler interface {
	AssembleTurnInstructions(ctx context.Context, in TurnInstructionInput) (string, error)
}

// StreamSink receives live streaming deltas, phase updates, tool activity, buffer resets, and completion.
// Directly satisfied by *hub.LiveHub.
type StreamSink interface {
	OnLiveDelta(chatID, commandID, kind, content string)
	OnLivePhase(chatID, commandID, phase string)
	OnLiveToolStarted(chatID, commandID, callID, name, arguments, executor string)
	OnLiveToolCompleted(chatID, commandID, callID, name, content string, isError bool)
	OnLiveReset(chatID, commandID string)
	OnLiveDone(chatID, commandID, messageID string)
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

// SubagentSink optionally receives subagent lifecycle events (e.g. for WebSocket fan-out).
type SubagentSink interface {
	OnSubagentEvent(ev SubagentEvent)
}

// TurnEndedHook is invoked asynchronously when a Turn settles terminally (e.g., Web Push).
type TurnEndedHook func(ctx context.Context, orgID, userID, chatID, title string, failed bool)

// OrgSettingsReader reads workspace settings and optional org_kv entries (satisfied by *org.Store).
type OrgSettingsReader interface {
	GetIdentity(ctx context.Context, orgID string) (*org.Identity, error)
}

// AppFunctionApprovalInfo describes the approval classification of an app_call_function invocation.
type AppFunctionApprovalInfo struct {
	ReadOnlyAutoAllow bool
	AlwaysAsk         bool
}

// AppApprovalClassifier resolves approval classification for app_call_function calls.
type AppApprovalClassifier func(ctx context.Context, orgID, userID, appID, fnName string) (AppFunctionApprovalInfo, error)

// ModelRouteInfo describes a guild-gateway model route's wire protocol and context limit.
type ModelRouteInfo struct {
	Protocol      harnesspb.ModelProtocol
	ContextWindow int32
}

// ModelRouteLookup resolves model_route metadata from guild-gateway or PostgreSQL.
type ModelRouteLookup func(ctx context.Context, orgID, modelRoute string) (*ModelRouteInfo, error)

// PrincipalResolver resolves the verified PrincipalInfo for a user/caller.
type PrincipalResolver func(ctx context.Context, orgID, userID string) (*PrincipalInfo, error)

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

// TurnPhaseString maps harnesspb.TurnPhase to the canonical Guild UI phase string.
func TurnPhaseString(p harnesspb.TurnPhase) string {
	switch p {
	case harnesspb.TurnPhase_TURN_PHASE_STARTING:
		return "starting"
	case harnesspb.TurnPhase_TURN_PHASE_RECALLING_MEMORY:
		return "recalling_memory"
	case harnesspb.TurnPhase_TURN_PHASE_WORKING:
		return "working"
	case harnesspb.TurnPhase_TURN_PHASE_WAITING_APPROVAL:
		return "waiting_approval"
	case harnesspb.TurnPhase_TURN_PHASE_WAITING_USER:
		return "waiting_user"
	case harnesspb.TurnPhase_TURN_PHASE_WAITING_SUBAGENTS:
		return "waiting_subagents"
	case harnesspb.TurnPhase_TURN_PHASE_COMPACTING:
		return "compacting"
	default:
		return ""
	}
}
