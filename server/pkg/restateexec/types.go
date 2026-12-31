// Package restateexec coordinates hosted execution using Restate.
package restateexec

import (
	"context"
	"time"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/spaces"
	"guild.dev/server/pkg/threads"
)

type Config struct {
	ColdStateTTL       time.Duration
	SandboxIdleTimeout time.Duration
	StopGrace          time.Duration
	InteractionTimeout time.Duration
	RoutineTimeout     time.Duration
	MaxSteps           int
}

func (c Config) defaults() Config {
	if c.ColdStateTTL <= 0 {
		c.ColdStateTTL = 24 * time.Hour
	}
	if c.SandboxIdleTimeout <= 0 {
		c.SandboxIdleTimeout = 30 * time.Minute
	}
	if c.StopGrace <= 0 {
		c.StopGrace = 5 * time.Second
	}
	if c.InteractionTimeout <= 0 {
		c.InteractionTimeout = 15 * time.Minute
	}
	if c.RoutineTimeout <= 0 {
		c.RoutineTimeout = 15 * time.Minute
	}
	return c
}

type SpaceRef = threads.SpaceRef

type SubmitRequest struct {
	MessageID            string                 `json:"message_id"`
	OrgID                string                 `json:"org_id"`
	UserID               string                 `json:"user_id"`
	ChatID               string                 `json:"chat_id"`
	Text                 string                 `json:"text"`
	Metadata             map[string]string      `json:"metadata,omitempty"`
	AttachmentIDs        []string               `json:"attachment_ids,omitempty"`
	SpaceRefs            []SpaceRef             `json:"space_refs,omitempty"`
	Mode                 string                 `json:"mode,omitempty"`
	ProfileID            *string                `json:"profile_id,omitempty"`
	ProfileSlug          string                 `json:"profile_slug,omitempty"`
	ProjectID            *string                `json:"project_id,omitempty"`
	Unattended           bool                   `json:"unattended,omitempty"`
	Ephemeral            bool                   `json:"ephemeral,omitempty"`
	Kind                 string                 `json:"kind,omitempty"`
	ManualTrigger        bool                   `json:"manual_trigger,omitempty"`
	RoutineID            string                 `json:"routine_id,omitempty"`
	RoutineName          string                 `json:"routine_name,omitempty"`
	RoutineTimezone      string                 `json:"routine_timezone,omitempty"`
	RoutineDelivery      string                 `json:"routine_delivery,omitempty"`
	DeliveryChatID       string                 `json:"delivery_chat_id,omitempty"`
	ParentChatID         string                 `json:"parent_chat_id,omitempty"`
	SubagentID           string                 `json:"subagent_id,omitempty"`
	DeliveringSubagentID string                 `json:"delivering_subagent_id,omitempty"`
	SubagentRole         string                 `json:"subagent_role,omitempty"`
	Principal            *runtime.PrincipalInfo `json:"principal,omitempty"`
	ParentResume         *SubmitRequest         `json:"parent_resume,omitempty"`
	ParentUnattended     bool                   `json:"parent_unattended,omitempty"`
	ApprovalChatID       string                 `json:"approval_chat_id,omitempty"`
	SubagentApprovalMode string                 `json:"subagent_approval_mode,omitempty"`
	SubagentLimits       *SubagentLimits        `json:"subagent_limits,omitempty"`
	TimeoutSeconds       int                    `json:"timeout_seconds,omitempty"`
	ModelOverride        string                 `json:"model_override,omitempty"`
	ParentToolPolicy     *agentloop.ToolPolicy  `json:"parent_tool_policy,omitempty"`
	ChildToolPolicy      *agentloop.ToolPolicy  `json:"child_tool_policy,omitempty"`
	Depth                int                    `json:"depth,omitempty"`
	RootTraceID          string                 `json:"root_trace_id,omitempty"`
	ParentSpanID         string                 `json:"parent_span_id,omitempty"`
}

type SubagentLimits struct {
	MaxDepth              int `json:"max_depth,omitempty"`
	MaxConcurrent         int `json:"max_concurrent,omitempty"`
	MaxTotalPerTurn       int `json:"max_total_per_turn,omitempty"`
	DefaultTimeoutSeconds int `json:"default_timeout_seconds,omitempty"`
	MaxTimeoutSeconds     int `json:"max_timeout_seconds,omitempty"`
}

type TurnInput struct {
	EgressProfile runtime.EgressProfileConfig `json:"egress_profile"`
	Number        int                         `json:"number"`
	Step          int                         `json:"step,omitempty"`
	SubmitRequest
	Messages  []agentloop.ModelMessage   `json:"messages"`
	Occupancy agentloop.ContextOccupancy `json:"occupancy"`
	Sandbox   SandboxRef                 `json:"sandbox"`
}

type SandboxRef struct {
	ActorName    string `json:"actor_name"`
	ActorUID     string `json:"actor_uid"`
	TemplateHash string `json:"template_hash"`
	EgressHash   string `json:"egress_hash"`
	ActivitySeq  uint64 `json:"activity_seq"`
	Ephemeral    bool   `json:"ephemeral"`
}

type ChatState struct {
	TurnNumber         int                        `json:"turn_number"`
	Children           []SubmitRequest            `json:"children"`
	Hydrated           bool                       `json:"hydrated"`
	Messages           []agentloop.ModelMessage   `json:"messages"`
	Occupancy          agentloop.ContextOccupancy `json:"occupancy"`
	ActiveTurnID       string                     `json:"active_turn_id"`
	ActiveInvocationID string                     `json:"active_invocation_id"`
	Active             SubmitRequest              `json:"active"`
	StopReason         string                     `json:"stop_reason,omitempty"`
	StoppingTurnID     string                     `json:"stopping_turn_id"`
	Compacting         bool                       `json:"compacting"`
	Queue              []SubmitRequest            `json:"queue"`
	Steers             []SteerInput               `json:"steers"`
	Seen               []string                   `json:"seen"`
	Sandbox            SandboxRef                 `json:"sandbox"`
	ActivitySeq        string                     `json:"activity_seq"`
	HistoryStale       bool                       `json:"history_stale,omitempty"`
	Deleted            bool                       `json:"deleted,omitempty"`
	APECActiveChunks   []agentloop.APECChunk      `json:"apec_active_chunks,omitempty"`
	APECReadyChunks    []agentloop.APECChunk      `json:"apec_ready_chunks,omitempty"`
	APECArchivedCount  int                        `json:"apec_archived_count,omitempty"`
	APECPendingEndIdx  int                        `json:"apec_pending_end_idx,omitempty"`
	APECNextChunkIndex int                        `json:"apec_next_chunk_index,omitempty"`
	APECBaseChunkIndex int                        `json:"apec_base_chunk_index,omitempty"`
	APECHistoryGen     int64                      `json:"apec_history_gen,omitempty"`
	APECEvictedMsgs    int                        `json:"apec_evicted_msgs,omitempty"`
	APECAttempt          int                        `json:"apec_attempt,omitempty"`
	APECFailedChunks     []APECChunkFailure         `json:"apec_failed_chunks,omitempty"`
	PendingPassiveEvents []agentloop.ModelMessage   `json:"pending_passive_events,omitempty"`
}

// APECChunkFailure reports a terminal background APEC summarization/save failure
// back to ChatSession so the reserved span and chunk index can be retried.
type APECChunkFailure struct {
	Generation int64 `json:"generation,omitempty"`
	ChunkIndex int   `json:"chunk_index"`
	StartIdx   int   `json:"start_idx"`
	EndIdx     int   `json:"end_idx"`
}

// APECCheckpoint records the mounted APEC prefix and anchored durable tail so
// cold hydration after EvictColdState restores the exact uncovered model history
// even when live history counts differ from reconstructed thread_events.
type APECCheckpoint struct {
	ActiveIndices  []int                    `json:"active_indices,omitempty"`
	ArchivedCount  int                      `json:"archived_count,omitempty"`
	EvictedMsgs    int                      `json:"evicted_msgs,omitempty"`
	BaseChunkIndex int                      `json:"base_chunk_index,omitempty"`
	RemainingTail  []agentloop.ModelMessage `json:"remaining_tail,omitempty"`
	CheckpointSeq  int64                    `json:"checkpoint_seq,omitempty"`
}

type SessionEndRequest struct {
	OrgID     string `json:"org_id"`
	UserID    string `json:"user_id"`
	Reason    string `json:"reason"`
	ActorName string `json:"actor_name,omitempty"`
	ActorUID  string `json:"actor_uid,omitempty"`
}

type SteerInput struct {
	ID            string   `json:"id"`
	TurnID        string   `json:"turn_id"`
	Text          string   `json:"text"`
	AttachmentIDs []string `json:"attachment_ids"`
	Internal      bool     `json:"internal,omitempty"`
}

type DrainResult struct {
	Steers        []SteerInput `json:"steers"`
	StopRequested bool         `json:"stop_requested"`
}

type TurnResult struct {
	Compaction      *threads.CompactionResult  `json:"compaction,omitempty"`
	TurnID          string                     `json:"turn_id"`
	Status          string                     `json:"status"`
	Text            string                     `json:"text"`
	Error           string                     `json:"error"`
	Messages        []agentloop.ModelMessage   `json:"messages"`
	Occupancy       agentloop.ContextOccupancy `json:"occupancy"`
	Sandbox         SandboxRef                 `json:"sandbox"`
	Usage           agentloop.Usage            `json:"usage"`
	StartedAt       time.Time                  `json:"started_at,omitempty"`
	ApprovalsOK     int                        `json:"approvals_ok,omitempty"`
	ApprovalsDenied int                        `json:"approvals_denied,omitempty"`
}

type CommitResult struct {
	Status  string       `json:"status"`
	Settled bool         `json:"settled"`
	Steers  []SteerInput `json:"steers"`
}

type TurnStatus struct {
	ChatID string `json:"chat_id"`
	Phase  string `json:"phase"`
}
type ApprovalDecision struct {
	CallID   string `json:"call_id"`
	Approved bool   `json:"approved"`
}
type QuestionAnswer struct {
	QuestionID string     `json:"question_id"`
	Answers    [][]string `json:"answers"`
}
type PostTurnInput struct {
	Turn   SubmitRequest
	Result TurnResult
}
type NameThreadInput struct {
	Turn     SubmitRequest
	Settings TurnSettings
}
type SubagentDelivery struct {
	ID     string        `json:"id"`
	Result TurnResult    `json:"result"`
	Parent SubmitRequest `json:"parent"`
}
const (
	// DefaultTurnMaxSteps is 0 (unbounded): turns are not terminated by an
	// arbitrary model step limit unless a Profile or Config explicitly sets one.
	DefaultTurnMaxSteps = 0
	// DefaultTurnMaxCostUSD is 0 (unbounded): per-turn USD circuit breaking is
	// opt-in per Profile/Route; Guild Gateway monthly budgets are authoritative.
	DefaultTurnMaxCostUSD = 0
)

type TurnSettings struct {
	ApprovalPolicyPrompt string
	EgressProfile        runtime.EgressProfileConfig
	Principal            *runtime.PrincipalInfo
	ProfileID            string
	ProfileSlug          string
	ChatTitle            string
	SubagentRole         string
	RuntimeKind          string
	SessionMode          string
	ExternalHarness      string
	MachinePool          string
	AgentMemoryContext   string
	ResolvedProfileID    string
	CanInvoke            []string
	MaxOutputTokens      int
	MaxSteps             int
	MaxCostUSD           float64
	Model                string
	Protocol             agentloop.LLMProtocol
	ContextLimit         int64
	PricePerMTokInUSD    float64
	PricePerMTokOutUSD   float64
	SystemPrompt         string
	Sections             agentloop.PromptSections
	Tools                []agentloop.ToolDef
	Policy               agentloop.ToolPolicy
	Approval             agentloop.ApprovalModes
}

// EffectiveMaxSteps resolves the per-turn hard step cap for the internal Guild
// loop: TurnSettings.MaxSteps if set, else cfgMaxSteps if set, else
// DefaultTurnMaxSteps.
func (s TurnSettings) EffectiveMaxSteps(cfgMaxSteps int) int {
	if s.MaxSteps > 0 {
		return s.MaxSteps
	}
	if cfgMaxSteps > 0 {
		return cfgMaxSteps
	}
	return DefaultTurnMaxSteps
}

// EffectiveMaxCostUSD resolves the per-turn USD cost circuit breaker:
// TurnSettings.MaxCostUSD if positive, 0 if negative (explicitly disabled),
// else DefaultTurnMaxCostUSD.
func (s TurnSettings) EffectiveMaxCostUSD() float64 {
	if s.MaxCostUSD > 0 {
		return s.MaxCostUSD
	}
	if s.MaxCostUSD < 0 {
		return 0
	}
	return DefaultTurnMaxCostUSD
}

type Event struct {
	ApprovalSubagentID string
	RunID              string
	RequestEventID     string
	AttachStaged       bool
	CompactionTail     []agentloop.ModelMessage
	ID                 string
	Type               string
	Payload            map[string]any
}

type ThreadTitleStore interface {
	NameThread(context.Context, SubmitRequest, func(context.Context, string) string) error
}

type Store interface {
	Hydrate(context.Context, string) ([]agentloop.ModelMessage, error)
	Settings(context.Context, SubmitRequest) (TurnSettings, error)
	Admit(context.Context, SubmitRequest) (threads.TurnCommand, error)
	Withdraw(context.Context, string, string) error
	SetRunning(context.Context, SubmitRequest, string) error
	SetStopping(context.Context, string, string) error
	Events(context.Context, string, []Event) error
	Finish(context.Context, SubmitRequest, TurnResult) error
	SaveSandbox(context.Context, string, SandboxRef) error
}

type QueueStore interface {
	Prioritize(context.Context, string, string) error
}

type ColdStore interface {
	ColdState(context.Context, string) (ColdState, error)
}

// DirectStarter atomically admits and starts a turn on an idle Thread in one
// PostgreSQL transaction, avoiding a transient "pending" queue notification
// and emitting user_message + generating=true together.
type DirectStarter interface {
	AdmitAndStart(ctx context.Context, in SubmitRequest, invocation string) (threads.TurnCommand, bool, error)
}
type ColdState struct {
	Messages          []agentloop.ModelMessage   `json:"messages"`
	Occupancy         agentloop.ContextOccupancy `json:"occupancy"`
	Sandbox           SandboxRef                 `json:"sandbox"`
	TurnNumber        int                        `json:"turn_number"`
	APECActiveChunks   []agentloop.APECChunk      `json:"apec_active_chunks,omitempty"`
	APECReadyChunks    []agentloop.APECChunk      `json:"apec_ready_chunks,omitempty"`
	APECArchivedCount  int                        `json:"apec_archived_count,omitempty"`
	APECEvictedMsgs    int                        `json:"apec_evicted_msgs,omitempty"`
	APECBaseChunkIndex int                        `json:"apec_base_chunk_index,omitempty"`
	APECNextChunkIndex int                        `json:"apec_next_chunk_index,omitempty"`
}

type GatewayCallerStore interface {
	GatewayCaller(context.Context, SubmitRequest) (gateway.CallerIdentity, error)
}
type MCPAttachmentStore interface {
	StageMCPAttachment(context.Context, SubmitRequest, mcp.ContentBlock) (agentloop.AttachmentRef, error)
}

type AttachmentMetadataStore interface {
	ResolveAttachments(ctx context.Context, chat string, ids []string) ([]agentloop.AttachmentRef, error)
}

type SubagentFailureStore interface {
	FailChild(ctx context.Context, id, reason string) error
}

type ToolApprovalRequirement struct {
	Required  bool   `json:"required"`
	AlwaysAsk bool   `json:"always_ask"`
	Summary   string `json:"summary,omitempty"`
}

type subagentTarget struct {
	ChatID string
	TurnID string
}

type SubagentStore interface {
	ChildTarget(context.Context, SubmitRequest, string) (subagentTarget, error)
	ReserveChild(context.Context, TurnInput, agentloop.ToolCall, string) (SubmitRequest, bool, error)
	DeliverChild(context.Context, string) error
}

type RoutineStore interface {
	UpdateSchedule(context.Context, string, time.Time, bool) error
	BeginRoutine(context.Context, RoutineInput, string) (SubmitRequest, error)
	FinishRoutine(context.Context, RoutineInput, TurnResult) (string, error)
	ActiveRoutines(context.Context) ([]routines.Routine, error)
}

// RoutineStateReader optionally loads the persisted Routine row so RecordOutcome
// can reconcile failure accounting across schedule generations.
type RoutineStateReader interface {
	GetRoutine(context.Context, string) (*routines.Routine, error)
}

type SandboxManager interface {
	Ensure(context.Context, TurnInput, SandboxRef) (SandboxRef, error)
	Execute(context.Context, SubmitRequest, SandboxRef, agentloop.ToolCall, string) (agentloop.ToolResult, error)
	Suspend(context.Context, SandboxRef) error
	Delete(context.Context, SandboxRef) error
}

// SandboxWorkspaceWriter writes a file inside a running sandbox workspace. The
// sandbox /data volume persists, so large tool output files stay inspectable by
// later shell commands and later Turns.
type SandboxWorkspaceWriter interface {
	WriteWorkspaceFile(ctx context.Context, ref SandboxRef, relativePath, content, idempotencyKey string) error
}

// MachineBridge verifies the bound Machine is online and applies its exec policy
// before dispatching the tool with an exact approval receipt.
type MachineBridge interface {
	Dispatch(context.Context, MachineDispatch) error
}
type MachineDispatch struct {
	Turn            SubmitRequest
	Call            agentloop.ToolCall
	AwakeableID     string
	ApprovalEventID string
	PreApproved     bool
}

type PromptProvider interface {
	Sections(context.Context, SubmitRequest) (agentloop.PromptSections, error)
}

type ToolDefinitionProvider interface {
	ToolDefinitions(context.Context, SubmitRequest) ([]agentloop.ToolDef, error)
}

type GuildToolExecutor interface {
	Execute(context.Context, SubmitRequest, agentloop.ToolCall) (agentloop.ToolResult, error)
}
type Telemetry interface {
	TurnEnded(context.Context, SubmitRequest, TurnResult)
}

type TraceObserver interface {
	Traceparent(rootTraceID, spanID string) string
	ModelStepEnded(context.Context, ModelStepTrace)
	ToolCallEnded(context.Context, ToolCallTrace)
}

type ModelStepTrace struct {
	Turn            SubmitRequest
	SpanID          string
	ParentSpanID    string
	Operation       string
	Model           string
	ResponseModel   string
	RequestMessages []agentloop.ModelMessage
	SystemPrompt    string
	Tools           []agentloop.ToolDef
	ResponseText    string
	Thinking        string
	ToolCalls       []agentloop.ToolCall
	Usage           agentloop.Usage
	CostUSD         float64
	Failed          bool
	Error           string
	StartedAt       time.Time
	FinishedAt      time.Time
}

type ToolCallTrace struct {
	Turn         SubmitRequest
	SpanID       string
	ParentSpanID string
	Call         agentloop.ToolCall
	Executor     string
	Output       agentloop.ToolResult
	StartedAt    time.Time
	FinishedAt   time.Time
}

// RootTraceID returns the logical root trace identifier for a Turn, falling back
// to the Turn's own MessageID for root turns.
func RootTraceID(in SubmitRequest) string {
	if in.RootTraceID != "" {
		return in.RootTraceID
	}
	return in.MessageID
}

func (d Deps) traceObserver() TraceObserver {
	if obs, ok := d.Telemetry.(TraceObserver); ok {
		return obs
	}
	return nil
}

func (d Deps) traceparent(rootID, spanID string) string {
	if obs := d.traceObserver(); obs != nil {
		return obs.Traceparent(rootID, spanID)
	}
	return ""
}

func computeModelCostUSD(settings TurnSettings, usage agentloop.Usage) float64 {
	if settings.PricePerMTokInUSD <= 0 && settings.PricePerMTokOutUSD <= 0 {
		return 0
	}
	nonCachedIn := usage.InputTokens - usage.CachedTokens
	if nonCachedIn < 0 {
		nonCachedIn = 0
	}
	cachedIn := usage.CachedTokens
	if cachedIn < 0 {
		cachedIn = 0
	}
	// Discount cached input tokens (standard 0.1x rate when separate cached pricing is not configured).
	inCost := (float64(nonCachedIn)/1_000_000.0)*settings.PricePerMTokInUSD +
		(float64(cachedIn)/1_000_000.0)*(settings.PricePerMTokInUSD*0.1)
	return inCost + (float64(usage.OutputTokens)/1_000_000.0)*settings.PricePerMTokOutUSD
}

type PushNotifier interface {
	OnTurnEnded(context.Context, SubmitRequest, TurnResult)
}
type StopPublisher interface {
	Stop(context.Context, string) error
}
type LivePublisher = agentloop.LivePublisher

type ScopedHydrator func(context.Context, SubmitRequest, string) ([]byte, string, error)

type Deps struct {
	Prompt             PromptProvider
	HydrateAttachment  ScopedHydrator
	Store              Store
	Routines           RoutineStore
	Subagents          SubagentStore
	Spaces             *spaces.Service
	Sandbox            SandboxManager
	Machine            MachineBridge
	MachineExecPolicy  *machines.ExecPolicy
	GuildTools         GuildToolExecutor
	Live               LivePublisher
	Stops              *StopRegistry
	StopPublisher      StopPublisher
	LLM               *agentloop.LLMClient
	MCP               *agentloop.MCPBridge
	GatewayKey        string
	TitleModel        *config.TitleModelConfig
	Telemetry          Telemetry
	Push               PushNotifier
	ExternalHarness    ExternalHarnessBridge
}
