package threads

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// APIError is a structured HTTP error for thread routes.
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

// RuntimeEventID derives a deterministic UUIDv8-shaped identifier matching runtime.RuntimeEventID.
func RuntimeEventID(key string) string {
	sum := sha256.Sum256([]byte("runtime:" + key))
	h := hex.EncodeToString(sum[:])
	return fmt.Sprintf("%s-%s-8%s-a%s-%s", h[0:8], h[8:12], h[13:16], h[17:20], h[20:32])
}

// KagentEventID derives a deterministic UUIDv8-shaped identifier for legacy kagent-projected events.
func KagentEventID(key string) string {
	sum := sha256.Sum256([]byte("kagent:" + key))
	h := hex.EncodeToString(sum[:])
	return fmt.Sprintf("%s-%s-8%s-a%s-%s", h[0:8], h[8:12], h[13:16], h[17:20], h[20:32])
}

// ChatRow is the wire representation of a Thread in lists and single-thread responses.
type ChatRow struct {
	ID                  string  `json:"id"`
	OrgID               string  `json:"org_id"`
	UserID              string  `json:"user_id"`
	Title               *string `json:"title,omitempty"`
	CreatedAt           string  `json:"created_at"`
	MachineID           *string `json:"machine_id,omitempty"`
	MachineLabel        *string `json:"machine_label,omitempty"`
	Generating          bool    `json:"generating"`
	Unread              bool    `json:"unread"`
	Working             bool    `json:"working"`
	Blocked             bool    `json:"blocked"`
	LastActivityAt      string  `json:"last_activity_at"`
	LastMessagePreview  *string `json:"last_message_preview,omitempty"`
	LastMessageRole     *string `json:"last_message_role,omitempty"`
	ProjectID           *string `json:"project_id,omitempty"`
	ProjectName         *string `json:"project_name,omitempty"`
	ProjectMachineLabel *string `json:"project_machine_label,omitempty"`
	MachineOnline       bool    `json:"machine_online"`
	Type                string  `json:"type"`
	Archived            bool    `json:"archived"`
	Deleted             bool    `json:"deleted"`
	PinnedAt            *string `json:"pinned_at,omitempty"`
	PinRank             *int    `json:"pin_rank,omitempty"`
	AssistantInbox      *bool   `json:"assistant_inbox,omitempty"`
	KagentAgent         *string `json:"kagent_agent,omitempty"`
	KagentSessionID     *string `json:"kagent_session_id,omitempty"`
}

// MessageAttachment is the wire metadata for an attachment chip on a Thread message.
type MessageAttachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	Modality    string `json:"modality"`
}

// ThreadEventRow represents one persisted row from thread_events.
type ThreadEventRow struct {
	ID        string          `json:"id"`
	ChatID    string          `json:"chat_id"`
	Seq       int64           `json:"seq"`
	Event     json.RawMessage `json:"event"`
	CreatedAt string          `json:"created_at"`
}

// QueuedInput represents a pending queued user input waiting for admission.
type QueuedInput struct {
	ID          string              `json:"id"`
	Kind        string              `json:"kind"`
	Mode        string              `json:"mode"`
	Text        string              `json:"text"`
	Attachments []MessageAttachment `json:"attachments"`
	StopAndSend bool                `json:"stop_and_send,omitempty"`
}

// LiveBuffers holds unpersisted streaming text and reasoning buffers for an active Turn.
type LiveBuffers struct {
	Text     string
	Thinking string
	Phase    string
}

// ThreadStateCapture is the atomic snapshot projected into a ThreadState WebSocket frame.
type ThreadStateCapture struct {
	ChatID              string           `json:"chat_id"`
	Seq                 int64            `json:"seq"`
	Events              []ThreadEventRow `json:"events"`
	Text                string           `json:"text"`
	Thinking            string           `json:"thinking"`
	Generating          bool             `json:"generating"`
	Phase               string           `json:"phase,omitempty"`
	ProjectID           *string          `json:"project_id,omitempty"`
	ProjectName         *string          `json:"project_name,omitempty"`
	ProjectMachineLabel *string          `json:"project_machine_label,omitempty"`
	HasMoreEvents       bool             `json:"has_more_events"`
	Compacting          bool             `json:"compacting"`
	CompactionAvailable bool             `json:"compaction_available"`
	Queue               []QueuedInput    `json:"queue,omitempty"`
}

// ContextOccupancy holds the active Session's reported context window usage.
type ContextOccupancy struct {
	Tokens       *int    `json:"tokens"`
	ContextLimit *int    `json:"context_limit"`
	SessionID    *string `json:"session_id,omitempty"`
	Model        *string `json:"model,omitempty"`
	UpdatedAt    *string `json:"updated_at,omitempty"`
}

// SessionInfo holds a Thread's kagent Agent & Session binding.
type SessionInfo struct {
	ChatID    string
	OrgID     string
	UserID    string
	Title     *string
	Agent     *string
	SessionID *string
}

// TurnCommand represents a durable row in turn_commands.
type TurnCommand struct {
	ID           string          `json:"id"`
	OrgID        string          `json:"org_id"`
	UserID       string          `json:"user_id"`
	ChatID       string          `json:"chat_id"`
	Position     int64           `json:"position"`
	Request      json.RawMessage `json:"request"`
	Payload      json.RawMessage `json:"payload"`
	Status       string          `json:"status"`
	InvocationID *string         `json:"invocation_id"`
	KagentTaskID *string         `json:"kagent_task_id,omitempty"`
	StopAndSend  bool            `json:"stop_and_send"`
	CreatedAt    time.Time       `json:"created_at"`
	FinishedAt   *time.Time      `json:"finished_at,omitempty"`
}

// ProjectContext identifies the bound paired-Machine Project on a Turn.
type ProjectContext struct {
	ID      string  `json:"id,omitempty"`
	Name    string  `json:"name"`
	Folder  string  `json:"folder,omitempty"`
	Machine *string `json:"machine"`
}

// MachineBinding is the immutable (project_id, machine_id, folder_path) tuple
// snapshotted onto turn_commands.payload->'machine_binding' at Turn admission.
type MachineBinding struct {
	ProjectID  string `json:"project_id"`
	MachineID  string `json:"machine_id"`
	FolderPath string `json:"folder_path"`
}

// UnmarshalJSON decodes both the canonical object shape {"project_id","machine_id","folder_path"}
// and the legacy 3-element tuple [project_id, machine_id, folder_path].
func (m *MachineBinding) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	if trimmed[0] == '[' {
		var tuple []string
		if err := json.Unmarshal(trimmed, &tuple); err != nil {
			return err
		}
		if len(tuple) != 3 {
			return fmt.Errorf("invalid machine_binding tuple length %d", len(tuple))
		}
		m.ProjectID = tuple[0]
		m.MachineID = tuple[1]
		m.FolderPath = tuple[2]
		return nil
	}
	type alias MachineBinding
	var a alias
	if err := json.Unmarshal(trimmed, &a); err != nil {
		return err
	}
	*m = MachineBinding(a)
	return nil
}

// TurnPayload holds structured fields decoded from turn_commands.payload.
type TurnPayload struct {
	UserMessage         string          `json:"user_message,omitempty"`
	AttachmentIDs       []string        `json:"attachment_ids,omitempty"`
	AgentID             string          `json:"agent_id,omitempty"`
	KagentTarget        string          `json:"kagent_target,omitempty"`
	ForceKagentTarget   bool            `json:"force_kagent_target,omitempty"`
	ProjectID           *string         `json:"project_id,omitempty"`
	MachineID           *string         `json:"machine_id,omitempty"`
	MachineLabel        *string         `json:"machine_label,omitempty"`
	MachineBinding      *MachineBinding `json:"machine_binding,omitempty"`
	KagentStopRequested bool            `json:"kagent_stop_requested,omitempty"`
	Unattended          bool            `json:"unattended,omitempty"`
	SendMode            string          `json:"send_mode,omitempty"`
}

// KagentCommand is an admitted or active hosted kagent Turn command.
type KagentCommand struct {
	ID             string
	ChatID         string
	OrgID          string
	UserID         string
	InvocationID   string
	KagentTaskID   *string
	KagentTarget   string
	CreatedAt      time.Time
	Position       int64
	StopAndSend    bool
	MemberText     string
	Payload        TurnPayload
	ProjectContext *ProjectContext
	MachineBinding *MachineBinding
}

// AttachmentRow represents one row in attachments.
type AttachmentRow struct {
	ID              string  `json:"id"`
	OrgID           string  `json:"org_id"`
	ChatID          string  `json:"chat_id"`
	Filename        string  `json:"filename"`
	ContentType     string  `json:"content_type"`
	SizeBytes       int64   `json:"size_bytes"`
	ObjectKey       string  `json:"-"`
	AuthorKind      string  `json:"author_kind,omitempty"`
	AuthorID        string  `json:"author_id,omitempty"`
	EventID         *string `json:"event_id,omitempty"`
	HostedCommandID *string `json:"hosted_command_id,omitempty"`
	CreatedAt       string  `json:"created_at"`
}

// ToolArtifactRow represents one row in tool_artifacts.
type ToolArtifactRow struct {
	ID          string `json:"id"`
	OrgID       string `json:"org_id"`
	ChatID      string `json:"chat_id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	ObjectKey   string `json:"-"`
	ToolName    string `json:"tool_name"`
	CallID      string `json:"call_id"`
	CreatedAt   string `json:"created_at"`
}

// ActorIdentity is a verified kagent Actor resolved from a Bearer Actor JWT.
type ActorIdentity struct {
	Namespace string
	Name      string
	SessionID string
}

// HostedFileScope describes the active Turn authorized for an Actor's hosted-files call.
type HostedFileScope struct {
	OrgID         string
	UserID        string
	ChatID        string
	CommandID     string
	AuthorID      string
	AttachmentIDs []string
}

// UsageEventInput captures one execution's token counts for PostgreSQL usage_events.
type UsageEventInput struct {
	OrgID           string
	UserID          *string
	TeamID          *string
	ChatID          *string
	RunID           *string
	ExecutionKey    string
	Model           string
	InputTokens     *int64
	OutputTokens    *int64
	ReasoningTokens *int64
	CachedTokens    *int64
	TokenKnown      bool
}

// ApprovalDecision represents a persisted approval_decision event.
type ApprovalDecision struct {
	CallID   string  `json:"call_id"`
	Approved bool    `json:"approved"`
	Reason   *string `json:"reason,omitempty"`
	Expired  bool    `json:"expired"`
}

// SubmitTurnMessage is one chat message element carried by client turn submissions.
type SubmitTurnMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// SpaceRef identifies a Space or SpaceDocument attached to a Turn via @-mention.
type SpaceRef struct {
	Kind  string `json:"kind"`
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
}

// SubmitTurnRequest is the parsed request for POST /api/v1/threads/:id/turns.
type SubmitTurnRequest struct {
	MessageID     string              `json:"message_id"`
	UserMessageID string              `json:"user_message_id"`
	Content       string              `json:"content"`
	Text          string              `json:"text"`
	Messages      []SubmitTurnMessage `json:"messages"`
	AttachmentIDs []string            `json:"attachment_ids"`
	SpaceRefs     []SpaceRef          `json:"space_refs,omitempty"`
	ProjectID     *string             `json:"project_id"`
	SendMode      string              `json:"send_mode"`
	// Unattended and KagentAgent are trusted server-internal execution controls
	// (populated by the Routine scheduler) and are never decoded from public JSON.
	Unattended  bool   `json:"-"`
	KagentAgent string `json:"-"`
}

// CompactionResult reports the outcome of a manual compaction request.
type CompactionResult struct {
	OK           bool   `json:"ok"`
	Status       string `json:"status"`
	TaskID       string `json:"task_id,omitempty"`
	Compacted    bool   `json:"compacted"`
	Reason       string `json:"reason,omitempty"`
	BeforeTokens *int   `json:"before_tokens,omitempty"`
	AfterTokens  *int   `json:"after_tokens,omitempty"`
	Summary      string `json:"summary,omitempty"`
	Seq          int64  `json:"seq"`
}

// OnlineChecker reports whether a paired Machine currently holds a live WebSocket slot.
type OnlineChecker interface {
	MachineOnline(machineID string) bool
}

// ActorAuthenticator resolves an Actor JWT into its verified Agent + Session identity.
type ActorAuthenticator interface {
	ResolveAgentIdentity(ctx context.Context, audience, authHeader string) (*ActorIdentity, error)
}

// TurnRuntime is the narrow runtime interface consumed by HTTP handlers in threads.
type TurnRuntime interface {
	Submit(ctx context.Context, orgID, userID, chatID string, req SubmitTurnRequest) (*TurnCommand, error)
	Stop(ctx context.Context, orgID, userID, chatID string) error
	StopAndSend(ctx context.Context, orgID, userID, chatID, messageID string) error
	RecordApproval(ctx context.Context, chatID, callID string, approved bool) error
	ResolveApproval(ctx context.Context, chatID, callID string) error
	AnswerQuestion(ctx context.Context, chatID, requestID string, answers [][]string) error
	Compact(ctx context.Context, orgID, userID, chatID string) (*CompactionResult, error)
	CompactionStatus(ctx context.Context, chatID, taskID string) (*CompactionResult, error)
	CompactionAvailable(ctx context.Context, chatID string) bool
	SyncTitle(chatID string)
	LiveBuffers(chatID string) LiveBuffers
}
