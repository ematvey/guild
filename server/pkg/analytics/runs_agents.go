package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

func errConflict(code, msg string) *APIError {
	return &APIError{http.StatusConflict, code, msg}
}

// AgentThreadRow represents one Thread linked to an Agent, matching protocol/rest.schema.json#/$defs/AgentThread.
type AgentThreadRow struct {
	ID             string  `json:"id"`
	AgentID        string  `json:"agent_id"`
	UserID         string  `json:"user_id"`
	ChatID         string  `json:"chat_id"`
	Title          string  `json:"title"`
	TitleLocked    bool    `json:"title_locked"`
	Type           string  `json:"type"`
	IsDefault      bool    `json:"is_default"`
	ParentThreadID *string `json:"parent_thread_id"`
	OriginThreadID *string `json:"origin_thread_id"`
	Depth          int     `json:"depth"`
	ClosedAt       *string `json:"closed_at"`
	CreatedAt      string  `json:"created_at"`
	LastActivityAt string  `json:"last_activity_at"`
	Archived       bool    `json:"archived"`
	Deleted        bool    `json:"deleted"`
}

// AgentThreadChatCreator provisions the underlying Thread chat row (wired to threads.Store in httpapi).
type AgentThreadChatCreator interface {
	CreateAgentChat(ctx context.Context, orgID, userID string, title *string) (chatID string, err error)
}

// AgentTurnRequest carries validated inputs to submit a hosted Turn on an Agent Thread.
type AgentTurnRequest struct {
	OrgID         string
	UserID        string
	AgentID       string
	ThreadID      string
	ChatID        string
	MessageID     string
	Content       string
	AttachmentIDs []string
	SendMode      string
}

// AgentTurnReceipt is returned after durably accepting an Agent Thread Turn.
type AgentTurnReceipt struct {
	CommandID string
	ChatID    string
	Status    string
}

// AgentTurnSubmitter submits hosted Turns on an Agent Thread (wired to kagent.Runtime in httpapi).
type AgentTurnSubmitter interface {
	SubmitAgentTurn(ctx context.Context, req AgentTurnRequest) (*AgentTurnReceipt, error)
}

// RunRow represents one historical or active row in agent_runs matching protocol/rest.schema.json#/$defs/AgentRun.
type RunRow struct {
	ID              string  `json:"id"`
	AgentID         *string `json:"agent_id"`
	ChatID          *string `json:"chat_id,omitempty"`
	KagentAgent     *string `json:"kagent_agent,omitempty"`
	UserID          *string `json:"user_id"`
	ThreadID        *string `json:"thread_id"`
	RoutineID       *string `json:"routine_id"`
	ParentRunID     *string `json:"parent_run_id"`
	DelegateAgentID *string `json:"delegate_agent_id"`
	Depth           int     `json:"depth"`
	Trigger         string  `json:"trigger"`
	Status          string  `json:"status"`
	Summary         *string `json:"summary"`
	ErrorCode       *string `json:"error_code"`
	ErrorMessage    *string `json:"error_message"`
	ErrorStep       *string `json:"error_step"`
	Tokens          int64   `json:"tokens"`
	Internal        bool    `json:"internal"`
	StartedAt       *string `json:"started_at"`
	FinishedAt      *string `json:"finished_at"`
	CreatedAt       string  `json:"created_at"`
	AgentName       *string `json:"agent_name"`
	RoutineName     *string `json:"routine_name"`
}

// RunFilters filters GET /api/v1/runs and GET /api/v1/activity.
type RunFilters struct {
	OrgID     string
	ViewerID  string
	IsAdmin   bool
	AgentID   string
	RoutineID string
	Status    string
	Trigger   string
	Before    *time.Time
	Limit     int
}

// AgentRow represents one Guild Agent row matching protocol/rest.schema.json#/$defs/Agent.
type AgentRow struct {
	ID             string          `json:"id"`
	OrgID          string          `json:"org_id"`
	OwnerUserID    string          `json:"owner_user_id"`
	OwnerLabel     *string         `json:"owner_label"`
	OwnerEmail     *string         `json:"owner_email"`
	OwnerAvatarURL *string         `json:"owner_avatar_url"`
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	Model          string          `json:"model"`
	ModelAlias     *string         `json:"model_alias"`
	Tools          []string        `json:"tools"`
	ToolsMode      string          `json:"tools_mode"`
	GenerativeUI   bool            `json:"generative_ui"`
	Visibility     string          `json:"visibility"`
	Resources      json.RawMessage `json:"resources"`
	Status         string          `json:"status"`
	IsPersonal     bool            `json:"is_personal"`
	CanManage      bool            `json:"can_manage"`
	TeamIDs        []string        `json:"team_ids"`
	DeletedAt      *string         `json:"deleted_at"`
	PurgeAfter     *string         `json:"purge_after"`
	CreatedAt      string          `json:"created_at"`
	UpdatedAt      string          `json:"updated_at"`
}

// CoordinationOutcome is one preserved historical row from agent_coordination_inputs.
type CoordinationOutcome struct {
	ID                  string  `json:"id"`
	Kind                string  `json:"kind"`
	SourceName          *string `json:"source_name"`
	SourceKey           *string `json:"source_key"`
	CreatedAt           string  `json:"created_at"`
	DeliveredAt         *string `json:"delivered_at"`
	ReplyQueued         bool    `json:"reply_queued"`
	ReplyMissing        bool    `json:"reply_missing"`
	ReplyDeliveredAt    *string `json:"reply_delivered_at"`
	ReplyFailedAt       *string `json:"reply_failed_at"`
	Decision            *string `json:"decision"`
	DecisionReason      *string `json:"decision_reason"`
	MatchedRule         *string `json:"matched_rule"`
	AcceptedScope       *string `json:"accepted_scope"`
	LaunchedRunID       *string `json:"launched_run_id"`
	LaunchError         *string `json:"launch_error"`
	RunStatus           *string `json:"run_status"`
	WorkReportState     *string `json:"work_report_state"`
	WorkReportSummary   *string `json:"work_report_summary"`
	WorkReportQuestion  *string `json:"work_report_question"`
	SourceChatID        *string `json:"source_chat_id"`
	WorkerChatID        *string `json:"worker_chat_id"`
	Owned               bool    `json:"owned"`
	Retryable           bool    `json:"retryable"`
}

// CoordinationSnapshot is the read-only historical coordinator record snapshot.
type CoordinationSnapshot struct {
	Paused   bool                  `json:"paused"`
	Retired  bool                  `json:"retired"`
	Outcomes []CoordinationOutcome `json:"outcomes"`
}

const runSelectColumns = `
	r.id::text, r.agent_id::text, r.chat_id::text, r.kagent_agent, r.user_id::text, r.thread_id::text,
	r.routine_id::text, r.parent_run_id::text, r.delegate_agent_id::text,
	r.depth, r.trigger, r.status, r.summary, r.error_code, r.error_message,
	r.error_step, r.tokens, r.internal, r.started_at, r.finished_at, r.created_at,
	COALESCE(
	  NULLIF(a.name, ''),
	  NULLIF(split_part(COALESCE(r.kagent_agent, c.kagent_agent, ''), '/', 2), ''),
	  NULLIF(COALESCE(r.kagent_agent, c.kagent_agent, ''), '')
	) AS agent_name,
	rt.name AS routine_name
`

func scanRun(row pgx.Row) (*RunRow, error) {
	var r RunRow
	var startedAt, finishedAt *time.Time
	var createdAt time.Time
	err := row.Scan(
		&r.ID, &r.AgentID, &r.ChatID, &r.KagentAgent, &r.UserID, &r.ThreadID,
		&r.RoutineID, &r.ParentRunID, &r.DelegateAgentID,
		&r.Depth, &r.Trigger, &r.Status, &r.Summary, &r.ErrorCode, &r.ErrorMessage,
		&r.ErrorStep, &r.Tokens, &r.Internal, &startedAt, &finishedAt, &createdAt,
		&r.AgentName, &r.RoutineName,
	)
	if err != nil {
		return nil, err
	}
	r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	if startedAt != nil {
		s := startedAt.UTC().Format(time.RFC3339Nano)
		r.StartedAt = &s
	}
	if finishedAt != nil {
		s := finishedAt.UTC().Format(time.RFC3339Nano)
		r.FinishedAt = &s
	}
	return &r, nil
}

// ListRuns returns agent_runs visible to the caller (admins see whole org; members see own non-internal runs).
func (s *Store) ListRuns(ctx context.Context, f RunFilters) ([]RunRow, error) {
	if f.Limit < 1 {
		f.Limit = 50
	}
	if f.Limit > 200 {
		f.Limit = 200
	}
	args := []any{f.OrgID}
	where := []string{"COALESCE(r.org_id, c.org_id, a.org_id) = $1::uuid"}
	if !f.IsAdmin {
		args = append(args, f.ViewerID)
		where = append(where, fmt.Sprintf("r.user_id = $%d::uuid AND NOT r.internal", len(args)))
	}
	if f.AgentID != "" {
		args = append(args, f.AgentID)
		if crypto.IsUUID(f.AgentID) {
			where = append(where, fmt.Sprintf("r.agent_id = $%d::uuid", len(args)))
		} else {
			where = append(where, fmt.Sprintf("COALESCE(r.kagent_agent, c.kagent_agent) = $%d", len(args)))
		}
	}
	if f.RoutineID != "" {
		args = append(args, f.RoutineID)
		where = append(where, fmt.Sprintf("r.routine_id = $%d::uuid", len(args)))
	}
	if f.Status != "" {
		args = append(args, f.Status)
		where = append(where, fmt.Sprintf("r.status = $%d", len(args)))
	}
	if f.Trigger != "" {
		args = append(args, f.Trigger)
		where = append(where, fmt.Sprintf("r.trigger = $%d", len(args)))
	}
	if f.Before != nil {
		args = append(args, f.Before.UTC())
		where = append(where, fmt.Sprintf("r.created_at < $%d::timestamptz", len(args)))
	}
	args = append(args, f.Limit)

	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`SELECT %s
		 FROM agent_runs r
		 LEFT JOIN agents a ON a.id = r.agent_id
		 LEFT JOIN chats c ON c.id = r.chat_id
		 LEFT JOIN agent_routines rt ON rt.id = r.routine_id
		 WHERE %s
		 ORDER BY r.created_at DESC, r.id DESC
		 LIMIT $%d`, runSelectColumns, strings.Join(where, " AND "), len(args)),
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]RunRow, 0)
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// GetRun returns one run visible to the caller, plus its linked thread if any.
func (s *Store) GetRun(ctx context.Context, orgID, viewerID string, isAdmin bool, runID string) (*RunRow, *ConversationThread, error) {
	r, err := scanRun(s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s
		 FROM agent_runs r
		 LEFT JOIN agents a ON a.id = r.agent_id
		 LEFT JOIN chats c ON c.id = r.chat_id
		 LEFT JOIN agent_routines rt ON rt.id = r.routine_id
		 WHERE r.id = $1::uuid AND COALESCE(r.org_id, c.org_id, a.org_id) = $2::uuid`, runSelectColumns),
		runID, orgID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, errNotFound("no such run")
	}
	if err != nil {
		return nil, nil, err
	}
	if !isAdmin {
		if r.Internal || r.UserID == nil || *r.UserID != viewerID {
			return nil, nil, errNotFound("no such run")
		}
	}

	var thread *ConversationThread
	if r.ThreadID != nil {
		var ct ConversationThread
		err := s.pool.QueryRow(ctx,
			`SELECT t.id::text, t.chat_id::text, t.type, t.parent_thread_id::text, pt.chat_id::text, pt.title
			 FROM agent_threads t
			 JOIN chats c ON c.id = t.chat_id
			 LEFT JOIN agent_threads pt ON pt.id = t.parent_thread_id AND ($3::bool OR pt.execution_role <> 'coordinator')
			 WHERE c.org_id = $1::uuid AND t.id = $2::uuid AND ($3::bool OR NOT c.internal)`,
			orgID, *r.ThreadID, isAdmin,
		).Scan(&ct.ID, &ct.ChatID, &ct.Type, &ct.ParentThreadID, &ct.ParentChatID, &ct.ParentTitle)
		if err == nil {
			thread = &ct
		}
	} else if r.ChatID != nil {
		var cid string
		err := s.pool.QueryRow(ctx,
			`SELECT c.id::text
			 FROM chats c
			 WHERE c.org_id = $1::uuid AND c.id = $2::uuid AND ($3::bool OR NOT c.internal)`,
			orgID, *r.ChatID, isAdmin,
		).Scan(&cid)
		if err == nil {
			thread = &ConversationThread{
				ID:     cid,
				ChatID: cid,
				Type:   "user",
			}
		}
	}
	return r, thread, nil
}

// ListChildRuns lists child runs of runID visible to the caller.
func (s *Store) ListChildRuns(ctx context.Context, orgID, viewerID string, isAdmin bool, runID string) ([]RunRow, error) {
	if _, _, err := s.GetRun(ctx, orgID, viewerID, isAdmin, runID); err != nil {
		return nil, err
	}
	args := []any{orgID, runID}
	extra := ""
	if !isAdmin {
		args = append(args, viewerID)
		extra = " AND r.user_id = $3::uuid AND NOT r.internal"
	}
	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`SELECT %s
		 FROM agent_runs r
		 LEFT JOIN agents a ON a.id = r.agent_id
		 LEFT JOIN chats c ON c.id = r.chat_id
		 LEFT JOIN agent_routines rt ON rt.id = r.routine_id
		 WHERE COALESCE(r.org_id, c.org_id, a.org_id) = $1::uuid AND r.parent_run_id = $2::uuid%s
		 ORDER BY r.created_at ASC, r.id ASC`, runSelectColumns, extra),
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]RunRow, 0)
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func agentSelectColumns(viewerParam, isAdminParam string) string {
	return fmt.Sprintf(`
		a.id::text, a.org_id::text, a.owner_user_id::text,
		COALESCE(NULLIF(u.display_name, ''), u.email) AS owner_label,
		u.email AS owner_email,
		u.avatar_url AS owner_avatar_url,
		a.name, a.description, a.model,
		a.tools, a.tools_mode, a.generative_ui, a.visibility, a.resources,
		a.status, a.is_personal,
		(
		  %s::bool
		  OR a.owner_user_id = %s::uuid
		  OR EXISTS (
		    SELECT 1 FROM agent_access aa
		    WHERE aa.agent_id = a.id AND aa.level = 'edit' AND (
		      aa.user_id = %s::uuid
		      OR EXISTS (
		        SELECT 1 FROM team_members tm
		        WHERE tm.team_id = aa.team_id AND tm.user_id = %s::uuid
		      )
		    )
		  )
		) AS can_manage,
		COALESCE(
		  ARRAY(
		    SELECT aa.team_id::text
		    FROM agent_access aa
		    WHERE aa.agent_id = a.id AND aa.team_id IS NOT NULL
		    ORDER BY aa.team_id
		  ),
		  ARRAY[]::text[]
		) AS team_ids,
		a.deleted_at, a.purge_after, a.created_at, a.updated_at
	`, isAdminParam, viewerParam, viewerParam, viewerParam)
}

func scanAgent(row pgx.Row) (*AgentRow, error) {
	var a AgentRow
	var toolsRaw json.RawMessage
	var deletedAt, purgeAfter *time.Time
	var createdAt, updatedAt time.Time
	err := row.Scan(
		&a.ID, &a.OrgID, &a.OwnerUserID,
		&a.OwnerLabel, &a.OwnerEmail, &a.OwnerAvatarURL,
		&a.Name, &a.Description, &a.Model,
		&toolsRaw, &a.ToolsMode, &a.GenerativeUI, &a.Visibility, &a.Resources,
		&a.Status, &a.IsPersonal, &a.CanManage, &a.TeamIDs,
		&deletedAt, &purgeAfter, &createdAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	a.Tools = make([]string, 0)
	if len(toolsRaw) > 0 {
		var parsed []string
		if json.Unmarshal(toolsRaw, &parsed) == nil && parsed != nil {
			a.Tools = parsed
		}
	}
	if a.TeamIDs == nil {
		a.TeamIDs = make([]string, 0)
	}
	if len(a.Resources) == 0 {
		a.Resources = json.RawMessage("{}")
	}
	if deletedAt != nil {
		s := deletedAt.UTC().Format(time.RFC3339Nano)
		a.DeletedAt = &s
	}
	if purgeAfter != nil {
		s := purgeAfter.UTC().Format(time.RFC3339Nano)
		a.PurgeAfter = &s
	}
	a.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	a.UpdatedAt = updatedAt.UTC().Format(time.RFC3339Nano)
	return &a, nil
}

// ListAgents lists historical/mapped Guild Agents visible to the caller.
func (s *Store) ListAgents(ctx context.Context, orgID, viewerID string, isAdmin bool, includeArchived bool, status string) ([]AgentRow, error) {
	args := []any{orgID, viewerID, isAdmin}
	where := []string{
		`a.org_id = $1::uuid`,
		`(
		   $3::bool
		   OR a.owner_user_id = $2::uuid
		   OR (
		     NOT a.is_personal
		     AND (
		       a.visibility = 'org'
		       OR EXISTS (SELECT 1 FROM agent_access aa WHERE aa.agent_id = a.id AND aa.user_id = $2::uuid)
		       OR EXISTS (
		         SELECT 1 FROM agent_access aa
		         JOIN team_members tm ON tm.team_id = aa.team_id
		         WHERE aa.agent_id = a.id AND tm.user_id = $2::uuid
		       )
		     )
		   )
		 )`,
	}
	if status != "" {
		args = append(args, status)
		where = append(where, fmt.Sprintf("a.status = $%d", len(args)))
	} else if !includeArchived {
		where = append(where, "a.status = 'active'")
	} else {
		where = append(where, "a.status <> 'deleted'")
	}

	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`SELECT %s FROM agents a LEFT JOIN users u ON u.id = a.owner_user_id WHERE %s ORDER BY a.created_at DESC`,
			agentSelectColumns("$2", "$3"), strings.Join(where, " AND ")),
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AgentRow, 0)
	for rows.Next() {
		a, err := scanAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// GetAgent fetches one Agent visible to the caller (returns 404 when invisible or missing).
func (s *Store) GetAgent(ctx context.Context, orgID, viewerID string, isAdmin bool, agentID string) (*AgentRow, error) {
	a, err := scanAgent(s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s FROM agents a
		 LEFT JOIN users u ON u.id = a.owner_user_id
		 WHERE a.id = $1::uuid AND a.org_id = $2::uuid
		   AND (
		     $4::bool
		     OR a.owner_user_id = $3::uuid
		     OR (
		       NOT a.is_personal
		       AND (
		         a.visibility = 'org'
		         OR EXISTS (SELECT 1 FROM agent_access aa WHERE aa.agent_id = a.id AND aa.user_id = $3::uuid)
		         OR EXISTS (
		           SELECT 1 FROM agent_access aa
		           JOIN team_members tm ON tm.team_id = aa.team_id
		           WHERE aa.agent_id = a.id AND tm.user_id = $3::uuid
		         )
		       )
		     )
		   )`, agentSelectColumns("$3", "$4")),
		agentID, orgID, viewerID, isAdmin,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such agent")
	}
	return a, err
}

// GetCoordinationSnapshot returns preserved historical coordinator records for an Agent.
// Coordinators and background workers are retired; this read path preserves historical audit visibility.
func (s *Store) GetCoordinationSnapshot(ctx context.Context, orgID, viewerID string, isAdmin bool, agentID string) (*CoordinationSnapshot, error) {
	if _, err := s.GetAgent(ctx, orgID, viewerID, isAdmin, agentID); err != nil {
		return nil, err
	}

	var pausedAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT paused_at FROM agent_coordination_state WHERE agent_id = $1::uuid`,
		agentID,
	).Scan(&pausedAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	rows, err := s.pool.Query(ctx,
		`SELECT i.id::text, i.kind, i.source_name, i.source_key,
		        i.created_at, i.delivered_at,
		        i.reply_due_at IS NOT NULL AS reply_queued,
		        i.reply_missing, i.reply_delivered_at, i.reply_failed_at,
		        i.decision, i.decision_reason, i.matched_rule, i.accepted_scope,
		        r.id::text AS launched_run_id, i.launch_error, r.status AS run_status,
		        r.work_report_state, r.work_report_summary, r.work_report_question,
		        CASE WHEN i.user_id = $2::uuid THEN origin.chat_id::text END AS source_chat_id,
		        CASE WHEN i.user_id = $2::uuid THEN worker.chat_id::text END AS worker_chat_id,
		        (i.user_id = $2::uuid) AS owned
		 FROM agent_coordination_inputs i
		 LEFT JOIN agent_runs r ON r.id = COALESCE(i.launched_run_id, i.followup_run_id)
		 LEFT JOIN agent_threads origin ON origin.id = i.source_thread_id AND origin.user_id = i.user_id
		 LEFT JOIN agent_threads worker ON worker.id = r.thread_id AND worker.user_id = i.user_id
		 WHERE i.agent_id = $1::uuid
		   AND ($3::bool OR i.user_id = $2::uuid)
		   AND i.kind IN ('request', 'candidate', 'work_followup')
		 ORDER BY i.seq DESC
		 LIMIT 100`,
		agentID, viewerID, isAdmin,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	outcomes := make([]CoordinationOutcome, 0)
	for rows.Next() {
		var o CoordinationOutcome
		var createdAt time.Time
		var deliveredAt, replyDeliveredAt, replyFailedAt *time.Time
		if err := rows.Scan(
			&o.ID, &o.Kind, &o.SourceName, &o.SourceKey,
			&createdAt, &deliveredAt,
			&o.ReplyQueued,
			&o.ReplyMissing, &replyDeliveredAt, &replyFailedAt,
			&o.Decision, &o.DecisionReason, &o.MatchedRule, &o.AcceptedScope,
			&o.LaunchedRunID, &o.LaunchError, &o.RunStatus,
			&o.WorkReportState, &o.WorkReportSummary, &o.WorkReportQuestion,
			&o.SourceChatID, &o.WorkerChatID, &o.Owned,
		); err != nil {
			return nil, err
		}
		o.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		if deliveredAt != nil {
			s := deliveredAt.UTC().Format(time.RFC3339Nano)
			o.DeliveredAt = &s
		}
		if replyDeliveredAt != nil {
			s := replyDeliveredAt.UTC().Format(time.RFC3339Nano)
			o.ReplyDeliveredAt = &s
		}
		if replyFailedAt != nil {
			s := replyFailedAt.UTC().Format(time.RFC3339Nano)
			o.ReplyFailedAt = &s
		}
		o.Retryable = false
		outcomes = append(outcomes, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return &CoordinationSnapshot{
		Paused:   pausedAt != nil,
		Retired:  true,
		Outcomes: outcomes,
	}, nil
}

const agentThreadSelectColumns = `
	t.id::text, t.agent_id::text, t.user_id::text, t.chat_id::text,
	COALESCE(t.title, ''), t.title_locked, t.type,
	t.parent_thread_id::text, t.origin_thread_id::text, t.depth,
	t.closed_at, t.created_at, t.last_activity_at,
	c.archived_at IS NOT NULL AS archived, c.deleted_at IS NOT NULL AS deleted
`

func scanAgentThread(row pgx.Row) (*AgentThreadRow, error) {
	var t AgentThreadRow
	var closedAt *time.Time
	var createdAt, lastActivity time.Time
	err := row.Scan(
		&t.ID, &t.AgentID, &t.UserID, &t.ChatID,
		&t.Title, &t.TitleLocked, &t.Type,
		&t.ParentThreadID, &t.OriginThreadID, &t.Depth,
		&closedAt, &createdAt, &lastActivity,
		&t.Archived, &t.Deleted,
	)
	if err != nil {
		return nil, err
	}
	t.IsDefault = false
	t.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	t.LastActivityAt = lastActivity.UTC().Format(time.RFC3339Nano)
	if closedAt != nil {
		s := closedAt.UTC().Format(time.RFC3339Nano)
		t.ClosedAt = &s
	}
	return &t, nil
}

// ListAgentThreads lists active, non-internal Threads linked to agentID visible to the caller
// (org admins see all members' display threads for the Agent; members see only their own).
func (s *Store) ListAgentThreads(ctx context.Context, orgID, viewerID string, isAdmin bool, agentID string) ([]AgentThreadRow, error) {
	if _, err := s.GetAgent(ctx, orgID, viewerID, isAdmin, agentID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`SELECT %s
		 FROM agent_threads t
		 JOIN chats c ON c.id = t.chat_id
		 LEFT JOIN agent_threads parent ON parent.id = t.parent_thread_id
		 WHERE (t.agent_id = $1::uuid OR (parent.agent_id = $1::uuid AND parent.execution_role = 'coordinator'))
		   AND c.org_id = $2::uuid
		   AND ($3::bool OR t.user_id = $4::uuid)
		   AND NOT c.internal
		   AND (t.type = 'user' OR COALESCE(parent.execution_role = 'coordinator', false))
		   AND c.archived_at IS NULL
		   AND c.deleted_at IS NULL
		 ORDER BY t.last_activity_at DESC, t.id DESC
		 LIMIT 100`, agentThreadSelectColumns),
		agentID, orgID, isAdmin, viewerID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AgentThreadRow, 0)
	for rows.Next() {
		row, err := scanAgentThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *row)
	}
	return out, rows.Err()
}

// CreateAgentThread creates a caller-owned Thread linked in agent_threads to agentID with type='user',
// emitting guild_agent_threads and guild_workspace notifications.
func (s *Store) CreateAgentThread(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	agentID, title string,
	chatCreator AgentThreadChatCreator,
) (*AgentThreadRow, error) {
	agent, err := s.GetAgent(ctx, orgID, userID, isAdmin, agentID)
	if err != nil {
		return nil, err
	}
	if agent.Status == "deleting" || agent.Status == "deleted" {
		return nil, errConflict("agent_deleting", "agent is being deleted")
	}

	cleanTitleStr := strings.TrimSpace(title)
	var cleanTitlePtr *string
	if cleanTitleStr != "" {
		cleanTitlePtr = &cleanTitleStr
	}

	var chatID string
	createdExternally := false
	if chatCreator != nil {
		cid, err := chatCreator.CreateAgentChat(ctx, orgID, userID, cleanTitlePtr)
		if err != nil {
			return nil, err
		}
		chatID = cid
		createdExternally = true
	}

	threadID := crypto.UUIDv7()
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if chatID == "" {
			chatID = crypto.UUIDv7()
			if _, err := tx.Exec(ctx,
				`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1::uuid, $2::uuid, $3::uuid, $4)`,
				chatID, orgID, userID, cleanTitlePtr,
			); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO agent_threads (id, agent_id, user_id, chat_id, title, title_locked, type)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5, false, 'user')`,
			threadID, agentID, userID, chatID, cleanTitleStr,
		); err != nil {
			return err
		}
		atPayload, _ := json.Marshal(map[string]string{
			"org_id":   orgID,
			"user_id":  userID,
			"agent_id": agentID,
		})
		if err := db.Notify(ctx, tx, "guild_agent_threads", string(atPayload)); err != nil {
			return err
		}
		if err := db.Notify(ctx, tx, "guild_subagent_tree", chatID); err != nil {
			return err
		}
		if err := db.Notify(ctx, tx, "guild_activity_conversation", chatID); err != nil {
			return err
		}
		wsPayload, _ := json.Marshal(map[string]any{
			"org_id":  orgID,
			"user_id": userID,
			"parts":   []string{"chats"},
		})
		return db.Notify(ctx, tx, "guild_workspace", string(wsPayload))
	})
	if err != nil {
		if createdExternally && chatID != "" {
			_, _ = s.pool.Exec(ctx, `DELETE FROM chats WHERE id = $1::uuid AND org_id = $2::uuid`, chatID, orgID)
			_ = db.Notify(ctx, s.pool, "guild_activity_conversation", chatID)
		}
		return nil, err
	}

	row, err := scanAgentThread(s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT %s
		 FROM agent_threads t
		 JOIN chats c ON c.id = t.chat_id
		 WHERE t.id = $1::uuid AND c.org_id = $2::uuid`, agentThreadSelectColumns),
		threadID, orgID,
	))
	if err != nil {
		return nil, err
	}
	return row, nil
}

// GetOwnedAgentThread loads one non-deleted, non-internal Thread linked to agentID and owned by userID,
// matched by threadID (when non-empty) or chatID.
func (s *Store) GetOwnedAgentThread(ctx context.Context, orgID, userID, agentID, threadID, chatID string) (*AgentThreadRow, error) {
	var row pgx.Row
	if threadID != "" {
		row = s.pool.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s
			 FROM agent_threads t
			 JOIN chats c ON c.id = t.chat_id
			 WHERE t.id = $1::uuid AND t.agent_id = $2::uuid AND t.user_id = $3::uuid
			   AND c.org_id = $4::uuid AND NOT c.internal AND c.deleted_at IS NULL`, agentThreadSelectColumns),
			threadID, agentID, userID, orgID,
		)
	} else {
		row = s.pool.QueryRow(ctx,
			fmt.Sprintf(`SELECT %s
			 FROM agent_threads t
			 JOIN chats c ON c.id = t.chat_id
			 WHERE t.chat_id = $1::uuid AND t.agent_id = $2::uuid AND t.user_id = $3::uuid
			   AND c.org_id = $4::uuid AND NOT c.internal AND c.deleted_at IS NULL`, agentThreadSelectColumns),
			chatID, agentID, userID, orgID,
		)
	}
	t, err := scanAgentThread(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such thread")
	}
	return t, err
}

// TouchAgentThread updates an Agent Thread's last_activity_at timestamp.
func (s *Store) TouchAgentThread(ctx context.Context, agentID, threadID string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE agent_threads SET last_activity_at = now() WHERE agent_id = $1::uuid AND id = $2::uuid`,
		agentID, threadID,
	)
	return err
}
