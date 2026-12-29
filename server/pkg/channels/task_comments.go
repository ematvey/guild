package channels

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const maxTaskCommentRunes = 16000

// TaskComment represents a human/agent comment or system activity event on a Task.
type TaskComment struct {
	ID              string    `json:"id"`
	TaskID          string    `json:"task_id"`
	Kind            string    `json:"kind"`
	AuthorUserID    *string   `json:"author_user_id"`
	AuthorProfileID *string   `json:"author_profile_id"`
	AuthorLabel     string    `json:"author_label"`
	AuthorAvatarURL *string   `json:"author_avatar_url"`
	Body            string    `json:"body"`
	CreatedAt       time.Time `json:"created_at"`
}

const taskCommentColumns = `
	id::text,
	task_id::text,
	kind,
	author_user_id::text,
	author_profile_id::text,
	author_label,
	author_avatar_url,
	body,
	created_at
`

func scanTaskComment(row pgx.Row) (TaskComment, error) {
	var c TaskComment
	err := row.Scan(
		&c.ID,
		&c.TaskID,
		&c.Kind,
		&c.AuthorUserID,
		&c.AuthorProfileID,
		&c.AuthorLabel,
		&c.AuthorAvatarURL,
		&c.Body,
		&c.CreatedAt,
	)
	return c, err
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

// ListTaskComments returns all comments and activity events for taskID ordered chronologically.
func (s *Store) ListTaskComments(ctx context.Context, orgID, userID string, isAdmin bool, taskID string) ([]TaskComment, error) {
	if _, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx,
		`SELECT `+taskCommentColumns+`
		 FROM channel_task_comments
		 WHERE org_id = $1 AND task_id = $2
		 ORDER BY created_at ASC, id ASC`,
		orgID, taskID,
	)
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

		commentID := crypto.UUIDv7()
		c, err := scanTaskComment(tx.QueryRow(ctx,
			`INSERT INTO channel_task_comments (
				id, org_id, task_id, kind, author_user_id, author_label, author_avatar_url, body
			) VALUES ($1, $2, $3, 'comment', $4, $5, $6, $7)
			RETURNING `+taskCommentColumns,
			commentID, orgID, taskID, userID, authorLabel, authorAvatar, trimmed,
		))
		if err != nil {
			return err
		}
		if err := notifyTasksChanged(ctx, tx, orgID, task.ChannelID, task.ProjectID, task.ID); err != nil {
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

		commentID := crypto.UUIDv7()
		c, err := scanTaskComment(tx.QueryRow(ctx,
			`INSERT INTO channel_task_comments (
				id, org_id, task_id, kind, author_profile_id, author_label, body
			) VALUES ($1, $2, $3, 'comment', $4, $5, $6)
			RETURNING `+taskCommentColumns,
			commentID, orgID, taskID, profIDPtr, label, trimmed,
		))
		if err != nil {
			return err
		}
		if err := notifyTasksChanged(ctx, tx, orgID, channelID, projectID, taskID); err != nil {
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

// RecordTaskEvent inserts a system activity event (kind = 'event') for taskID.
// Errors are logged and swallowed so task mutations never fail due to activity logging.
func (s *Store) RecordTaskEvent(ctx context.Context, orgID, taskID string, actorUserID *string, actorProfileID *string, actorLabel, body string) {
	if s == nil || s.pool == nil {
		return
	}
	trimmedBody := strings.TrimSpace(body)
	if trimmedBody == "" {
		return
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
		if err := s.pool.QueryRow(ctx,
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
		_ = s.pool.QueryRow(ctx,
			`SELECT COALESCE(NULLIF(label, ''), slug, '') FROM profiles WHERE id = $1 AND org_id = $2`,
			*profileIDPtr, orgID,
		).Scan(&label)
	}

	eventID := crypto.UUIDv7()
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO channel_task_comments (
			id, org_id, task_id, kind, author_user_id, author_profile_id, author_label, author_avatar_url, body
		) VALUES ($1, $2, $3, 'event', $4, $5, $6, $7, $8)`,
		eventID, orgID, taskID, userIDPtr, profileIDPtr, label, avatarURL, trimmedBody,
	); err != nil {
		slog.Warn("record task event failed", "org_id", orgID, "task_id", taskID, "err", err)
	}
}
