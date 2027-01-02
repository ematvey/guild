package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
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

// TaskComment represents a human/agent comment, threaded reply, peer DM, or system activity event on a Task.
type TaskComment struct {
	SwarmMessage      bool           `json:"swarm_message,omitempty"`
	ID                string         `json:"id"`
	TaskID            string         `json:"task_id"`
	Kind              string         `json:"kind"`
	AuthorUserID      *string        `json:"author_user_id"`
	AuthorProfileID   *string        `json:"author_profile_id"`
	AuthorLabel       string         `json:"author_label"`
	AuthorAvatarURL   *string        `json:"author_avatar_url"`
	ParentCommentID   *string        `json:"parent_comment_id,omitempty"`
	SenderMemberID    *string        `json:"sender_member_id,omitempty"`
	RecipientMemberID *string        `json:"recipient_member_id,omitempty"`
	SenderHandle      string         `json:"sender_handle,omitempty"`
	HumanReply        bool           `json:"human_reply,omitempty"`
	AddressedHandles  []string       `json:"addressed_handles,omitempty"`
	RecipientHandle   string         `json:"recipient_handle,omitempty"`
	Body              string         `json:"body"`
	Metadata          map[string]any `json:"metadata,omitempty"`
	CreatedAt         time.Time      `json:"created_at"`
}

const taskCommentColumns = `
	id::text,
	task_id::text,
	kind, swarm_message,
	author_user_id::text,
	author_profile_id::text,
	author_label,
	author_avatar_url,
	parent_comment_id::text,
	sender_member_id::text,
	recipient_member_id::text,
	sender_handle,
	recipient_handle,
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
		&c.Kind, &c.SwarmMessage,
		&c.AuthorUserID,
		&c.AuthorProfileID,
		&c.AuthorLabel,
		&c.AuthorAvatarURL,
		&c.ParentCommentID,
		&c.SenderMemberID,
		&c.RecipientMemberID,
		&c.SenderHandle,
		&c.RecipientHandle,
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
			if recipients, ok := meta["swarm_targets"].(map[string]any); ok {
				c.HumanReply = len(recipients) == 0
				for _, value := range recipients {
					if handle, ok := value.(string); ok {
						c.AddressedHandles = append(c.AddressedHandles, handle)
					}
				}
				sort.Strings(c.AddressedHandles)
			}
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
	ctc.kind, ctc.swarm_message,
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
	ctc.sender_member_id::text,
	ctc.recipient_member_id::text,
	ctc.sender_handle,
	ctc.recipient_handle,
	ctc.body,
	ctc.metadata,
	ctc.created_at
`

const taskCommentJoinChats = `
	FROM channel_task_comments ctc
	LEFT JOIN channel_tasks ct ON ct.id = ctc.task_id
	LEFT JOIN agent_swarms sw ON ct.assignee_type = 'swarm' AND sw.id = ct.assignee_id
	LEFT JOIN task_swarm_members tsm ON tsm.id = ctc.sender_member_id
	LEFT JOIN chats ch ON ch.id = COALESCE(
		CASE
			WHEN (ctc.metadata->>'chat_id') ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
			THEN (ctc.metadata->>'chat_id')::uuid
		END,
		tsm.chat_id,
		CASE
			WHEN ctc.author_profile_id IS NOT NULL
			     AND ct.assignee_type = 'profile'
			     AND ct.assignee_id = ctc.author_profile_id
			THEN ct.chat_id
		END,
		CASE
			WHEN ctc.author_profile_id IS NOT NULL
			THEN (
				SELECT m.chat_id
				FROM task_swarm_members m
				WHERE m.task_id = ctc.task_id
				  AND m.profile_id = ctc.author_profile_id
				  AND m.chat_id IS NOT NULL
				ORDER BY m.created_at DESC
				LIMIT 1
			)
		END
	)
`

// ListTaskComments returns public comments and activity events for taskID ordered chronologically.
func (s *Store) ListTaskComments(ctx context.Context, orgID, userID string, isAdmin bool, taskID string) ([]TaskComment, error) {
	return s.ListTaskCommentsFiltered(ctx, orgID, userID, isAdmin, taskID, false)
}

// ListTaskCommentsFiltered keeps the legacy includeDMs argument for callers.
// Only card comments and events belong in either timeline projection.
func (s *Store) ListTaskCommentsFiltered(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, _ bool) ([]TaskComment, error) {
	if _, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID); err != nil {
		return nil, err
	}
	return s.listPublicTaskPosts(ctx, orgID, taskID, false)
}

func (s *Store) listPublicTaskPosts(ctx context.Context, orgID, taskID string, swarm bool) ([]TaskComment, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+taskCommentSelectColumns+taskCommentJoinChats+`
 WHERE ctc.org_id = $1 AND ctc.task_id = $2 AND ctc.swarm_message = $3
 AND ctc.recipient_member_id IS NULL AND COALESCE(ctc.recipient_handle, '') = ''
 ORDER BY ctc.created_at ASC, ctc.id ASC`, orgID, taskID, swarm)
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

// ListSwarmMessagesInternal returns recent messages on the card and in the swarm conversation, a specific reply thread,
// or DMs involving memberID (for agent MCP reads and dispatch context).
func (s *Store) ListSwarmMessagesInternal(ctx context.Context, orgID, taskID, parentCommentID, memberID string, includeDMs bool, limit int) ([]TaskComment, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	if !crypto.IsUUID(memberID) {
		memberID = ""
	}
	if !crypto.IsUUID(parentCommentID) {
		parentCommentID = ""
	}
	rows, err := s.pool.Query(ctx, `SELECT `+taskCommentColumns+`
 FROM (SELECT `+taskCommentSelectColumns+taskCommentJoinChats+`
 WHERE ctc.org_id=$1 AND ctc.task_id=$2
 AND ($3::text='' OR ctc.id=NULLIF($3,'')::uuid OR ctc.parent_comment_id=NULLIF($3,'')::uuid)
 AND ((ctc.recipient_member_id IS NULL AND COALESCE(ctc.recipient_handle,'')='')
 OR ($5 AND (ctc.recipient_member_id=NULLIF($4,'')::uuid OR ctc.sender_member_id=NULLIF($4,'')::uuid)))
 AND (ctc.metadata->'swarm_targets' IS NULL OR ctc.metadata->'swarm_targets' ? $4 OR ctc.sender_member_id=NULLIF($4,'')::uuid)
 ORDER BY ctc.created_at DESC, ctc.id DESC LIMIT $6) sub ORDER BY created_at ASC, id ASC`,
		orgID, taskID, parentCommentID, memberID, includeDMs, limit)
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

// ListSwarmMessagesAfterInternal returns the next contiguous batch of unread
// card and swarm messages and DMs involving memberID strictly after the given
// watermark, ordered ascending by created_at. Ties on the batch's boundary
// timestamp are included together so advancing the watermark to the last
// returned message's created_at never skips a sibling message with the same
// timestamp. The returned bool reports whether additional unread messages
// remain beyond this batch.
func (s *Store) ListSwarmMessagesAfterInternal(ctx context.Context, orgID, taskID, memberID string, after time.Time, limit int) ([]TaskComment, bool, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	hasMember := memberID != "" && crypto.IsUUID(memberID)
	var (
		rows pgx.Rows
		err  error
	)
	if hasMember {
		rows, err = s.pool.Query(ctx,
			`SELECT `+taskCommentColumns+`
			 FROM (
				SELECT `+taskCommentSelectColumns+taskCommentJoinChats+`
				WHERE ctc.org_id = $1 AND ctc.task_id = $2
				  AND ctc.created_at > $4
                  AND (ctc.metadata->'swarm_targets' IS NULL OR ctc.metadata->'swarm_targets' ? $3::uuid::text OR ctc.sender_member_id=$3)
				  AND ((ctc.recipient_member_id IS NULL AND COALESCE(ctc.recipient_handle, '') = '') OR ctc.recipient_member_id = $3 OR ctc.sender_member_id = $3)
				ORDER BY ctc.created_at ASC
				FETCH FIRST $5 ROWS WITH TIES
			 ) sub
			 ORDER BY created_at ASC, id ASC`,
			orgID, taskID, memberID, after, limit,
		)
	} else {
		rows, err = s.pool.Query(ctx,
			`SELECT `+taskCommentColumns+`
			 FROM (
				SELECT `+taskCommentSelectColumns+taskCommentJoinChats+`
				WHERE ctc.org_id = $1 AND ctc.task_id = $2
				  AND ctc.created_at > $3
                  AND ctc.metadata->'swarm_targets' IS NULL
				  AND ctc.recipient_member_id IS NULL AND COALESCE(ctc.recipient_handle, '') = ''
				ORDER BY ctc.created_at ASC
				FETCH FIRST $4 ROWS WITH TIES
			 ) sub
			 ORDER BY created_at ASC, id ASC`,
			orgID, taskID, after, limit,
		)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	out := make([]TaskComment, 0)
	for rows.Next() {
		c, scanErr := scanTaskComment(rows)
		if scanErr != nil {
			return nil, false, scanErr
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(out) < limit {
		return out, false, nil
	}
	lastAt := out[len(out)-1].CreatedAt
	var hasMore bool
	if hasMember {
		_ = s.pool.QueryRow(ctx,
			`SELECT EXISTS(
				SELECT 1 FROM channel_task_comments ctc
				WHERE ctc.org_id = $1 AND ctc.task_id = $2
				  AND ctc.created_at > $4
                  AND (ctc.metadata->'swarm_targets' IS NULL OR ctc.metadata->'swarm_targets' ? $3::uuid::text OR ctc.sender_member_id=$3)
				  AND ((ctc.recipient_member_id IS NULL AND COALESCE(ctc.recipient_handle, '') = '') OR ctc.recipient_member_id = $3 OR ctc.sender_member_id = $3)
			)`,
			orgID, taskID, memberID, lastAt,
		).Scan(&hasMore)
	} else {
		_ = s.pool.QueryRow(ctx,
			`SELECT EXISTS(
				SELECT 1 FROM channel_task_comments ctc
				WHERE ctc.org_id = $1 AND ctc.task_id = $2
				  AND ctc.created_at > $3
                  AND ctc.metadata->'swarm_targets' IS NULL
				  AND ctc.recipient_member_id IS NULL AND COALESCE(ctc.recipient_handle, '') = ''
			)`,
			orgID, taskID, lastAt,
		).Scan(&hasMore)
	}
	return out, hasMore, nil
}

// PostTaskComment adds a human comment to taskID after verifying write permission and notifies subscribers.
func (s *Store) PostTaskComment(ctx context.Context, orgID, userID string, isAdmin bool, taskID, body string) (TaskComment, error) {
	return s.PostTaskCommentThreaded(ctx, orgID, userID, isAdmin, taskID, body, "")
}

// PostTaskCommentThreaded adds a human comment (optionally replying to parentCommentID) on taskID.
func (s *Store) PostTaskCommentThreaded(ctx context.Context, orgID, userID string, isAdmin bool, taskID, body, parentCommentID string) (TaskComment, error) {
	return s.PostTaskReply(ctx, orgID, userID, isAdmin, taskID, body, parentCommentID, "")
}

// PostTaskReply binds an explicit decision to the question the Member saw.
// A competing answer or replacement question rolls back the entire comment.
func (s *Store) PostTaskReply(ctx context.Context, orgID, userID string, isAdmin bool, taskID, body, parentCommentID, assignmentID string) (TaskComment, error) {
	return s.postTaskReply(ctx, orgID, userID, isAdmin, taskID, body, parentCommentID, assignmentID, false)
}

func (s *Store) postTaskReply(ctx context.Context, orgID, userID string, isAdmin bool, taskID, body, parentCommentID, assignmentID string, swarm bool) (TaskComment, error) {
	if swarm && assignmentID != "" {
		return TaskComment{}, errBadRequest("Decision answers belong on the task.")
	}
	if assignmentID != "" && (!crypto.IsUUID(assignmentID) || strings.TrimSpace(parentCommentID) == "") {
		return TaskComment{}, errBadRequest("a decision requires an assignment and question")
	}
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

		if swarm {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_swarm_members WHERE org_id=$1 AND task_id=$2 OFFSET 1)`, orgID, taskID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return errBadRequest("This task has no swarm.")
			}
		}
		if parentPtr != nil {
			var parentExists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (
					SELECT 1 FROM channel_task_comments
					WHERE id = $1::uuid AND org_id = $2::uuid AND task_id = $3::uuid AND swarm_message=$4 AND recipient_member_id IS NULL AND COALESCE(recipient_handle,'')=''
				)`,
				*parentPtr, orgID, task.ID, swarm,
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
		metadata := map[string]any{}
		if swarm {
			rows, err := tx.Query(ctx, "SELECT id::text,handle FROM task_swarm_members WHERE org_id=$1 AND task_id=$2", orgID, taskID)
			if err != nil {
				return err
			}
			members, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (TaskSwarmMember, error) {
				var m TaskSwarmMember
				err := r.Scan(&m.ID, &m.Handle)
				return m, err
			})
			if err != nil {
				return err
			}
			targets := map[string]string{}
			for _, m := range matchSwarmMembersInBody(trimmed, members) {
				targets[m.ID] = m.Handle
			}
			if len(targets) > 0 {
				metadata["swarm_targets"] = targets
			} else {
				metadata["swarm_broadcast"] = true
			}
		}
		commentID := crypto.UUIDv7()
		c, err := scanTaskComment(tx.QueryRow(ctx,
			`INSERT INTO channel_task_comments (
				id, org_id, task_id, kind, author_user_id, author_label, author_avatar_url, parent_comment_id, body, swarm_message, metadata
			) VALUES ($1, $2, $3, 'comment', $4, $5, $6, $7, $8, $9,$10)
			RETURNING `+taskCommentColumns,
			commentID, orgID, taskID, userID, authorLabel, authorAvatar, parentPtr, trimmed, swarm, metadata,
		))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET updated_at = now() WHERE id = $1 AND org_id = $2`, task.ID, orgID); err != nil {
			return err
		}
		if parentPtr != nil {
			tag, err := tx.Exec(ctx, `UPDATE swarm_delegations SET answer_id=$4, answer_pending=true, last_notified_at=now() WHERE org_id=$1 AND task_id=$2 AND question_id=$3 AND outcome IS NULL AND answer_id IS NULL
				AND ($5::text = '' OR id = NULLIF($5,'')::uuid)`, orgID, taskID, *parentPtr, commentID, assignmentID)
			if err != nil {
				return err
			}
			if assignmentID != "" && tag.RowsAffected() != 1 {
				return errConflict("decision_closed", "This question is no longer open. Check the latest replies.")
			}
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

// PostSwarmMessageInput describes an agent post, threaded reply, or peer-to-peer DM in a swarm conversation.
type PostSwarmMessageInput struct {
	Targets           map[string]string // Member ID to handle at send time.
	Broadcast         bool
	ProfileID         string
	ProfileLabel      string
	SenderMemberID    string
	SenderHandle      string
	ParentCommentID   string
	RecipientMemberID string
	RecipientHandle   string
	Body              string
}

// postParticipantReply routes automatic output using the roster at completion.
// An individual may have added teammates during the turn.
func (s *Store) postParticipantReply(ctx context.Context, orgID, taskID string, in PostSwarmMessageInput, meta map[string]any) (TaskComment, error) {
	if in.SenderMemberID != "" {
		var team bool
		if err := s.pool.QueryRow(ctx, `SELECT coalesce(assignee_type='swarm',false) OR coalesce(swarm_instance_slug,'')<>'' OR EXISTS(SELECT 1 FROM task_swarm_members m WHERE m.task_id=t.id OFFSET 1) FROM channel_tasks t WHERE org_id=$1 AND id=$2`, orgID, taskID).Scan(&team); err != nil {
			return TaskComment{}, err
		}
		if team {
			// An automatic final reply is for the human reader. Peer delivery requires an explicit post.
			in.Targets = map[string]string{}
			return s.PostSwarmMessage(ctx, orgID, taskID, in)
		}
	}
	return s.PostAgentTaskCommentWithSenderAndMetadata(ctx, orgID, taskID, in.ProfileID, in.ProfileLabel, in.SenderMemberID, in.SenderHandle, in.Body, meta)
}

// PostSwarmMessage inserts an agent-authored swarm conversation post, reply, or peer DM.
func (s *Store) PostSwarmMessage(ctx context.Context, orgID, taskID string, in PostSwarmMessageInput) (TaskComment, error) {
	trimmed := strings.TrimSpace(in.Body)
	if trimmed == "" {
		return TaskComment{}, errBadRequest("comment body is required")
	}
	if utf8.RuneCountInString(trimmed) > maxTaskCommentRunes {
		return TaskComment{}, errBadRequest("comment body is too long")
	}

	var profIDPtr, parentPtr, senderMemPtr, recipMemPtr *string
	if pid := strings.TrimSpace(in.ProfileID); pid != "" && crypto.IsUUID(pid) {
		profIDPtr = &pid
	}
	if pid := strings.TrimSpace(in.ParentCommentID); pid != "" {
		if !crypto.IsUUID(pid) {
			return TaskComment{}, errBadRequest("invalid parent_comment_id")
		}
		parentPtr = &pid
	}
	if sid := strings.TrimSpace(in.SenderMemberID); sid != "" && crypto.IsUUID(sid) {
		senderMemPtr = &sid
	}
	if rid := strings.TrimSpace(in.RecipientMemberID); rid != "" && crypto.IsUUID(rid) {
		recipMemPtr = &rid
	}
	label := strings.TrimSpace(in.ProfileLabel)
	meta := map[string]any{}
	if in.Targets != nil {
		meta["swarm_targets"] = in.Targets
	}
	if in.Broadcast {
		meta["swarm_broadcast"] = true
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

		if parentPtr != nil {
			var parentExists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (
					SELECT 1 FROM channel_task_comments
					WHERE id = $1::uuid AND org_id = $2::uuid AND task_id = $3::uuid
				)`,
				*parentPtr, orgID, taskID,
			).Scan(&parentExists); err != nil {
				return err
			}
			if !parentExists {
				return errBadRequest("parent_comment_id does not belong to this task")
			}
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
				parent_comment_id, sender_member_id, recipient_member_id,
				sender_handle, recipient_handle, body, swarm_message, metadata
			) VALUES ($1, $2, $3, 'comment', $4, $5, $6, $7, $8, $9, $10, $11, true,$12)
			RETURNING `+taskCommentColumns,
			commentID, orgID, taskID, profIDPtr, label,
			parentPtr, senderMemPtr, recipMemPtr,
			strings.TrimSpace(in.SenderHandle), strings.TrimSpace(in.RecipientHandle),
			trimmed, meta,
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

// PostAgentTaskComment adds a comment authored by an org Work Profile to taskID and notifies subscribers.
func (s *Store) PostAgentTaskComment(ctx context.Context, orgID, taskID, profileID, profileLabel, body string) (TaskComment, error) {
	return s.PostAgentTaskCommentWithMetadata(ctx, orgID, taskID, profileID, profileLabel, body, nil)
}

// PostAgentTaskCommentWithMetadata adds a comment authored by an org Work Profile
// to taskID with optional structured metadata (e.g. chat_id, message_seq,
// origin_chat_id, origin_message_seq) and notifies subscribers.
func (s *Store) PostAgentTaskCommentWithMetadata(
	ctx context.Context,
	orgID, taskID, profileID, profileLabel, body string,
	metadata map[string]any,
) (TaskComment, error) {
	return s.PostAgentTaskCommentWithSenderAndMetadata(ctx, orgID, taskID, profileID, profileLabel, "", "", body, metadata)
}

// PostAgentTaskCommentWithSenderAndMetadata adds a comment authored by an org Work
// Profile to taskID, optionally attributing sender_member_id/sender_handle when
// posted from an active swarm member chat, with optional structured metadata.
func (s *Store) PostAgentTaskCommentWithSenderAndMetadata(
	ctx context.Context,
	orgID, taskID, profileID, profileLabel, senderMemberID, senderHandle, body string,
	metadata map[string]any,
) (TaskComment, error) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return TaskComment{}, errBadRequest("comment body is required")
	}
	if utf8.RuneCountInString(trimmed) > maxTaskCommentRunes {
		return TaskComment{}, errBadRequest("comment body is too long")
	}

	var profIDPtr, senderMemPtr *string
	if pid := strings.TrimSpace(profileID); pid != "" && crypto.IsUUID(pid) {
		profIDPtr = &pid
	}
	if sid := strings.TrimSpace(senderMemberID); sid != "" && crypto.IsUUID(sid) {
		senderMemPtr = &sid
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
				sender_member_id, sender_handle, body, metadata
			) VALUES ($1, $2, $3, 'comment', $4, $5, $6, $7, $8, $9::jsonb)
			RETURNING `+taskCommentColumns,
			commentID, orgID, taskID, profIDPtr, label,
			senderMemPtr, strings.TrimSpace(senderHandle), trimmed, rawMeta,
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
// within the last few seconds for taskID (e.g. immediately after CreateTask,
// UpdateTask, or ClaimTaskByID), preserving any existing keys.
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

// HasAgentCommentSince returns true when the given swarm member (when
// senderMemberID is a valid UUID) or profileID (fallback when senderMemberID is
// empty) has already posted a non-event comment on taskID at or after since.
// Keying by sender_member_id ensures parallel workers sharing a profile never
// silence each other.
func (s *Store) HasAgentCommentSince(ctx context.Context, orgID, taskID, profileID, senderMemberID string, since time.Time) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(taskID) {
		return false
	}
	var exists bool
	sid := strings.TrimSpace(senderMemberID)
	pid := strings.TrimSpace(profileID)
	if crypto.IsUUID(sid) {
		if crypto.IsUUID(pid) {
			_ = s.pool.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM channel_task_comments
					WHERE org_id = $1::uuid
					  AND task_id = $2::uuid
					  AND (sender_member_id = $3::uuid OR (sender_member_id IS NULL AND author_profile_id = $4::uuid))
					  AND kind = 'comment'
					  AND created_at >= $5
				)`,
				orgID, taskID, sid, pid, since,
			).Scan(&exists)
		} else {
			_ = s.pool.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1
					FROM channel_task_comments
					WHERE org_id = $1::uuid
					  AND task_id = $2::uuid
					  AND sender_member_id = $3::uuid
					  AND kind = 'comment'
					  AND created_at >= $4
				)`,
				orgID, taskID, sid, since,
			).Scan(&exists)
		}
		return exists
	}
	if crypto.IsUUID(pid) {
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
	}
	return exists
}

// HasMemberWokenPeerSince reports whether senderMemberID posted a comment on
// taskID at or after since that already wakes peerMemberID (either via a direct
// DM to peerMemberID or via an unquoted @peerHandle mention in a public post).
func (s *Store) HasMemberWokenPeerSince(ctx context.Context, orgID, taskID, senderMemberID, peerMemberID, peerHandle string, since time.Time) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(taskID) || !crypto.IsUUID(senderMemberID) {
		return false
	}
	rows, err := s.pool.Query(ctx, `
		SELECT recipient_member_id::text, body, metadata->'swarm_targets' ? $5, metadata->>'swarm_broadcast'='true'
		FROM channel_task_comments
		WHERE org_id = $1::uuid
		  AND task_id = $2::uuid
		  AND sender_member_id = $3::uuid
		  AND kind = 'comment'
		  AND created_at >= $4`,
		orgID, taskID, senderMemberID, since, peerMemberID,
	)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var recipID *string
		var body string
		var targeted, broadcast *bool
		if err := rows.Scan(&recipID, &body, &targeted, &broadcast); err != nil {
			continue
		}
		if broadcast != nil && *broadcast {
			return true
		}
		if targeted != nil {
			if *targeted {
				return true
			}
			continue
		}
		if recipID != nil && *recipID != "" {
			if *recipID == peerMemberID {
				return true
			}
			continue
		}
		if peerHandle != "" && bodyMentionsToken(stripMarkdownCode(body), peerHandle) {
			return true
		}
	}
	return false
}

// LatestMemberCommentSince returns the most recent non-event comment posted by
// senderMemberID on taskID at or after since that is visible to viewerMemberID
// (public board comments or DMs addressed to viewerMemberID).
func (s *Store) LatestMemberCommentSince(ctx context.Context, orgID, taskID, senderMemberID, viewerMemberID string, since time.Time) *TaskComment {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(taskID) || !crypto.IsUUID(senderMemberID) {
		return nil
	}
	var viewerPtr *string
	if v := strings.TrimSpace(viewerMemberID); crypto.IsUUID(v) {
		viewerPtr = &v
	}
	c, err := scanTaskComment(s.pool.QueryRow(ctx,
		`SELECT `+taskCommentSelectColumns+taskCommentJoinChats+`
		 WHERE ctc.org_id = $1::uuid
		   AND ctc.task_id = $2::uuid
		   AND ctc.sender_member_id = $3::uuid
		   AND ctc.kind = 'comment'
		   AND ctc.created_at >= $4
           AND (ctc.metadata->'swarm_targets' IS NULL OR ctc.metadata->'swarm_targets' ? $5::uuid::text)
           AND (
		     (ctc.recipient_member_id IS NULL AND COALESCE(ctc.recipient_handle, '') = '')
		     OR ($5::uuid IS NOT NULL AND ctc.recipient_member_id = $5::uuid)
		   )
		 ORDER BY ctc.created_at DESC, ctc.id DESC
		 LIMIT 1`,
		orgID, taskID, senderMemberID, since, viewerPtr,
	))
	if err != nil {
		return nil
	}
	return &c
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
// Errors are logged and swallowed so task mutations never fail due to activity logging.
func (s *Store) RecordTaskEvent(ctx context.Context, orgID, taskID string, actorUserID *string, actorProfileID *string, actorLabel, body string) {
	s.RecordTaskEventWithMetadata(ctx, orgID, taskID, actorUserID, actorProfileID, actorLabel, body, nil)
}

// recordTaskEventTx inserts a system activity event (kind = 'event') inside an
// existing transaction so callers can keep audit rows atomic with parent mutations.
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
// Errors are logged and swallowed so task mutations never fail due to activity logging.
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
