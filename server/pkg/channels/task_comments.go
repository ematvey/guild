package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	maxTaskCommentRunes = 16000

	// TaskAuditEventTypeCreated is the metadata.event_type for task creation events.
	TaskAuditEventTypeCreated = "task_created"
	// TaskAuditEventTypeUpdated is the metadata.event_type for task title/description edit events.
	TaskAuditEventTypeUpdated = "task_updated"
)

// TaskComment represents a human/agent comment, threaded reply, or system activity event on a Task card.
type TaskComment struct {
	ID              string         `json:"id"`
	TaskID          string         `json:"task_id"`
	Kind            string         `json:"kind"`
	AuthorUserID    *string        `json:"author_user_id"`
	AuthorProfileID *string        `json:"author_profile_id"`
	AuthorLabel     string         `json:"author_label"`
	AuthorAvatarURL *string        `json:"author_avatar_url"`
	ParentCommentID *string        `json:"parent_comment_id,omitempty"`
	SenderHandle    string         `json:"sender_handle,omitempty"`
	Body            string         `json:"body"`
	Metadata        map[string]any `json:"metadata,omitempty"`
	CreatedAt       time.Time      `json:"created_at"`
}

const taskCommentColumns = `
	id::text,
	task_id::text,
	kind,
	author_user_id::text,
	author_profile_id::text,
	author_label,
	author_avatar_url,
	parent_comment_id::text,
	sender_handle,
	body,
	metadata,
	created_at
`

func scanTaskComment(row pgx.Row) (TaskComment, error) {
	var c TaskComment
	var rawMeta []byte
	err := row.Scan(
		&c.ID,
		&c.TaskID,
		&c.Kind,
		&c.AuthorUserID,
		&c.AuthorProfileID,
		&c.AuthorLabel,
		&c.AuthorAvatarURL,
		&c.ParentCommentID,
		&c.SenderHandle,
		&c.Body,
		&rawMeta,
		&c.CreatedAt,
	)
	if err != nil {
		return c, err
	}
	if len(rawMeta) > 0 {
		var meta map[string]any
		if jsonErr := json.Unmarshal(rawMeta, &meta); jsonErr == nil && len(meta) > 0 {
			c.Metadata = meta
		}
	}
	return c, nil
}

func taskStatusDisplayLabel(status string) string {
	switch status {
	case "queued":
		return "Queued"
	case "in_progress":
		return "In Progress"
	case "blocked":
		return "Blocked"
	case "needs_review":
		return "Needs Review"
	case "done":
		return "Done"
	default:
		return status
	}
}

const taskCommentSelectColumns = `
	ctc.id::text,
	ctc.task_id::text,
	ctc.kind,
	ctc.author_user_id::text,
	ctc.author_profile_id::text,
	CASE
		WHEN ctc.author_profile_id IS NOT NULL
		     AND NULLIF(BTRIM(COALESCE(ch.title, '')), '') IS NOT NULL
		THEN BTRIM(ch.title)
		ELSE ctc.author_label
	END AS author_label,
	ctc.author_avatar_url,
	ctc.parent_comment_id::text,
	ctc.sender_handle,
	ctc.body,
	ctc.metadata,
	ctc.created_at
`

const taskCommentJoinChats = `
	FROM channel_task_comments ctc
	LEFT JOIN channel_tasks ct ON ct.id = ctc.task_id
	LEFT JOIN chats ch ON ch.id = COALESCE(
		CASE
			WHEN (ctc.metadata->>'chat_id') ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
			THEN (ctc.metadata->>'chat_id')::uuid
		END,
		CASE
			WHEN ctc.author_profile_id IS NOT NULL
			     AND ct.assignee_type = 'profile'
			     AND ct.assignee_id = ctc.author_profile_id
			THEN ct.chat_id
		END,
		CASE
			WHEN ctc.author_profile_id IS NOT NULL AND ct.swarm_instance_id IS NOT NULL
			THEN (
				SELECT sp.chat_id
				FROM swarm_peers sp
				WHERE sp.instance_id = ct.swarm_instance_id
				  AND sp.profile_id = ctc.author_profile_id
				  AND sp.chat_id IS NOT NULL
				ORDER BY sp.created_at DESC
				LIMIT 1
			)
		END
	)
`

// ListTaskComments returns public comments and activity events for taskID ordered chronologically.
func (s *Store) ListTaskComments(ctx context.Context, orgID, userID string, isAdmin bool, taskID string) ([]TaskComment, error) {
	return s.ListTaskCommentsFiltered(ctx, orgID, userID, isAdmin, taskID, false)
}

// ListTaskCommentsFiltered returns card comments and activity events for taskID.
func (s *Store) ListTaskCommentsFiltered(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, _ bool) ([]TaskComment, error) {
	if _, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+taskCommentSelectColumns+taskCommentJoinChats+`
		WHERE ctc.org_id = $1 AND ctc.task_id = $2
		ORDER BY ctc.created_at ASC, ctc.id ASC`, orgID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]TaskComment, 0)
	for rows.Next() {
		c, err := scanTaskComment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PostTaskComment adds a human comment to taskID after verifying write permission and notifies subscribers.
func (s *Store) PostTaskComment(ctx context.Context, orgID, userID string, isAdmin bool, taskID, body string) (TaskComment, error) {
	return s.PostTaskCommentThreaded(ctx, orgID, userID, isAdmin, taskID, body, "")
}

// PostTaskCommentThreaded adds a human comment (optionally replying to parentCommentID) on taskID.
func (s *Store) PostTaskCommentThreaded(ctx context.Context, orgID, userID string, isAdmin bool, taskID, body, parentCommentID string) (TaskComment, error) {
	task, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID)
	if err != nil {
		return TaskComment{}, err
	}
	if err := s.CheckTaskWritePermission(ctx, orgID, userID, isAdmin, task); err != nil {
		return TaskComment{}, err
	}

	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return TaskComment{}, errBadRequest("comment body is required")
	}
	if utf8.RuneCountInString(trimmed) > maxTaskCommentRunes {
		return TaskComment{}, errBadRequest("comment body is too long")
	}
	var parentPtr *string
	if pid := strings.TrimSpace(parentCommentID); pid != "" {
		if !crypto.IsUUID(pid) {
			return TaskComment{}, errBadRequest("invalid parent_comment_id")
		}
		parentPtr = &pid
	}

	var created TaskComment
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var authorLabel string
		var authorAvatar *string
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(NULLIF(display_name, ''), email, ''), avatar_url
			 FROM users
			 WHERE id = $1 AND org_id = $2`,
			userID, orgID,
		).Scan(&authorLabel, &authorAvatar); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		if parentPtr != nil {
			var parentExists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (
					SELECT 1 FROM channel_task_comments
					WHERE id = $1::uuid AND org_id = $2::uuid AND task_id = $3::uuid
				)`,
				*parentPtr, orgID, task.ID,
			).Scan(&parentExists); err != nil {
				return err
			}
			if !parentExists {
				return errBadRequest("parent_comment_id does not belong to this task")
			}
		}

		resolved, resolveErr := resolveTaskPeople(ctx, tx, orgID, taskID, trimmed)
		if resolveErr != nil {
			return resolveErr
		}
		trimmed = resolved

		commentID := crypto.UUIDv7()
		c, err := scanTaskComment(tx.QueryRow(ctx,
			`INSERT INTO channel_task_comments (
				id, org_id, task_id, kind, author_user_id, author_label, author_avatar_url, parent_comment_id, body, metadata
			) VALUES ($1, $2, $3, 'comment', $4, $5, $6, $7, $8, '{}'::jsonb)
			RETURNING `+taskCommentColumns,
			commentID, orgID, taskID, userID, authorLabel, authorAvatar, parentPtr, trimmed,
		))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET updated_at = now() WHERE id = $1 AND org_id = $2`, task.ID, orgID); err != nil {
			return err
		}
		if err := notifyTasksChanged(ctx, tx, orgID, task.ChannelID, task.ProjectID, task.ID); err != nil {
			return err
		}
		if err := recordTaskMentions(ctx, tx, orgID, c); err != nil {
			return err
		}
		created = c
		return nil
	})
	if err != nil {
		return TaskComment{}, err
	}
	return created, nil
}

// PostAgentTaskComment adds a comment authored by an org Work Profile to taskID and notifies subscribers.
func (s *Store) PostAgentTaskComment(ctx context.Context, orgID, taskID, profileID, profileLabel, body string) (TaskComment, error) {
	return s.PostAgentTaskCommentWithMetadata(ctx, orgID, taskID, profileID, profileLabel, body, nil)
}

// PostAgentTaskCommentWithMetadata adds a comment authored by an org Work Profile
// to taskID with optional structured metadata and notifies subscribers.
func (s *Store) PostAgentTaskCommentWithMetadata(
	ctx context.Context,
	orgID, taskID, profileID, profileLabel, body string,
	metadata map[string]any,
) (TaskComment, error) {
	return s.PostAgentTaskCommentWithSenderAndMetadata(ctx, orgID, taskID, profileID, profileLabel, "", "", body, metadata)
}

// PostAgentTaskCommentWithSenderAndMetadata adds a comment authored by an org Work
// Profile to taskID, optionally attributing sender_handle when posted from a swarm
// participant thread, with optional structured metadata.
func (s *Store) PostAgentTaskCommentWithSenderAndMetadata(
	ctx context.Context,
	orgID, taskID, profileID, profileLabel, _ string,
	senderHandle, body string,
	metadata map[string]any,
) (TaskComment, error) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return TaskComment{}, errBadRequest("comment body is required")
	}
	if utf8.RuneCountInString(trimmed) > maxTaskCommentRunes {
		return TaskComment{}, errBadRequest("comment body is too long")
	}

	var profIDPtr *string
	if pid := strings.TrimSpace(profileID); pid != "" && crypto.IsUUID(pid) {
		profIDPtr = &pid
	}
	label := strings.TrimSpace(profileLabel)
	rawMeta := []byte("{}")
	if len(metadata) > 0 {
		if cid, ok := metadata["chat_id"].(string); ok && crypto.IsUUID(strings.TrimSpace(cid)) {
			if inst := s.GetChatTitle(ctx, cid); inst != "" {
				label = inst
			}
		}
		if b, err := json.Marshal(metadata); err == nil {
			rawMeta = b
		}
	}

	var created TaskComment
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channelID, projectID *string
		err := tx.QueryRow(ctx,
			`SELECT channel_id::text, project_id::text
			 FROM channel_tasks
			 WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL`,
			taskID, orgID,
		).Scan(&channelID, &projectID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such task")
		}
		if err != nil {
			return err
		}

		if label == "" && profIDPtr != nil {
			_ = tx.QueryRow(ctx,
				`SELECT COALESCE(NULLIF(label, ''), slug, '') FROM profiles WHERE id = $1 AND org_id = $2`,
				*profIDPtr, orgID,
			).Scan(&label)
		}

		resolved, resolveErr := resolveTaskPeople(ctx, tx, orgID, taskID, trimmed)
		if resolveErr != nil {
			return resolveErr
		}
		trimmed = resolved
		commentID := crypto.UUIDv7()
		c, err := scanTaskComment(tx.QueryRow(ctx,
			`INSERT INTO channel_task_comments (
				id, org_id, task_id, kind, author_profile_id, author_label,
				sender_handle, body, metadata
			) VALUES ($1, $2, $3, 'comment', $4, $5, $6, $7, $8::jsonb)
			RETURNING `+taskCommentColumns,
			commentID, orgID, taskID, profIDPtr, label,
			strings.TrimSpace(senderHandle), trimmed, rawMeta,
		))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET updated_at = now() WHERE id = $1 AND org_id = $2`, taskID, orgID); err != nil {
			return err
		}
		if err := notifyTasksChanged(ctx, tx, orgID, channelID, projectID, taskID); err != nil {
			return err
		}
		if err := recordTaskMentions(ctx, tx, orgID, c); err != nil {
			return err
		}
		created = c
		return nil
	})
	if err != nil {
		return TaskComment{}, err
	}
	return created, nil
}

// LatestChatMessageSeq returns the latest rendered message seq (user_message or
// assistant_message) in chatID from thread_events, or 0 if unavailable.
func (s *Store) LatestChatMessageSeq(ctx context.Context, chatID string) int64 {
	if s == nil || s.pool == nil {
		return 0
	}
	cid := strings.TrimSpace(chatID)
	if !crypto.IsUUID(cid) {
		return 0
	}
	var seq *int64
	if err := s.pool.QueryRow(ctx,
		`SELECT MAX(seq)
		 FROM thread_events
		 WHERE chat_id = $1
		   AND type IN ('user_message', 'assistant_message')`,
		cid,
	).Scan(&seq); err != nil || seq == nil || *seq <= 0 {
		return 0
	}
	return *seq
}

// LookupTaskOriginChat returns the most recent orchestrator origin_chat_id and
// optional origin_message_seq recorded on taskID in channel_task_comments.
func (s *Store) LookupTaskOriginChat(ctx context.Context, orgID, taskID string) (string, int64) {
	if s == nil || s.pool == nil || !crypto.IsUUID(taskID) {
		return "", 0
	}
	var originChatID string
	var originSeq int64
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(metadata->>'origin_chat_id', ''),
		        CASE
		            WHEN (metadata->>'origin_message_seq') ~ '^[0-9]+$'
		            THEN (metadata->>'origin_message_seq')::bigint
		            ELSE 0
		        END
		 FROM channel_task_comments
		 WHERE org_id = $1
		   AND task_id = $2
		   AND COALESCE(metadata->>'origin_chat_id', '') ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
		 ORDER BY created_at DESC, id DESC
		 LIMIT 1`,
		orgID, taskID,
	).Scan(&originChatID, &originSeq)
	if err != nil {
		return "", 0
	}
	return strings.TrimSpace(originChatID), originSeq
}

// EnrichRecentTaskEventsMetadata merges metadata into event rows recorded
// within the last few seconds for taskID, preserving any existing keys.
func (s *Store) EnrichRecentTaskEventsMetadata(
	ctx context.Context,
	orgID, taskID, actorProfileID string,
	metadata map[string]any,
) {
	if s == nil || s.pool == nil || !crypto.IsUUID(taskID) || len(metadata) == 0 {
		return
	}
	raw, err := json.Marshal(metadata)
	if err != nil {
		return
	}
	pid := strings.TrimSpace(actorProfileID)
	if pid != "" && crypto.IsUUID(pid) {
		_, err = s.pool.Exec(ctx,
			`UPDATE channel_task_comments
			 SET metadata = $3::jsonb || COALESCE(metadata, '{}'::jsonb)
			 WHERE org_id = $1
			   AND task_id = $2
			   AND kind = 'event'
			   AND author_profile_id = $4::uuid
			   AND created_at >= now() - interval '10 seconds'`,
			orgID, taskID, raw, pid,
		)
	} else {
		_, err = s.pool.Exec(ctx,
			`UPDATE channel_task_comments
			 SET metadata = $3::jsonb || COALESCE(metadata, '{}'::jsonb)
			 WHERE org_id = $1
			   AND task_id = $2
			   AND kind = 'event'
			   AND author_profile_id IS NULL
			   AND created_at >= now() - interval '10 seconds'`,
			orgID, taskID, raw,
		)
	}
	if err != nil {
		slog.Warn("enrich recent task events metadata failed", "org_id", orgID, "task_id", taskID, "err", err)
	}
}

// HasAgentCommentSince returns true when profileID has already posted a
// non-event comment on taskID at or after since.
func (s *Store) HasAgentCommentSince(ctx context.Context, orgID, taskID, profileID, _ string, since time.Time) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(taskID) {
		return false
	}
	pid := strings.TrimSpace(profileID)
	if !crypto.IsUUID(pid) {
		return false
	}
	var exists bool
	_ = s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM channel_task_comments
			WHERE org_id = $1::uuid
			  AND task_id = $2::uuid
			  AND author_profile_id = $3::uuid
			  AND kind = 'comment'
			  AND created_at >= $4
		)`,
		orgID, taskID, pid, since,
	).Scan(&exists)
	return exists
}

// FormatTaskCreatedEventBody builds the human- and agent-readable body for a task_created audit event.
func FormatTaskCreatedEventBody(title, description string) string {
	t := strings.TrimSpace(title)
	d := strings.TrimSpace(description)
	if d == "" {
		return fmt.Sprintf("created task %q", t)
	}
	return fmt.Sprintf("created task %q\n\n%s", t, d)
}

// BuildTaskCreatedEventMetadata constructs the structured metadata for a task_created audit event.
func BuildTaskCreatedEventMetadata(title, description, authorKind, authorID, authorLabel string) map[string]any {
	meta := map[string]any{
		"event_type":  TaskAuditEventTypeCreated,
		"title":       title,
		"description": description,
	}
	if authorKind != "" {
		meta["author_kind"] = authorKind
	}
	if authorID != "" {
		meta["author_id"] = authorID
	}
	if authorLabel != "" {
		meta["author_label"] = authorLabel
	}
	return meta
}

// FormatTaskUpdatedEventBody builds the human- and agent-readable body for a task_updated audit event.
func FormatTaskUpdatedEventBody(changedFields []string, title, description string) string {
	hasTitle := false
	hasDesc := false
	for _, f := range changedFields {
		switch f {
		case "title":
			hasTitle = true
		case "description":
			hasDesc = true
		}
	}
	t := strings.TrimSpace(title)
	d := strings.TrimSpace(description)
	switch {
	case hasTitle && hasDesc:
		if d == "" {
			return fmt.Sprintf("updated title and cleared description\n\nTitle: %s", t)
		}
		return fmt.Sprintf("updated title and description\n\nTitle: %s\n\n%s", t, d)
	case hasTitle:
		return fmt.Sprintf("updated title to %q", t)
	case hasDesc:
		if d == "" {
			return "cleared description"
		}
		return fmt.Sprintf("updated description\n\n%s", d)
	default:
		return "updated task"
	}
}

// BuildTaskUpdatedEventMetadata constructs the structured metadata for a task_updated audit event.
func BuildTaskUpdatedEventMetadata(
	changedFields []string,
	title, description, previousTitle, previousDescription string,
	authorKind, authorID, authorLabel string,
) map[string]any {
	fields := make([]string, len(changedFields))
	copy(fields, changedFields)
	meta := map[string]any{
		"event_type":           TaskAuditEventTypeUpdated,
		"changed_fields":       fields,
		"title":                title,
		"description":          description,
		"previous_title":       previousTitle,
		"previous_description": previousDescription,
	}
	if authorKind != "" {
		meta["author_kind"] = authorKind
	}
	if authorID != "" {
		meta["author_id"] = authorID
	}
	if authorLabel != "" {
		meta["author_label"] = authorLabel
	}
	return meta
}

// RecordTaskEvent inserts a system activity event (kind = 'event') for taskID.
func (s *Store) RecordTaskEvent(ctx context.Context, orgID, taskID string, actorUserID *string, actorProfileID *string, actorLabel, body string) {
	s.RecordTaskEventWithMetadata(ctx, orgID, taskID, actorUserID, actorProfileID, actorLabel, body, nil)
}

func (s *Store) recordTaskEventTx(
	ctx context.Context,
	tx pgx.Tx,
	orgID, taskID string,
	actorUserID *string,
	actorProfileID *string,
	actorLabel, body string,
	metadata map[string]any,
) error {
	trimmedBody := strings.TrimSpace(body)
	if trimmedBody == "" {
		return nil
	}

	var userIDPtr *string
	if actorUserID != nil {
		if uid := strings.TrimSpace(*actorUserID); uid != "" && crypto.IsUUID(uid) {
			userIDPtr = &uid
		}
	}
	var profileIDPtr *string
	if actorProfileID != nil {
		if pid := strings.TrimSpace(*actorProfileID); pid != "" && crypto.IsUUID(pid) {
			profileIDPtr = &pid
		}
	}

	label := strings.TrimSpace(actorLabel)
	var avatarURL *string
	if userIDPtr != nil {
		var dbLabel string
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(NULLIF(display_name, ''), email, ''), avatar_url
			 FROM users
			 WHERE id = $1 AND org_id = $2`,
			*userIDPtr, orgID,
		).Scan(&dbLabel, &avatarURL); err == nil {
			if label == "" {
				label = dbLabel
			}
		}
	} else if label == "" && profileIDPtr != nil {
		_ = tx.QueryRow(ctx,
			`SELECT COALESCE(NULLIF(label, ''), slug, '') FROM profiles WHERE id = $1 AND org_id = $2`,
			*profileIDPtr, orgID,
		).Scan(&label)
	}

	rawMeta := []byte("{}")
	if len(metadata) > 0 {
		enriched := make(map[string]any, len(metadata)+3)
		for k, v := range metadata {
			enriched[k] = v
		}
		if _, ok := enriched["author_kind"]; !ok {
			if profileIDPtr != nil {
				enriched["author_kind"] = "agent"
			} else {
				enriched["author_kind"] = "user"
			}
		}
		if _, ok := enriched["author_id"]; !ok {
			if profileIDPtr != nil {
				enriched["author_id"] = *profileIDPtr
			} else if userIDPtr != nil {
				enriched["author_id"] = *userIDPtr
			}
		}
		if label != "" {
			if cur, ok := enriched["author_label"].(string); !ok || strings.TrimSpace(cur) == "" {
				enriched["author_label"] = label
			}
		}
		if b, err := json.Marshal(enriched); err == nil {
			rawMeta = b
		}
	}

	eventID := crypto.UUIDv7()
	_, err := tx.Exec(ctx,
		`INSERT INTO channel_task_comments (
			id, org_id, task_id, kind, author_user_id, author_profile_id, author_label, author_avatar_url, body, metadata
		) VALUES ($1, $2, $3, 'event', $4, $5, $6, $7, $8, $9::jsonb)`,
		eventID, orgID, taskID, userIDPtr, profileIDPtr, label, avatarURL, trimmedBody, rawMeta,
	)
	return err
}

// RecordTaskEventWithMetadata inserts a system activity event (kind = 'event')
// with optional structured metadata, bumps channel_tasks.updated_at, and notifies
// live subscribers inside the same transaction.
func (s *Store) RecordTaskEventWithMetadata(
	ctx context.Context,
	orgID, taskID string,
	actorUserID *string,
	actorProfileID *string,
	actorLabel, body string,
	metadata map[string]any,
) {
	if s == nil || s.pool == nil {
		return
	}
	if strings.TrimSpace(body) == "" {
		return
	}
	if err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if err := s.recordTaskEventTx(ctx, tx, orgID, taskID, actorUserID, actorProfileID, actorLabel, body, metadata); err != nil {
			return err
		}
		var channelID, projectID *string
		if err := tx.QueryRow(ctx,
			`UPDATE channel_tasks
			 SET updated_at = now()
			 WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL
			 RETURNING channel_id::text, project_id::text`,
			taskID, orgID,
		).Scan(&channelID, &projectID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		return notifyTasksChanged(ctx, tx, orgID, channelID, projectID, taskID)
	}); err != nil {
		slog.Warn("record task event failed", "org_id", orgID, "task_id", taskID, "err", err)
	}
}
