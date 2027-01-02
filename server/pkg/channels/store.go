package channels

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	NotifyChannelChannels = "guild_channels"
	NotifyChannelMessages = "guild_channel_messages"

	maxChannelNameRunes    = 80
	maxChannelTopicRunes   = 500
	maxMessageBodyRunes    = 32000
	defaultMessagePageSize = 50
	maxMessagePageSize     = 200
	// MaxAttachmentBytes is the maximum size for a Channel file attachment (64 MiB).
	MaxAttachmentBytes = 64 * 1024 * 1024
)

// APIError is a structured HTTP error returned by channels store and handlers.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }

func errBadRequest(msg string) *APIError { return &APIError{http.StatusBadRequest, "bad_request", msg} }
func errForbidden(msg string) *APIError  { return &APIError{http.StatusForbidden, "forbidden", msg} }
func errNotFound(msg string) *APIError   { return &APIError{http.StatusNotFound, "not_found", msg} }
func errConflict(code, msg string) *APIError {
	return &APIError{http.StatusConflict, code, msg}
}
func errInternal(msg string) *APIError {
	return &APIError{http.StatusInternalServerError, "internal", msg}
}

// ChannelSummary is the wire representation of a Channel for a specific Member.
type ChannelSummary struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	BoardKey      string     `json:"board_key"`
	Topic         string     `json:"topic"`
	OwnerUserID   string     `json:"owner_user_id"`
	OwnerLabel    string     `json:"owner_label"`
	Visibility    string     `json:"visibility"`
	AccessLevel   string     `json:"access_level"`
	Archived      bool       `json:"archived"`
	LastSeq       int64      `json:"last_seq"`
	LastMessageAt *time.Time `json:"last_message_at"`
	UnreadCount   int64      `json:"unread_count"`
	MemberCount   int        `json:"member_count"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// ChannelAttachment is the wire representation of an S3-backed file attachment in a Channel.
type ChannelAttachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
	URL         string `json:"url"`
}

func channelAttachmentURL(channelID, attachmentID string) string {
	return "/api/v1/channels/" + channelID + "/attachments/" + attachmentID
}

// ChannelMessage is the wire representation of a single ordered message in a Channel.
type ChannelMessage struct {
	ID              string              `json:"id"`
	ChannelID       string              `json:"channel_id"`
	Seq             int64               `json:"seq"`
	AuthorUserID    *string             `json:"author_user_id"`
	AuthorProfileID *string             `json:"author_profile_id,omitempty"`
	AuthorLabel     string              `json:"author_label"`
	AuthorAvatarURL *string             `json:"author_avatar_url"`
	Body            string              `json:"body"`
	ParentMessageID *string             `json:"parent_message_id,omitempty"`
	ReplyCount      int                 `json:"reply_count,omitempty"`
	LastReplyAt     *time.Time          `json:"last_reply_at,omitempty"`
	Attachments     []ChannelAttachment `json:"attachments,omitempty"`
	CreatedAt       time.Time           `json:"created_at"`
}

// ChannelMention is an unread @mention notification for a member in a Channel.
type ChannelMention struct {
	ID              string    `json:"id"`
	ChannelID       string    `json:"channel_id"`
	ChannelName     string    `json:"channel_name"`
	MessageID       string    `json:"message_id"`
	ParentMessageID *string   `json:"parent_message_id,omitempty"`
	AuthorLabel     string    `json:"author_label"`
	Excerpt         string    `json:"excerpt"`
	CreatedAt       time.Time `json:"created_at"`
}

// ChannelMember is the wire representation of an org member who has access to a Channel.
type ChannelMember struct {
	ID          string  `json:"id"`
	Label       string  `json:"label"`
	Email       string  `json:"email"`
	AvatarURL   *string `json:"avatar_url"`
	AccessLevel string  `json:"access_level"` // "owner" | "edit" | "read"
}

// UpdatePatch holds optional fields for updating a Channel.
type UpdatePatch struct {
	Name     *string `json:"name,omitempty"`
	Topic    *string `json:"topic,omitempty"`
	Archived *bool   `json:"archived,omitempty"`
	BoardKey *string `json:"board_key,omitempty"`
}

func normalizeBoardKey(raw string) (string, error) {
	key := strings.ToUpper(strings.TrimSpace(raw))
	if len(key) < 2 || len(key) > 10 {
		return "", errBadRequest("board_key must be 2 to 10 alphanumeric characters")
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			return "", errBadRequest("board_key must contain only uppercase letters and digits")
		}
	}
	return key, nil
}

// Store manages multiplayer Channels, messages, and per-member read markers in PostgreSQL.
// TaskAutoDispatchEvent carries a newly created or updated task so board column
// listeners and newly assigned agent profiles can react automatically.
type TaskAutoDispatchEvent struct {
	OrgID                  string
	CallerUserID           string
	CallerIsAdmin          bool
	ActorProfileID         string
	Task                   ChannelTask
	StatusChanged          bool
	PreviousStatus         string
	NewlyAssignedProfileID string
}

// TaskAutoDispatcher is invoked asynchronously after task create/update mutations.
type TaskAutoDispatcher func(ctx context.Context, ev TaskAutoDispatchEvent)

type Store struct {
	pool             *pgxpool.Pool
	access           *access.Store
	taskAutoDispatch TaskAutoDispatcher
	runCanceller     func(ctx context.Context, orgID, chatID string)
	runTurnCanceller func(ctx context.Context, orgID, chatID, turnID string)
}

// SetRunCanceller configures a callback to cancel active Restate turns for a
// chat_id when a task swarm is paused, retired, or deleted.
func (s *Store) SetRunCanceller(fn func(ctx context.Context, orgID, chatID string)) {
	if s != nil {
		s.runCanceller = fn
	}
}

// SetTurnCanceller configures a turn-scoped callback to cancel a specific
// interrupted Restate turn_id on chat_id without affecting any replacement turn.
func (s *Store) SetTurnCanceller(fn func(ctx context.Context, orgID, chatID, turnID string)) {
	if s != nil {
		s.runTurnCanceller = fn
	}
}

// SetTaskAutoDispatcher configures automatic dispatch to column listeners and
// newly assigned Agent Profiles whenever tasks are created or updated.
func (s *Store) SetTaskAutoDispatcher(fn TaskAutoDispatcher) {
	if s != nil {
		s.taskAutoDispatch = fn
	}
}

// NewStore creates a channels Store.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{
		pool:   pool,
		access: access.NewStore(pool),
	}
}

const channelSharedSQL = `(c.visibility = 'org' OR EXISTS (SELECT 1 FROM channel_access ca WHERE ca.channel_id = c.id))`

const channelVisibleToCallerSQL = `(
	c.owner_user_id = $2
	OR c.visibility = 'org'
	OR EXISTS (
		SELECT 1 FROM channel_access g
		WHERE g.channel_id = c.id AND (
			g.user_id = $2
			OR (g.team_id IS NOT NULL AND EXISTS (
				SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $2
			))
		)
	)
	OR ($3::boolean AND ` + channelSharedSQL + `)
)`

const channelSummarySelectSQL = `
	SELECT
		c.id::text,
		c.name,
		COALESCE(c.board_key, ''),
		c.topic,
		c.owner_user_id::text,
		COALESCE(NULLIF(u.display_name, ''), u.email, '') AS owner_label,
		CASE
			WHEN c.visibility = 'org' THEN 'org'
			WHEN EXISTS (SELECT 1 FROM channel_access ca WHERE ca.channel_id = c.id) THEN 'shared'
			ELSE 'private'
		END AS visibility,
		CASE
			WHEN c.owner_user_id = $2 THEN 'owner'
			WHEN ($3::boolean AND ` + channelSharedSQL + `) THEN 'edit'
			WHEN EXISTS (
				SELECT 1 FROM channel_access g
				WHERE g.channel_id = c.id AND g.level = 'edit' AND (
					g.user_id = $2
					OR (g.team_id IS NOT NULL AND EXISTS (
						SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $2
					))
				)
			) THEN 'edit'
			ELSE 'read'
		END AS access_level,
		c.archived,
		COALESCE(ms.last_seq, 0) AS last_seq,
		ms.last_message_at,
		GREATEST(0, COALESCE(ms.last_seq, 0) - COALESCE(rm.last_read_seq, 0)) AS unread_count,
		CASE
			WHEN c.visibility = 'org' THEN (SELECT COUNT(*)::int FROM users ou WHERE ou.org_id = c.org_id)
			ELSE (
				SELECT COUNT(*)::int FROM (
					SELECT c.owner_user_id AS uid
					UNION
					SELECT ca.user_id AS uid FROM channel_access ca WHERE ca.channel_id = c.id AND ca.user_id IS NOT NULL
					UNION
					SELECT tm.user_id AS uid
					FROM channel_access ca
					JOIN team_members tm ON tm.team_id = ca.team_id
					WHERE ca.channel_id = c.id AND ca.team_id IS NOT NULL
				) members
			)
		END AS member_count,
		c.created_at,
		c.updated_at
	FROM channels c
	LEFT JOIN users u ON u.id = c.owner_user_id
	LEFT JOIN LATERAL (
		SELECT MAX(m.seq) AS last_seq, MAX(m.created_at) AS last_message_at
		FROM channel_messages m
		WHERE m.channel_id = c.id
	) ms ON true
	LEFT JOIN channel_read_markers rm ON rm.channel_id = c.id AND rm.user_id = $2
`

func scanChannelSummary(row pgx.Row) (ChannelSummary, error) {
	var ch ChannelSummary
	err := row.Scan(
		&ch.ID,
		&ch.Name,
		&ch.BoardKey,
		&ch.Topic,
		&ch.OwnerUserID,
		&ch.OwnerLabel,
		&ch.Visibility,
		&ch.AccessLevel,
		&ch.Archived,
		&ch.LastSeq,
		&ch.LastMessageAt,
		&ch.UnreadCount,
		&ch.MemberCount,
		&ch.CreatedAt,
		&ch.UpdatedAt,
	)
	return ch, err
}

func scanChannelMessage(row pgx.Row) (ChannelMessage, error) {
	var msg ChannelMessage
	err := row.Scan(
		&msg.ID,
		&msg.ChannelID,
		&msg.Seq,
		&msg.AuthorUserID,
		&msg.AuthorProfileID,
		&msg.AuthorLabel,
		&msg.AuthorAvatarURL,
		&msg.Body,
		&msg.ParentMessageID,
		&msg.CreatedAt,
	)
	return msg, err
}

func scanChannelMessageWithReplies(row pgx.Row) (ChannelMessage, error) {
	var msg ChannelMessage
	err := row.Scan(
		&msg.ID,
		&msg.ChannelID,
		&msg.Seq,
		&msg.AuthorUserID,
		&msg.AuthorProfileID,
		&msg.AuthorLabel,
		&msg.AuthorAvatarURL,
		&msg.Body,
		&msg.ParentMessageID,
		&msg.ReplyCount,
		&msg.LastReplyAt,
		&msg.CreatedAt,
	)
	return msg, err
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func notifyChannelsTx(ctx context.Context, tx pgx.Tx, payload map[string]any) error {
	raw, _ := json.Marshal(payload)
	return db.Notify(ctx, tx, NotifyChannelChannels, string(raw))
}

func notifyChannelMessagesTx(ctx context.Context, tx pgx.Tx, orgID, channelID string, seq int64) error {
	raw, _ := json.Marshal(map[string]any{
		"org_id":     orgID,
		"channel_id": channelID,
		"seq":        seq,
	})
	return db.Notify(ctx, tx, NotifyChannelMessages, string(raw))
}

// ListForUser returns non-deleted, non-archived channels visible to (userID, isAdmin), ordered by name.
func (s *Store) ListForUser(ctx context.Context, orgID, userID string, isAdmin bool) ([]ChannelSummary, error) {
	rows, err := s.pool.Query(ctx,
		channelSummarySelectSQL+`
		WHERE c.org_id = $1
		  AND c.deleted_at IS NULL
		  AND c.archived = false
		  AND `+channelVisibleToCallerSQL+`
		ORDER BY lower(c.name) ASC, c.created_at ASC`,
		orgID, userID, isAdmin,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ChannelSummary, 0)
	for rows.Next() {
		ch, err := scanChannelSummary(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

// GetForUser returns a single non-deleted channel visible to (userID, isAdmin).
func (s *Store) GetForUser(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) (*ChannelSummary, error) {
	row := s.pool.QueryRow(ctx,
		channelSummarySelectSQL+`
		WHERE c.org_id = $1
		  AND c.id = $4
		  AND c.deleted_at IS NULL
		  AND `+channelVisibleToCallerSQL,
		orgID, userID, isAdmin, channelID,
	)
	ch, err := scanChannelSummary(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such channel")
	}
	if err != nil {
		return nil, err
	}
	return &ch, nil
}

// Create creates a new Channel with optional initial access grants and notifies guild_channels.
func (s *Store) Create(ctx context.Context, orgID, userID, name, topic string, initialAccess []access.Input) (*ChannelSummary, error) {
	name = strings.TrimSpace(name)
	topic = strings.TrimSpace(topic)
	if name == "" {
		return nil, errBadRequest("name is required")
	}
	if utf8.RuneCountInString(name) > maxChannelNameRunes {
		return nil, errBadRequest("name is too long")
	}
	if utf8.RuneCountInString(topic) > maxChannelTopicRunes {
		return nil, errBadRequest("topic is too long")
	}

	var orgShared bool
	var userIDs, teamIDs []string
	var grants []access.Input
	if len(initialAccess) > 0 {
		if err := access.ValidateInputs(initialAccess); err != nil {
			var accessErr *access.APIError
			if errors.As(err, &accessErr) {
				return nil, &APIError{Status: accessErr.Status, Code: accessErr.Code, Message: accessErr.Message}
			}
			return nil, errBadRequest(err.Error())
		}
		for _, in := range initialAccess {
			if in.SubjectKind == access.SubjectOrg {
				orgShared = true
				continue
			}
			grants = append(grants, in)
			if in.SubjectKind == access.SubjectUser && in.SubjectID != nil {
				userIDs = append(userIDs, *in.SubjectID)
			} else if in.SubjectKind == access.SubjectTeam && in.SubjectID != nil {
				teamIDs = append(teamIDs, *in.SubjectID)
			}
		}
	}

	if len(userIDs) > 0 {
		var count int
		if err := s.pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM users WHERE org_id = $1 AND id = ANY($2::uuid[])`,
			orgID, userIDs,
		).Scan(&count); err != nil {
			return nil, err
		}
		if count != len(userIDs) {
			return nil, errBadRequest("unknown member")
		}
	}
	if len(teamIDs) > 0 {
		var count int
		if err := s.pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM teams WHERE org_id = $1 AND id = ANY($2::uuid[])`,
			orgID, teamIDs,
		).Scan(&count); err != nil {
			return nil, err
		}
		if count != len(teamIDs) {
			return nil, errBadRequest("unknown team")
		}
	}

	visibility := "private"
	if orgShared {
		visibility = "org"
	}
	id := crypto.UUIDv7()

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		boardKey, err := allocateUniqueBoardKey(ctx, tx, orgID, name)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx,
			`INSERT INTO channels (id, org_id, name, topic, owner_user_id, visibility, board_key)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			id, orgID, name, topic, userID, visibility, boardKey,
		)
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("channel_exists", "a channel with that name already exists")
			}
			return err
		}
		for _, g := range grants {
			var uID, tID *string
			if g.SubjectKind == access.SubjectUser {
				uID = g.SubjectID
			} else {
				tID = g.SubjectID
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO channel_access (channel_id, user_id, team_id, level) VALUES ($1, $2, $3, $4)`,
				id, uID, tID, string(g.Level),
			); err != nil {
				return err
			}
		}
		return notifyChannelsTx(ctx, tx, map[string]any{
			"org_id":     orgID,
			"channel_id": id,
			"action":     "created",
		})
	})
	if err != nil {
		return nil, err
	}
	return s.GetForUser(ctx, orgID, userID, false, id)
}

// Update modifies mutable fields on a Channel and notifies guild_channels.
func (s *Store) Update(ctx context.Context, orgID, userID string, isAdmin bool, channelID string, patch UpdatePatch) (*ChannelSummary, error) {
	if patch.Name != nil {
		trimmed := strings.TrimSpace(*patch.Name)
		if trimmed == "" {
			return nil, errBadRequest("name cannot be empty")
		}
		if utf8.RuneCountInString(trimmed) > maxChannelNameRunes {
			return nil, errBadRequest("name is too long")
		}
		patch.Name = &trimmed
	}
	if patch.Topic != nil {
		trimmed := strings.TrimSpace(*patch.Topic)
		if utf8.RuneCountInString(trimmed) > maxChannelTopicRunes {
			return nil, errBadRequest("topic is too long")
		}
		patch.Topic = &trimmed
	}
	if patch.BoardKey != nil {
		norm, err := normalizeBoardKey(*patch.BoardKey)
		if err != nil {
			return nil, err
		}
		patch.BoardKey = &norm
	}

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ownerID string
		var isShared, hasEditGrant bool
		err := tx.QueryRow(ctx,
			`SELECT c.owner_user_id::text,
			        `+channelSharedSQL+` AS is_shared,
			        EXISTS (
			          SELECT 1 FROM channel_access g
			          WHERE g.channel_id = c.id AND g.level = 'edit' AND (
			            g.user_id = $2
			            OR (g.team_id IS NOT NULL AND EXISTS (
			              SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $2
			            ))
			          )
			        ) AS has_edit
			 FROM channels c
			 WHERE c.org_id = $1 AND c.id = $4 AND c.deleted_at IS NULL AND `+channelVisibleToCallerSQL+`
			 FOR UPDATE`,
			orgID, userID, isAdmin, channelID,
		).Scan(&ownerID, &isShared, &hasEditGrant)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such channel")
		}
		if err != nil {
			return err
		}
		isOwner := ownerID == userID
		canManage := isOwner || (isAdmin && isShared)
		if !canManage && !hasEditGrant {
			return errForbidden("you do not have permission to edit this channel")
		}
		if patch.Archived != nil && !canManage {
			return errForbidden("only the channel owner or an organization admin can archive this channel")
		}

		if patch.BoardKey != nil {
			if err := lockBoardKeyNamespace(ctx, tx, orgID); err != nil {
				return err
			}
			excludeChanID := channelID
			taken, err := boardKeyTaken(ctx, tx, orgID, *patch.BoardKey, nil, &excludeChanID, nil)
			if err != nil {
				return err
			}
			if taken {
				return errConflict("board_key_exists", "that board code is already in use by another board, channel, or project")
			}
		}

		_, err = tx.Exec(ctx,
			`UPDATE channels SET
			   name = COALESCE($3, name),
			   topic = COALESCE($4, topic),
			   archived = COALESCE($5, archived),
			   board_key = COALESCE($6, board_key),
			   updated_at = now()
			 WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
			orgID, channelID, patch.Name, patch.Topic, patch.Archived, patch.BoardKey,
		)
		if err != nil {
			if isUniqueViolation(err) {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.ConstraintName == "idx_channels_org_board_key" {
					return errConflict("board_key_exists", "that board code is already in use by another channel or project")
				}
				return errConflict("channel_exists", "a channel with that name already exists")
			}
			return err
		}
		return notifyChannelsTx(ctx, tx, map[string]any{
			"org_id":     orgID,
			"channel_id": channelID,
			"action":     "updated",
		})
	})
	if err != nil {
		return nil, err
	}
	return s.GetForUser(ctx, orgID, userID, isAdmin, channelID)
}

// Delete soft-deletes a Channel (owner or org admin on shared channels) and notifies guild_channels.
func (s *Store) Delete(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ownerID string
		var isShared bool
		err := tx.QueryRow(ctx,
			`SELECT c.owner_user_id::text, `+channelSharedSQL+` AS is_shared
			 FROM channels c
			 WHERE c.org_id = $1 AND c.id = $4 AND c.deleted_at IS NULL AND `+channelVisibleToCallerSQL+`
			 FOR UPDATE`,
			orgID, userID, isAdmin, channelID,
		).Scan(&ownerID, &isShared)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such channel")
		}
		if err != nil {
			return err
		}
		if ownerID != userID && !(isAdmin && isShared) {
			return errForbidden("only the channel owner or an organization admin can delete this channel")
		}
		if _, err := tx.Exec(ctx,
			`UPDATE channels SET deleted_at = now(), updated_at = now() WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
			orgID, channelID,
		); err != nil {
			return err
		}
		return notifyChannelsTx(ctx, tx, map[string]any{
			"org_id":     orgID,
			"channel_id": channelID,
			"action":     "deleted",
		})
	})
}

// ListMessages returns a page of top-level messages (parent_message_id IS NULL) in chronological
// order (seq ASC), including computed reply_count and last_reply_at, along with hasMore and lastSeq.
func (s *Store) ListMessages(ctx context.Context, orgID, userID string, isAdmin bool, channelID string, beforeSeq int64, limit int) ([]ChannelMessage, bool, int64, error) {
	ok, err := s.CanAccess(ctx, orgID, userID, isAdmin, channelID)
	if err != nil {
		return nil, false, 0, err
	}
	if !ok {
		return nil, false, 0, errNotFound("no such channel")
	}

	if limit <= 0 {
		limit = defaultMessagePageSize
	}
	if limit > maxMessagePageSize {
		limit = maxMessagePageSize
	}

	var lastSeq int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM channel_messages WHERE channel_id = $1`,
		channelID,
	).Scan(&lastSeq); err != nil {
		return nil, false, 0, err
	}

	const selectWithReplies = `
		SELECT m.id::text, m.channel_id::text, m.seq, m.author_user_id::text, m.author_profile_id::text,
		       m.author_label, m.author_avatar_url, m.body, m.parent_message_id::text,
		       COALESCE(r.reply_count, 0) AS reply_count,
		       r.last_reply_at,
		       m.created_at
		FROM channel_messages m
		LEFT JOIN LATERAL (
			SELECT COUNT(*)::int AS reply_count, MAX(rm.created_at) AS last_reply_at
			FROM channel_messages rm
			WHERE rm.channel_id = m.channel_id AND rm.parent_message_id = m.id
		) r ON true`

	var rows pgx.Rows
	if beforeSeq > 0 {
		rows, err = s.pool.Query(ctx,
			selectWithReplies+`
			 WHERE m.channel_id = $1 AND m.parent_message_id IS NULL AND m.seq < $2
			 ORDER BY m.seq DESC
			 LIMIT $3`,
			channelID, beforeSeq, limit+1,
		)
	} else {
		rows, err = s.pool.Query(ctx,
			selectWithReplies+`
			 WHERE m.channel_id = $1 AND m.parent_message_id IS NULL
			 ORDER BY m.seq DESC
			 LIMIT $2`,
			channelID, limit+1,
		)
	}
	if err != nil {
		return nil, false, 0, err
	}
	defer rows.Close()

	msgs := make([]ChannelMessage, 0, limit+1)
	for rows.Next() {
		m, err := scanChannelMessageWithReplies(rows)
		if err != nil {
			return nil, false, 0, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, 0, err
	}

	hasMore := false
	if len(msgs) > limit {
		hasMore = true
		msgs = msgs[:limit]
	}
	// Reverse to chronological (seq ASC) order.
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	if err := s.hydrateAttachments(ctx, channelID, msgs); err != nil {
		return nil, false, 0, err
	}
	return msgs, hasMore, lastSeq, nil
}

// GetChannelMessage loads a single message (with reply metadata and attachments)
// by ID inside channelID after verifying read access.
func (s *Store) GetChannelMessage(ctx context.Context, orgID, userID string, isAdmin bool, channelID, messageID string) (*ChannelMessage, error) {
	ok, err := s.CanAccess(ctx, orgID, userID, isAdmin, channelID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNotFound("no such channel")
	}
	row := s.pool.QueryRow(ctx, `
		SELECT m.id::text, m.channel_id::text, m.seq, m.author_user_id::text, m.author_profile_id::text,
		       m.author_label, m.author_avatar_url, m.body, m.parent_message_id::text,
		       COALESCE(r.reply_count, 0) AS reply_count,
		       r.last_reply_at,
		       m.created_at
		FROM channel_messages m
		LEFT JOIN LATERAL (
			SELECT COUNT(*)::int AS reply_count, MAX(rm.created_at) AS last_reply_at
			FROM channel_messages rm
			WHERE rm.channel_id = m.channel_id AND rm.parent_message_id = m.id
		) r ON true
		WHERE m.channel_id = $1 AND m.id = $2`,
		channelID, messageID,
	)
	msg, err := scanChannelMessageWithReplies(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such message")
	}
	if err != nil {
		return nil, err
	}
	msgs := []ChannelMessage{msg}
	if err := s.hydrateAttachments(ctx, channelID, msgs); err != nil {
		return nil, err
	}
	return &msgs[0], nil
}

// ListMessagesAfter returns all messages (both top-level and thread replies) in
// a channel with seq > afterSeq in ascending sequence order, for live WebSocket push.
func (s *Store) ListMessagesAfter(ctx context.Context, orgID, userID string, isAdmin bool, channelID string, afterSeq int64, limit int) ([]ChannelMessage, error) {
	ok, err := s.CanAccess(ctx, orgID, userID, isAdmin, channelID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNotFound("no such channel")
	}
	if limit <= 0 {
		limit = defaultMessagePageSize
	}
	if limit > maxMessagePageSize {
		limit = maxMessagePageSize
	}
	rows, err := s.pool.Query(ctx,
		`SELECT m.id::text, m.channel_id::text, m.seq, m.author_user_id::text, m.author_profile_id::text, m.author_label, m.author_avatar_url,
		        m.body, m.parent_message_id::text, m.created_at
		 FROM channel_messages m
		 WHERE m.channel_id = $1 AND m.seq > $2
		 ORDER BY m.seq ASC
		 LIMIT $3`,
		channelID, afterSeq, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := make([]ChannelMessage, 0, limit)
	for rows.Next() {
		m, err := scanChannelMessage(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.hydrateAttachments(ctx, channelID, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

// ListThreadReplies returns a page of replies for a top-level message in chronological order (seq ASC),
// along with hasMore and the thread's lastSeq.
func (s *Store) ListThreadReplies(ctx context.Context, orgID, userID string, isAdmin bool, channelID, parentMessageID string, beforeSeq int64, limit int) ([]ChannelMessage, bool, int64, error) {
	ok, err := s.CanAccess(ctx, orgID, userID, isAdmin, channelID)
	if err != nil {
		return nil, false, 0, err
	}
	if !ok {
		return nil, false, 0, errNotFound("no such channel")
	}

	var parentExists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM channel_messages
			WHERE id = $1 AND channel_id = $2 AND parent_message_id IS NULL
		)`,
		parentMessageID, channelID,
	).Scan(&parentExists); err != nil {
		return nil, false, 0, err
	}
	if !parentExists {
		return nil, false, 0, errNotFound("no such parent message")
	}

	if limit <= 0 {
		limit = defaultMessagePageSize
	}
	if limit > maxMessagePageSize {
		limit = maxMessagePageSize
	}

	var lastSeq int64
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM channel_messages WHERE channel_id = $1 AND parent_message_id = $2`,
		channelID, parentMessageID,
	).Scan(&lastSeq); err != nil {
		return nil, false, 0, err
	}

	var rows pgx.Rows
	if beforeSeq > 0 {
		rows, err = s.pool.Query(ctx,
			`SELECT id::text, channel_id::text, seq, author_user_id::text, author_profile_id::text, author_label, author_avatar_url, body, parent_message_id::text, created_at
			 FROM channel_messages
			 WHERE channel_id = $1 AND parent_message_id = $2 AND seq < $3
			 ORDER BY seq DESC
			 LIMIT $4`,
			channelID, parentMessageID, beforeSeq, limit+1,
		)
	} else {
		rows, err = s.pool.Query(ctx,
			`SELECT id::text, channel_id::text, seq, author_user_id::text, author_profile_id::text, author_label, author_avatar_url, body, parent_message_id::text, created_at
			 FROM channel_messages
			 WHERE channel_id = $1 AND parent_message_id = $2
			 ORDER BY seq DESC
			 LIMIT $3`,
			channelID, parentMessageID, limit+1,
		)
	}
	if err != nil {
		return nil, false, 0, err
	}
	defer rows.Close()

	msgs := make([]ChannelMessage, 0, limit+1)
	for rows.Next() {
		m, err := scanChannelMessage(rows)
		if err != nil {
			return nil, false, 0, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, 0, err
	}

	hasMore := false
	if len(msgs) > limit {
		hasMore = true
		msgs = msgs[:limit]
	}
	// Reverse to chronological (seq ASC) order.
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	if err := s.hydrateAttachments(ctx, channelID, msgs); err != nil {
		return nil, false, 0, err
	}
	return msgs, hasMore, lastSeq, nil
}

func (s *Store) hydrateAttachments(ctx context.Context, channelID string, msgs []ChannelMessage) error {
	if len(msgs) == 0 {
		return nil
	}
	msgIDs := make([]string, len(msgs))
	for i, m := range msgs {
		msgIDs[i] = m.ID
	}
	rows, err := s.pool.Query(ctx,
		`SELECT message_id::text, id::text, filename, content_type, size_bytes
		 FROM channel_attachments
		 WHERE channel_id = $1 AND message_id = ANY($2::uuid[])
		 ORDER BY created_at ASC, id ASC`,
		channelID, msgIDs,
	)
	if err != nil {
		return err
	}
	defer rows.Close()

	byMsg := make(map[string][]ChannelAttachment)
	for rows.Next() {
		var msgID string
		var att ChannelAttachment
		if err := rows.Scan(&msgID, &att.ID, &att.Filename, &att.ContentType, &att.SizeBytes); err != nil {
			return err
		}
		att.URL = channelAttachmentURL(channelID, att.ID)
		byMsg[msgID] = append(byMsg[msgID], att)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range msgs {
		if atts := byMsg[msgs[i].ID]; len(atts) > 0 {
			msgs[i].Attachments = atts
		}
	}
	return nil
}

// CheckPostPermission verifies that (userID, isAdmin) can access and post/upload in channelID.
func (s *Store) CheckPostPermission(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) error {
	var ownerID, visibility string
	var archived, isShared, hasEditGrant bool
	err := s.pool.QueryRow(ctx,
		`SELECT c.owner_user_id::text,
		        c.visibility,
		        c.archived,
		        `+channelSharedSQL+` AS is_shared,
		        EXISTS (
		          SELECT 1 FROM channel_access g
		          WHERE g.channel_id = c.id AND g.level = 'edit' AND (
		            g.user_id = $2
		            OR (g.team_id IS NOT NULL AND EXISTS (
		              SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $2
		            ))
		          )
		        ) AS has_edit
		 FROM channels c
		 WHERE c.org_id = $1 AND c.id = $4 AND c.deleted_at IS NULL AND `+channelVisibleToCallerSQL,
		orgID, userID, isAdmin, channelID,
	).Scan(&ownerID, &visibility, &archived, &isShared, &hasEditGrant)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound("no such channel")
	}
	if err != nil {
		return err
	}
	if archived {
		return errBadRequest("channel is archived")
	}
	canPost := ownerID == userID || (isAdmin && isShared) || hasEditGrant || visibility == "org"
	if !canPost {
		return errForbidden("you do not have permission to post in this channel")
	}
	return nil
}

// CreateAttachment persists an S3-backed file attachment row for a Channel after verifying
// that the caller can access and post in the channel.
func (s *Store) CreateAttachment(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	channelID, filename, contentType string,
	sizeBytes int64,
	storageKey string,
) (*ChannelAttachment, error) {
	if err := s.CheckPostPermission(ctx, orgID, userID, isAdmin, channelID); err != nil {
		return nil, err
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	id := crypto.UUIDv7()
	var att ChannelAttachment
	err := s.pool.QueryRow(ctx,
		`INSERT INTO channel_attachments
		   (id, org_id, channel_id, uploader_user_id, filename, content_type, size_bytes, storage_key)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		 RETURNING id::text, filename, content_type, size_bytes`,
		id, orgID, channelID, userID, filename, contentType, sizeBytes, storageKey,
	).Scan(&att.ID, &att.Filename, &att.ContentType, &att.SizeBytes)
	if err != nil {
		return nil, err
	}
	att.URL = channelAttachmentURL(channelID, att.ID)
	return &att, nil
}

// GetAttachment returns attachment metadata and its S3 storage key after verifying
// that the caller can access the channel.
func (s *Store) GetAttachment(
	ctx context.Context,
	orgID, userID string,
	isAdmin bool,
	channelID, attachmentID string,
) (*ChannelAttachment, string, error) {
	ok, err := s.CanAccess(ctx, orgID, userID, isAdmin, channelID)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "", errNotFound("no such channel")
	}
	var att ChannelAttachment
	var storageKey string
	err = s.pool.QueryRow(ctx,
		`SELECT id::text, filename, content_type, size_bytes, storage_key
		 FROM channel_attachments
		 WHERE id = $1 AND org_id = $2 AND channel_id = $3`,
		attachmentID, orgID, channelID,
	).Scan(&att.ID, &att.Filename, &att.ContentType, &att.SizeBytes, &storageKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, "", errNotFound("no such attachment")
	}
	if err != nil {
		return nil, "", err
	}
	att.URL = channelAttachmentURL(channelID, att.ID)
	return &att, storageKey, nil
}

// PostMessage appends a message (or thread reply when parentMessageID is non-empty) to a Channel
// (idempotent on clientMsgID), binds any matching unattached attachmentIDs, allocates the next
// sequence number under a row lock, advances the author's read marker, and publishes notifications.
func (s *Store) PostMessage(ctx context.Context, orgID, userID string, isAdmin bool, channelID, body, clientMsgID, parentMessageID string, attachmentIDs []string) (*ChannelMessage, bool, error) {
	body = strings.TrimSpace(body)
	var cleanAttachmentIDs []string
	if len(attachmentIDs) > 0 {
		seen := make(map[string]struct{}, len(attachmentIDs))
		for _, raw := range attachmentIDs {
			aid := strings.TrimSpace(raw)
			if aid == "" {
				continue
			}
			if !crypto.IsUUID(aid) {
				return nil, false, errBadRequest("invalid attachment_id")
			}
			if _, dup := seen[aid]; dup {
				continue
			}
			seen[aid] = struct{}{}
			cleanAttachmentIDs = append(cleanAttachmentIDs, aid)
		}
	}
	if body == "" && len(cleanAttachmentIDs) == 0 {
		return nil, false, errBadRequest("message body or attachments required")
	}
	if utf8.RuneCountInString(body) > maxMessageBodyRunes {
		return nil, false, errBadRequest("message body is too long")
	}

	clientMsgID = strings.TrimSpace(clientMsgID)
	var clientMsgPtr *string
	if clientMsgID != "" {
		clientMsgPtr = &clientMsgID
	}

	parentMessageID = strings.TrimSpace(parentMessageID)
	var parentMsgPtr *string
	if parentMessageID != "" {
		if !crypto.IsUUID(parentMessageID) {
			return nil, false, errBadRequest("invalid parent_message_id")
		}
		parentMsgPtr = &parentMessageID
	}

	var result ChannelMessage
	var created bool

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ownerID, visibility string
		var archived, isShared, hasEditGrant bool
		err := tx.QueryRow(ctx,
			`SELECT c.owner_user_id::text,
			        c.visibility,
			        c.archived,
			        `+channelSharedSQL+` AS is_shared,
			        EXISTS (
			          SELECT 1 FROM channel_access g
			          WHERE g.channel_id = c.id AND g.level = 'edit' AND (
			            g.user_id = $2
			            OR (g.team_id IS NOT NULL AND EXISTS (
			              SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $2
			            ))
			          )
			        ) AS has_edit
			 FROM channels c
			 WHERE c.org_id = $1 AND c.id = $4 AND c.deleted_at IS NULL AND `+channelVisibleToCallerSQL+`
			 FOR UPDATE`,
			orgID, userID, isAdmin, channelID,
		).Scan(&ownerID, &visibility, &archived, &isShared, &hasEditGrant)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such channel")
		}
		if err != nil {
			return err
		}
		if archived {
			return errBadRequest("channel is archived")
		}
		canPost := ownerID == userID || (isAdmin && isShared) || hasEditGrant || visibility == "org"
		if !canPost {
			return errForbidden("you do not have permission to post in this channel")
		}

		if parentMsgPtr != nil {
			var parentOfParent *string
			err := tx.QueryRow(ctx,
				`SELECT parent_message_id::text FROM channel_messages WHERE id = $1 AND channel_id = $2`,
				*parentMsgPtr, channelID,
			).Scan(&parentOfParent)
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such parent message")
			}
			if err != nil {
				return err
			}
			if parentOfParent != nil {
				return errBadRequest("cannot reply to a thread reply")
			}
		}

		if clientMsgPtr != nil {
			existing, err := scanChannelMessage(tx.QueryRow(ctx,
				`SELECT id::text, channel_id::text, seq, author_user_id::text, author_profile_id::text, author_label, author_avatar_url, body, parent_message_id::text, created_at
				 FROM channel_messages
				 WHERE channel_id = $1 AND client_msg_id = $2`,
				channelID, *clientMsgPtr,
			))
			if err == nil {
				attRows, err := tx.Query(ctx,
					`SELECT id::text, filename, content_type, size_bytes
					 FROM channel_attachments
					 WHERE channel_id = $1 AND message_id = $2
					 ORDER BY created_at ASC, id ASC`,
					channelID, existing.ID,
				)
				if err != nil {
					return err
				}
				for attRows.Next() {
					var att ChannelAttachment
					if err := attRows.Scan(&att.ID, &att.Filename, &att.ContentType, &att.SizeBytes); err != nil {
						attRows.Close()
						return err
					}
					att.URL = channelAttachmentURL(channelID, att.ID)
					existing.Attachments = append(existing.Attachments, att)
				}
				if err := attRows.Err(); err != nil {
					attRows.Close()
					return err
				}
				attRows.Close()
				result = existing
				created = false
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}

		var authorLabel string
		var authorAvatarURL *string
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(NULLIF(display_name, ''), email), avatar_url
			 FROM users WHERE id = $1 AND org_id = $2`,
			userID, orgID,
		).Scan(&authorLabel, &authorAvatarURL); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such user")
			}
			return err
		}

		var nextSeq int64
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(MAX(seq), 0) + 1 FROM channel_messages WHERE channel_id = $1`,
			channelID,
		).Scan(&nextSeq); err != nil {
			return err
		}

		msgID := crypto.UUIDv7()
		msg, err := scanChannelMessage(tx.QueryRow(ctx,
			`INSERT INTO channel_messages (id, channel_id, seq, author_user_id, author_label, author_avatar_url, body, client_msg_id, parent_message_id)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			 RETURNING id::text, channel_id::text, seq, author_user_id::text, author_profile_id::text, author_label, author_avatar_url, body, parent_message_id::text, created_at`,
			msgID, channelID, nextSeq, userID, authorLabel, authorAvatarURL, body, clientMsgPtr, parentMsgPtr,
		))
		if err != nil {
			return err
		}

		if len(cleanAttachmentIDs) > 0 {
			attRows, err := tx.Query(ctx,
				`WITH updated AS (
					UPDATE channel_attachments
					SET message_id = $1
					WHERE org_id = $2
					  AND channel_id = $3
					  AND message_id IS NULL
					  AND id = ANY($4::uuid[])
					RETURNING id::text, filename, content_type, size_bytes, created_at
				)
				SELECT id, filename, content_type, size_bytes
				FROM updated
				ORDER BY created_at ASC, id ASC`,
				msg.ID, orgID, channelID, cleanAttachmentIDs,
			)
			if err != nil {
				return err
			}
			for attRows.Next() {
				var att ChannelAttachment
				if err := attRows.Scan(&att.ID, &att.Filename, &att.ContentType, &att.SizeBytes); err != nil {
					attRows.Close()
					return err
				}
				att.URL = channelAttachmentURL(channelID, att.ID)
				msg.Attachments = append(msg.Attachments, att)
			}
			if err := attRows.Err(); err != nil {
				attRows.Close()
				return err
			}
			attRows.Close()
			if body == "" && len(msg.Attachments) == 0 {
				return errBadRequest("no valid attachments found")
			}
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO channel_read_markers (channel_id, user_id, last_read_seq, updated_at)
			 VALUES ($1, $2, $3, now())
			 ON CONFLICT (channel_id, user_id)
			 DO UPDATE SET last_read_seq = GREATEST(channel_read_markers.last_read_seq, EXCLUDED.last_read_seq),
			               updated_at = now()`,
			channelID, userID, nextSeq,
		); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx,
			`UPDATE channels SET updated_at = now() WHERE id = $1`,
			channelID,
		); err != nil {
			return err
		}

		if err := notifyChannelMessagesTx(ctx, tx, orgID, channelID, nextSeq); err != nil {
			return err
		}

		result = msg
		created = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return &result, created, nil
}

// MarkRead monotonically advances the caller's read marker for a Channel and notifies guild_channels.
func (s *Store) MarkRead(ctx context.Context, orgID, userID string, isAdmin bool, channelID string, seq int64) error {
	if seq < 0 {
		return errBadRequest("seq must be non-negative")
	}
	ok, err := s.CanAccess(ctx, orgID, userID, isAdmin, channelID)
	if err != nil {
		return err
	}
	if !ok {
		return errNotFound("no such channel")
	}

	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`INSERT INTO channel_read_markers (channel_id, user_id, last_read_seq, updated_at)
			 VALUES ($1, $2, $3, now())
			 ON CONFLICT (channel_id, user_id)
			 DO UPDATE SET last_read_seq = GREATEST(channel_read_markers.last_read_seq, EXCLUDED.last_read_seq),
			               updated_at = now()`,
			channelID, userID, seq,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE channel_mentions cm
			 SET read_at = now()
			 FROM channel_messages m
			 WHERE cm.message_id = m.id
			   AND cm.org_id = $1
			   AND cm.mentioned_user_id = $2
			   AND cm.channel_id = $3
			   AND cm.read_at IS NULL
			   AND m.seq <= $4`,
			orgID, userID, channelID, seq,
		); err != nil {
			return err
		}
		return notifyChannelsTx(ctx, tx, map[string]any{
			"org_id":     orgID,
			"user_id":    userID,
			"channel_id": channelID,
			"action":     "read",
		})
	})
}

// CanAccess reports whether (userID, isAdmin) can view channelID within orgID.
func (s *Store) CanAccess(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) (bool, error) {
	var allowed bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM channels c
			WHERE c.org_id = $1 AND c.id = $4 AND c.deleted_at IS NULL AND `+channelVisibleToCallerSQL+`
		)`,
		orgID, userID, isAdmin, channelID,
	).Scan(&allowed)
	return allowed, err
}

// ListMembers returns every active org user who has access to channelID, ordered by owner first
// and then LOWER(label) ASC.
func (s *Store) ListMembers(ctx context.Context, orgID, userID string, isAdmin bool, channelID string) ([]ChannelMember, error) {
	ok, err := s.CanAccess(ctx, orgID, userID, isAdmin, channelID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errNotFound("no such channel")
	}

	var ownerID, visibility string
	var isShared bool
	err = s.pool.QueryRow(ctx,
		`SELECT c.owner_user_id::text, c.visibility, `+channelSharedSQL+` AS is_shared
		 FROM channels c
		 WHERE c.org_id = $1 AND c.id = $2 AND c.deleted_at IS NULL`,
		orgID, channelID,
	).Scan(&ownerID, &visibility, &isShared)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such channel")
	}
	if err != nil {
		return nil, err
	}

	var rows pgx.Rows
	switch {
	case visibility == "org":
		rows, err = s.pool.Query(ctx,
			`SELECT
				u.id::text,
				COALESCE(NULLIF(u.display_name, ''), u.email, '') AS label,
				u.email,
				u.avatar_url,
				CASE
					WHEN u.id = $3::uuid THEN 'owner'
					WHEN u.role = 'admin' THEN 'edit'
					WHEN EXISTS (
						SELECT 1 FROM channel_access g
						WHERE g.channel_id = $2 AND g.level = 'edit' AND (
							g.user_id = u.id
							OR (g.team_id IS NOT NULL AND EXISTS (
								SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = u.id
							))
						)
					) THEN 'edit'
					ELSE 'read'
				END AS access_level
			 FROM users u
			 WHERE u.org_id = $1 AND u.active = true
			 ORDER BY (CASE WHEN u.id = $3::uuid THEN 0 ELSE 1 END) ASC,
			          LOWER(COALESCE(NULLIF(u.display_name, ''), u.email, '')) ASC,
			          u.id ASC`,
			orgID, channelID, ownerID,
		)
	case !isShared:
		rows, err = s.pool.Query(ctx,
			`SELECT
				u.id::text,
				COALESCE(NULLIF(u.display_name, ''), u.email, '') AS label,
				u.email,
				u.avatar_url,
				'owner' AS access_level
			 FROM users u
			 WHERE u.org_id = $1 AND u.id = $2::uuid AND u.active = true`,
			orgID, ownerID,
		)
	default:
		rows, err = s.pool.Query(ctx,
			`SELECT
				u.id::text,
				COALESCE(NULLIF(u.display_name, ''), u.email, '') AS label,
				u.email,
				u.avatar_url,
				CASE
					WHEN u.id = $3::uuid THEN 'owner'
					WHEN u.role = 'admin' THEN 'edit'
					WHEN EXISTS (
						SELECT 1 FROM channel_access g
						WHERE g.channel_id = $2 AND g.level = 'edit' AND (
							g.user_id = u.id
							OR (g.team_id IS NOT NULL AND EXISTS (
								SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = u.id
							))
						)
					) THEN 'edit'
					ELSE 'read'
				END AS access_level
			 FROM users u
			 WHERE u.org_id = $1
			   AND u.active = true
			   AND (
			     u.id = $3::uuid
			     OR u.role = 'admin'
			     OR EXISTS (
			       SELECT 1 FROM channel_access g
			       WHERE g.channel_id = $2 AND (
			         g.user_id = u.id
			         OR (g.team_id IS NOT NULL AND EXISTS (
			           SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = u.id
			         ))
			       )
			     )
			   )
			 ORDER BY (CASE WHEN u.id = $3::uuid THEN 0 ELSE 1 END) ASC,
			          LOWER(COALESCE(NULLIF(u.display_name, ''), u.email, '')) ASC,
			          u.id ASC`,
			orgID, channelID, ownerID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ChannelMember, 0)
	for rows.Next() {
		var m ChannelMember
		if err := rows.Scan(&m.ID, &m.Label, &m.Email, &m.AvatarURL, &m.AccessLevel); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AuthorizedUserIDs returns the distinct user IDs in orgID who can view channelID (for hub fan-out).
func (s *Store) AuthorizedUserIDs(ctx context.Context, orgID, channelID string) ([]string, error) {
	var ownerID, visibility string
	var isShared bool
	err := s.pool.QueryRow(ctx,
		`SELECT c.owner_user_id::text, c.visibility, `+channelSharedSQL+` AS is_shared
		 FROM channels c
		 WHERE c.org_id = $1 AND c.id = $2 AND c.deleted_at IS NULL`,
		orgID, channelID,
	).Scan(&ownerID, &visibility, &isShared)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	if !isShared {
		return []string{ownerID}, nil
	}

	var rows pgx.Rows
	if visibility == "org" {
		rows, err = s.pool.Query(ctx,
			`SELECT id::text FROM users WHERE org_id = $1 ORDER BY id`,
			orgID,
		)
	} else {
		rows, err = s.pool.Query(ctx,
			`SELECT DISTINCT uid::text FROM (
				SELECT $3::uuid AS uid
				UNION
				SELECT ca.user_id AS uid
				FROM channel_access ca
				WHERE ca.channel_id = $2 AND ca.user_id IS NOT NULL
				UNION
				SELECT tm.user_id AS uid
				FROM channel_access ca
				JOIN team_members tm ON tm.team_id = ca.team_id
				WHERE ca.channel_id = $2 AND ca.team_id IS NOT NULL
				UNION
				SELECT u.id AS uid
				FROM users u
				WHERE u.org_id = $1 AND u.role = 'admin'
			) authorized
			ORDER BY uid::text`,
			orgID, channelID, ownerID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]string, 0)
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		out = append(out, uid)
	}
	return out, rows.Err()
}

// PostAgentMessage appends a message authored by an org Work Profile (author_user_id = NULL,
// author_profile_id = profileID) into a Channel or thread, allocates the next sequence number,
// and emits guild_channel_messages so live subscribers receive it immediately.
func (s *Store) PostAgentMessage(ctx context.Context, orgID, channelID, parentMessageID, profileID, profileName, body string) (*ChannelMessage, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return nil, errBadRequest("message body is required")
	}
	if utf8.RuneCountInString(body) > maxMessageBodyRunes {
		runes := []rune(body)
		body = string(runes[:maxMessageBodyRunes])
	}
	profileName = strings.TrimSpace(profileName)
	if profileName == "" {
		profileName = "Agent"
	}
	var profileIDPtr *string
	if pid := strings.TrimSpace(profileID); pid != "" {
		if !crypto.IsUUID(pid) {
			return nil, errBadRequest("invalid profile_id")
		}
		profileIDPtr = &pid
	}

	parentMessageID = strings.TrimSpace(parentMessageID)
	var parentMsgPtr *string
	if parentMessageID != "" {
		if !crypto.IsUUID(parentMessageID) {
			return nil, errBadRequest("invalid parent_message_id")
		}
		parentMsgPtr = &parentMessageID
	}

	var result ChannelMessage
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT true FROM channels WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL FOR UPDATE`,
			orgID, channelID,
		).Scan(&exists); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such channel")
			}
			return err
		}

		if parentMsgPtr != nil {
			var parentOfParent *string
			err := tx.QueryRow(ctx,
				`SELECT parent_message_id::text FROM channel_messages WHERE id = $1 AND channel_id = $2`,
				*parentMsgPtr, channelID,
			).Scan(&parentOfParent)
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such parent message")
			}
			if err != nil {
				return err
			}
			if parentOfParent != nil {
				// Reply to the thread's root message rather than nesting a reply under a reply.
				root := *parentOfParent
				parentMsgPtr = &root
			}
		}

		var nextSeq int64
		if err := tx.QueryRow(ctx,
			`SELECT COALESCE(MAX(seq), 0) + 1 FROM channel_messages WHERE channel_id = $1`,
			channelID,
		).Scan(&nextSeq); err != nil {
			return err
		}

		msgID := crypto.UUIDv7()
		msg, err := scanChannelMessage(tx.QueryRow(ctx,
			`INSERT INTO channel_messages (id, channel_id, seq, author_user_id, author_profile_id, author_label, author_avatar_url, body, parent_message_id)
			 VALUES ($1, $2, $3, NULL, $4, $5, NULL, $6, $7)
			 RETURNING id::text, channel_id::text, seq, author_user_id::text, author_profile_id::text, author_label, author_avatar_url, body, parent_message_id::text, created_at`,
			msgID, channelID, nextSeq, profileIDPtr, profileName, body, parentMsgPtr,
		))
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx,
			`UPDATE channels SET updated_at = now() WHERE id = $1`,
			channelID,
		); err != nil {
			return err
		}

		if err := notifyChannelMessagesTx(ctx, tx, orgID, channelID, nextSeq); err != nil {
			return err
		}

		result = msg
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// RecordMentions parses @Name tokens in body, matches active channel members excluding authorUserID,
// inserts rows into channel_mentions, and returns the mentioned user IDs.
func (s *Store) RecordMentions(ctx context.Context, orgID, channelID, messageID, authorUserID, body string) ([]string, error) {
	if !strings.Contains(body, "@") {
		return nil, nil
	}
	members, err := s.listActiveChannelMembers(ctx, orgID, channelID)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return nil, nil
	}

	broadcast := bodyMentionsToken(body, "channel") || bodyMentionsToken(body, "here")
	structuredPersonIDs := extractStructuredMentionIDs(body, "person")
	mentioned := make([]string, 0)
	seen := make(map[string]struct{})
	for _, m := range members {
		if m.ID == authorUserID {
			continue
		}
		if _, dup := seen[m.ID]; dup {
			continue
		}
		_, matchedByID := structuredPersonIDs[m.ID]
		if broadcast || matchedByID || memberMatchesMention(body, m) {
			seen[m.ID] = struct{}{}
			mentioned = append(mentioned, m.ID)
		}
	}
	if len(mentioned) == 0 {
		return nil, nil
	}

	inserted := make([]string, 0, len(mentioned))
	for _, uid := range mentioned {
		tag, err := s.pool.Exec(ctx,
			`INSERT INTO channel_mentions (org_id, channel_id, message_id, mentioned_user_id)
			 VALUES ($1, $2, $3, $4)
			 ON CONFLICT (message_id, mentioned_user_id) DO NOTHING`,
			orgID, channelID, messageID, uid,
		)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() > 0 {
			inserted = append(inserted, uid)
		}
	}
	if len(inserted) > 0 {
		notifyChannelMentions(ctx, s.pool, orgID, inserted)
	}
	return inserted, nil
}

func memberMatchesMention(body string, m ChannelMember) bool {
	if bodyMentionsToken(body, m.Label) {
		return true
	}
	if at := strings.IndexByte(m.Email, '@'); at > 0 {
		if bodyMentionsToken(body, m.Email[:at]) {
			return true
		}
	}
	// Also match first whitespace-separated token of label (e.g. "@Alice" for "Alice Smith").
	if parts := strings.Fields(m.Label); len(parts) > 1 && len(parts[0]) >= 2 {
		if bodyMentionsToken(body, parts[0]) {
			return true
		}
	}
	return false
}

func (s *Store) listActiveChannelMembers(ctx context.Context, orgID, channelID string) ([]ChannelMember, error) {
	var ownerID, visibility string
	var isShared bool
	err := s.pool.QueryRow(ctx,
		`SELECT c.owner_user_id::text, c.visibility, `+channelSharedSQL+` AS is_shared
		 FROM channels c
		 WHERE c.org_id = $1 AND c.id = $2 AND c.deleted_at IS NULL`,
		orgID, channelID,
	).Scan(&ownerID, &visibility, &isShared)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	var rows pgx.Rows
	switch {
	case visibility == "org":
		rows, err = s.pool.Query(ctx,
			`SELECT u.id::text, COALESCE(NULLIF(u.display_name, ''), u.email, ''), u.email, u.avatar_url
			 FROM users u
			 WHERE u.org_id = $1 AND u.active = true`,
			orgID,
		)
	case !isShared:
		rows, err = s.pool.Query(ctx,
			`SELECT u.id::text, COALESCE(NULLIF(u.display_name, ''), u.email, ''), u.email, u.avatar_url
			 FROM users u
			 WHERE u.org_id = $1 AND u.id = $2::uuid AND u.active = true`,
			orgID, ownerID,
		)
	default:
		rows, err = s.pool.Query(ctx,
			`SELECT u.id::text, COALESCE(NULLIF(u.display_name, ''), u.email, ''), u.email, u.avatar_url
			 FROM users u
			 WHERE u.org_id = $1
			   AND u.active = true
			   AND (
			     u.id = $3::uuid
			     OR u.role = 'admin'
			     OR EXISTS (
			       SELECT 1 FROM channel_access g
			       WHERE g.channel_id = $2 AND (
			         g.user_id = u.id
			         OR (g.team_id IS NOT NULL AND EXISTS (
			           SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = u.id
			         ))
			       )
			     )
			   )`,
			orgID, channelID, ownerID,
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ChannelMember, 0)
	for rows.Next() {
		var m ChannelMember
		if err := rows.Scan(&m.ID, &m.Label, &m.Email, &m.AvatarURL); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ListUnreadMentions returns unread channel @mentions for userID in orgID, newest first.
func (s *Store) ListUnreadMentions(ctx context.Context, orgID, userID string) ([]ChannelMention, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT cm.id::text,
		        cm.channel_id::text,
		        c.name,
		        cm.message_id::text,
		        m.parent_message_id::text,
		        m.author_label,
		        LEFT(m.body, 200) AS excerpt,
		        cm.created_at
		 FROM channel_mentions cm
		 JOIN channels c ON c.id = cm.channel_id AND c.deleted_at IS NULL
		 JOIN channel_messages m ON m.id = cm.message_id
		 WHERE cm.org_id = $1
		   AND cm.mentioned_user_id = $2
		   AND cm.read_at IS NULL
		   AND (
		     c.owner_user_id = $2::uuid
		     OR c.visibility = 'org'
		     OR EXISTS (SELECT 1 FROM users u WHERE u.id = $2::uuid AND u.org_id = $1::uuid AND u.role = 'admin')
		     OR EXISTS (
		       SELECT 1 FROM channel_access ca
		       WHERE ca.channel_id = c.id AND (
		         ca.user_id = $2::uuid
		         OR (ca.team_id IS NOT NULL AND EXISTS (
		           SELECT 1 FROM team_members tm WHERE tm.team_id = ca.team_id AND tm.user_id = $2::uuid
		         ))
		       )
		     )
		   )
		 ORDER BY cm.created_at DESC
		 LIMIT 100`,
		orgID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ChannelMention, 0)
	for rows.Next() {
		var item ChannelMention
		if err := rows.Scan(
			&item.ID,
			&item.ChannelID,
			&item.ChannelName,
			&item.MessageID,
			&item.ParentMessageID,
			&item.AuthorLabel,
			&item.Excerpt,
			&item.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// MarkChannelMentionsRead marks all unread @mentions for userID in channelID as read.
func (s *Store) MarkChannelMentionsRead(ctx context.Context, orgID, userID, channelID string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE channel_mentions
		 SET read_at = now()
		 WHERE org_id = $1 AND mentioned_user_id = $2 AND channel_id = $3 AND read_at IS NULL`,
		orgID, userID, channelID,
	)
	return err
}

// GetChannelMeta returns a channel's name and topic for internal dispatch and notification formatting.
func (s *Store) GetChannelMeta(ctx context.Context, orgID, channelID string) (string, string, error) {
	var name, topic string
	err := s.pool.QueryRow(ctx,
		`SELECT name, topic FROM channels WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL`,
		orgID, channelID,
	).Scan(&name, &topic)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", errNotFound("no such channel")
	}
	return name, topic, err
}

// IsChannelOrgVisible reports whether channelID is an active org-visible channel.
func (s *Store) IsChannelOrgVisible(ctx context.Context, orgID, channelID string) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(channelID) {
		return false
	}
	var ok bool
	_ = s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM channels WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL AND visibility = 'org')`,
		orgID, channelID,
	).Scan(&ok)
	return ok
}

// GetMessageByID loads a single channel message by ID.
func (s *Store) GetMessageByID(ctx context.Context, channelID, messageID string) (*ChannelMessage, error) {
	msg, err := scanChannelMessage(s.pool.QueryRow(ctx,
		`SELECT id::text, channel_id::text, seq, author_user_id::text, author_profile_id::text, author_label, author_avatar_url, body, parent_message_id::text, created_at
		 FROM channel_messages
		 WHERE channel_id = $1 AND id = $2`,
		channelID, messageID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such message")
	}
	if err != nil {
		return nil, err
	}
	return &msg, nil
}

// ListRecentTopLevelMessages returns up to limit recent top-level messages in chronological order
// for a non-deleted channel belonging to orgID.
func (s *Store) ListRecentTopLevelMessages(ctx context.Context, orgID, channelID string, limit int) ([]ChannelMessage, error) {
	if limit <= 0 {
		limit = 15
	}
	rows, err := s.pool.Query(ctx,
		`SELECT cm.id::text, cm.channel_id::text, cm.seq, cm.author_user_id::text, cm.author_profile_id::text, cm.author_label, cm.author_avatar_url, cm.body, cm.parent_message_id::text, cm.created_at
		 FROM channel_messages cm
		 JOIN channels c ON c.id = cm.channel_id
		 WHERE c.org_id = $1 AND c.deleted_at IS NULL
		   AND cm.channel_id = $2 AND cm.parent_message_id IS NULL
		 ORDER BY cm.seq DESC
		 LIMIT $3`,
		orgID, channelID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := make([]ChannelMessage, 0, limit)
	for rows.Next() {
		m, err := scanChannelMessage(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

// ListAllThreadReplies returns up to limit replies in a thread in chronological order
// for a non-deleted channel belonging to orgID.
func (s *Store) ListAllThreadReplies(ctx context.Context, orgID, channelID, parentMessageID string, limit int) ([]ChannelMessage, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx,
		`SELECT cm.id::text, cm.channel_id::text, cm.seq, cm.author_user_id::text, cm.author_profile_id::text, cm.author_label, cm.author_avatar_url, cm.body, cm.parent_message_id::text, cm.created_at
		 FROM channel_messages cm
		 JOIN channels c ON c.id = cm.channel_id
		 WHERE c.org_id = $1 AND c.deleted_at IS NULL
		   AND cm.channel_id = $2 AND cm.parent_message_id = $3
		 ORDER BY cm.seq DESC
		 LIMIT $4`,
		orgID, channelID, parentMessageID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	msgs := make([]ChannelMessage, 0, limit)
	for rows.Next() {
		m, err := scanChannelMessage(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs, nil
}

// CanUserAccessProfile verifies that (userID, isAdmin) in orgID is permitted to use
// the target Work Profile (enforcing org scoping, swarm/instance ownership, and profiles.allowed_teams).
func (s *Store) CanUserAccessProfile(ctx context.Context, orgID, userID string, isAdmin bool, profileID, profileSlug string) error {
	profileID = strings.TrimSpace(profileID)
	profileSlug = strings.TrimSpace(profileSlug)
	var allowedTeams []string
	var swarmOwner string
	var swarmInstanceID string
	var err error
	switch {
	case profileID != "":
		if !crypto.IsUUID(profileID) {
			return errBadRequest("invalid profile id")
		}
		err = s.pool.QueryRow(ctx,
			`SELECT COALESCE(p.allowed_teams, '{}'), COALESCE(sw.owner_user_id::text, ''), COALESCE(p.swarm_instance_id::text, '')
			 FROM profiles p
			 LEFT JOIN agent_swarms sw ON sw.id = p.swarm_id
			 WHERE p.org_id = $1 AND p.id = $2`,
			orgID, profileID,
		).Scan(&allowedTeams, &swarmOwner, &swarmInstanceID)
	case profileSlug != "":
		err = s.pool.QueryRow(ctx,
			`SELECT COALESCE(allowed_teams, '{}'), '', '' FROM profiles WHERE org_id = $1 AND swarm_id IS NULL AND swarm_instance_id IS NULL AND slug = $2`,
			orgID, profileSlug,
		).Scan(&allowedTeams, &swarmOwner, &swarmInstanceID)
	default:
		return errBadRequest("profile id or slug is required")
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound("no such profile")
	}
	if err != nil {
		return err
	}
	if swarmInstanceID != "" {
		_, aErr := s.CheckSwarmInstanceAccess(ctx, orgID, userID, isAdmin, swarmInstanceID, false)
		return aErr
	}
	if swarmOwner != "" && swarmOwner != userID {
		return errNotFound("no such profile")
	}
	if isAdmin || len(allowedTeams) == 0 {
		return nil
	}
	cleanedAllowed := make([]string, 0, len(allowedTeams))
	for _, t := range allowedTeams {
		if c := strings.TrimSpace(t); c != "" {
			cleanedAllowed = append(cleanedAllowed, c)
		}
	}
	if len(cleanedAllowed) == 0 {
		return nil
	}
	if !crypto.IsUUID(userID) {
		return errForbidden("you do not have permission to use this profile")
	}
	rows, err := s.pool.Query(ctx,
		`SELECT t.name
		 FROM teams t
		 JOIN team_members tm ON tm.team_id = t.id
		 WHERE tm.user_id = $1::uuid AND t.org_id = $2::uuid`,
		userID, orgID,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var teamName string
		if err := rows.Scan(&teamName); err != nil {
			return err
		}
		teamName = strings.TrimSpace(teamName)
		for _, req := range cleanedAllowed {
			if strings.EqualFold(teamName, req) {
				return nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return errForbidden("you do not have permission to use this profile")
}
