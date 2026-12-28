package channels

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	// NotifyChannelTasks is the Postgres/NATS notification channel for Channel Task Board changes.
	NotifyChannelTasks = "guild_channel_tasks"

	maxTaskTitleRunes       = 200
	maxTaskDescriptionRunes = 16000
	taskPositionStep        = 1000.0
)

// ChannelTask is the wire representation of a task on a Channel Task Board.
type ChannelTask struct {
	ID              string    `json:"id"`
	ChannelID       string    `json:"channel_id"`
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

// CreateTaskInput holds the fields for creating a Channel task.
type CreateTaskInput struct {
	Title           string  `json:"title"`
	Description     string  `json:"description"`
	Status          string  `json:"status"`
	AssigneeType    *string `json:"assignee_type"`
	AssigneeID      *string `json:"assignee_id"`
	ParentTaskID    *string `json:"parent_task_id"`
	BlockedByTaskID *string `json:"blocked_by_task_id"`
	SourceMessageID *string `json:"source_message_id"`
	ChatID          *string `json:"chat_id"`
	Position        float64 `json:"position"`
}

// UpdateTaskPatch holds optional fields for updating a Channel task.
type UpdateTaskPatch struct {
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

const channelTaskColumns = `
	id::text,
	channel_id::text,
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
	switch status {
	case "queued", "in_progress", "blocked", "needs_review", "done":
		return true
	default:
		return false
	}
}

func isValidTaskActorType(actorType string) bool {
	return actorType == "member" || actorType == "profile"
}

func notifyChannelTasksTx(ctx context.Context, tx pgx.Tx, orgID, channelID, taskID string) error {
	raw, _ := json.Marshal(map[string]any{
		"org_id":     orgID,
		"channel_id": channelID,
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
			`SELECT id::text, slug, label FROM profiles WHERE org_id = $1 AND id = $2`,
			orgID, profileID,
		).Scan(&p.ID, &p.Slug, &p.Label)
	case profileSlug != "":
		err = s.pool.QueryRow(ctx,
			`SELECT id::text, slug, label FROM profiles WHERE org_id = $1 AND slug = $2`,
			orgID, profileSlug,
		).Scan(&p.ID, &p.Slug, &p.Label)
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

// ListTasks returns all non-deleted tasks for channelID ordered by status, position ASC, created_at ASC.
func (s *Store) ListTasks(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) ([]ChannelTask, error) {
	ok, err := s.CanAccess(ctx, orgID, userID, isAdmin, channelID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNotFound("no such channel")
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+channelTaskColumns+`
		 FROM channel_tasks
		 WHERE org_id = $1 AND channel_id = $2 AND deleted_at IS NULL
		 ORDER BY status ASC, position ASC, created_at ASC`,
		orgID, channelID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ChannelTask, 0)
	for rows.Next() {
		t, err := scanChannelTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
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

// CreateTask creates a new task on channelID's Task Board and notifies guild_channel_tasks.
func (s *Store) CreateTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID string, in CreateTaskInput) (*ChannelTask, error) {
	if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, channelID); err != nil {
		return nil, err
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
	chatID, err := cleanOptionalUUID(in.ChatID, "chat_id")
	if err != nil {
		return nil, err
	}

	var created ChannelTask
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if parentTaskID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND channel_id = $3 AND deleted_at IS NULL)`,
				*parentTaskID, orgID, channelID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("parent_task_id does not belong to this channel")
			}
		}
		if blockedByTaskID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND channel_id = $3 AND deleted_at IS NULL)`,
				*blockedByTaskID, orgID, channelID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("blocked_by_task_id does not belong to this channel")
			}
		}
		if sourceMessageID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_messages WHERE id = $1 AND channel_id = $2)`,
				*sourceMessageID, channelID,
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
			if err := tx.QueryRow(ctx,
				`SELECT COALESCE(MAX(position), 0) + $3 FROM channel_tasks WHERE org_id = $1 AND channel_id = $2 AND deleted_at IS NULL`,
				orgID, channelID, taskPositionStep,
			).Scan(&position); err != nil {
				return err
			}
		}

		taskID := crypto.UUIDv7()
		t, err := scanChannelTask(tx.QueryRow(ctx,
			`INSERT INTO channel_tasks (
				id, org_id, channel_id, title, description, status,
				assignee_type, assignee_id, assignee_label,
				parent_task_id, blocked_by_task_id, source_message_id, chat_id,
				position, created_by_user_id, created_by_label
			) VALUES (
				$1, $2, $3, $4, $5, $6,
				$7, $8, $9,
				$10, $11, $12, $13,
				$14, $15, $16
			)
			RETURNING `+channelTaskColumns,
			taskID, orgID, channelID, title, desc, status,
			assigneeType, assigneeID, assigneeLabel,
			parentTaskID, blockedByTaskID, sourceMessageID, chatID,
			position, userID, createdByLabel,
		))
		if err != nil {
			return err
		}
		if err := notifyChannelTasksTx(ctx, tx, orgID, channelID, t.ID); err != nil {
			return err
		}
		created = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &created, nil
}

// UpdateTask updates mutable fields on a Channel task with optional optimistic CAS on claim_version.
func (s *Store) UpdateTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string, patch UpdateTaskPatch) (*ChannelTask, error) {
	if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, channelID); err != nil {
		return nil, err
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
		var err error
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
		var err error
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
		var err error
		newChatID, err = cleanOptionalUUID(patch.ChatID, "chat_id")
		if err != nil {
			return nil, err
		}
	}

	clearClaim := patch.Status != nil && *patch.Status == "queued"

	var updated ChannelTask
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		newAssigneeLabel := ""
		if updateAssignee && newAssigneeType != nil && newAssigneeID != nil {
			var err error
			newAssigneeLabel, err = resolveTaskActorLabel(ctx, tx, orgID, *newAssigneeType, *newAssigneeID)
			if err != nil {
				return err
			}
		}
		if updateParent && newParentTaskID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND channel_id = $3 AND deleted_at IS NULL)`,
				*newParentTaskID, orgID, channelID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("parent_task_id does not belong to this channel")
			}
		}
		if updateBlockedBy && newBlockedByTaskID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND channel_id = $3 AND deleted_at IS NULL)`,
				*newBlockedByTaskID, orgID, channelID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("blocked_by_task_id does not belong to this channel")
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
			 SET title = COALESCE($4, title),
			     description = COALESCE($5, description),
			     status = COALESCE($6, status),
			     assignee_type = CASE WHEN $7::boolean THEN $8 ELSE assignee_type END,
			     assignee_id = CASE WHEN $7::boolean THEN $9::uuid ELSE assignee_id END,
			     assignee_label = CASE WHEN $7::boolean THEN $10 ELSE assignee_label END,
			     parent_task_id = CASE WHEN $11::boolean THEN $12::uuid ELSE parent_task_id END,
			     blocked_by_task_id = CASE WHEN $13::boolean THEN $14::uuid ELSE blocked_by_task_id END,
			     chat_id = CASE WHEN $15::boolean THEN $16::uuid ELSE chat_id END,
			     position = COALESCE($17, position),
			     claimed_by_type = CASE WHEN $18::boolean THEN NULL ELSE claimed_by_type END,
			     claimed_by_id = CASE WHEN $18::boolean THEN NULL ELSE claimed_by_id END,
			     claimed_by_label = CASE WHEN $18::boolean THEN '' ELSE claimed_by_label END,
			     claim_version = claim_version + 1,
			     updated_at = now()
			 WHERE id = $1
			   AND org_id = $2
			   AND channel_id = $3
			   AND deleted_at IS NULL
			   AND ($19::bigint IS NULL OR claim_version = $19)
			 RETURNING `+channelTaskColumns,
			taskID, orgID, channelID,
			patch.Title, patch.Description, patch.Status,
			updateAssignee, newAssigneeType, newAssigneeID, newAssigneeLabel,
			updateParent, newParentTaskID,
			updateBlockedBy, newBlockedByTaskID,
			updateChat, newChatID,
			patch.Position,
			clearClaim,
			patch.ExpectedClaimVersion,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if checkErr := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND channel_id = $3 AND deleted_at IS NULL)`,
				taskID, orgID, channelID,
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
		if err := notifyChannelTasksTx(ctx, tx, orgID, channelID, t.ID); err != nil {
			return err
		}
		updated = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// DeleteTask soft-deletes a task on channelID's Task Board and notifies guild_channel_tasks.
func (s *Store) DeleteTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string) error {
	if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, channelID); err != nil {
		return err
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE channel_tasks
			 SET deleted_at = now(), updated_at = now()
			 WHERE id = $1 AND org_id = $2 AND channel_id = $3 AND deleted_at IS NULL`,
			taskID, orgID, channelID,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("no such task")
		}
		return notifyChannelTasksTx(ctx, tx, orgID, channelID, taskID)
	})
}

// ClaimTask atomically transitions a queued task to in_progress using CAS on status='queued'
// (and optional claim_version). Returns 409 Conflict if the task is already claimed or not queued.
func (s *Store) ClaimTask(ctx context.Context, orgID, userID string, isAdmin bool, channelID, taskID string, in ClaimTaskInput) (*ChannelTask, error) {
	if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, channelID); err != nil {
		return nil, err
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
			     claimed_by_type = $4,
			     claimed_by_id = $5,
			     claimed_by_label = $6,
			     assignee_type = COALESCE(assignee_type, $4),
			     assignee_id = COALESCE(assignee_id, $5),
			     assignee_label = CASE WHEN assignee_id IS NULL THEN $6 ELSE assignee_label END,
			     chat_id = COALESCE($7, chat_id),
			     claim_version = claim_version + 1,
			     updated_at = now()
			 WHERE id = $1
			   AND org_id = $2
			   AND channel_id = $3
			   AND deleted_at IS NULL
			   AND status = 'queued'
			   AND ($8::bigint IS NULL OR claim_version = $8)
			 RETURNING `+channelTaskColumns,
			taskID, orgID, channelID,
			claimedByType, claimedByID, claimedByLabel,
			chatID,
			in.ExpectedClaimVersion,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if checkErr := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM channel_tasks WHERE id = $1 AND org_id = $2 AND channel_id = $3 AND deleted_at IS NULL)`,
				taskID, orgID, channelID,
			).Scan(&exists); checkErr != nil {
				return checkErr
			}
			if !exists {
				return errNotFound("no such task")
			}
			return errConflict("task_already_claimed", "task is already claimed or not queued")
		}
		if err != nil {
			return err
		}
		if err := notifyChannelTasksTx(ctx, tx, orgID, channelID, t.ID); err != nil {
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
