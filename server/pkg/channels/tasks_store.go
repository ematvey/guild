package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	// NotifyChannelTasks is the Postgres/NATS notification channel for Task changes.
	NotifyChannelTasks = "guild_channel_tasks"

	maxTaskTitleRunes       = 200
	maxTaskDescriptionRunes = 16000
	taskPositionStep        = 1000.0
)

// ErrTaskAlreadyClaimed is returned (409 Conflict) when claiming a task that is not queued
// or fails an optimistic claim_version check.
var ErrTaskAlreadyClaimed = errConflict("task_already_claimed", "task is already claimed or not queued")

// TaskDecision links an unanswered public question to its active assignment.
type TaskDecision struct {
	AssignmentID string    `json:"assignment_id"`
	CommentID    string    `json:"comment_id"`
	WorkerHandle string    `json:"worker_handle"`
	Body         string    `json:"body"`
	CreatedAt    time.Time `json:"created_at"`
}

// ChannelTask is the wire representation of a first-class Task that may optionally link
// to a Channel, a Project, both, or neither (standalone).
type ChannelTask struct {
	OwnerUnavailable     bool           `json:"owner_unavailable,omitempty"`
	ReviewerUnavailable  bool           `json:"reviewer_unavailable,omitempty"`
	OwnerUserID          *string        `json:"owner_user_id,omitempty"`
	OwnerLabel           string         `json:"owner_label,omitempty"`
	ReviewerUserID       *string        `json:"reviewer_user_id,omitempty"`
	ReviewerLabel        string         `json:"reviewer_label,omitempty"`
	ID                   string         `json:"id"`
	TaskNumber           int            `json:"task_number"`
	TaskKey              string         `json:"task_key"`
	BoardID              *string        `json:"board_id"`
	ChannelID            *string        `json:"channel_id"`
	ProjectID            *string        `json:"project_id"`
	CoordinatorProfileID *string        `json:"coordinator_profile_id"`
	SourceChannelID      *string        `json:"source_channel_id"`
	Title                string         `json:"title"`
	Description          string         `json:"description"`
	Status               string         `json:"status"`
	AssigneeType         *string        `json:"assignee_type"`
	AssigneeID           *string        `json:"assignee_id"`
	AssigneeLabel        string         `json:"assignee_label"`
	ClaimedByType        *string        `json:"claimed_by_type"`
	ClaimedByID          *string        `json:"claimed_by_id"`
	ClaimedByLabel       string         `json:"claimed_by_label"`
	ClaimVersion         int64          `json:"claim_version"`
	ParentTaskID         *string        `json:"parent_task_id"`
	BlockedByTaskID      *string        `json:"blocked_by_task_id"`
	SourceMessageID      *string        `json:"source_message_id"`
	ChatID               *string        `json:"chat_id"`
	ChatTitle            string         `json:"chat_title,omitempty"`
	SwarmTotal           int            `json:"swarm_total"`
	SwarmWorking         int            `json:"swarm_working"`
	SwarmPaused          int            `json:"swarm_paused"`
	SwarmFailed          int            `json:"swarm_failed"`
	UnreadMentions       []TaskMention  `json:"unread_mentions,omitempty"`
	OpenDecisions        []TaskDecision `json:"open_decisions,omitempty"`
	SwarmInstanceSlug    string         `json:"swarm_instance_slug"`
	Position             float64        `json:"position"`
	CreatedByUserID      *string        `json:"created_by_user_id"`
	CreatedByLabel       string         `json:"created_by_label"`
	CreatedAt            time.Time      `json:"created_at"`
	UpdatedAt            time.Time      `json:"updated_at"`
}

// CreateTaskInput holds the fields for creating a Task.
type CreateTaskInput struct {
	OwnerUserID          *string `json:"owner_user_id,omitempty"`
	ReviewerUserID       *string `json:"reviewer_user_id,omitempty"`
	BoardID              *string `json:"board_id"`
	ChannelID            *string `json:"channel_id"`
	ProjectID            *string `json:"project_id"`
	CoordinatorProfileID *string `json:"coordinator_profile_id"`
	SourceChannelID      *string `json:"source_channel_id"`
	Title                string  `json:"title"`
	Description          string  `json:"description"`
	Status               string  `json:"status"`
	AssigneeType         *string `json:"assignee_type"`
	AssigneeID           *string `json:"assignee_id"`
	ParentTaskID         *string `json:"parent_task_id"`
	BlockedByTaskID      *string `json:"blocked_by_task_id"`
	SourceMessageID      *string `json:"source_message_id"`
	ChatID               *string `json:"chat_id"`
	Position             float64 `json:"position"`
	ActorProfileID       string  `json:"-"`
	ActorProfileLabel    string  `json:"-"`
}

// UpdateTaskPatch holds optional fields for updating a Task.
type UpdateTaskPatch struct {
	ActorChatID          string   `json:"-"`
	AgentInitiated       bool     `json:"-"`
	ReviewRevision       *int64   `json:"-"`
	ReviewAssignmentID   string   `json:"-"`
	ReviewAction         string   `json:"-"`
	ReviewFeedback       string   `json:"-"`
	SetOwner             bool     `json:"-"`
	SetReviewer          bool     `json:"-"`
	OwnerUserID          *string  `json:"owner_user_id,omitempty"`
	ReviewerUserID       *string  `json:"reviewer_user_id,omitempty"`
	SetChannelID         bool     `json:"-"`
	ChannelID            *string  `json:"channel_id,omitempty"`
	SetProjectID         bool     `json:"-"`
	ProjectID            *string  `json:"project_id,omitempty"`
	Title                *string  `json:"title,omitempty"`
	Description          *string  `json:"description,omitempty"`
	Status               *string  `json:"status,omitempty"`
	AssigneeType         *string  `json:"assignee_type,omitempty"`
	AssigneeID           *string  `json:"assignee_id,omitempty"`
	ClearAssignee        bool     `json:"-"`
	ParentTaskID         *string  `json:"parent_task_id,omitempty"`
	ClearParentTask      bool     `json:"-"`
	BlockedByTaskID      *string  `json:"blocked_by_task_id,omitempty"`
	ClearBlockedByTask   bool     `json:"-"`
	ChatID               *string  `json:"chat_id,omitempty"`
	ClearChat            bool     `json:"-"`
	Position             *float64 `json:"position,omitempty"`
	ExpectedClaimVersion *int64   `json:"expected_claim_version,omitempty"`
	ActorProfileID       string   `json:"-"`
	ActorProfileLabel    string   `json:"-"`
}

// UnmarshalJSON distinguishes omitted nullable fields from explicit JSON null values.
func (p *UpdateTaskPatch) UnmarshalJSON(data []byte) error {
	type alias UpdateTaskPatch
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*p = UpdateTaskPatch(decoded)
	_, p.SetOwner = raw["owner_user_id"]
	_, p.SetReviewer = raw["reviewer_user_id"]
	if _, ok := raw["channel_id"]; ok {
		p.SetChannelID = true
	}
	if _, ok := raw["project_id"]; ok {
		p.SetProjectID = true
	}
	if v, ok := raw["assignee_id"]; ok && string(v) == "null" {
		p.ClearAssignee = true
	}
	if v, ok := raw["assignee_type"]; ok && string(v) == "null" {
		p.ClearAssignee = true
	}
	if v, ok := raw["parent_task_id"]; ok && string(v) == "null" {
		p.ClearParentTask = true
	}
	if v, ok := raw["blocked_by_task_id"]; ok && string(v) == "null" {
		p.ClearBlockedByTask = true
	}
	if v, ok := raw["chat_id"]; ok && string(v) == "null" {
		p.ClearChat = true
	}
	return nil
}

// ClaimTaskInput holds optional parameters for atomically claiming a queued task.
type ClaimTaskInput struct {
	ClaimedByType        string  `json:"claimed_by_type"`
	ClaimedByID          string  `json:"claimed_by_id"`
	ChatID               *string `json:"chat_id,omitempty"`
	ExpectedClaimVersion *int64  `json:"expected_claim_version,omitempty"`
}

// ListTasksFilter restricts which visible tasks are returned by ListVisibleTasks.
type ListTasksFilter struct {
	BoardID     string
	ChannelID   string
	ProjectID   string
	Status      string
	AssigneeID  string
	Mine        bool
	NeedsReview bool
}

const channelTaskColumns = `
	owner_user_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM users WHERE id=channel_tasks.owner_user_id AND org_id=channel_tasks.org_id AND active),
	reviewer_user_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM users WHERE id=channel_tasks.reviewer_user_id AND org_id=channel_tasks.org_id AND active),
	owner_user_id::text,
	COALESCE((SELECT COALESCE(NULLIF(display_name, ''), email) FROM users WHERE id=channel_tasks.owner_user_id AND org_id=channel_tasks.org_id), ''),
	reviewer_user_id::text,
	COALESCE((SELECT COALESCE(NULLIF(display_name, ''), email) FROM users WHERE id=channel_tasks.reviewer_user_id AND org_id=channel_tasks.org_id), ''),
	id::text,
	COALESCE(task_number, 0),
	COALESCE(task_key, ''),
	board_id::text,
	channel_id::text,
	project_id::text,
	coordinator_profile_id::text,
	source_channel_id::text,
	title,
	description,
	status,
	assignee_type,
	assignee_id::text,
	assignee_label,
	claimed_by_type,
	claimed_by_id::text,
	claimed_by_label,
	claim_version,
	parent_task_id::text,
	blocked_by_task_id::text,
	source_message_id::text,
	chat_id::text,
	COALESCE((SELECT title FROM chats WHERE id = channel_tasks.chat_id), ''),
	COALESCE((SELECT count(*)::int FROM task_swarm_members WHERE task_id = channel_tasks.id AND status <> 'removed'), 0),
	COALESCE((SELECT count(*)::int FROM task_swarm_members WHERE task_id = channel_tasks.id AND status = 'working'), 0),
	COALESCE((SELECT count(*)::int FROM task_swarm_members WHERE task_id = channel_tasks.id AND status = 'paused'), 0),
	COALESCE((SELECT count(*)::int FROM task_swarm_members WHERE task_id = channel_tasks.id AND status = 'failed'), 0),
	(SELECT jsonb_agg(jsonb_build_object(
		'assignment_id', d.id, 'comment_id', q.id, 'worker_handle', m.handle,
		'body', q.body, 'created_at', q.created_at
	) ORDER BY q.created_at, q.id)
	FROM task_swarm_members m
	JOIN swarm_delegations d ON d.worker_id=m.id AND d.task_id=m.task_id AND d.org_id=m.org_id
	JOIN channel_task_comments q ON q.id=d.question_id AND q.task_id=d.task_id AND q.org_id=d.org_id
	WHERE m.task_id=channel_tasks.id AND m.org_id=channel_tasks.org_id
	  AND d.outcome IS NULL AND d.answer_id IS NULL
	  AND q.recipient_member_id IS NULL AND COALESCE(q.recipient_handle, '')=''),
	COALESCE(swarm_instance_slug, ''),
	position,
	created_by_user_id::text,
	created_by_label,
	created_at,
	updated_at
`

func scanChannelTask(row pgx.Row) (ChannelTask, error) {
	var t ChannelTask
	err := row.Scan(
		&t.OwnerUnavailable, &t.ReviewerUnavailable,
		&t.OwnerUserID, &t.OwnerLabel, &t.ReviewerUserID, &t.ReviewerLabel,
		&t.ID,
		&t.TaskNumber,
		&t.TaskKey,
		&t.BoardID,
		&t.ChannelID,
		&t.ProjectID,
		&t.CoordinatorProfileID,
		&t.SourceChannelID,
		&t.Title,
		&t.Description,
		&t.Status,
		&t.AssigneeType,
		&t.AssigneeID,
		&t.AssigneeLabel,
		&t.ClaimedByType,
		&t.ClaimedByID,
		&t.ClaimedByLabel,
		&t.ClaimVersion,
		&t.ParentTaskID,
		&t.BlockedByTaskID,
		&t.SourceMessageID,
		&t.ChatID,
		&t.ChatTitle,
		&t.SwarmTotal,
		&t.SwarmWorking,
		&t.SwarmPaused,
		&t.SwarmFailed,
		&t.OpenDecisions,
		&t.SwarmInstanceSlug,
		&t.Position,
		&t.CreatedByUserID,
		&t.CreatedByLabel,
		&t.CreatedAt,
		&t.UpdatedAt,
	)
	for i := range t.OpenDecisions {
		q := &t.OpenDecisions[i]
		q.Body = strings.TrimPrefix(q.Body, decisionPrefix)
	}
	return t, err
}

func isValidTaskStatus(status string) bool {
	return boardStatusSlugRe.MatchString(strings.TrimSpace(status))
}

func isValidTaskActorType(actorType string) bool {
	return actorType == "member" || actorType == "profile"
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func notifyTasksChanged(ctx context.Context, tx pgx.Tx, orgID string, channelID, projectID *string, taskID string) error {
	raw, _ := json.Marshal(map[string]any{
		"org_id":     orgID,
		"channel_id": derefStr(channelID),
		"project_id": derefStr(projectID),
		"task_id":    taskID,
	})
	return db.Notify(ctx, tx, NotifyChannelTasks, string(raw))
}

type taskQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func validateChatLinkAccess(ctx context.Context, q taskQuerier, orgID, userID string, isAdmin bool, chatID string, targetTaskID string, targetChannelID *string) error {
	var exists bool
	var err error
	if isAdmin || strings.TrimSpace(userID) == "" {
		err = q.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM chats WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL)`,
			chatID, orgID,
		).Scan(&exists)
	} else {
		err = q.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM chats WHERE id = $1 AND org_id = $2 AND user_id = $3 AND deleted_at IS NULL)`,
			chatID, orgID, userID,
		).Scan(&exists)
	}
	if err != nil {
		return err
	}
	if !exists {
		return errBadRequest("unknown chat_id")
	}
	// Never allow binding an internal execution chat (or descendant of one) that
	// is already governed by a singleton profile, another task/swarm member, or a
	// channel thread subscription outside targetChannelID. Otherwise attaching it
	// to a more permissive task (e.g. an org-visible board) would widen or restore
	// access to a restricted transcript.
	var restrictedBinding bool
	var targetTaskPtr *string
	if crypto.IsUUID(targetTaskID) {
		targetTaskPtr = &targetTaskID
	}
	err = q.QueryRow(ctx, `
		WITH RECURSIVE ancestry AS (
			SELECT id, parent_chat_id, COALESCE(internal, false) AS internal, 0 AS depth
			FROM chats
			WHERE id = $1::uuid AND org_id = $2::uuid
			UNION ALL
			SELECT c.id, c.parent_chat_id, COALESCE(c.internal, false) AS internal, a.depth + 1
			FROM chats c
			JOIN ancestry a ON c.id = a.parent_chat_id
			WHERE c.org_id = $2::uuid AND a.depth < 16
		)
		SELECT (
			EXISTS (SELECT 1 FROM ancestry WHERE internal)
			AND (
				EXISTS (
					SELECT 1 FROM profiles p
					WHERE p.org_id = $2::uuid AND p.singleton_chat_id IN (SELECT id FROM ancestry)
				)
				OR EXISTS (
					SELECT 1 FROM channel_tasks ct
					WHERE ct.org_id = $2::uuid
					  AND ct.chat_id IN (SELECT id FROM ancestry)
					  AND ($3::uuid IS NULL OR ct.id <> $3::uuid)
				)
				OR EXISTS (
					SELECT 1 FROM task_swarm_members tsm
					WHERE tsm.org_id = $2::uuid
					  AND tsm.chat_id IN (SELECT id FROM ancestry)
					  AND ($3::uuid IS NULL OR tsm.task_id <> $3::uuid)
				)
				OR EXISTS (
					SELECT 1 FROM task_execution_chats tec
					WHERE tec.org_id = $2::uuid
					  AND tec.chat_id IN (SELECT id FROM ancestry)
					  AND ($3::uuid IS NULL OR tec.task_id <> $3::uuid)
				)
				OR EXISTS (
					SELECT 1 FROM thread_subscriptions ts
					WHERE ts.org_id = $2::uuid
					  AND ts.chat_id IN (SELECT id FROM ancestry)
					  AND ts.source = 'channel_thread'
					  AND (
						$4::uuid IS NULL
						OR split_part(ts.external_id, ':', 1) <> $4::text
					  )
				)
			)
		)`,
		chatID, orgID, targetTaskPtr, targetChannelID,
	).Scan(&restrictedBinding)
	if err != nil {
		return err
	}
	if restrictedBinding {
		return errBadRequest("chat_id is already bound to another resource")
	}
	return nil
}

func resolveTaskActorLabel(ctx context.Context, q taskQuerier, orgID, actorType, actorID string) (string, error) {
	if !isValidTaskActorType(actorType) {
		return "", errBadRequest("invalid actor type; must be 'member' or 'profile'")
	}
	if !crypto.IsUUID(actorID) {
		return "", errBadRequest("invalid actor id")
	}
	var label string
	var err error
	if actorType == "member" {
		err = q.QueryRow(ctx,
			`SELECT COALESCE(NULLIF(display_name, ''), email, '') FROM users WHERE id = $1 AND org_id = $2`,
			actorID, orgID,
		).Scan(&label)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errBadRequest("unknown member")
		}
	} else {
		err = q.QueryRow(ctx,
			`SELECT COALESCE(NULLIF(label, ''), slug, '') FROM profiles WHERE id = $1 AND org_id = $2`,
			actorID, orgID,
		).Scan(&label)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", errBadRequest("unknown profile")
		}
	}
	if err != nil {
		return "", err
	}
	return label, nil
}

// canReadProject reports whether (userID, isAdmin) has at least Read access to projectID in orgID.
func (s *Store) canReadProject(ctx context.Context, orgID, userID string, isAdmin bool, projectID string) (bool, error) {
	lv, err := s.access.Level(ctx, orgID, access.KindProject, projectID, userID, isAdmin)
	if err != nil {
		return false, err
	}
	return lv == access.LevelRead || lv == access.LevelEdit, nil
}

// checkProjectWritePermission verifies that (userID, isAdmin) has Edit access (or is owner/admin)
// on projectID in orgID.
func (s *Store) checkProjectWritePermission(ctx context.Context, orgID, userID string, isAdmin bool, projectID string) error {
	lv, err := s.access.Level(ctx, orgID, access.KindProject, projectID, userID, isAdmin)
	if err != nil {
		return err
	}
	if lv == "" {
		return errNotFound("no such project")
	}
	if lv != access.LevelEdit {
		return errForbidden("you do not have permission to edit tasks in this project")
	}
	return nil
}

func isStandaloneTaskParticipant(userID string, isAdmin bool, task *ChannelTask) bool {
	if isAdmin {
		return true
	}
	if task.CreatedByUserID != nil && *task.CreatedByUserID == userID {
		return true
	}
	if task.AssigneeType != nil && *task.AssigneeType == "member" && task.AssigneeID != nil && *task.AssigneeID == userID {
		return true
	}
	return false
}

// canReadTask checks read access for a task based on its scope (channel > project > board > standalone).
func (s *Store) canReadTask(ctx context.Context, orgID, userID string, isAdmin bool, task *ChannelTask) (bool, error) {
	if task.ChannelID != nil && *task.ChannelID != "" {
		return s.CanAccess(ctx, orgID, userID, isAdmin, *task.ChannelID)
	}
	if task.ProjectID != nil && *task.ProjectID != "" {
		return s.canReadProject(ctx, orgID, userID, isAdmin, *task.ProjectID)
	}
	if task.BoardID != nil && *task.BoardID != "" {
		return true, nil
	}
	return isStandaloneTaskParticipant(userID, isAdmin, task), nil
}

// CheckTaskWritePermission verifies write permission for a task based on its scope (channel > project > board > standalone).
func (s *Store) CheckTaskWritePermission(ctx context.Context, orgID, userID string, isAdmin bool, task *ChannelTask) error {
	if task.ChannelID != nil && *task.ChannelID != "" {
		return s.CheckPostPermission(ctx, orgID, userID, isAdmin, *task.ChannelID)
	}
	if task.ProjectID != nil && *task.ProjectID != "" {
		return s.checkProjectWritePermission(ctx, orgID, userID, isAdmin, *task.ProjectID)
	}
	if task.BoardID != nil && *task.BoardID != "" {
		return nil
	}
	if isStandaloneTaskParticipant(userID, isAdmin, task) {
		return nil
	}
	return errNotFound("no such task")
}

// GetChatTitle returns the title of chatID (e.g. "factory-coder-10"), or "" if unavailable.
func (s *Store) GetChatTitle(ctx context.Context, chatID string) string {
	chatID = strings.TrimSpace(chatID)
	if !crypto.IsUUID(chatID) {
		return ""
	}
	var title string
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(title, '') FROM chats WHERE id = $1::uuid`, chatID).Scan(&title); err != nil {
		return ""
	}
	return strings.TrimSpace(title)
}

// LookupProfile resolves an org Work Profile by ID or slug.
func (s *Store) LookupProfile(ctx context.Context, orgID, profileID, profileSlug string) (*ProfileCandidate, error) {
	profileID = strings.TrimSpace(profileID)
	profileSlug = strings.TrimSpace(profileSlug)
	var p ProfileCandidate
	var err error
	switch {
	case profileID != "":
		if !crypto.IsUUID(profileID) {
			return nil, errBadRequest("invalid profile id")
		}
		err = s.pool.QueryRow(ctx,
			`SELECT id::text, slug, label, COALESCE(session_mode, 'per_task'), COALESCE(singleton_chat_id::text, '') FROM profiles WHERE org_id = $1 AND id = $2`,
			orgID, profileID,
		).Scan(&p.ID, &p.Slug, &p.Label, &p.SessionMode, &p.SingletonChatID)
	case profileSlug != "":
		err = s.pool.QueryRow(ctx,
			`SELECT id::text, slug, label, COALESCE(session_mode, 'per_task'), COALESCE(singleton_chat_id::text, '') FROM profiles WHERE org_id = $1 AND swarm_id IS NULL AND slug = $2`,
			orgID, profileSlug,
		).Scan(&p.ID, &p.Slug, &p.Label, &p.SessionMode, &p.SingletonChatID)
	default:
		return nil, errBadRequest("profile id or slug is required")
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such profile")
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// Only actionable questions belong in the Member's Inbox. The public
// discussion remains readable under the Task's ordinary read permission.
func (s *Store) scopeDecisions(ctx context.Context, orgID, userID string, isAdmin bool, t *ChannelTask) error {
	if t.OwnerUserID != nil && !t.OwnerUnavailable && (len(t.OpenDecisions) > 0 || t.Status == "blocked") {
		if err := s.checkResponsibleMember(ctx, orgID, *t.OwnerUserID, t); err != nil {
			if !responsibilityDenied(err) {
				return err
			}
			t.OwnerUnavailable = true
		}
	}
	if t.ReviewerUserID != nil && !t.ReviewerUnavailable && t.Status == "needs_review" {
		if err := s.checkResponsibleMember(ctx, orgID, *t.ReviewerUserID, t); err != nil {
			if !responsibilityDenied(err) {
				return err
			}
			t.ReviewerUnavailable = true
		}
	}
	if len(t.OpenDecisions) == 0 {
		return nil
	}
	err := s.CheckTaskWritePermission(ctx, orgID, userID, isAdmin, t)
	var denied *APIError
	if errors.As(err, &denied) && denied.Status >= 400 && denied.Status < 500 {
		t.OpenDecisions = nil
		return nil
	}
	return err
}

// ListVisibleTasks returns all non-deleted tasks in orgID matching filter that the caller can read.
func (s *Store) ListVisibleTasks(ctx context.Context, orgID, userID string, isAdmin bool, filter ListTasksFilter) ([]ChannelTask, error) {
	boardID := strings.TrimSpace(filter.BoardID)
	channelID := strings.TrimSpace(filter.ChannelID)
	projectID := strings.TrimSpace(filter.ProjectID)
	status := strings.TrimSpace(filter.Status)
	assigneeID := strings.TrimSpace(filter.AssigneeID)

	if boardID != "" {
		if !crypto.IsUUID(boardID) {
			return nil, errBadRequest("invalid board_id")
		}
	}
	if channelID != "" {
		if !crypto.IsUUID(channelID) {
			return nil, errBadRequest("invalid channel_id")
		}
		ok, err := s.CanAccess(ctx, orgID, userID, isAdmin, channelID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errNotFound("no such channel")
		}
	}
	if projectID != "" {
		if !crypto.IsUUID(projectID) {
			return nil, errBadRequest("invalid project_id")
		}
		ok, err := s.canReadProject(ctx, orgID, userID, isAdmin, projectID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errNotFound("no such project")
		}
	}
	if status != "" && !isValidTaskStatus(status) {
		return nil, errBadRequest("invalid task status")
	}
	if assigneeID != "" && !crypto.IsUUID(assigneeID) {
		return nil, errBadRequest("invalid assignee_id")
	}

	var where strings.Builder
	where.WriteString("WHERE org_id = $1 AND deleted_at IS NULL")
	args := []any{orgID}
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	if boardID != "" {
		fmt.Fprintf(&where, " AND board_id = %s", nextArg(boardID))
	}
	if channelID != "" {
		fmt.Fprintf(&where, " AND channel_id = %s", nextArg(channelID))
	}
	if projectID != "" {
		fmt.Fprintf(&where, " AND project_id = %s", nextArg(projectID))
	}
	if status != "" {
		fmt.Fprintf(&where, " AND status = %s", nextArg(status))
	}
	if filter.NeedsReview {
		where.WriteString(" AND status = 'needs_review'")
	}
	if assigneeID != "" {
		fmt.Fprintf(&where, " AND assignee_id = %s", nextArg(assigneeID))
	}
	if filter.Mine {
		uRef := nextArg(userID)
		fmt.Fprintf(&where, " AND ((assignee_type = 'member' AND assignee_id = %s) OR (claimed_by_type = 'member' AND claimed_by_id = %s) OR created_by_user_id = %s OR owner_user_id = %s OR reviewer_user_id = %s)", uRef, uRef, uRef, uRef, uRef)
	}

	orderBy := "ORDER BY updated_at DESC, created_at DESC"
	if boardID != "" || channelID != "" || projectID != "" {
		orderBy = "ORDER BY status ASC, position ASC, created_at ASC"
	}

	rows, err := s.pool.Query(ctx,
		`SELECT `+channelTaskColumns+` FROM channel_tasks `+where.String()+` `+orderBy,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	channelCache := make(map[string]bool)
	projectCache := make(map[string]bool)
	if channelID != "" {
		channelCache[channelID] = true
	}
	if projectID != "" {
		projectCache[projectID] = true
	}

	out := make([]ChannelTask, 0)
	for rows.Next() {
		t, err := scanChannelTask(rows)
		if err != nil {
			return nil, err
		}
		var allowed bool
		if t.ChannelID != nil && *t.ChannelID != "" {
			cid := *t.ChannelID
			if cached, ok := channelCache[cid]; ok {
				allowed = cached
			} else {
				allowed, err = s.CanAccess(ctx, orgID, userID, isAdmin, cid)
				if err != nil {
					return nil, err
				}
				channelCache[cid] = allowed
			}
		} else if t.ProjectID != nil && *t.ProjectID != "" {
			pid := *t.ProjectID
			if cached, ok := projectCache[pid]; ok {
				allowed = cached
			} else {
				allowed, err = s.canReadProject(ctx, orgID, userID, isAdmin, pid)
				if err != nil {
					return nil, err
				}
				projectCache[pid] = allowed
			}
		} else if t.BoardID != nil && *t.BoardID != "" {
			allowed = true
		} else {
			allowed = isStandaloneTaskParticipant(userID, isAdmin, &t)
		}
		if allowed {
			out = append(out, t)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if err := s.scopeDecisions(ctx, orgID, userID, isAdmin, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, s.attachTaskMentions(ctx, orgID, userID, out)
}

// ListTasks returns all non-deleted tasks for channelID ordered by status, position ASC, created_at ASC.
func (s *Store) ListTasks(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) ([]ChannelTask, error) {
	return s.ListVisibleTasks(ctx, orgID, userID, isAdmin, ListTasksFilter{ChannelID: channelID})
}

// GetTaskByID returns a single non-deleted task by ID after verifying read access.
func (s *Store) GetTaskByID(ctx context.Context, orgID, userID string, isAdmin bool, taskID string) (*ChannelTask, error) {
	t, err := scanChannelTask(s.pool.QueryRow(ctx,
		`SELECT `+channelTaskColumns+`
		 FROM channel_tasks
		 WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
		orgID, taskID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such task")
	}
	if err != nil {
		return nil, err
	}
	ok, err := s.canReadTask(ctx, orgID, userID, isAdmin, &t)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNotFound("no such task")
	}
	if err := s.scopeDecisions(ctx, orgID, userID, isAdmin, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// GetTask returns a single non-deleted task in channelID after checking channel access.
func (s *Store) GetTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string) (*ChannelTask, error) {
	ok, err := s.CanAccess(ctx, orgID, userID, isAdmin, channelID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNotFound("no such channel")
	}
	t, err := scanChannelTask(s.pool.QueryRow(ctx,
		`SELECT `+channelTaskColumns+`
		 FROM channel_tasks
		 WHERE org_id = $1 AND channel_id = $2 AND id = $3 AND deleted_at IS NULL`,
		orgID, channelID, taskID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such task")
	}
	if err != nil {
		return nil, err
	}
	if err := s.scopeDecisions(ctx, orgID, userID, isAdmin, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// CreateTask creates a new task (optionally scoped to channelID and/or in.ProjectID) and notifies guild_channel_tasks.
// When channelID is non-empty, it takes precedence over in.ChannelID.
func (s *Store) CreateTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID string, in CreateTaskInput) (*ChannelTask, error) {
	var targetChannelID *string
	if trimmed := strings.TrimSpace(channelID); trimmed != "" {
		if !crypto.IsUUID(trimmed) {
			return nil, errBadRequest("invalid channel_id")
		}
		targetChannelID = &trimmed
	} else {
		var err error
		targetChannelID, err = cleanOptionalUUID(in.ChannelID, "channel_id")
		if err != nil {
			return nil, err
		}
	}

	targetBoardID, err := cleanOptionalUUID(in.BoardID, "board_id")
	if err != nil {
		return nil, err
	}
	targetProjectID, err := cleanOptionalUUID(in.ProjectID, "project_id")
	if err != nil {
		return nil, err
	}
	coordinatorProfileID, err := cleanOptionalUUID(in.CoordinatorProfileID, "coordinator_profile_id")
	if err != nil {
		return nil, err
	}
	sourceChannelID, err := cleanOptionalUUID(in.SourceChannelID, "source_channel_id")
	if err != nil {
		return nil, err
	}
	if sourceChannelID == nil && targetChannelID != nil {
		sourceChannelID = targetChannelID
	}

	if targetBoardID != nil {
		if _, err := s.GetBoard(ctx, orgID, *targetBoardID); err != nil {
			return nil, err
		}
	}
	if coordinatorProfileID != nil {
		if err := s.verifyOrgProfilesExist(ctx, orgID, []string{*coordinatorProfileID}); err != nil {
			return nil, err
		}
		if !isAdmin && strings.TrimSpace(userID) != "" {
			if err := s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, *coordinatorProfileID, ""); err != nil {
				return nil, err
			}
		}
	}
	if targetChannelID != nil {
		if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, *targetChannelID); err != nil {
			return nil, err
		}
	}
	if sourceChannelID != nil && (targetChannelID == nil || *sourceChannelID != *targetChannelID) {
		if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, *sourceChannelID); err != nil {
			return nil, err
		}
	}
	if targetProjectID != nil {
		if err := s.checkProjectWritePermission(ctx, orgID, userID, isAdmin, *targetProjectID); err != nil {
			return nil, err
		}
	}

	title := strings.TrimSpace(in.Title)
	if title == "" {
		return nil, errBadRequest("title is required")
	}
	if utf8.RuneCountInString(title) > maxTaskTitleRunes {
		return nil, errBadRequest("title is too long")
	}
	desc := strings.TrimSpace(in.Description)
	if utf8.RuneCountInString(desc) > maxTaskDescriptionRunes {
		return nil, errBadRequest("description is too long")
	}

	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "queued"
	}
	if !isValidTaskStatus(status) {
		return nil, errBadRequest("invalid task status")
	}

	var assigneeType, assigneeID *string
	if in.AssigneeType != nil || in.AssigneeID != nil {
		at := ""
		aid := ""
		if in.AssigneeType != nil {
			at = strings.TrimSpace(*in.AssigneeType)
		}
		if in.AssigneeID != nil {
			aid = strings.TrimSpace(*in.AssigneeID)
		}
		if at != "" || aid != "" {
			if at == "" || aid == "" {
				return nil, errBadRequest("assignee_type and assignee_id must both be provided")
			}
			assigneeType = &at
			assigneeID = &aid
		}
	}

	parentTaskID, err := cleanOptionalUUID(in.ParentTaskID, "parent_task_id")
	if err != nil {
		return nil, err
	}
	blockedByTaskID, err := cleanOptionalUUID(in.BlockedByTaskID, "blocked_by_task_id")
	if err != nil {
		return nil, err
	}
	sourceMessageID, err := cleanOptionalUUID(in.SourceMessageID, "source_message_id")
	if err != nil {
		return nil, err
	}
	msgChannelID := sourceChannelID
	if msgChannelID == nil {
		msgChannelID = targetChannelID
	}
	if sourceMessageID != nil && msgChannelID == nil {
		return nil, errBadRequest("source_message_id requires channel_id or source_channel_id")
	}
	chatID, err := cleanOptionalUUID(in.ChatID, "chat_id")
	if err != nil {
		return nil, err
	}

	if assigneeType != nil && *assigneeType == "profile" && assigneeID != nil {
		if !crypto.IsUUID(*assigneeID) {
			return nil, errBadRequest("invalid actor id")
		}
		if err := s.verifyOrgProfilesExist(ctx, orgID, []string{*assigneeID}); err != nil {
			return nil, err
		}
		if !isAdmin && strings.TrimSpace(userID) != "" {
			if err := s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, *assigneeID, ""); err != nil {
				return nil, err
			}
		}
		if actorProfID := strings.TrimSpace(in.ActorProfileID); actorProfID != "" {
			if err := s.CanProfileInvoke(ctx, orgID, actorProfID, *assigneeID, ""); err != nil {
				return nil, err
			}
		}
	}

	var (
		resolvedSwarm     *AgentSwarm
		swarmInstanceSlug string
	)
	if assigneeType != nil && *assigneeType == "swarm" && assigneeID != nil {
		if crypto.IsUUID(*assigneeID) {
			resolvedSwarm, err = s.GetAgentSwarm(ctx, orgID, *assigneeID)
		} else {
			resolvedSwarm, err = s.GetAgentSwarmBySlug(ctx, orgID, *assigneeID)
		}
		if err != nil {
			return nil, err
		}
		if !isAdmin && resolvedSwarm.TeamID != "" && !s.inTeam(ctx, orgID, userID, resolvedSwarm.TeamID) {
			return nil, errForbidden("Swarm team membership required.")
		}
		if len(resolvedSwarm.ParticipantProfileIDs) < 2 {
			return nil, errBadRequest("Assign an individual agent or choose a swarm with at least two agents.")
		}
		for _, pid := range resolvedSwarm.ParticipantProfileIDs {
			if !isAdmin && userID != "" {
				if err := s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, pid, ""); err != nil {
					return nil, err
				}
			}
			if actor := strings.TrimSpace(in.ActorProfileID); actor != "" {
				if err := s.CanProfileInvoke(ctx, orgID, actor, pid, ""); err != nil {
					return nil, err
				}
			}
		}
		resolvedID := resolvedSwarm.ID
		assigneeID = &resolvedID
		swarmInstanceSlug, err = s.NextSwarmInstanceSlug(ctx, orgID, resolvedSwarm.ID)
		if err != nil {
			return nil, err
		}
	}

	if in.ActorProfileID != "" && (in.OwnerUserID != nil || in.ReviewerUserID != nil) {
		return nil, errForbidden("Only Members can assign responsibility")
	}
	if err := s.validateResponsibility(ctx, orgID, &ChannelTask{
		ChannelID: targetChannelID, BoardID: targetBoardID, ProjectID: targetProjectID,
		CreatedByUserID: &userID, AssigneeType: assigneeType, AssigneeID: assigneeID,
		OwnerUserID: in.OwnerUserID, ReviewerUserID: in.ReviewerUserID,
	}); err != nil {
		return nil, err
	}
	if status == "done" {
		if err := checkReviewer(userID, in.ActorProfileID != "", in.ReviewerUserID); err != nil {
			return nil, err
		}
	}

	var created ChannelTask
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if parentTaskID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL)`,
				*parentTaskID, orgID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("unknown parent_task_id")
			}
		}
		if blockedByTaskID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL)`,
				*blockedByTaskID, orgID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("unknown blocked_by_task_id")
			}
		}
		if sourceMessageID != nil && msgChannelID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (
					SELECT 1
					FROM channel_messages cm
					JOIN channels c ON c.id = cm.channel_id
					WHERE cm.id = $1 AND cm.channel_id = $2 AND c.org_id = $3 AND c.deleted_at IS NULL
				)`,
				*sourceMessageID, *msgChannelID, orgID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("source_message_id does not belong to this channel")
			}
		}
		if chatID != nil {
			if err := validateChatLinkAccess(ctx, tx, orgID, userID, isAdmin, *chatID, "", targetChannelID); err != nil {
				return err
			}
		}

		assigneeLabel := ""
		if resolvedSwarm != nil {
			assigneeLabel = resolvedSwarm.Label
		} else if assigneeType != nil && assigneeID != nil {
			assigneeLabel, err = resolveTaskActorLabel(ctx, tx, orgID, *assigneeType, *assigneeID)
			if err != nil {
				return err
			}
		}

		var createdByLabel string
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(NULLIF(display_name, ''), email, '') FROM users WHERE id = $1 AND org_id = $2`,
			userID, orgID,
		).Scan(&createdByLabel); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		position := in.Position
		if position == 0 {
			switch {
			case targetBoardID != nil:
				err = tx.QueryRow(ctx,
					`SELECT COALESCE(MAX(position), 0) + $3 FROM channel_tasks WHERE org_id = $1 AND board_id = $2 AND deleted_at IS NULL`,
					orgID, *targetBoardID, taskPositionStep,
				).Scan(&position)
			case targetChannelID != nil:
				err = tx.QueryRow(ctx,
					`SELECT COALESCE(MAX(position), 0) + $3 FROM channel_tasks WHERE org_id = $1 AND channel_id = $2 AND deleted_at IS NULL`,
					orgID, *targetChannelID, taskPositionStep,
				).Scan(&position)
			case targetProjectID != nil:
				err = tx.QueryRow(ctx,
					`SELECT COALESCE(MAX(position), 0) + $3 FROM channel_tasks WHERE org_id = $1 AND project_id = $2 AND channel_id IS NULL AND deleted_at IS NULL`,
					orgID, *targetProjectID, taskPositionStep,
				).Scan(&position)
			default:
				err = tx.QueryRow(ctx,
					`SELECT COALESCE(MAX(position), 0) + $2 FROM channel_tasks WHERE org_id = $1 AND board_id IS NULL AND channel_id IS NULL AND project_id IS NULL AND deleted_at IS NULL`,
					orgID, taskPositionStep,
				).Scan(&position)
			}
			if err != nil {
				return err
			}
		}

		taskNumber, taskKey, err := allocateNextTaskKey(ctx, tx, orgID, targetBoardID, targetChannelID, targetProjectID)
		if err != nil {
			return err
		}

		taskID := crypto.UUIDv7()
		t, err := scanChannelTask(tx.QueryRow(ctx,
			`INSERT INTO channel_tasks (
				id, org_id, board_id, channel_id, project_id, coordinator_profile_id, source_channel_id,
				task_number, task_key, title, description, status,
				assignee_type, assignee_id, assignee_label,
				parent_task_id, blocked_by_task_id, source_message_id, chat_id,
				swarm_instance_slug,
				position, created_by_user_id, created_by_label, owner_user_id, reviewer_user_id
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				$8, $9, $10, $11, $12,
				$13, $14, $15,
				$16, $17, $18, $19,
				$20,
				$21, $22, $23, $24, $25
			)
			RETURNING `+channelTaskColumns,
			taskID, orgID, targetBoardID, targetChannelID, targetProjectID, coordinatorProfileID, sourceChannelID,
			taskNumber, taskKey, title, desc, status,
			assigneeType, assigneeID, assigneeLabel,
			parentTaskID, blockedByTaskID, sourceMessageID, chatID,
			swarmInstanceSlug,
			position, userID, createdByLabel, in.OwnerUserID, in.ReviewerUserID,
		))
		if err != nil {
			return err
		}

		createdBody := FormatTaskCreatedEventBody(t.Title, t.Description)
		if pid := strings.TrimSpace(in.ActorProfileID); pid != "" {
			meta := BuildTaskCreatedEventMetadata(t.Title, t.Description, "agent", pid, strings.TrimSpace(in.ActorProfileLabel))
			if err := s.recordTaskEventTx(ctx, tx, orgID, t.ID, nil, &pid, in.ActorProfileLabel, createdBody, meta); err != nil {
				return err
			}
		} else {
			meta := BuildTaskCreatedEventMetadata(t.Title, t.Description, "user", userID, strings.TrimSpace(t.CreatedByLabel))
			if err := s.recordTaskEventTx(ctx, tx, orgID, t.ID, &userID, nil, t.CreatedByLabel, createdBody, meta); err != nil {
				return err
			}
		}
		if err := notifyTasksChanged(ctx, tx, orgID, t.ChannelID, t.ProjectID, t.ID); err != nil {
			return err
		}
		created = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.taskAutoDispatch != nil {
		assignedProfID := ""
		if created.AssigneeType != nil && *created.AssigneeType == "profile" && created.AssigneeID != nil {
			assignedProfID = *created.AssigneeID
		}
		ev := TaskAutoDispatchEvent{
			OrgID:                  orgID,
			CallerUserID:           userID,
			CallerIsAdmin:          isAdmin,
			ActorProfileID:         strings.TrimSpace(in.ActorProfileID),
			Task:                   created,
			StatusChanged:          true,
			NewlyAssignedProfileID: assignedProfID,
		}
		go s.taskAutoDispatch(context.Background(), ev)
	}
	return &created, nil
}

// UpdateTaskByID updates mutable fields on any visible/writable task by ID with optional optimistic CAS on claim_version.
func (s *Store) UpdateTaskByID(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, patch UpdateTaskPatch) (*ChannelTask, error) {
	return s.updateTaskInternal(ctx, orgID, userID, isAdmin, nil, taskID, patch)
}

// UpdateTask updates mutable fields on a Channel task with optional optimistic CAS on claim_version.
func (s *Store) UpdateTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string, patch UpdateTaskPatch) (*ChannelTask, error) {
	if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, channelID); err != nil {
		return nil, err
	}
	return s.updateTaskInternal(ctx, orgID, userID, isAdmin, &channelID, taskID, patch)
}

func (s *Store) updateTaskInternal(ctx context.Context, orgID, userID string, isAdmin bool, requiredChannelID *string, taskID string, patch UpdateTaskPatch) (*ChannelTask, error) {
	var existing ChannelTask
	var err error
	if requiredChannelID != nil {
		existing, err = scanChannelTask(s.pool.QueryRow(ctx,
			`SELECT `+channelTaskColumns+`
			 FROM channel_tasks
			 WHERE org_id = $1 AND channel_id = $2 AND id = $3 AND deleted_at IS NULL`,
			orgID, *requiredChannelID, taskID,
		))
	} else {
		existing, err = scanChannelTask(s.pool.QueryRow(ctx,
			`SELECT `+channelTaskColumns+`
			 FROM channel_tasks
			 WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
			orgID, taskID,
		))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such task")
	}
	if err != nil {
		return nil, err
	}

	if requiredChannelID == nil {
		if err := s.CheckTaskWritePermission(ctx, orgID, userID, isAdmin, &existing); err != nil {
			return nil, err
		}
	}

	updateChannel := patch.SetChannelID || patch.ChannelID != nil
	var newChannelID *string
	if updateChannel {
		newChannelID, err = cleanOptionalUUID(patch.ChannelID, "channel_id")
		if err != nil {
			return nil, err
		}
		if newChannelID != nil && (existing.ChannelID == nil || *existing.ChannelID != *newChannelID) {
			if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, *newChannelID); err != nil {
				return nil, err
			}
		}
	}

	updateProject := patch.SetProjectID || patch.ProjectID != nil
	var newProjectID *string
	if updateProject {
		newProjectID, err = cleanOptionalUUID(patch.ProjectID, "project_id")
		if err != nil {
			return nil, err
		}
		if newProjectID != nil && (existing.ProjectID == nil || *existing.ProjectID != *newProjectID) {
			if err := s.checkProjectWritePermission(ctx, orgID, userID, isAdmin, *newProjectID); err != nil {
				return nil, err
			}
		}
	}

	if patch.Title != nil {
		trimmed := strings.TrimSpace(*patch.Title)
		if trimmed == "" {
			return nil, errBadRequest("title cannot be empty")
		}
		if utf8.RuneCountInString(trimmed) > maxTaskTitleRunes {
			return nil, errBadRequest("title is too long")
		}
		patch.Title = &trimmed
	}
	if patch.Description != nil {
		trimmed := strings.TrimSpace(*patch.Description)
		if utf8.RuneCountInString(trimmed) > maxTaskDescriptionRunes {
			return nil, errBadRequest("description is too long")
		}
		patch.Description = &trimmed
	}
	if patch.Status != nil {
		trimmed := strings.TrimSpace(*patch.Status)
		if !isValidTaskStatus(trimmed) {
			return nil, errBadRequest("invalid task status")
		}
		patch.Status = &trimmed
	}

	updateAssignee := patch.ClearAssignee || patch.AssigneeType != nil || patch.AssigneeID != nil
	var newAssigneeType, newAssigneeID *string
	if updateAssignee {
		if !patch.ClearAssignee {
			at := ""
			aid := ""
			if patch.AssigneeType != nil {
				at = strings.TrimSpace(*patch.AssigneeType)
			}
			if patch.AssigneeID != nil {
				aid = strings.TrimSpace(*patch.AssigneeID)
			}
			if at != "" || aid != "" {
				if at == "" || aid == "" {
					return nil, errBadRequest("assignee_type and assignee_id must both be provided")
				}
				newAssigneeType = &at
				newAssigneeID = &aid
			}
		}
		if derefStr(existing.AssigneeType) != derefStr(newAssigneeType) || derefStr(existing.AssigneeID) != derefStr(newAssigneeID) {
			var swarmRunning bool
			_ = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_swarm_members WHERE task_id = $1::uuid AND status = 'working')`, taskID).Scan(&swarmRunning)
			if swarmRunning {
				return nil, errConflict("swarm_running", "cannot reassign while swarm is running")
			}
		}
	}

	updateParent := patch.ClearParentTask || patch.ParentTaskID != nil
	var newParentTaskID *string
	if updateParent && !patch.ClearParentTask && patch.ParentTaskID != nil {
		newParentTaskID, err = cleanOptionalUUID(patch.ParentTaskID, "parent_task_id")
		if err != nil {
			return nil, err
		}
		if newParentTaskID != nil && *newParentTaskID == taskID {
			return nil, errBadRequest("task cannot be its own parent")
		}
	}

	updateBlockedBy := patch.ClearBlockedByTask || patch.BlockedByTaskID != nil
	var newBlockedByTaskID *string
	if updateBlockedBy && !patch.ClearBlockedByTask && patch.BlockedByTaskID != nil {
		newBlockedByTaskID, err = cleanOptionalUUID(patch.BlockedByTaskID, "blocked_by_task_id")
		if err != nil {
			return nil, err
		}
		if newBlockedByTaskID != nil && *newBlockedByTaskID == taskID {
			return nil, errBadRequest("task cannot be blocked by itself")
		}
	}

	updateChat := patch.ClearChat || patch.ChatID != nil
	var newChatID *string
	if updateChat && !patch.ClearChat && patch.ChatID != nil {
		newChatID, err = cleanOptionalUUID(patch.ChatID, "chat_id")
		if err != nil {
			return nil, err
		}
	}

	clearClaim := patch.Status != nil && *patch.Status == "queued"

	var (
		resolvedSwarm           *AgentSwarm
		updateSwarmInstanceSlug bool
		newSwarmInstanceSlug    string
	)
	if updateAssignee {
		if newAssigneeType != nil && *newAssigneeType == "profile" && newAssigneeID != nil {
			if !crypto.IsUUID(*newAssigneeID) {
				return nil, errBadRequest("invalid actor id")
			}
			if err := s.verifyOrgProfilesExist(ctx, orgID, []string{*newAssigneeID}); err != nil {
				return nil, err
			}
			if !isAdmin && strings.TrimSpace(userID) != "" {
				if err := s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, *newAssigneeID, ""); err != nil {
					return nil, err
				}
			}
			if actorProfID := strings.TrimSpace(patch.ActorProfileID); actorProfID != "" {
				if err := s.CanProfileInvoke(ctx, orgID, actorProfID, *newAssigneeID, ""); err != nil {
					return nil, err
				}
			}
		}
		if newAssigneeType != nil && *newAssigneeType == "swarm" && newAssigneeID != nil {
			if crypto.IsUUID(*newAssigneeID) {
				resolvedSwarm, err = s.GetAgentSwarm(ctx, orgID, *newAssigneeID)
			} else {
				resolvedSwarm, err = s.GetAgentSwarmBySlug(ctx, orgID, *newAssigneeID)
			}
			if err != nil {
				return nil, err
			}
			if !isAdmin && resolvedSwarm.TeamID != "" && !s.inTeam(ctx, orgID, userID, resolvedSwarm.TeamID) {
				return nil, errForbidden("Swarm team membership required.")
			}
			if len(resolvedSwarm.ParticipantProfileIDs) < 2 {
				return nil, errBadRequest("Assign an individual agent or choose a swarm with at least two agents.")
			}
			for _, pid := range resolvedSwarm.ParticipantProfileIDs {
				if !isAdmin && userID != "" {
					if err := s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, pid, ""); err != nil {
						return nil, err
					}
				}
				if actor := strings.TrimSpace(patch.ActorProfileID); actor != "" {
					if err := s.CanProfileInvoke(ctx, orgID, actor, pid, ""); err != nil {
						return nil, err
					}
				}
			}
			resolvedID := resolvedSwarm.ID
			newAssigneeID = &resolvedID
			needNewSlug := derefStr(existing.AssigneeType) != "swarm" ||
				derefStr(existing.AssigneeID) != resolvedSwarm.ID ||
				strings.TrimSpace(existing.SwarmInstanceSlug) == ""
			if needNewSlug {
				newSwarmInstanceSlug, err = s.NextSwarmInstanceSlug(ctx, orgID, resolvedSwarm.ID)
				if err != nil {
					return nil, err
				}
				updateSwarmInstanceSlug = true
			}
		} else {
			// Unassigned or reassigned to a non-swarm ('member' / 'profile'): clear swarm_instance_slug.
			updateSwarmInstanceSlug = true
			newSwarmInstanceSlug = ""
		}
	}

	assigneeChanged := updateAssignee && (derefStr(existing.AssigneeType) != derefStr(newAssigneeType) ||
		derefStr(existing.AssigneeID) != derefStr(newAssigneeID))
	resetSwarmBinding := (updateSwarmInstanceSlug && newSwarmInstanceSlug != "") ||
		(assigneeChanged && (derefStr(newAssigneeType) == "profile" || derefStr(newAssigneeType) == "swarm"))
	if resetSwarmBinding && !updateChat {
		updateChat = true
		newChatID = nil
	}

	setOwner := patch.SetOwner || patch.OwnerUserID != nil
	setReviewer := patch.SetReviewer || patch.ReviewerUserID != nil
	if setOwner || setReviewer {
		if patch.AgentInitiated || patch.ActorProfileID != "" || (!isAdmin && derefStr(existing.CreatedByUserID) != userID && derefStr(existing.OwnerUserID) != userID) {
			return nil, errForbidden("Only the Task creator, owner or an administrator can assign responsibility")
		}
	}
	if setOwner || setReviewer || updateChannel || updateProject || (updateAssignee && existing.ChannelID == nil && existing.ProjectID == nil && existing.BoardID == nil) {
		next := existing
		if setOwner {
			next.OwnerUserID = patch.OwnerUserID
		}
		if setReviewer {
			next.ReviewerUserID = patch.ReviewerUserID
		}
		if updateChannel {
			next.ChannelID = newChannelID
		}
		if updateProject {
			next.ProjectID = newProjectID
		}
		if updateAssignee {
			next.AssigneeType, next.AssigneeID = newAssigneeType, newAssigneeID
		}
		// A stale role must not prevent repairing the other one. Revalidate
		// both when changing the scope that determines access.
		if !updateChannel && !updateProject && !updateAssignee {
			if !setOwner {
				next.OwnerUserID = nil
			}
			if !setReviewer {
				next.ReviewerUserID = nil
			}
		}
		if err := s.validateResponsibility(ctx, orgID, &next); err != nil {
			return nil, err
		}
		// Scope and current ownership are inputs to the authorization above.
		if patch.ExpectedClaimVersion != nil && *patch.ExpectedClaimVersion != existing.ClaimVersion {
			return nil, errConflict("claim_version_mismatch", "task was modified concurrently")
		}
		patch.ExpectedClaimVersion = &existing.ClaimVersion
	}

	var updated ChannelTask
	type retiredTurnTarget struct {
		chatID string
		turnID string
	}
	var retiredCancelTargets []retiredTurnTarget
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		newAssigneeLabel := ""
		if resolvedSwarm != nil {
			newAssigneeLabel = resolvedSwarm.Label
		} else if updateAssignee && newAssigneeType != nil && newAssigneeID != nil {
			newAssigneeLabel, err = resolveTaskActorLabel(ctx, tx, orgID, *newAssigneeType, *newAssigneeID)
			if err != nil {
				return err
			}
		}
		if updateParent && newParentTaskID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL)`,
				*newParentTaskID, orgID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("unknown parent_task_id")
			}
		}
		if updateBlockedBy && newBlockedByTaskID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL)`,
				*newBlockedByTaskID, orgID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("unknown blocked_by_task_id")
			}
		}
		if updateChat && newChatID != nil {
			if err := validateChatLinkAccess(ctx, tx, orgID, userID, isAdmin, *newChatID, taskID, existing.ChannelID); err != nil {
				return err
			}
		}

		if patch.ReviewAction != "" || patch.Status != nil {
			var reviewer *string
			var status string
			var activeReviewer bool
			if err := tx.QueryRow(ctx, `SELECT reviewer_user_id::text, status,
				EXISTS (SELECT 1 FROM users WHERE id=reviewer_user_id AND org_id=$2 AND active)
				FROM channel_tasks WHERE id=$1 AND org_id=$2 AND deleted_at IS NULL FOR UPDATE`, taskID, orgID).Scan(&reviewer, &status, &activeReviewer); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return errNotFound("no such task")
				}
				return err
			}
			target := derefStr(patch.Status)
			if patch.ReviewAction != "" || target == "done" || (status == "needs_review" && target == "in_progress") {
				if reviewer != nil && !activeReviewer {
					return errForbidden("Reassign the inactive reviewer before review")
				}
				if err := checkReviewer(userID, patch.AgentInitiated || patch.ActorProfileID != "", reviewer); err != nil {
					return err
				}
				if setReviewer && derefStr(reviewer) != derefStr(patch.ReviewerUserID) {
					return errBadRequest("Change the reviewer separately from the review")
				}
			}
			if patch.ReviewAction != "" || target == "done" {
				if err := checkSteeringReview(ctx, tx, orgID, taskID, userID, patch); err != nil {
					return err
				}
			}
		}
		t, err := scanChannelTask(tx.QueryRow(ctx,
			`UPDATE channel_tasks
			 SET channel_id = CASE WHEN $3::boolean THEN $4::uuid ELSE channel_id END,
			     project_id = CASE WHEN $5::boolean THEN $6::uuid ELSE project_id END,
			     title = COALESCE($7, title),
			     description = COALESCE($8, description),
			     status = COALESCE($9, status),
			     assignee_type = CASE WHEN $10::boolean THEN $11 ELSE assignee_type END,
			     assignee_id = CASE WHEN $10::boolean THEN $12::uuid ELSE assignee_id END,
			     assignee_label = CASE WHEN $10::boolean THEN $13 ELSE assignee_label END,
			     parent_task_id = CASE WHEN $14::boolean THEN $15::uuid ELSE parent_task_id END,
			     blocked_by_task_id = CASE WHEN $16::boolean THEN $17::uuid ELSE blocked_by_task_id END,
			     chat_id = CASE WHEN $18::boolean THEN $19::uuid ELSE chat_id END,
			     position = COALESCE($20, position),
			     claimed_by_type = CASE WHEN $21::boolean THEN NULL ELSE claimed_by_type END,
			     claimed_by_id = CASE WHEN $21::boolean THEN NULL ELSE claimed_by_id END,
			     claimed_by_label = CASE WHEN $21::boolean THEN '' ELSE claimed_by_label END,
			     swarm_instance_slug = CASE WHEN $24::boolean THEN $25 ELSE swarm_instance_slug END,
			     owner_user_id = CASE WHEN $26::boolean THEN $27::uuid ELSE owner_user_id END,
			     reviewer_user_id = CASE WHEN $28::boolean THEN $29::uuid ELSE reviewer_user_id END,
			     claim_version = claim_version + 1,
			     updated_at = now()
			 WHERE id = $1
			   AND org_id = $2
			   AND deleted_at IS NULL
			   AND ($22::uuid IS NULL OR channel_id = $22::uuid)
			   AND ($23::bigint IS NULL OR claim_version = $23)
			 RETURNING `+channelTaskColumns,
			taskID, orgID,
			updateChannel, newChannelID,
			updateProject, newProjectID,
			patch.Title, patch.Description, patch.Status,
			updateAssignee, newAssigneeType, newAssigneeID, newAssigneeLabel,
			updateParent, newParentTaskID,
			updateBlockedBy, newBlockedByTaskID,
			updateChat, newChatID,
			patch.Position,
			clearClaim,
			requiredChannelID,
			patch.ExpectedClaimVersion,
			updateSwarmInstanceSlug, newSwarmInstanceSlug,
			setOwner, patch.OwnerUserID, setReviewer, patch.ReviewerUserID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if checkErr := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL AND ($3::uuid IS NULL OR channel_id = $3::uuid))`,
				taskID, orgID, requiredChannelID,
			).Scan(&exists); checkErr != nil {
				return checkErr
			}
			if exists && patch.ExpectedClaimVersion != nil {
				return errConflict("claim_version_mismatch", "task was modified concurrently")
			}
			return errNotFound("no such task")
		}
		if err != nil {
			return err
		}

		if updateChat && existing.ChatID != nil && crypto.IsUUID(*existing.ChatID) && derefStr(existing.ChatID) != derefStr(t.ChatID) {
			if _, histErr := tx.Exec(ctx,
				`INSERT INTO task_execution_chats (org_id, task_id, chat_id)
				 VALUES ($1, $2, $3)
				 ON CONFLICT (task_id, chat_id) DO NOTHING`,
				orgID, t.ID, *existing.ChatID,
			); histErr != nil {
				return histErr
			}
		}
		if resetSwarmBinding {
			if _, histErr := tx.Exec(ctx,
				`INSERT INTO task_execution_chats (org_id, task_id, chat_id)
				 SELECT org_id, task_id, chat_id
				 FROM task_swarm_members
				 WHERE org_id = $1 AND task_id = $2 AND chat_id IS NOT NULL
				 ON CONFLICT (task_id, chat_id) DO NOTHING`,
				orgID, t.ID,
			); histErr != nil {
				return histErr
			}
			tRows, tErr := tx.Query(ctx,
				`SELECT tc.chat_id::text, tc.id::text
				 FROM turn_commands tc
				 WHERE tc.org_id = $1::uuid
				   AND tc.status IN ('pending', 'submitted', 'running') AND tc.finished_at IS NULL
				   AND tc.chat_id IN (
				     SELECT chat_id FROM task_swarm_members
				     WHERE org_id = $1::uuid AND task_id = $2::uuid AND chat_id IS NOT NULL
				   )
				   AND (
				     tc.request->'metadata'->>'task_id' = $2::text
				     OR (
				       COALESCE(tc.request->'metadata'->>'task_id', '') = ''
				       AND NOT EXISTS (
				         SELECT 1 FROM task_swarm_members other
				         WHERE other.org_id = $1::uuid AND other.chat_id = tc.chat_id AND other.task_id <> $2::uuid
				       )
				     )
				   )`,
				orgID, t.ID,
			)
			if tErr != nil {
				return tErr
			}
			for tRows.Next() {
				var cid, tid string
				if sErr := tRows.Scan(&cid, &tid); sErr == nil && crypto.IsUUID(cid) && crypto.IsUUID(tid) {
					retiredCancelTargets = append(retiredCancelTargets, retiredTurnTarget{chatID: cid, turnID: tid})
				}
			}
			tRows.Close()
			if _, delErr := tx.Exec(ctx,
				`DELETE FROM task_swarm_members
				 WHERE org_id = $1 AND task_id = $2`,
				orgID, t.ID,
			); delErr != nil {
				return delErr
			}
		}
		recordEventTx := func(body string) error {
			if strings.TrimSpace(patch.ActorProfileID) != "" {
				pid := strings.TrimSpace(patch.ActorProfileID)
				return s.recordTaskEventTx(ctx, tx, orgID, t.ID, nil, &pid, patch.ActorProfileLabel, body, nil)
			}
			return s.recordTaskEventTx(ctx, tx, orgID, t.ID, &userID, nil, "", body, nil)
		}
		for _, change := range []struct{ role, before, after, label string }{
			{"owner", derefStr(existing.OwnerUserID), derefStr(t.OwnerUserID), t.OwnerLabel},
			{"reviewer", derefStr(existing.ReviewerUserID), derefStr(t.ReviewerUserID), t.ReviewerLabel},
		} {
			if change.before != change.after {
				body := "cleared the " + change.role
				if change.after != "" {
					body = "set " + change.role + " to " + change.label
				}
				if err := recordEventTx(body); err != nil {
					return err
				}
			}
		}
		titleChanged := existing.Title != t.Title
		descChanged := existing.Description != t.Description
		if titleChanged || descChanged {
			changedFields := make([]string, 0, 2)
			if titleChanged {
				changedFields = append(changedFields, "title")
			}
			if descChanged {
				changedFields = append(changedFields, "description")
			}
			editBody := FormatTaskUpdatedEventBody(changedFields, t.Title, t.Description)
			if pid := strings.TrimSpace(patch.ActorProfileID); pid != "" {
				meta := BuildTaskUpdatedEventMetadata(
					changedFields,
					t.Title, t.Description,
					existing.Title, existing.Description,
					"agent", pid, strings.TrimSpace(patch.ActorProfileLabel),
				)
				if err := s.recordTaskEventTx(ctx, tx, orgID, t.ID, nil, &pid, patch.ActorProfileLabel, editBody, meta); err != nil {
					return err
				}
			} else {
				meta := BuildTaskUpdatedEventMetadata(
					changedFields,
					t.Title, t.Description,
					existing.Title, existing.Description,
					"user", userID, "",
				)
				if err := s.recordTaskEventTx(ctx, tx, orgID, t.ID, &userID, nil, "", editBody, meta); err != nil {
					return err
				}
			}
		}
		if existing.Status != t.Status {
			body := fmt.Sprintf("moved to %s", taskStatusDisplayLabel(t.Status))
			if crypto.IsUUID(patch.ActorChatID) && patch.ActorProfileID != "" {
				meta := map[string]any{"status": t.Status}
				var event string
				err := tx.QueryRow(ctx, `SELECT id::text FROM turn_commands WHERE chat_id=$1 AND org_id=$2 AND profile_id=$3
       AND status='running' AND request->'metadata'->>'swarm_event'='swarm.idle'
       AND request->'metadata'->>'task_id'=$4`, patch.ActorChatID, orgID, patch.ActorProfileID, t.ID).Scan(&event)
				if err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				if event != "" {
					var current string
					err = tx.QueryRow(ctx, `SELECT a.event_id::text FROM swarm_activity a JOIN channel_tasks t ON t.swarm_instance_id=a.instance_id
         WHERE t.id=$1 AND t.coordinator_profile_id=$2 AND NOT t.swarm_paused AND a.idle_at IS NOT NULL
         AND a.event_id=$3 FOR UPDATE OF a`, t.ID, patch.ActorProfileID, event).Scan(&current)
					if errors.Is(err, pgx.ErrNoRows) {
						return errConflict("swarm_resumed", "The swarm or assignment changed. Review the current activity.")
					}
					if err != nil {
						return err
					}
					meta["swarm_event_id"] = event
				}
				if err := s.recordTaskEventTx(ctx, tx, orgID, t.ID, nil, &patch.ActorProfileID, patch.ActorProfileLabel, body, meta); err != nil {
					return err
				}
			} else if err := recordEventTx(body); err != nil {
				return err
			}
		}
		if derefStr(existing.AssigneeType) != derefStr(t.AssigneeType) || derefStr(existing.AssigneeID) != derefStr(t.AssigneeID) {
			prevName := strings.TrimSpace(existing.SwarmInstanceSlug)
			if prevName == "" {
				prevName = strings.TrimSpace(existing.AssigneeLabel)
			}
			if t.AssigneeID != nil && *t.AssigneeID != "" {
				assigneeName := strings.TrimSpace(t.SwarmInstanceSlug)
				if assigneeName == "" {
					assigneeName = strings.TrimSpace(t.AssigneeLabel)
				}
				if assigneeName == "" {
					assigneeName = *t.AssigneeID
				}
				if prevName != "" {
					if err := recordEventTx(fmt.Sprintf("handed off from %s to %s", prevName, assigneeName)); err != nil {
						return err
					}
				} else {
					if err := recordEventTx(fmt.Sprintf("assigned to %s", assigneeName)); err != nil {
						return err
					}
				}
			} else if prevName != "" {
				if err := recordEventTx(fmt.Sprintf("unassigned %s", prevName)); err != nil {
					return err
				}
			} else {
				if err := recordEventTx("unassigned"); err != nil {
					return err
				}
			}
		}
		if derefStr(existing.ProjectID) != derefStr(t.ProjectID) {
			if t.ProjectID != nil && *t.ProjectID != "" {
				var projectName string
				_ = tx.QueryRow(ctx, `SELECT name FROM projects WHERE id = $1 AND org_id = $2`, *t.ProjectID, orgID).Scan(&projectName)
				if strings.TrimSpace(projectName) != "" {
					if err := recordEventTx(fmt.Sprintf("moved to project %s", strings.TrimSpace(projectName))); err != nil {
						return err
					}
				} else {
					if err := recordEventTx("moved to a project"); err != nil {
						return err
					}
				}
			} else {
				if err := recordEventTx("removed from project"); err != nil {
					return err
				}
			}
		}
		if derefStr(existing.ChannelID) != derefStr(t.ChannelID) {
			if t.ChannelID != nil && *t.ChannelID != "" {
				var channelName string
				_ = tx.QueryRow(ctx, `SELECT name FROM channels WHERE id = $1 AND org_id = $2`, *t.ChannelID, orgID).Scan(&channelName)
				if strings.TrimSpace(channelName) != "" {
					if err := recordEventTx(fmt.Sprintf("linked to #%s", strings.TrimSpace(channelName))); err != nil {
						return err
					}
				} else {
					if err := recordEventTx("linked to a channel"); err != nil {
						return err
					}
				}
			} else {
				if err := recordEventTx("unlinked from channel"); err != nil {
					return err
				}
			}
		}
		if derefStr(existing.ParentTaskID) != derefStr(t.ParentTaskID) {
			if t.ParentTaskID != nil && *t.ParentTaskID != "" {
				if err := recordEventTx("linked parent task"); err != nil {
					return err
				}
			} else {
				if err := recordEventTx("unlinked parent task"); err != nil {
					return err
				}
			}
		}
		if derefStr(existing.BlockedByTaskID) != derefStr(t.BlockedByTaskID) {
			if t.BlockedByTaskID != nil && *t.BlockedByTaskID != "" {
				if err := recordEventTx("marked blocked by another task"); err != nil {
					return err
				}
			} else {
				if err := recordEventTx("cleared blocker"); err != nil {
					return err
				}
			}
		}
		if derefStr(existing.ChatID) != derefStr(t.ChatID) {
			if t.ChatID != nil && *t.ChatID != "" {
				if err := recordEventTx("linked execution thread"); err != nil {
					return err
				}
			} else {
				if err := recordEventTx("unlinked execution thread"); err != nil {
					return err
				}
			}
		}
		if err := notifyTasksChanged(ctx, tx, orgID, t.ChannelID, t.ProjectID, t.ID); err != nil {
			return err
		}
		if existing.ChannelID != nil && derefStr(existing.ChannelID) != derefStr(t.ChannelID) {
			if err := notifyTasksChanged(ctx, tx, orgID, existing.ChannelID, existing.ProjectID, t.ID); err != nil {
				return err
			}
		}
		updated = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(retiredCancelTargets) > 0 && (s.runTurnCanceller != nil || s.runCanceller != nil) {
		if s.runTurnCanceller != nil {
			turnCanceller := s.runTurnCanceller
			targets := retiredCancelTargets
			go func() {
				cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				for _, target := range targets {
					turnCanceller(cancelCtx, orgID, target.chatID, target.turnID)
				}
			}()
		} else {
			canceller := s.runCanceller
			targets := retiredCancelTargets
			go func() {
				cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				seen := make(map[string]struct{}, len(targets))
				for _, target := range targets {
					if _, dup := seen[target.chatID]; dup {
						continue
					}
					seen[target.chatID] = struct{}{}
					canceller(cancelCtx, orgID, target.chatID)
				}
			}()
		}
	}
	if s.taskAutoDispatch != nil {
		statusChanged := existing.Status != updated.Status
		assigneeChanged := derefStr(existing.AssigneeType) != derefStr(updated.AssigneeType) ||
			derefStr(existing.AssigneeID) != derefStr(updated.AssigneeID)
		newlyAssignedProfID := ""
		if assigneeChanged &&
			updated.AssigneeType != nil && *updated.AssigneeType == "profile" && updated.AssigneeID != nil {
			newlyAssignedProfID = *updated.AssigneeID
		}
		newlyAssignedSwarm := assigneeChanged &&
			updated.AssigneeType != nil && *updated.AssigneeType == "swarm" && updated.AssigneeID != nil && *updated.AssigneeID != ""
		if statusChanged || newlyAssignedProfID != "" || newlyAssignedSwarm {
			ev := TaskAutoDispatchEvent{
				OrgID:                  orgID,
				CallerUserID:           userID,
				CallerIsAdmin:          isAdmin,
				ActorProfileID:         strings.TrimSpace(patch.ActorProfileID),
				Task:                   updated,
				StatusChanged:          statusChanged,
				PreviousStatus:         existing.Status,
				NewlyAssignedProfileID: newlyAssignedProfID,
			}
			go s.taskAutoDispatch(context.Background(), ev)
		}
	}
	return &updated, nil
}

// DeleteTaskByID soft-deletes a task by ID after checking write permission and notifies guild_channel_tasks.
func (s *Store) DeleteTaskByID(ctx context.Context, orgID, userID string, isAdmin bool, taskID string) error {
	existing, err := scanChannelTask(s.pool.QueryRow(ctx,
		`SELECT `+channelTaskColumns+`
		 FROM channel_tasks
		 WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
		orgID, taskID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound("no such task")
	}
	if err != nil {
		return err
	}
	if err := s.CheckTaskWritePermission(ctx, orgID, userID, isAdmin, &existing); err != nil {
		return err
	}
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE channel_tasks
			 SET deleted_at = now(), updated_at = now()
			 WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL`,
			taskID, orgID,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("no such task")
		}
		return notifyTasksChanged(ctx, tx, orgID, existing.ChannelID, existing.ProjectID, taskID)
	})
	if err == nil {
		s.cancelSwarmMemberRuns(orgID, taskID)
	}
	return err
}

// DeleteTask soft-deletes a task on channelID's Task Board and notifies guild_channel_tasks.
func (s *Store) DeleteTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string) error {
	if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, channelID); err != nil {
		return err
	}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var projectID *string
		err := tx.QueryRow(ctx,
			`UPDATE channel_tasks
			 SET deleted_at = now(), updated_at = now()
			 WHERE id = $1 AND org_id = $2 AND channel_id = $3 AND deleted_at IS NULL
			 RETURNING project_id::text`,
			taskID, orgID, channelID,
		).Scan(&projectID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such task")
		}
		if err != nil {
			return err
		}
		return notifyTasksChanged(ctx, tx, orgID, &channelID, projectID, taskID)
	})
	if err == nil {
		s.cancelSwarmMemberRuns(orgID, taskID)
	}
	return err
}

// ClaimTaskByID atomically transitions a queued task to in_progress using CAS on status='queued'
// (and optional claim_version). Returns ErrTaskAlreadyClaimed (409) on conflict.
func (s *Store) ClaimTaskByID(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, in ClaimTaskInput) (*ChannelTask, error) {
	return s.claimTaskInternal(ctx, orgID, userID, isAdmin, nil, taskID, in)
}

// ClaimTask atomically transitions a queued channel task to in_progress using CAS on status='queued'
// (and optional claim_version). Returns ErrTaskAlreadyClaimed (409) on conflict.
func (s *Store) ClaimTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string, in ClaimTaskInput) (*ChannelTask, error) {
	if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, channelID); err != nil {
		return nil, err
	}
	return s.claimTaskInternal(ctx, orgID, userID, isAdmin, &channelID, taskID, in)
}

func (s *Store) claimTaskInternal(ctx context.Context, orgID, userID string, isAdmin bool, requiredChannelID *string, taskID string, in ClaimTaskInput) (*ChannelTask, error) {
	targetChannelID := requiredChannelID
	if requiredChannelID == nil {
		existing, err := scanChannelTask(s.pool.QueryRow(ctx,
			`SELECT `+channelTaskColumns+`
			 FROM channel_tasks
			 WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
			orgID, taskID,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errNotFound("no such task")
		}
		if err != nil {
			return nil, err
		}
		if err := s.CheckTaskWritePermission(ctx, orgID, userID, isAdmin, &existing); err != nil {
			return nil, err
		}
		targetChannelID = existing.ChannelID
	}

	claimedByType := strings.TrimSpace(in.ClaimedByType)
	if claimedByType == "" {
		claimedByType = "member"
	}
	claimedByID := strings.TrimSpace(in.ClaimedByID)
	if claimedByType == "member" && claimedByID == "" {
		claimedByID = userID
	}
	if claimedByType == "profile" && claimedByID != "" {
		if !crypto.IsUUID(claimedByID) {
			return nil, errBadRequest("invalid actor id")
		}
		if !isAdmin && strings.TrimSpace(userID) != "" {
			if err := s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, claimedByID, ""); err != nil {
				return nil, err
			}
		}
	}

	chatID, err := cleanOptionalUUID(in.ChatID, "chat_id")
	if err != nil {
		return nil, err
	}

	var claimed ChannelTask
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		claimedByLabel, err := resolveTaskActorLabel(ctx, tx, orgID, claimedByType, claimedByID)
		if err != nil {
			return err
		}
		if chatID != nil {
			if err := validateChatLinkAccess(ctx, tx, orgID, userID, isAdmin, *chatID, taskID, targetChannelID); err != nil {
				return err
			}
		}

		t, err := scanChannelTask(tx.QueryRow(ctx,
			`UPDATE channel_tasks
			 SET status = 'in_progress',
			     claimed_by_type = $3,
			     claimed_by_id = $4,
			     claimed_by_label = $5,
			     assignee_type = COALESCE(assignee_type, $3),
			     assignee_id = COALESCE(assignee_id, $4),
			     assignee_label = CASE WHEN assignee_id IS NULL THEN $5 ELSE assignee_label END,
			     chat_id = COALESCE($6, chat_id),
			     claim_version = claim_version + 1,
			     updated_at = now()
			 WHERE id = $1
			   AND org_id = $2
			   AND deleted_at IS NULL
			   AND status = 'queued'
			   AND ($7::uuid IS NULL OR channel_id = $7::uuid)
			   AND ($8::bigint IS NULL OR claim_version = $8)
			 RETURNING `+channelTaskColumns,
			taskID, orgID,
			claimedByType, claimedByID, claimedByLabel,
			chatID,
			requiredChannelID,
			in.ExpectedClaimVersion,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if checkErr := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL AND ($3::uuid IS NULL OR channel_id = $3::uuid))`,
				taskID, orgID, requiredChannelID,
			).Scan(&exists); checkErr != nil {
				return checkErr
			}
			if !exists {
				return errNotFound("no such task")
			}
			return ErrTaskAlreadyClaimed
		}
		if err != nil {
			return err
		}
		if t.ClaimedByType != nil && *t.ClaimedByType == "profile" {
			claimVerb := "claimed this task"
			if t.AssigneeType != nil && *t.AssigneeType == "swarm" {
				claimVerb = "was spawned for this task"
			}
			if err := s.recordTaskEventTx(ctx, tx, orgID, t.ID, nil, t.ClaimedByID, t.ClaimedByLabel, claimVerb, nil); err != nil {
				return err
			}
		} else {
			actorUID := t.ClaimedByID
			if actorUID == nil {
				actorUID = &userID
			}
			if err := s.recordTaskEventTx(ctx, tx, orgID, t.ID, actorUID, nil, t.ClaimedByLabel, "claimed this task", nil); err != nil {
				return err
			}
		}
		if err := notifyTasksChanged(ctx, tx, orgID, t.ChannelID, t.ProjectID, t.ID); err != nil {
			return err
		}
		claimed = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &claimed, nil
}

func cleanOptionalUUID(raw *string, field string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	v := strings.TrimSpace(*raw)
	if v == "" {
		return nil, nil
	}
	if !crypto.IsUUID(v) {
		return nil, errBadRequest("invalid " + field)
	}
	return &v, nil
}

// deriveBoardKey derives an uppercase 2-6 alphanumeric board code from name
// (default "TSK").
func deriveBoardKey(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c)
		case c >= '0' && c <= '9':
			b.WriteByte(c)
		}
		if b.Len() >= 3 {
			break
		}
	}
	s := b.String()
	switch len(s) {
	case 0:
		return "TSK"
	case 1:
		return s + "XX"
	default:
		return s
	}
}

func lockBoardKeyNamespace(ctx context.Context, tx pgx.Tx, orgID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('board_key:' || $1))`, orgID)
	return err
}

func boardKeyTaken(ctx context.Context, tx pgx.Tx, orgID, candidate string, excludeBoardID, excludeChannelID, excludeProjectID *string) (bool, error) {
	if strings.EqualFold(strings.TrimSpace(candidate), "TASK") {
		return true, nil
	}
	var taken bool
	err := tx.QueryRow(ctx,
		`SELECT (
			EXISTS (SELECT 1 FROM boards WHERE org_id = $1::uuid AND UPPER(board_key) = UPPER($2) AND ($3::uuid IS NULL OR id <> $3::uuid))
			OR EXISTS (SELECT 1 FROM channels WHERE org_id = $1 AND UPPER(board_key) = UPPER($2) AND ($4::uuid IS NULL OR id <> $4::uuid))
			OR EXISTS (SELECT 1 FROM projects WHERE org_id = $1 AND UPPER(board_key) = UPPER($2) AND ($5::uuid IS NULL OR id <> $5::uuid))
			OR EXISTS (
				SELECT 1 FROM channel_tasks
				WHERE org_id = $1
				  AND deleted_at IS NULL
				  AND task_key <> ''
				  AND UPPER(split_part(task_key, '-', 1)) = UPPER($2)
				  AND ($3::uuid IS NULL OR board_id IS DISTINCT FROM $3::uuid)
				  AND ($4::uuid IS NULL OR channel_id IS DISTINCT FROM $4::uuid)
				  AND ($5::uuid IS NULL OR project_id IS DISTINCT FROM $5::uuid)
			)
		)`,
		orgID, candidate, excludeBoardID, excludeChannelID, excludeProjectID,
	).Scan(&taken)
	return taken, err
}

// allocateUniqueBoardKey derives a board_key from name that is unique across
// boards, channels, and projects within orgID. Must be called inside a transaction.
func allocateUniqueBoardKey(ctx context.Context, tx pgx.Tx, orgID, name string) (string, error) {
	if err := lockBoardKeyNamespace(ctx, tx, orgID); err != nil {
		return "", err
	}
	base := deriveBoardKey(name)
	candidate := base
	for suffix := 2; ; suffix++ {
		taken, err := boardKeyTaken(ctx, tx, orgID, candidate, nil, nil, nil)
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
		suffixStr := fmt.Sprintf("%d", suffix)
		prefix := base
		if len(prefix)+len(suffixStr) > 6 {
			maxPrefix := 6 - len(suffixStr)
			if maxPrefix < 1 {
				maxPrefix = 1
			}
			prefix = prefix[:maxPrefix]
		}
		candidate = prefix + suffixStr
	}
}

// allocateNextTaskKey atomically allocates the next serial task_number and task_key
// for a task scoped to targetBoardID, targetChannelID, targetProjectID, or standalone org-level.
func allocateNextTaskKey(ctx context.Context, tx pgx.Tx, orgID string, targetBoardID, targetChannelID, targetProjectID *string) (int, string, error) {
	if targetBoardID != nil {
		var boardKey string
		var num int
		err := tx.QueryRow(ctx,
			`UPDATE boards
			 SET next_task_number = next_task_number + 1,
			     updated_at = now()
			 WHERE id = $1::uuid AND org_id = $2::uuid
			 RETURNING board_key, next_task_number`,
			*targetBoardID, orgID,
		).Scan(&boardKey, &num)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, "", errNotFound("board not found")
		}
		if err != nil {
			return 0, "", err
		}
		return num, fmt.Sprintf("%s-%d", boardKey, num), nil
	}

	if targetChannelID != nil {
		var boardKey string
		var num int
		// If this channel was backfilled into a Board sharing its board_key,
		// allocate from the Board's counter so channel and board routes share
		// one authoritative task-number sequence.
		if err := tx.QueryRow(ctx,
			`UPDATE boards b
			 SET next_task_number = b.next_task_number + 1,
			     updated_at = now()
			 FROM channels c
			 WHERE c.id = $1::uuid AND c.org_id = $2
			   AND b.org_id = $2::uuid
			   AND c.board_key <> ''
			   AND UPPER(b.board_key) = UPPER(c.board_key)
			 RETURNING b.board_key, b.next_task_number`,
			*targetChannelID, orgID,
		).Scan(&boardKey, &num); err == nil {
			return num, fmt.Sprintf("%s-%d", boardKey, num), nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return 0, "", err
		}
		err := tx.QueryRow(ctx,
			`UPDATE channels
			 SET next_task_number = next_task_number + 1
			 WHERE id = $1::uuid AND org_id = $2 AND board_key <> ''
			 RETURNING board_key, next_task_number`,
			*targetChannelID, orgID,
		).Scan(&boardKey, &num)
		if errors.Is(err, pgx.ErrNoRows) {
			var chName, existingKey string
			if err := tx.QueryRow(ctx,
				`SELECT name, COALESCE(board_key, '') FROM channels WHERE id = $1::uuid AND org_id = $2 FOR UPDATE`,
				*targetChannelID, orgID,
			).Scan(&chName, &existingKey); err != nil {
				return 0, "", err
			}
			if existingKey == "" {
				existingKey, err = allocateUniqueBoardKey(ctx, tx, orgID, chName)
				if err != nil {
					return 0, "", err
				}
			}
			if err := tx.QueryRow(ctx,
				`UPDATE channels
				 SET board_key = $3, next_task_number = next_task_number + 1
				 WHERE id = $1::uuid AND org_id = $2
				 RETURNING board_key, next_task_number`,
				*targetChannelID, orgID, existingKey,
			).Scan(&boardKey, &num); err != nil {
				return 0, "", err
			}
		} else if err != nil {
			return 0, "", err
		}
		return num, fmt.Sprintf("%s-%d", boardKey, num), nil
	}

	if targetProjectID != nil {
		var boardKey string
		var num int
		if err := tx.QueryRow(ctx,
			`UPDATE boards b
			 SET next_task_number = b.next_task_number + 1,
			     updated_at = now()
			 FROM projects p
			 WHERE p.id = $1::uuid AND p.org_id = $2
			   AND b.org_id = $2::uuid
			   AND p.board_key <> ''
			   AND UPPER(b.board_key) = UPPER(p.board_key)
			 RETURNING b.board_key, b.next_task_number`,
			*targetProjectID, orgID,
		).Scan(&boardKey, &num); err == nil {
			return num, fmt.Sprintf("%s-%d", boardKey, num), nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return 0, "", err
		}
		err := tx.QueryRow(ctx,
			`UPDATE projects
			 SET next_task_number = next_task_number + 1
			 WHERE id = $1::uuid AND org_id = $2 AND board_key <> ''
			 RETURNING board_key, next_task_number`,
			*targetProjectID, orgID,
		).Scan(&boardKey, &num)
		if errors.Is(err, pgx.ErrNoRows) {
			var projName, existingKey string
			if err := tx.QueryRow(ctx,
				`SELECT name, COALESCE(board_key, '') FROM projects WHERE id = $1::uuid AND org_id = $2 FOR UPDATE`,
				*targetProjectID, orgID,
			).Scan(&projName, &existingKey); err != nil {
				return 0, "", err
			}
			if existingKey == "" {
				existingKey, err = allocateUniqueBoardKey(ctx, tx, orgID, projName)
				if err != nil {
					return 0, "", err
				}
			}
			if err := tx.QueryRow(ctx,
				`UPDATE projects
				 SET board_key = $3, next_task_number = next_task_number + 1
				 WHERE id = $1::uuid AND org_id = $2
				 RETURNING board_key, next_task_number`,
				*targetProjectID, orgID, existingKey,
			).Scan(&boardKey, &num); err != nil {
				return 0, "", err
			}
		} else if err != nil {
			return 0, "", err
		}
		return num, fmt.Sprintf("%s-%d", boardKey, num), nil
	}

	// Standalone org-level task: TASK-<N>.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('standalone_task_num:' || $1))`, orgID); err != nil {
		return 0, "", err
	}
	var num int
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(MAX(task_number), 0) + 1
		 FROM channel_tasks
		 WHERE org_id = $1 AND channel_id IS NULL AND project_id IS NULL`,
		orgID,
	).Scan(&num); err != nil {
		return 0, "", err
	}
	return num, fmt.Sprintf("TASK-%d", num), nil
}

// ResolveTaskID resolves either a task UUID or a human-friendly task_key (e.g. "RES-1")
// within orgID to the task's canonical UUID.
func (s *Store) ResolveTaskID(ctx context.Context, orgID, idOrKey string) (string, error) {
	v := strings.TrimSpace(idOrKey)
	if v == "" {
		return "", errBadRequest("task_id is required")
	}
	if crypto.IsUUID(v) {
		return v, nil
	}
	var id string
	err := s.pool.QueryRow(ctx,
		`SELECT id::text
		 FROM channel_tasks
		 WHERE org_id = $1 AND UPPER(task_key) = UPPER($2) AND deleted_at IS NULL
		 LIMIT 1`,
		orgID, v,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNotFound("no such task")
	}
	if err != nil {
		return "", err
	}
	return id, nil
}

// IsTaskOrgVisible reports whether taskID belongs to an org-visible scope
// (org-visible channel, org-visible project, or org board) so singleton
// profiles may safely reuse their shared session without leaking restricted
// channel/project task activity into shared memory.
func (s *Store) IsTaskOrgVisible(ctx context.Context, orgID, taskID string) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(taskID) {
		return false
	}
	var visible bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM channel_tasks ct
			WHERE ct.id = $1::uuid
			  AND ct.org_id = $2::uuid
			  AND ct.deleted_at IS NULL
			  AND (
			    CASE
			      WHEN ct.channel_id IS NOT NULL THEN EXISTS (
			        SELECT 1 FROM channels ch
			        WHERE ch.id = ct.channel_id AND ch.org_id = $2::uuid AND ch.deleted_at IS NULL AND ch.visibility = 'org'
			      )
			      WHEN ct.project_id IS NOT NULL THEN EXISTS (
			        SELECT 1 FROM projects pr
			        WHERE pr.id = ct.project_id AND pr.org_id = $2::uuid AND pr.archived_at IS NULL AND pr.visibility = 'org'
			      )
			      WHEN ct.board_id IS NOT NULL THEN EXISTS (
			        SELECT 1 FROM boards b WHERE b.id = ct.board_id AND b.org_id = $2::uuid
			      )
			      ELSE FALSE
			    END
			  )
		)`,
		taskID, orgID,
	).Scan(&visible)
	return err == nil && visible
}

// CanProfileInvoke enforces the calling Work Profile's agent-graph allowlist
// (profiles.can_invoke) before spawning or delegating to targetProfileID/Slug.
func (s *Store) CanProfileInvoke(ctx context.Context, orgID, callerProfileID, targetProfileID, targetProfileSlug string) error {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(callerProfileID) {
		return nil
	}
	var canInvoke []string
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(can_invoke, '{}') FROM profiles WHERE org_id = $1::uuid AND id = $2::uuid`,
		orgID, callerProfileID,
	).Scan(&canInvoke); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	if len(canInvoke) == 0 {
		return nil
	}
	target, err := s.LookupProfile(ctx, orgID, targetProfileID, targetProfileSlug)
	if err != nil {
		return err
	}
	if target == nil {
		return errNotFound("target profile not found")
	}
	if strings.EqualFold(target.ID, callerProfileID) {
		return nil
	}
	for _, allowed := range canInvoke {
		a := strings.TrimSpace(allowed)
		if a == "" {
			continue
		}
		if strings.EqualFold(a, target.ID) || strings.EqualFold(a, target.Slug) {
			return nil
		}
	}
	return errForbidden("calling profile is not permitted by can_invoke policy to spawn target profile")
}
