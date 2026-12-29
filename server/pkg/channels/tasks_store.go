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

// ChannelTask is the wire representation of a first-class Task that may optionally link
// to a Channel, a Project, both, or neither (standalone).
type ChannelTask struct {
	ID              string    `json:"id"`
	ChannelID       *string   `json:"channel_id"`
	ProjectID       *string   `json:"project_id"`
	Title           string    `json:"title"`
	Description     string    `json:"description"`
	Status          string    `json:"status"`
	AssigneeType    *string   `json:"assignee_type"`
	AssigneeID      *string   `json:"assignee_id"`
	AssigneeLabel   string    `json:"assignee_label"`
	ClaimedByType   *string   `json:"claimed_by_type"`
	ClaimedByID     *string   `json:"claimed_by_id"`
	ClaimedByLabel  string    `json:"claimed_by_label"`
	ClaimVersion    int64     `json:"claim_version"`
	ParentTaskID    *string   `json:"parent_task_id"`
	BlockedByTaskID *string   `json:"blocked_by_task_id"`
	SourceMessageID *string   `json:"source_message_id"`
	ChatID          *string   `json:"chat_id"`
	Position        float64   `json:"position"`
	CreatedByUserID *string   `json:"created_by_user_id"`
	CreatedByLabel  string    `json:"created_by_label"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// CreateTaskInput holds the fields for creating a Task.
type CreateTaskInput struct {
	ChannelID       *string `json:"channel_id"`
	ProjectID       *string `json:"project_id"`
	Title           string  `json:"title"`
	Description     string  `json:"description"`
	Status          string  `json:"status"`
	AssigneeType    *string `json:"assignee_type"`
	AssigneeID      *string `json:"assignee_id"`
	ParentTaskID    *string `json:"parent_task_id"`
	BlockedByTaskID *string `json:"blocked_by_task_id"`
	SourceMessageID *string `json:"source_message_id"`
	ChatID            *string `json:"chat_id"`
	Position          float64 `json:"position"`
	ActorProfileID    string  `json:"-"`
	ActorProfileLabel string  `json:"-"`
}

// UpdateTaskPatch holds optional fields for updating a Task.
type UpdateTaskPatch struct {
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
	ChannelID   string
	ProjectID   string
	Status      string
	AssigneeID  string
	Mine        bool
	NeedsReview bool
}

const channelTaskColumns = `
	id::text,
	channel_id::text,
	project_id::text,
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
	position,
	created_by_user_id::text,
	created_by_label,
	created_at,
	updated_at
`

func scanChannelTask(row pgx.Row) (ChannelTask, error) {
	var t ChannelTask
	err := row.Scan(
		&t.ID,
		&t.ChannelID,
		&t.ProjectID,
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
		&t.Position,
		&t.CreatedByUserID,
		&t.CreatedByLabel,
		&t.CreatedAt,
		&t.UpdatedAt,
	)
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

// canReadTask checks read access for a task based on its scope (channel > project > standalone).
func (s *Store) canReadTask(ctx context.Context, orgID, userID string, isAdmin bool, task *ChannelTask) (bool, error) {
	if task.ChannelID != nil && *task.ChannelID != "" {
		return s.CanAccess(ctx, orgID, userID, isAdmin, *task.ChannelID)
	}
	if task.ProjectID != nil && *task.ProjectID != "" {
		return s.canReadProject(ctx, orgID, userID, isAdmin, *task.ProjectID)
	}
	return isStandaloneTaskParticipant(userID, isAdmin, task), nil
}

// CheckTaskWritePermission verifies write permission for a task based on its scope (channel > project > standalone).
func (s *Store) CheckTaskWritePermission(ctx context.Context, orgID, userID string, isAdmin bool, task *ChannelTask) error {
	if task.ChannelID != nil && *task.ChannelID != "" {
		return s.CheckPostPermission(ctx, orgID, userID, isAdmin, *task.ChannelID)
	}
	if task.ProjectID != nil && *task.ProjectID != "" {
		return s.checkProjectWritePermission(ctx, orgID, userID, isAdmin, *task.ProjectID)
	}
	if isStandaloneTaskParticipant(userID, isAdmin, task) {
		return nil
	}
	return errNotFound("no such task")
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
			`SELECT id::text, slug, label, COALESCE(session_mode, 'per_task'), COALESCE(singleton_chat_id::text, '') FROM profiles WHERE org_id = $1 AND slug = $2`,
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

// ListVisibleTasks returns all non-deleted tasks in orgID matching filter that the caller can read.
func (s *Store) ListVisibleTasks(ctx context.Context, orgID, userID string, isAdmin bool, filter ListTasksFilter) ([]ChannelTask, error) {
	channelID := strings.TrimSpace(filter.ChannelID)
	projectID := strings.TrimSpace(filter.ProjectID)
	status := strings.TrimSpace(filter.Status)
	assigneeID := strings.TrimSpace(filter.AssigneeID)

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
		fmt.Fprintf(&where, " AND ((assignee_type = 'member' AND assignee_id = %s) OR (claimed_by_type = 'member' AND claimed_by_id = %s) OR created_by_user_id = %s)", uRef, uRef, uRef)
	}

	orderBy := "ORDER BY updated_at DESC, created_at DESC"
	if channelID != "" || projectID != "" {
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
		} else {
			allowed = isStandaloneTaskParticipant(userID, isAdmin, &t)
		}
		if allowed {
			out = append(out, t)
		}
	}
	return out, rows.Err()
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

	targetProjectID, err := cleanOptionalUUID(in.ProjectID, "project_id")
	if err != nil {
		return nil, err
	}

	if targetChannelID != nil {
		if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, *targetChannelID); err != nil {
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
	if sourceMessageID != nil && targetChannelID == nil {
		return nil, errBadRequest("source_message_id requires channel_id")
	}
	chatID, err := cleanOptionalUUID(in.ChatID, "chat_id")
	if err != nil {
		return nil, err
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
		if sourceMessageID != nil && targetChannelID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_messages WHERE id = $1 AND channel_id = $2)`,
				*sourceMessageID, *targetChannelID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("source_message_id does not belong to this channel")
			}
		}
		if chatID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM chats WHERE id = $1 AND org_id = $2)`,
				*chatID, orgID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("unknown chat_id")
			}
		}

		assigneeLabel := ""
		if assigneeType != nil && assigneeID != nil {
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
					`SELECT COALESCE(MAX(position), 0) + $2 FROM channel_tasks WHERE org_id = $1 AND channel_id IS NULL AND project_id IS NULL AND deleted_at IS NULL`,
					orgID, taskPositionStep,
				).Scan(&position)
			}
			if err != nil {
				return err
			}
		}

		taskID := crypto.UUIDv7()
		t, err := scanChannelTask(tx.QueryRow(ctx,
			`INSERT INTO channel_tasks (
				id, org_id, channel_id, project_id, title, description, status,
				assignee_type, assignee_id, assignee_label,
				parent_task_id, blocked_by_task_id, source_message_id, chat_id,
				position, created_by_user_id, created_by_label
			) VALUES (
				$1, $2, $3, $4, $5, $6, $7,
				$8, $9, $10,
				$11, $12, $13, $14,
				$15, $16, $17
			)
			RETURNING `+channelTaskColumns,
			taskID, orgID, targetChannelID, targetProjectID, title, desc, status,
			assigneeType, assigneeID, assigneeLabel,
			parentTaskID, blockedByTaskID, sourceMessageID, chatID,
			position, userID, createdByLabel,
		))
		if err != nil {
			return err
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
	if strings.TrimSpace(in.ActorProfileID) != "" {
		pid := strings.TrimSpace(in.ActorProfileID)
		s.RecordTaskEvent(ctx, orgID, created.ID, nil, &pid, in.ActorProfileLabel, "created this task")
	} else {
		s.RecordTaskEvent(ctx, orgID, created.ID, &userID, nil, created.CreatedByLabel, "created this task")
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

	var updated ChannelTask
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		newAssigneeLabel := ""
		if updateAssignee && newAssigneeType != nil && newAssigneeID != nil {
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
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM chats WHERE id = $1 AND org_id = $2)`,
				*newChatID, orgID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("unknown chat_id")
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
	recordEvent := func(body string) {
		if strings.TrimSpace(patch.ActorProfileID) != "" {
			pid := strings.TrimSpace(patch.ActorProfileID)
			s.RecordTaskEvent(ctx, orgID, updated.ID, nil, &pid, patch.ActorProfileLabel, body)
		} else {
			s.RecordTaskEvent(ctx, orgID, updated.ID, &userID, nil, "", body)
		}
	}
	if existing.Title != updated.Title {
		recordEvent(fmt.Sprintf("renamed to %q", updated.Title))
	}
	if existing.Description != updated.Description {
		if strings.TrimSpace(updated.Description) == "" {
			recordEvent("cleared description")
		} else {
			recordEvent("updated description")
		}
	}
	if existing.Status != updated.Status {
		recordEvent(fmt.Sprintf("moved to %s", taskStatusDisplayLabel(updated.Status)))
	}
	if derefStr(existing.AssigneeType) != derefStr(updated.AssigneeType) || derefStr(existing.AssigneeID) != derefStr(updated.AssigneeID) {
		if updated.AssigneeID != nil && *updated.AssigneeID != "" {
			assigneeName := strings.TrimSpace(updated.AssigneeLabel)
			if assigneeName == "" {
				assigneeName = *updated.AssigneeID
			}
			recordEvent(fmt.Sprintf("assigned to %s", assigneeName))
		} else {
			recordEvent("unassigned")
		}
	}
	if derefStr(existing.ProjectID) != derefStr(updated.ProjectID) {
		if updated.ProjectID != nil && *updated.ProjectID != "" {
			var projectName string
			_ = s.pool.QueryRow(ctx, `SELECT name FROM projects WHERE id = $1 AND org_id = $2`, *updated.ProjectID, orgID).Scan(&projectName)
			if strings.TrimSpace(projectName) != "" {
				recordEvent(fmt.Sprintf("moved to project %s", strings.TrimSpace(projectName)))
			} else {
				recordEvent("moved to a project")
			}
		} else {
			recordEvent("removed from project")
		}
	}
	if derefStr(existing.ChannelID) != derefStr(updated.ChannelID) {
		if updated.ChannelID != nil && *updated.ChannelID != "" {
			var channelName string
			_ = s.pool.QueryRow(ctx, `SELECT name FROM channels WHERE id = $1 AND org_id = $2`, *updated.ChannelID, orgID).Scan(&channelName)
			if strings.TrimSpace(channelName) != "" {
				recordEvent(fmt.Sprintf("linked to #%s", strings.TrimSpace(channelName)))
			} else {
				recordEvent("linked to a channel")
			}
		} else {
			recordEvent("unlinked from channel")
		}
	}
	if derefStr(existing.ParentTaskID) != derefStr(updated.ParentTaskID) {
		if updated.ParentTaskID != nil && *updated.ParentTaskID != "" {
			recordEvent("linked parent task")
		} else {
			recordEvent("unlinked parent task")
		}
	}
	if derefStr(existing.BlockedByTaskID) != derefStr(updated.BlockedByTaskID) {
		if updated.BlockedByTaskID != nil && *updated.BlockedByTaskID != "" {
			recordEvent("marked blocked by another task")
		} else {
			recordEvent("cleared blocker")
		}
	}
	if derefStr(existing.ChatID) != derefStr(updated.ChatID) {
		if updated.ChatID != nil && *updated.ChatID != "" {
			recordEvent("linked execution thread")
		} else {
			recordEvent("unlinked execution thread")
		}
	}
	if s.taskAutoDispatch != nil {
		statusChanged := existing.Status != updated.Status
		newlyAssignedProfID := ""
		if (derefStr(existing.AssigneeType) != derefStr(updated.AssigneeType) || derefStr(existing.AssigneeID) != derefStr(updated.AssigneeID)) &&
			updated.AssigneeType != nil && *updated.AssigneeType == "profile" && updated.AssigneeID != nil {
			newlyAssignedProfID = *updated.AssigneeID
		}
		if statusChanged || newlyAssignedProfID != "" {
			ev := TaskAutoDispatchEvent{
				OrgID:                  orgID,
				CallerUserID:           userID,
				CallerIsAdmin:          isAdmin,
				ActorProfileID:         strings.TrimSpace(patch.ActorProfileID),
				Task:                   updated,
				StatusChanged:          statusChanged,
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
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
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
}

// DeleteTask soft-deletes a task on channelID's Task Board and notifies guild_channel_tasks.
func (s *Store) DeleteTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string) error {
	if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, channelID); err != nil {
		return err
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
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
	}

	claimedByType := strings.TrimSpace(in.ClaimedByType)
	if claimedByType == "" {
		claimedByType = "member"
	}
	claimedByID := strings.TrimSpace(in.ClaimedByID)
	if claimedByType == "member" && claimedByID == "" {
		claimedByID = userID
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
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM chats WHERE id = $1 AND org_id = $2)`,
				*chatID, orgID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("unknown chat_id")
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
		if err := notifyTasksChanged(ctx, tx, orgID, t.ChannelID, t.ProjectID, t.ID); err != nil {
			return err
		}
		claimed = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	if claimed.ClaimedByType != nil && *claimed.ClaimedByType == "profile" {
		s.RecordTaskEvent(ctx, orgID, claimed.ID, nil, claimed.ClaimedByID, claimed.ClaimedByLabel, "claimed this task")
	} else {
		actorUID := claimed.ClaimedByID
		if actorUID == nil {
			actorUID = &userID
		}
		s.RecordTaskEvent(ctx, orgID, claimed.ID, actorUID, nil, claimed.ClaimedByLabel, "claimed this task")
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
