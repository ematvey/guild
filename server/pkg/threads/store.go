package threads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	// ThreadStateEventLimit is the default tail window size for ThreadState snapshots.
	// ThreadStateByteBudget still caps the serialized frame size.
	ThreadStateEventLimit = 500
	// ThreadStateByteBudget bounds serialized event bytes in a ThreadState frame.
	ThreadStateByteBudget = 512 * 1024
	// SessionRestoredSummary is the canonical durable event summary on Session replacement.
	SessionRestoredSummary = "Session was restored from transcript"
	// SidebarUngroupedInitialLimit bounds the initial ungrouped active threads pushed over WS.
	SidebarUngroupedInitialLimit = 30
	// SidebarProjectInitialLimit bounds the initial active threads per project pushed over WS.
	SidebarProjectInitialLimit = 5
	// SidebarArchivedInitialLimit bounds the initial archived threads pushed over WS.
	SidebarArchivedInitialLimit = 30
	// MaxListChatsLimit caps a single REST thread list page.
	MaxListChatsLimit = 100
)

// Store manages Threads, durable events, Turn commands, attachments, tool artifacts,
// context occupancy, and PostgreSQL usage events.
type Store struct {
	pool   *pgxpool.Pool
	online OnlineChecker
}

// NewStore creates a threads Store backed by pool.
func NewStore(pool *pgxpool.Pool, online OnlineChecker) *Store {
	return &Store{pool: pool, online: online}
}

// Pool exposes the underlying pgxpool for coordinated transactions.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// SetOnlineChecker sets or updates the paired-Machine presence checker.
func (s *Store) SetOnlineChecker(online OnlineChecker) { s.online = online }

// CreateChat inserts a new Thread row and notifies workspace listeners.
func (s *Store) CreateChat(ctx context.Context, orgID, userID string, title *string, projectID *string) (*ChatRow, error) {
	id := crypto.UUIDv7()
	var cleanTitle *string
	if title != nil {
		if t := strings.TrimSpace(*title); t != "" {
			cleanTitle = &t
		}
	}

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if projectID != nil && *projectID != "" {
			err := tx.QueryRow(ctx,
				`SELECT p.user_id::text
				 FROM projects p
				 WHERE p.id = $1 AND p.org_id = $2 AND p.archived_at IS NULL
				   AND (
				     p.user_id = $3
				     OR p.visibility = 'org'
				     OR EXISTS (
				       SELECT 1 FROM project_access g
				       WHERE g.project_id = p.id AND (
				         g.user_id = $3
				         OR (g.team_id IS NOT NULL AND EXISTS (
				           SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3
				         ))
				       )
				     )
				   )`,
				*projectID, orgID, userID,
			).Scan(new(string))
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound("no such project")
			}
			if err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx,
			`INSERT INTO chats (id, org_id, user_id, title, project_id, machine_id, machine_label)
			 VALUES ($1, $2, $3, $4, $5, NULL, NULL)`,
			id, orgID, userID, cleanTitle, projectID,
		); err != nil {
			return err
		}
		return notifyWorkspaceTx(ctx, tx, orgID, userID, []string{"chats"})
	})
	if err != nil {
		return nil, err
	}
	return s.GetChatListRow(ctx, orgID, userID, id)
}

// CreateInternalChat inserts a new internal Thread row (internal = TRUE) without
// notifying workspace sidebar listeners.
func (s *Store) CreateInternalChat(ctx context.Context, orgID, userID, title string, profileID *string) (*ChatRow, error) {
	id := crypto.UUIDv7()
	cleanTitle := strings.TrimSpace(title)
	var cleanProfileID *string
	if profileID != nil {
		if p := strings.TrimSpace(*profileID); p != "" {
			cleanProfileID = &p
		}
	}

	if _, err := s.pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, internal, profile_id, machine_id, machine_label)
		 VALUES ($1, $2, $3, NULLIF($4, ''), TRUE, $5, NULL, NULL)`,
		id, orgID, userID, cleanTitle, cleanProfileID,
	); err != nil {
		return nil, err
	}
	return s.GetChatListRow(ctx, orgID, userID, id)
}

// GetChat checks that chatID exists in orgID and is readable by user (owner, org admin,
// or non-admin org member when row.Internal is true and linked to a visible task, swarm
// member, or channel record in orgID).
func (s *Store) GetChat(ctx context.Context, orgID, chatID string, user *auth.User) (*ChatRow, error) {
	row, err := s.loadChatRow(ctx, orgID, user.ID, chatID, true, false)
	if err != nil {
		return nil, err
	}
	if user.Role != "admin" {
		if row.Internal && s.isLinkedInternalChat(ctx, orgID, chatID) {
			if !s.canReadLinkedInternalChat(ctx, orgID, chatID, user.ID) {
				return nil, ErrNotFound("no such thread")
			}
		} else if row.UserID != user.ID {
			return nil, ErrNotFound("no such thread")
		}
	}
	return row, nil
}

// isLinkedInternalChat reports whether chatID (or any ancestor execution chat
// via parent_chat_id) is a non-singleton internal execution chat bound to a
// task, swarm member, channel comment, or channel thread subscription whose
// current resource ACLs govern access even for the member who originally
// triggered the execution.
func (s *Store) isLinkedInternalChat(ctx context.Context, orgID, chatID string) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(chatID) {
		return false
	}
	var linked bool
	err := s.pool.QueryRow(ctx, `
		WITH RECURSIVE ancestry AS (
			SELECT id, parent_chat_id, 0 AS depth
			FROM chats
			WHERE id = $1::uuid AND org_id = $2::uuid
			UNION ALL
			SELECT c.id, c.parent_chat_id, a.depth + 1
			FROM chats c
			JOIN ancestry a ON c.id = a.parent_chat_id
			WHERE c.org_id = $2::uuid AND a.depth < 16
		)
		SELECT (
			NOT EXISTS (
				SELECT 1 FROM profiles p
				WHERE p.org_id = $2::uuid AND p.singleton_chat_id IN (SELECT id FROM ancestry)
			)
			AND (
				EXISTS (
					SELECT 1 FROM channel_tasks ct
					WHERE ct.org_id = $2::uuid AND ct.chat_id IN (SELECT id FROM ancestry)
				)
				OR EXISTS (
					SELECT 1 FROM swarm_peers sp
					JOIN swarm_instances si ON si.id = sp.instance_id
					WHERE si.org_id = $2::uuid AND sp.chat_id IN (SELECT id FROM ancestry)
				)
				OR EXISTS (
					SELECT 1 FROM task_execution_chats tec
					WHERE tec.org_id = $2::uuid AND tec.chat_id IN (SELECT id FROM ancestry)
				)
				OR EXISTS (
					SELECT 1 FROM thread_subscriptions ts
					WHERE ts.org_id = $2::uuid AND ts.chat_id IN (SELECT id FROM ancestry) AND ts.source = 'channel_thread'
				)
			)
		)`,
		chatID, orgID,
	).Scan(&linked)
	return err == nil && linked
}

// canReadLinkedInternalChat reports whether userID (a non-admin member in orgID)
// is authorized to read an internal execution thread (or descendant subagent
// thread) linked to a visible task, task swarm member, or channel subscription in orgID.
func (s *Store) canReadLinkedInternalChat(ctx context.Context, orgID, chatID, userID string) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(chatID) || !crypto.IsUUID(userID) {
		return false
	}
	var allowed bool
	err := s.pool.QueryRow(ctx, `
		WITH RECURSIVE ancestry AS (
			SELECT id, parent_chat_id, 0 AS depth
			FROM chats
			WHERE id = $1::uuid AND org_id = $2::uuid
			UNION ALL
			SELECT c.id, c.parent_chat_id, a.depth + 1
			FROM chats c
			JOIN ancestry a ON c.id = a.parent_chat_id
			WHERE c.org_id = $2::uuid AND a.depth < 16
		)
		SELECT (
			NOT EXISTS (
				SELECT 1
				FROM profiles p
				WHERE p.org_id = $2::uuid
				  AND p.singleton_chat_id IN (SELECT id FROM ancestry)
			)
			AND (
				EXISTS (
					SELECT 1
					FROM channel_tasks ct
					WHERE ct.org_id = $2::uuid
					  AND ct.deleted_at IS NULL
					  AND (
					    ct.chat_id IN (SELECT id FROM ancestry)
					    OR EXISTS (
					      SELECT 1 FROM swarm_peers sp
					      JOIN swarm_instances si ON si.id = sp.instance_id
					      WHERE si.org_id = $2::uuid
					        AND (si.id = ct.swarm_instance_id OR si.task_id = ct.id)
					        AND sp.chat_id IN (SELECT id FROM ancestry)
					    )
					    OR EXISTS (
					      SELECT 1 FROM task_execution_chats tec
					      WHERE tec.org_id = $2::uuid AND tec.task_id = ct.id AND tec.chat_id IN (SELECT id FROM ancestry)
					    )
					  )
					  AND (
					    CASE
					      WHEN ct.channel_id IS NOT NULL THEN EXISTS (
					        SELECT 1 FROM channels ch
					        WHERE ch.id = ct.channel_id AND ch.org_id = $2::uuid AND ch.deleted_at IS NULL
					          AND (
					            ch.owner_user_id = $3::uuid
					            OR ch.visibility = 'org'
					            OR EXISTS (
					              SELECT 1 FROM channel_access ca
					              WHERE ca.channel_id = ch.id AND (
					                ca.user_id = $3::uuid
					                OR (ca.team_id IS NOT NULL AND EXISTS (
					                  SELECT 1 FROM team_members tm WHERE tm.team_id = ca.team_id AND tm.user_id = $3::uuid
					                ))
					              )
					            )
					          )
					      )
					      WHEN ct.project_id IS NOT NULL THEN EXISTS (
					        SELECT 1 FROM projects p
					        WHERE p.id = ct.project_id AND p.org_id = $2::uuid AND p.archived_at IS NULL
					          AND (
					            p.user_id = $3::uuid
					            OR p.visibility = 'org'
					            OR EXISTS (
					              SELECT 1 FROM project_access pa
					              WHERE pa.project_id = p.id AND (
					                pa.user_id = $3::uuid
					                OR (pa.team_id IS NOT NULL AND EXISTS (
					                  SELECT 1 FROM team_members tm WHERE tm.team_id = pa.team_id AND tm.user_id = $3::uuid
					                ))
					              )
					            )
					          )
					      )
					      WHEN ct.board_id IS NOT NULL THEN EXISTS (
					        SELECT 1 FROM boards b WHERE b.id = ct.board_id AND b.org_id = $2::uuid
					      )
					      ELSE (
					        ct.created_by_user_id = $3::uuid
					        OR (ct.assignee_type = 'member' AND ct.assignee_id = $3::uuid)
					      )
					    END
					  )
				)
				OR EXISTS (
					SELECT 1
					FROM swarm_peers sp
					JOIN swarm_instances si ON si.id = sp.instance_id
					WHERE si.org_id = $2::uuid
					  AND NOT si.assigned
					  AND si.team_id IS NOT NULL
					  AND sp.chat_id IN (SELECT id FROM ancestry)
					  AND EXISTS (
					    SELECT 1 FROM team_members tm WHERE tm.team_id = si.team_id AND tm.user_id = $3::uuid
					  )
				)
				OR EXISTS (
					SELECT 1
					FROM thread_subscriptions ts
					JOIN channels ch
					  ON ts.source = 'channel_thread'
					 AND split_part(ts.external_id, ':', 1) ~ '^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
					 AND ch.id = split_part(ts.external_id, ':', 1)::uuid
					 AND ch.org_id = $2::uuid
					 AND ch.deleted_at IS NULL
					WHERE ts.org_id = $2::uuid
					  AND ts.chat_id IN (SELECT id FROM ancestry)
					  AND (
					    ch.owner_user_id = $3::uuid
					    OR ch.visibility = 'org'
					    OR EXISTS (
					      SELECT 1 FROM channel_access ca
					      WHERE ca.channel_id = ch.id AND (
					        ca.user_id = $3::uuid
					        OR (ca.team_id IS NOT NULL AND EXISTS (
					          SELECT 1 FROM team_members tm WHERE tm.team_id = ca.team_id AND tm.user_id = $3::uuid
					        ))
					      )
					    )
					  )
				)
			)
		)
	`, chatID, orgID, userID).Scan(&allowed)
	return err == nil && allowed
}

// GetOwnChat checks that chatID exists, is not deleted, and belongs to user.
// For linked internal execution chats (bound to a channel, task, or swarm),
// non-admin owners must also still satisfy the governing resource ACL.
func (s *Store) GetOwnChat(ctx context.Context, orgID, chatID string, user *auth.User) (*ChatRow, error) {
	row, err := s.loadChatRow(ctx, orgID, user.ID, chatID, false, false)
	if err != nil {
		return nil, err
	}
	if row.UserID != user.ID || row.Deleted {
		return nil, ErrNotFound("no such thread")
	}
	if row.Internal && user.Role != "admin" && s.isLinkedInternalChat(ctx, orgID, chatID) {
		if !s.canReadLinkedInternalChat(ctx, orgID, chatID, user.ID) {
			return nil, ErrNotFound("no such thread")
		}
	}
	return row, nil
}

// GetChatListRow loads a single Thread formatted as a ChatRow (including internal,
// child, and archived Threads for direct inspection).
func (s *Store) GetChatListRow(ctx context.Context, orgID, viewerUserID, chatID string) (*ChatRow, error) {
	return s.loadChatRow(ctx, orgID, viewerUserID, chatID, true, false)
}

// GetSidebarChatRow loads a single Thread formatted as a sidebar ChatRow iff it
// belongs in the viewer's active sidebar thread list (matching ListChats' filters).
// Internal, routine, subagent, archived, deleted, and non-owner Threads return (nil, nil).
func (s *Store) GetSidebarChatRow(ctx context.Context, orgID, viewerUserID, chatID string) (*ChatRow, error) {
	row, err := s.loadChatRow(ctx, orgID, viewerUserID, chatID, false, true)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == 404 {
			return nil, nil
		}
		return nil, err
	}
	return row, nil
}

// chatBlockedSQL derives whether a Thread is waiting on the Member for an
// unresolved approval request or an unanswered question on its active hosted Turn.
const chatBlockedSQL = `(EXISTS (
      SELECT 1 FROM thread_events e
      WHERE e.chat_id = c.id AND e.type = 'approval_request'
        AND e.created_at > now() - interval '10 minutes'
        AND NOT EXISTS (
          SELECT 1 FROM thread_events d
          WHERE d.chat_id = e.chat_id AND d.type = 'approval_decision'
            AND d.seq > e.seq AND d.payload->>'call_id' = e.payload->>'call_id')
    )
    OR (c.generating AND EXISTS (
      SELECT 1 FROM turn_commands tc
      JOIN thread_events turn_input ON turn_input.chat_id = tc.chat_id AND turn_input.id = tc.id
      JOIN thread_events q ON q.chat_id = tc.chat_id AND q.seq > turn_input.seq AND q.type = 'question_request'
      WHERE tc.chat_id = c.id AND tc.finished_at IS NULL AND tc.status = 'running'
        AND (tc.invocation_id LIKE 'inv_%' OR tc.invocation_id LIKE 'runtime:%' OR tc.invocation_id LIKE 'kagent:%' OR tc.runtime_run_id IS NOT NULL)
        AND NOT EXISTS (
          SELECT 1 FROM thread_events a
          WHERE a.chat_id = q.chat_id AND a.seq > q.seq AND a.type = 'question_answer'
            AND a.payload->>'request_id' = q.payload->>'request_id')
    ))) AS blocked`

// chatLastMessageJoinSQL resolves the latest non-empty user or assistant message
// snippet for sidebar hover previews using the (chat_id, seq DESC) index.
const chatLastMessageJoinSQL = `LEFT JOIN LATERAL (
		  SELECT
		    CASE WHEN e.type = 'user_message' THEN 'user' ELSE 'assistant' END AS role,
		    left(regexp_replace(trim(COALESCE(e.payload->>'text', e.payload->>'content', '')), '\s+', ' ', 'g'), 180) AS preview
		  FROM thread_events e
		  WHERE e.chat_id = c.id
		    AND e.type IN ('user_message', 'assistant_message')
		    AND trim(COALESCE(e.payload->>'text', e.payload->>'content', '')) <> ''
		  ORDER BY e.seq DESC
		  LIMIT 1
		) lm ON true`

func (s *Store) loadChatRow(ctx context.Context, orgID, viewerUserID, chatID string, includeDeleted, sidebarOnly bool) (*ChatRow, error) {
	extraClause := ""
	if sidebarOnly {
		extraClause = "AND c.user_id = $3 AND c.deleted_at IS NULL AND EXISTS (SELECT 1 FROM thread_supervision ts WHERE ts.chat_id=c.id AND ts.owner_kind='user') AND c.archived_at IS NULL"
	} else if !includeDeleted {
		extraClause = "AND c.deleted_at IS NULL"
	}
	query := fmt.Sprintf(`
		SELECT c.id::text, c.org_id::text, c.user_id::text, c.title, c.created_at,
		       c.machine_id, c.machine_label, c.generating,
		       c.project_id::text, p.name, NULL::text,
		       c.archived_at IS NOT NULL, c.deleted_at IS NOT NULL,
		       c.pinned_at, c.pin_rank,
		       c.kagent_agent, c.kagent_session_id,
		       c.type, COALESCE(c.internal, false),
		       COALESCE((SELECT MAX(e.created_at) FROM thread_events e WHERE e.chat_id = c.id), c.created_at),
		       NULLIF(lm.preview, ''), lm.role,
		       EXISTS (
		         SELECT 1 FROM thread_events e
		         WHERE e.chat_id = c.id AND e.type = 'assistant_message'
		           AND e.seq > COALESCE((SELECT r.last_read_seq FROM chat_reads r WHERE r.chat_id = c.id AND r.user_id = $3), 0)
		       ) AS unread,
		       %s
		FROM chats c
		LEFT JOIN projects p ON p.id = c.project_id
		%s
		WHERE c.id = $1 AND c.org_id = $2 %s
	`, chatBlockedSQL, chatLastMessageJoinSQL, extraClause)

	var r ChatRow
	var createdAt, lastActivity time.Time
	var pinnedAt *time.Time
	var unread bool
	err := s.pool.QueryRow(ctx, query, chatID, orgID, viewerUserID).Scan(
		&r.ID, &r.OrgID, &r.UserID, &r.Title, &createdAt,
		&r.MachineID, &r.MachineLabel, &r.Generating,
		&r.ProjectID, &r.ProjectName, &r.ProjectMachineLabel,
		&r.Archived, &r.Deleted, &pinnedAt, &r.PinRank,
		&r.KagentAgent, &r.KagentSessionID, &r.Type, &r.Internal,
		&lastActivity, &r.LastMessagePreview, &r.LastMessageRole, &unread, &r.Blocked,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such thread")
	}
	if err != nil {
		return nil, err
	}
	r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	r.LastActivityAt = lastActivity.UTC().Format(time.RFC3339Nano)
	if pinnedAt != nil {
		s := pinnedAt.UTC().Format(time.RFC3339Nano)
		r.PinnedAt = &s
	}
	r.Unread = unread && !r.Generating
	r.Working = r.Generating
	if r.MachineID != nil && *r.MachineID != "" && s.online != nil {
		r.MachineOnline = s.online.MachineOnline(*r.MachineID)
	}
	return &r, nil
}

// ListChatsOptions controls filtered, cursor-paginated thread listing.
type ListChatsOptions struct {
	Archived       bool
	ProjectID      string
	UngroupedOnly  bool
	Limit          int
	BeforeActivity *time.Time
	BeforeID       string
}

// ChatListCursor identifies the last row of a thread list page for keyset pagination.
type ChatListCursor struct {
	BeforeActivity string `json:"before_activity"`
	BeforeID       string `json:"before_id"`
}

// ChatListPage is one server-paginated slice of a member's threads.
type ChatListPage struct {
	Chats      []ChatRow
	HasMore    bool
	NextCursor *ChatListCursor
}

// SidebarChatsSnapshot is the bounded initial payload pushed over the member socket.
type SidebarChatsSnapshot struct {
	Chats          []ChatRow
	HasMore        bool
	ProjectHasMore []string
}

func (s *Store) scanChatRow(rows pgx.Rows, extra ...any) (ChatRow, error) {
	var r ChatRow
	var createdAt, lastActivity time.Time
	var pinnedAt *time.Time
	var unread bool
	dest := make([]any, 0, 24+len(extra))
	dest = append(dest,
		&r.ID, &r.OrgID, &r.UserID, &r.Title, &createdAt,
		&r.MachineID, &r.MachineLabel, &r.Generating,
		&r.ProjectID, &r.ProjectName, &r.ProjectMachineLabel,
		&r.Archived, &r.Deleted, &pinnedAt, &r.PinRank,
		&r.KagentAgent, &r.KagentSessionID, &r.Type, &r.Internal,
		&lastActivity, &r.LastMessagePreview, &r.LastMessageRole, &unread, &r.Blocked,
	)
	dest = append(dest, extra...)
	if err := rows.Scan(dest...); err != nil {
		return ChatRow{}, err
	}
	r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	r.LastActivityAt = lastActivity.UTC().Format(time.RFC3339Nano)
	if pinnedAt != nil {
		str := pinnedAt.UTC().Format(time.RFC3339Nano)
		r.PinnedAt = &str
	}
	r.Unread = unread && !r.Generating
	r.Working = r.Generating
	if r.MachineID != nil && *r.MachineID != "" && s.online != nil {
		r.MachineOnline = s.online.MachineOnline(*r.MachineID)
	}
	return r, nil
}

// ListSidebarChats returns the bounded initial active-thread snapshot for the sidebar:
// all pinned or generating threads, the newest ungroupedLimit ungrouped threads, and the
// newest perProjectLimit threads per project, together with exact has_more metadata.
func (s *Store) ListSidebarChats(ctx context.Context, orgID, userID string, ungroupedLimit, perProjectLimit int) (*SidebarChatsSnapshot, error) {
	if ungroupedLimit <= 0 {
		ungroupedLimit = SidebarUngroupedInitialLimit
	}
	if perProjectLimit <= 0 {
		perProjectLimit = SidebarProjectInitialLimit
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		WITH base AS (
		  SELECT c.id,
		         c.project_id,
		         c.pinned_at,
		         c.pin_rank,
		         c.generating,
		         COALESCE((SELECT MAX(e.created_at) FROM thread_events e WHERE e.chat_id = c.id), c.created_at) AS last_activity
		  FROM chats c
		  WHERE c.org_id = $1 AND c.user_id = $2
		    AND c.deleted_at IS NULL
		    AND EXISTS (SELECT 1 FROM thread_supervision ts WHERE ts.chat_id=c.id AND ts.owner_kind='user') AND c.archived_at IS NULL
		),
		ranked AS (
		  SELECT id, project_id, pinned_at, pin_rank, generating, last_activity,
		         ROW_NUMBER() OVER (PARTITION BY project_id ORDER BY last_activity DESC, id DESC) AS rn,
		         COUNT(*) OVER (PARTITION BY project_id) AS part_total
		  FROM base
		)
		SELECT c.id::text, c.org_id::text, c.user_id::text, c.title, c.created_at,
		       c.machine_id, c.machine_label, c.generating,
		       c.project_id::text, p.name, NULL::text,
		       c.archived_at IS NOT NULL, c.deleted_at IS NOT NULL,
		       c.pinned_at, c.pin_rank,
		       c.kagent_agent, c.kagent_session_id,
		       c.type, COALESCE(c.internal, false),
		       r.last_activity,
		       NULLIF(lm.preview, ''), lm.role,
		       EXISTS (
		         SELECT 1 FROM thread_events e
		         WHERE e.chat_id = c.id AND e.type = 'assistant_message'
		           AND e.seq > COALESCE((SELECT cr.last_read_seq FROM chat_reads cr WHERE cr.chat_id = c.id AND cr.user_id = $2), 0)
		       ) AS unread,
		       %s,
		       r.part_total
		FROM ranked r
		JOIN chats c ON c.id = r.id
		LEFT JOIN projects p ON p.id = c.project_id
		%s
		WHERE (r.project_id IS NULL AND r.rn <= $3)
		   OR (r.project_id IS NOT NULL AND r.rn <= $4)
		   OR r.pinned_at IS NOT NULL
		   OR r.generating = TRUE
		ORDER BY (c.pinned_at IS NOT NULL) DESC, c.pin_rank ASC NULLS FIRST, c.pinned_at DESC, r.last_activity DESC, c.id DESC
	`, chatBlockedSQL, chatLastMessageJoinSQL), orgID, userID, ungroupedLimit, perProjectLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ChatRow, 0)
	totalUngrouped := 0
	returnedUngrouped := 0
	totalByProject := make(map[string]int)
	returnedByProject := make(map[string]int)
	projectOrder := make([]string, 0)

	for rows.Next() {
		var partTotal int
		r, err := s.scanChatRow(rows, &partTotal)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
		if r.ProjectID == nil || *r.ProjectID == "" {
			totalUngrouped = partTotal
			returnedUngrouped++
		} else {
			pid := *r.ProjectID
			if _, seen := totalByProject[pid]; !seen {
				projectOrder = append(projectOrder, pid)
			}
			totalByProject[pid] = partTotal
			returnedByProject[pid]++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var projectHasMore []string
	for _, pid := range projectOrder {
		if totalByProject[pid] > returnedByProject[pid] {
			projectHasMore = append(projectHasMore, pid)
		}
	}
	return &SidebarChatsSnapshot{
		Chats:          out,
		HasMore:        totalUngrouped > returnedUngrouped,
		ProjectHasMore: projectHasMore,
	}, nil
}

// ListChatsPage lists a filtered, keyset-paginated page of non-deleted Threads for (orgID, userID).
// Rows are ordered by last_activity DESC, id DESC so keyset pagination stays stable as new messages arrive.
func (s *Store) ListChatsPage(ctx context.Context, orgID, userID string, opts ListChatsOptions) (*ChatListPage, error) {
	args := []any{orgID, userID}
	nextArg := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}

	var baseConds []string
	baseConds = append(baseConds,
		"c.org_id = $1",
		"c.user_id = $2",
		"c.deleted_at IS NULL",
		"EXISTS (SELECT 1 FROM thread_supervision ts WHERE ts.chat_id=c.id AND ts.owner_kind='user')",
	)
	if opts.Archived {
		baseConds = append(baseConds, "c.archived_at IS NOT NULL")
	} else {
		baseConds = append(baseConds, "c.archived_at IS NULL")
	}
	if opts.UngroupedOnly {
		baseConds = append(baseConds, "c.project_id IS NULL")
	} else if opts.ProjectID != "" {
		baseConds = append(baseConds, fmt.Sprintf("c.project_id = %s::uuid", nextArg(opts.ProjectID)))
	}

	cursorWhere := ""
	if opts.BeforeActivity != nil {
		tsArg := nextArg(opts.BeforeActivity.UTC())
		if opts.BeforeID != "" {
			idArg := nextArg(opts.BeforeID)
			cursorWhere = fmt.Sprintf("WHERE (b.last_activity < %s) OR (b.last_activity = %s AND b.id < %s::uuid)", tsArg, tsArg, idArg)
		} else {
			cursorWhere = fmt.Sprintf("WHERE b.last_activity < %s", tsArg)
		}
	}

	limit := opts.Limit
	if limit > MaxListChatsLimit {
		limit = MaxListChatsLimit
	}
	limitClause := ""
	if limit > 0 {
		limitClause = fmt.Sprintf("LIMIT %s", nextArg(limit+1))
	}

	query := fmt.Sprintf(`
		WITH base AS (
		  SELECT c.id,
		         COALESCE((SELECT MAX(e.created_at) FROM thread_events e WHERE e.chat_id = c.id), c.created_at) AS last_activity
		  FROM chats c
		  WHERE %s
		),
		page AS (
		  SELECT b.id, b.last_activity
		  FROM base b
		  %s
		  ORDER BY b.last_activity DESC, b.id DESC
		  %s
		)
		SELECT c.id::text, c.org_id::text, c.user_id::text, c.title, c.created_at,
		       c.machine_id, c.machine_label, c.generating,
		       c.project_id::text, p.name, NULL::text,
		       c.archived_at IS NOT NULL, c.deleted_at IS NOT NULL,
		       c.pinned_at, c.pin_rank,
		       c.kagent_agent, c.kagent_session_id,
		       c.type, COALESCE(c.internal, false),
		       pg.last_activity,
		       NULLIF(lm.preview, ''), lm.role,
		       EXISTS (
		         SELECT 1 FROM thread_events e
		         WHERE e.chat_id = c.id AND e.type = 'assistant_message'
		           AND e.seq > COALESCE((SELECT cr.last_read_seq FROM chat_reads cr WHERE cr.chat_id = c.id AND cr.user_id = $2), 0)
		       ) AS unread,
		       %s
		FROM page pg
		JOIN chats c ON c.id = pg.id
		LEFT JOIN projects p ON p.id = c.project_id
		%s
		ORDER BY pg.last_activity DESC, c.id DESC
	`, strings.Join(baseConds, " AND "), cursorWhere, limitClause, chatBlockedSQL, chatLastMessageJoinSQL)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ChatRow, 0)
	for rows.Next() {
		r, err := s.scanChatRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	hasMore := false
	if limit > 0 && len(out) > limit {
		hasMore = true
		out = out[:limit]
	}
	var nextCursor *ChatListCursor
	if hasMore && len(out) > 0 {
		last := out[len(out)-1]
		nextCursor = &ChatListCursor{
			BeforeActivity: last.LastActivityAt,
			BeforeID:       last.ID,
		}
	}
	return &ChatListPage{
		Chats:      out,
		HasMore:    hasMore,
		NextCursor: nextCursor,
	}, nil
}

// ListChats lists active or archived non-deleted Threads for (orgID, userID).
func (s *Store) ListChats(ctx context.Context, orgID, userID string, archived bool) ([]ChatRow, error) {
	archiveFilter := "c.archived_at IS NULL"
	if archived {
		archiveFilter = "c.archived_at IS NOT NULL"
	}
	rows, err := s.pool.Query(ctx, fmt.Sprintf(`
		SELECT c.id::text, c.org_id::text, c.user_id::text, c.title, c.created_at,
		       c.machine_id, c.machine_label, c.generating,
		       c.project_id::text, p.name, NULL::text,
		       c.archived_at IS NOT NULL, c.deleted_at IS NOT NULL,
		       c.pinned_at, c.pin_rank,
		       c.kagent_agent, c.kagent_session_id,
		       c.type, COALESCE(c.internal, false),
		       COALESCE((SELECT MAX(e.created_at) FROM thread_events e WHERE e.chat_id = c.id), c.created_at) AS last_activity,
		       NULLIF(lm.preview, ''), lm.role,
		       EXISTS (
		         SELECT 1 FROM thread_events e
		         WHERE e.chat_id = c.id AND e.type = 'assistant_message'
		           AND e.seq > COALESCE((SELECT r.last_read_seq FROM chat_reads r WHERE r.chat_id = c.id AND r.user_id = $2), 0)
		       ) AS unread,
		       %s
		FROM chats c
		LEFT JOIN projects p ON p.id = c.project_id
		%s
		WHERE c.org_id = $1 AND c.user_id = $2
		  AND c.deleted_at IS NULL
		  AND EXISTS (SELECT 1 FROM thread_supervision ts WHERE ts.chat_id=c.id AND ts.owner_kind='user') AND %s
		ORDER BY (c.pinned_at IS NOT NULL) DESC, c.pin_rank ASC NULLS FIRST, c.pinned_at DESC, last_activity DESC
	`, chatBlockedSQL, chatLastMessageJoinSQL, archiveFilter), orgID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]ChatRow, 0)
	for rows.Next() {
		r, err := s.scanChatRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateChat updates title, archive state, and/or pin state on a Thread owned by user.
func (s *Store) UpdateChat(ctx context.Context, orgID, chatID string, user *auth.User, titleSet bool, title *string, archived *bool, pinned *bool) (*ChatRow, error) {
	if _, err := s.GetOwnChat(ctx, orgID, chatID, user); err != nil {
		return nil, err
	}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if titleSet {
			if _, err := tx.Exec(ctx, `UPDATE chats SET title = $2 WHERE id = $1 AND org_id = $3`, chatID, title, orgID); err != nil {
				return err
			}
			_, _ = tx.Exec(ctx, `UPDATE agent_threads SET title = COALESCE($2, ''), title_locked = true WHERE chat_id = $1`, chatID, title)
		}
		if archived != nil {
			if *archived {
				if _, err := tx.Exec(ctx, `UPDATE chats SET archived_at = COALESCE(archived_at, now()) WHERE id = $1 AND org_id = $2`, chatID, orgID); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(ctx, `UPDATE chats SET archived_at = NULL WHERE id = $1 AND org_id = $2`, chatID, orgID); err != nil {
					return err
				}
			}
		}
		if pinned != nil {
			if *pinned {
				if _, err := tx.Exec(ctx,
					`UPDATE chats SET pinned_at = COALESCE(pinned_at, clock_timestamp())
					 WHERE id = $1 AND org_id = $2`,
					chatID, orgID,
				); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(ctx, `UPDATE chats SET pinned_at = NULL, pin_rank = NULL WHERE id = $1 AND org_id = $2`, chatID, orgID); err != nil {
					return err
				}
			}
		}
		parts := []string{"chats"}
		if archived != nil {
			parts = append(parts, "archived")
		}
		if err := notifyWorkspaceTx(ctx, tx, orgID, user.ID, parts); err != nil {
			return err
		}
		if err := notifyChatUpdatedTx(ctx, tx, orgID, user.ID, chatID); err != nil {
			return err
		}
		if titleSet || archived != nil {
			if err := notifyChatMetadataTx(ctx, tx, orgID, chatID, titleSet, archived != nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetChatListRow(ctx, orgID, user.ID, chatID)
}

// SetGeneratedTitle sets a generated title if the chat currently has no title.
func (s *Store) SetGeneratedTitle(ctx context.Context, orgID, chatID, title string) (bool, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return false, nil
	}
	var updated bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var userID string
		err := tx.QueryRow(ctx,
			`UPDATE chats SET title = $3
			 WHERE id = $1 AND org_id = $2 AND (title IS NULL OR btrim(title) = '')
			 RETURNING user_id::text`,
			chatID, orgID, title,
		).Scan(&userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		updated = true
		_, _ = tx.Exec(ctx, `UPDATE agent_threads SET title = $2 WHERE chat_id = $1 AND NOT title_locked`, chatID, title)
		if err := notifyWorkspaceTx(ctx, tx, orgID, userID, []string{"chats"}); err != nil {
			return err
		}
		if err := notifyChatMetadataTx(ctx, tx, orgID, chatID, true, false); err != nil {
			return err
		}
		return notifyChatUpdatedTx(ctx, tx, orgID, userID, chatID)
	})
	return updated, err
}

// FirstMessageForTitle returns the first user_message text if the chat has no title yet.
func (s *Store) FirstMessageForTitle(ctx context.Context, orgID, chatID string) (string, error) {
	var title *string
	if err := s.pool.QueryRow(ctx, `SELECT title FROM chats WHERE id = $1 AND org_id = $2`, chatID, orgID).Scan(&title); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	if title != nil && strings.TrimSpace(*title) != "" {
		return "", nil
	}
	var content string
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(payload->>'content', '') FROM thread_events
		 WHERE chat_id = $1 AND type = 'user_message' ORDER BY seq ASC LIMIT 1`,
		chatID,
	).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return strings.TrimSpace(content), err
}

// DeleteChat soft-deletes a Thread owned by user and closes its entire descendant
// agent-thread subtree (cancelling queued/running runs, closing agent_threads,
// soft-deleting descendant chats, and cancelling pending turn_commands).
// Returns the deleted root ChatRow and all descendant chat IDs so the caller can
// stop active upstream tasks across the full subtree.
func (s *Store) DeleteChat(ctx context.Context, orgID, chatID string, user *auth.User) (*ChatRow, []string, error) {
	var descendants []string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var rootID string
		err := tx.QueryRow(ctx,
			`UPDATE chats
			 SET deleted_at = COALESCE(deleted_at, now()),
			     generating = false,
			     state_seq = GREATEST(
			       state_seq,
			       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
			     ) + 1
			 WHERE id = $1 AND org_id = $2 AND user_id = $3
			 RETURNING id::text`,
			chatID, orgID, user.ID,
		).Scan(&rootID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound("no such thread")
		}
		if err != nil {
			return err
		}

		rows, err := tx.Query(ctx,
			`WITH RECURSIVE subtree AS (
			   SELECT id, chat_id, 0 AS distance
			   FROM agent_threads
			   WHERE chat_id = $1
			   UNION ALL
			   SELECT child.id, child.chat_id, subtree.distance + 1
			   FROM agent_threads child
			   JOIN subtree ON child.parent_thread_id = subtree.id
			   WHERE subtree.distance < 64
			 )
			 SELECT id::text, chat_id::text FROM subtree`,
			chatID,
		)
		if err != nil {
			return err
		}
		var threadIDs []string
		seenDesc := make(map[string]struct{})
		for rows.Next() {
			var tid, cid string
			if err := rows.Scan(&tid, &cid); err != nil {
				rows.Close()
				return err
			}
			threadIDs = append(threadIDs, tid)
			if cid != chatID {
				if _, exists := seenDesc[cid]; !exists {
					seenDesc[cid] = struct{}{}
					descendants = append(descendants, cid)
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// Also traverse v0.9 subagent/child chats via chats.parent_chat_id and subagent_runs
		// (depth-2+ nested subagents link back through parent_subagent_id -> child_chat_id).
		v09Rows, err := tx.Query(ctx,
			`WITH RECURSIVE direct_subtree AS (
			   SELECT id, 0 AS distance
			   FROM chats
			   WHERE id = $1::uuid
			   UNION ALL
			   SELECT child.id, ds.distance + 1
			   FROM chats child
			   JOIN direct_subtree ds ON child.parent_chat_id = ds.id
			   WHERE ds.distance < 64
			 ),
			 sr_subtree AS (
			   SELECT sr.id, sr.child_chat_id, 0 AS distance
			   FROM subagent_runs sr
			   WHERE sr.parent_chat_id IN (SELECT id FROM direct_subtree)
			      OR sr.parent_subagent_id IN (SELECT id FROM subagent_runs WHERE child_chat_id = $1::uuid)
			      OR sr.child_chat_id = $1::uuid
			   UNION ALL
			   SELECT child_sr.id, child_sr.child_chat_id, ss.distance + 1
			   FROM subagent_runs child_sr
			   JOIN sr_subtree ss ON child_sr.parent_subagent_id = ss.id
			   WHERE ss.distance < 64
			 )
			 SELECT DISTINCT chat_id::text
			 FROM (
			   SELECT id AS chat_id FROM direct_subtree
			   UNION ALL
			   SELECT child_chat_id AS chat_id FROM sr_subtree WHERE child_chat_id IS NOT NULL
			   UNION ALL
			   SELECT c.id AS chat_id FROM chats c
			   WHERE c.parent_chat_id IN (SELECT child_chat_id FROM sr_subtree WHERE child_chat_id IS NOT NULL)
			 ) u
			 WHERE chat_id <> $1::uuid`,
			chatID,
		)
		if err != nil {
			return err
		}
		for v09Rows.Next() {
			var cid string
			if err := v09Rows.Scan(&cid); err != nil {
				v09Rows.Close()
				return err
			}
			if _, exists := seenDesc[cid]; !exists {
				seenDesc[cid] = struct{}{}
				descendants = append(descendants, cid)
			}
		}
		v09Rows.Close()
		if err := v09Rows.Err(); err != nil {
			return err
		}

		allChatIDs := make([]string, 0, 1+len(descendants))
		allChatIDs = append(allChatIDs, chatID)
		allChatIDs = append(allChatIDs, descendants...)
		type cancelledAgentRun struct {
			runID     string
			agentID   string
			routineID string
		}
		var cancelledRuns []cancelledAgentRun
		runRows, err := tx.Query(ctx,
			`UPDATE agent_runs
			 SET status = 'cancelled', finished_at = COALESCE(finished_at, now())
			 WHERE (chat_id = ANY($1::uuid[]) OR (cardinality($2::uuid[]) > 0 AND thread_id = ANY($2::uuid[])))
			   AND status IN ('queued', 'running')
			 RETURNING id::text, COALESCE(agent_id::text, ''), COALESCE(routine_id::text, '')`,
			allChatIDs, threadIDs,
		)
		if err != nil {
			return err
		}
		for runRows.Next() {
			var cr cancelledAgentRun
			if err := runRows.Scan(&cr.runID, &cr.agentID, &cr.routineID); err != nil {
				runRows.Close()
				return err
			}
			cancelledRuns = append(cancelledRuns, cr)
		}
		runRows.Close()
		if err := runRows.Err(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE subagent_runs
			 SET status = 'cancelled',
			     completed_at = COALESCE(completed_at, now()),
			     updated_at = now()
			 WHERE (parent_chat_id = ANY($1::uuid[]) OR child_chat_id = ANY($1::uuid[]))
			   AND status IN ('spawning', 'running', 'waiting_approval')`,
			allChatIDs,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE actor_bindings
			 SET revoked_at = COALESCE(revoked_at, now())
			 WHERE chat_id = ANY($1::uuid[]) AND revoked_at IS NULL`,
			allChatIDs,
		); err != nil {
			return err
		}
		if len(threadIDs) > 0 {
			if _, err := tx.Exec(ctx,
				`UPDATE agent_threads
				 SET closed_at = COALESCE(closed_at, now())
				 WHERE id = ANY($1::uuid[]) AND closed_at IS NULL`,
				threadIDs,
			); err != nil {
				return err
			}
		}

		affectedUsers := map[string]struct{}{user.ID: {}}
		type deletedChatOwner struct {
			chatID string
			userID string
		}
		deletedChats := []deletedChatOwner{{chatID: chatID, userID: user.ID}}
		if len(descendants) > 0 {
			dRows, err := tx.Query(ctx,
				`UPDATE chats
				 SET deleted_at = COALESCE(deleted_at, now()),
				     generating = false,
				     state_seq = GREATEST(
				       state_seq,
				       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
				     ) + 1
				 WHERE org_id = $1 AND id = ANY($2::uuid[])
				 RETURNING id::text, user_id::text`,
				orgID, descendants,
			)
			if err != nil {
				return err
			}
			for dRows.Next() {
				var cid, uid string
				if err := dRows.Scan(&cid, &uid); err != nil {
					dRows.Close()
					return err
				}
				affectedUsers[uid] = struct{}{}
				deletedChats = append(deletedChats, deletedChatOwner{chatID: cid, userID: uid})
			}
			dRows.Close()
			if err := dRows.Err(); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx,
			`UPDATE turn_commands
			 SET status = 'cancelled', finished_at = COALESCE(finished_at, now())
			 WHERE chat_id = ANY($1::uuid[]) AND finished_at IS NULL AND status IN ('pending', 'submitted')`,
			allChatIDs,
		); err != nil {
			return err
		}

		for _, dc := range deletedChats {
			delPayload, _ := json.Marshal(map[string]string{
				"org_id":  orgID,
				"user_id": dc.userID,
				"chat_id": dc.chatID,
				"action":  "deleted",
			})
			if err := db.Notify(ctx, tx, "guild_chats", string(delPayload)); err != nil {
				return err
			}
		}
		for uid := range affectedUsers {
			if err := notifyWorkspaceTx(ctx, tx, orgID, uid, []string{"chats", "archived"}); err != nil {
				return err
			}
		}
		for _, cr := range cancelledRuns {
			runPayload, _ := json.Marshal(map[string]any{
				"org_id":   orgID,
				"agent_id": nullableJSONString(cr.agentID),
				"run_id":   cr.runID,
			})
			if err := db.Notify(ctx, tx, "guild_agent_runs", string(runPayload)); err != nil {
				return err
			}
			if cr.routineID != "" {
				rtPayload, _ := json.Marshal(map[string]any{
					"org_id":     orgID,
					"agent_id":   nullableJSONString(cr.agentID),
					"routine_id": cr.routineID,
				})
				if err := db.Notify(ctx, tx, "guild_agent_routines", string(rtPayload)); err != nil {
					return err
				}
			}
		}
		for _, cid := range allChatIDs {
			if err := notifyChatMetadataTx(ctx, tx, orgID, cid, false, true); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	row, err := s.GetChatListRow(ctx, orgID, user.ID, chatID)
	if err != nil {
		return nil, nil, err
	}
	return row, descendants, nil
}

// SetProject binds or unbinds a paired-Machine Project on a Thread.
func (s *Store) SetProject(ctx context.Context, orgID, chatID string, user *auth.User, projectID *string) (*ChatRow, error) {
	if _, err := s.GetOwnChat(ctx, orgID, chatID, user); err != nil {
		return nil, err
	}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var lockedChatID string
		err := tx.QueryRow(ctx,
			`SELECT id::text FROM chats
			 WHERE id = $1 AND org_id = $2 AND user_id = $3 AND deleted_at IS NULL
			 FOR UPDATE`,
			chatID, orgID, user.ID,
		).Scan(&lockedChatID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound("no such thread")
		}
		if err != nil {
			return err
		}
		var activeTurn bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (
			   SELECT 1 FROM turn_commands
			   WHERE chat_id = $1 AND status IN ('running', 'submitted')
			 )`,
			chatID,
		).Scan(&activeTurn); err != nil {
			return err
		}
		if activeTurn {
			return ErrConflict("turn_in_progress", "cannot change thread project while a turn is active")
		}
		if projectID == nil || *projectID == "" {
			if _, err := tx.Exec(ctx,
				`UPDATE chats SET project_id = NULL, machine_id = NULL, machine_label = NULL
				 WHERE id = $1 AND org_id = $2`,
				chatID, orgID,
			); err != nil {
				return err
			}
		} else {
			err := tx.QueryRow(ctx,
				`SELECT p.user_id::text FROM projects p
				 WHERE p.id = $1 AND p.org_id = $2 AND p.archived_at IS NULL
				   AND (
				     p.user_id = $3
				     OR p.visibility = 'org'
				     OR EXISTS (
				       SELECT 1 FROM project_access g
				       WHERE g.project_id = p.id AND (
				         g.user_id = $3
				         OR (g.team_id IS NOT NULL AND EXISTS (
				           SELECT 1 FROM team_members tm WHERE tm.team_id = g.team_id AND tm.user_id = $3
				         ))
				       )
				     )
				   )`,
				*projectID, orgID, user.ID,
			).Scan(new(string))
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound("no such project")
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				`UPDATE chats SET project_id = $3, machine_id = NULL, machine_label = NULL
				 WHERE id = $1 AND org_id = $2`,
				chatID, orgID, *projectID,
			); err != nil {
				return err
			}
		}
		if err := advanceStateSeqTx(ctx, tx, chatID); err != nil {
			return err
		}
		if err := db.Notify(ctx, tx, "guild_thread_committed", chatID); err != nil {
			return err
		}
		if err := notifyWorkspaceTx(ctx, tx, orgID, user.ID, []string{"chats"}); err != nil {
			return err
		}
		return notifyChatUpdatedTx(ctx, tx, orgID, user.ID, chatID)
	})
	if err != nil {
		return nil, err
	}
	return s.GetChatListRow(ctx, orgID, user.ID, chatID)
}

// ApprovalPolicy holds a Member's account-level approval configuration stored in users.approval.
type ApprovalPolicy struct {
	Default   *string           `json:"default,omitempty"`
	Overrides map[string]string `json:"overrides,omitempty"`
}

// EffectiveApprovalPolicy combines a Thread's per-chat approval mode with the owner's account policy.
type EffectiveApprovalPolicy struct {
	ChatMode   *string
	UserPolicy *ApprovalPolicy
}

// ApprovalPolicyOf resolves the Thread's per-chat approval default and the owner's
// account-level approval policy in one query.
func (s *Store) ApprovalPolicyOf(ctx context.Context, chatID string) (*EffectiveApprovalPolicy, error) {
	return s.ApprovalPolicyForUser(ctx, chatID, "")
}

// ApprovalPolicyForUser resolves the thread-level approval mode from chatID
// and the account-level approval policy from userID (falling back to the chat's
// creator when userID is empty). Shared internal/singleton chats require
// resolving account-level rules from the invoking turn's user rather than chats.user_id.
func (s *Store) ApprovalPolicyForUser(ctx context.Context, chatID, userID string) (*EffectiveApprovalPolicy, error) {
	var chatMode *string
	var userRaw []byte
	var err error
	if crypto.IsUUID(userID) {
		err = s.pool.QueryRow(ctx,
			`SELECT c.approval->>'default', u.approval
			 FROM chats c
			 LEFT JOIN users u ON u.id = $2::uuid AND u.org_id = c.org_id
			 WHERE c.id = $1::uuid`,
			chatID, userID,
		).Scan(&chatMode, &userRaw)
	} else {
		err = s.pool.QueryRow(ctx,
			`SELECT c.approval->>'default', u.approval
			 FROM chats c
			 JOIN users u ON u.id = c.user_id
			 WHERE c.id = $1::uuid`,
			chatID,
		).Scan(&chatMode, &userRaw)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := &EffectiveApprovalPolicy{ChatMode: chatMode}
	if len(userRaw) > 0 && string(userRaw) != "null" {
		var up ApprovalPolicy
		if err := json.Unmarshal(userRaw, &up); err == nil {
			out.UserPolicy = &up
		}
	}
	return out, nil
}

func parseApprovalMode(raw []byte) *string {
	if len(raw) == 0 {
		return nil
	}
	var parsed struct {
		Default *string `json:"default"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	return parsed.Default
}

func threadApprovalMode(raw []byte) string {
	if mode := parseApprovalMode(raw); mode != nil {
		switch *mode {
		case "ask", "approve_for_me", "full_access":
			return *mode
		}
	}
	return "default"
}

// GetApprovalPolicy returns the Thread's per-chat approval policy default (or nil).
func (s *Store) GetApprovalPolicy(ctx context.Context, orgID, chatID string, user *auth.User) (*string, error) {
	if _, err := s.GetChat(ctx, orgID, chatID, user); err != nil {
		return nil, err
	}
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT approval FROM chats WHERE id = $1 AND org_id = $2`, chatID, orgID).Scan(&raw)
	if err != nil {
		return nil, err
	}
	return parseApprovalMode(raw), nil
}

// SetApprovalPolicy updates the Thread's per-chat approval policy, advances
// state_seq, and notifies live viewers so every open socket receives the
// updated thread_state frame.
func (s *Store) SetApprovalPolicy(ctx context.Context, orgID, chatID string, user *auth.User, mode *string) error {
	if _, err := s.GetOwnChat(ctx, orgID, chatID, user); err != nil {
		return err
	}
	var val any
	if mode != nil {
		b, _ := json.Marshal(map[string]string{"default": *mode})
		val = string(b)
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE chats
			 SET approval = $3::jsonb,
			     state_seq = GREATEST(
			       state_seq,
			       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
			     ) + 1
			 WHERE id = $1 AND org_id = $2`,
			chatID, orgID, val,
		); err != nil {
			return err
		}
		return db.Notify(ctx, tx, "guild_chat_approval", chatID)
	})
}

// MarkRead records user's read marker up to the Thread's latest event sequence.
func (s *Store) MarkRead(ctx context.Context, orgID, chatID string, user *auth.User) error {
	if _, err := s.GetChat(ctx, orgID, chatID, user); err != nil {
		return err
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var maxSeq *int64
		if err := tx.QueryRow(ctx, `SELECT MAX(seq) FROM thread_events WHERE chat_id = $1`, chatID).Scan(&maxSeq); err != nil {
			return err
		}
		if maxSeq == nil {
			return nil
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO chat_reads (chat_id, user_id, last_read_seq) VALUES ($1, $2, $3)
			 ON CONFLICT (chat_id, user_id) DO UPDATE SET last_read_seq = GREATEST(chat_reads.last_read_seq, EXCLUDED.last_read_seq)`,
			chatID, user.ID, *maxSeq,
		); err != nil {
			return err
		}
		if err := notifyWorkspaceTx(ctx, tx, orgID, user.ID, []string{"chats"}); err != nil {
			return err
		}
		return notifyChatUpdatedTx(ctx, tx, orgID, user.ID, chatID)
	})
}

// ReorderPin moves a pinned Thread or Project before or after anchorID in the
// member's unified sidebar pin order across both chats and projects.
func (s *Store) ReorderPin(ctx context.Context, orgID, userID, pinID, anchorID string, after bool) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		// Lock projects first, then chats, matching project writes that touch chats.
		if _, err := tx.Exec(ctx,
			`SELECT id FROM projects
			 WHERE org_id = $1 AND user_id = $2 AND pinned_at IS NOT NULL
			 ORDER BY id FOR UPDATE`,
			orgID, userID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`SELECT id FROM chats
			 WHERE org_id = $1 AND user_id = $2 AND pinned_at IS NOT NULL AND deleted_at IS NULL
			 ORDER BY id FOR UPDATE`,
			orgID, userID,
		); err != nil {
			return err
		}

		rows, err := tx.Query(ctx,
			`SELECT id::text, 'chat' AS kind, pin_rank, pinned_at
			 FROM chats
			 WHERE org_id = $1 AND user_id = $2 AND pinned_at IS NOT NULL AND deleted_at IS NULL
			 UNION ALL
			 SELECT id::text, 'project' AS kind, pin_rank, pinned_at
			 FROM projects
			 WHERE org_id = $1 AND user_id = $2 AND pinned_at IS NOT NULL
			 ORDER BY pin_rank ASC NULLS FIRST, pinned_at DESC, id ASC`,
			orgID, userID,
		)
		if err != nil {
			return err
		}
		type pinEntry struct {
			id   string
			kind string
		}
		var order []pinEntry
		for rows.Next() {
			var e pinEntry
			var rank *int
			var pinnedAt time.Time
			if err := rows.Scan(&e.id, &e.kind, &rank, &pinnedAt); err != nil {
				rows.Close()
				return err
			}
			order = append(order, e)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		var source *pinEntry
		foundAnchor := false
		filtered := make([]pinEntry, 0, len(order))
		for i := range order {
			e := order[i]
			if e.id == pinID {
				cp := e
				source = &cp
				continue
			}
			if e.id == anchorID {
				foundAnchor = true
			}
			filtered = append(filtered, e)
		}
		if source == nil || !foundAnchor {
			return ErrNotFound("no such sidebar pin")
		}

		reordered := make([]pinEntry, 0, len(order))
		for _, e := range filtered {
			if e.id == anchorID {
				if after {
					reordered = append(reordered, e, *source)
				} else {
					reordered = append(reordered, *source, e)
				}
			} else {
				reordered = append(reordered, e)
			}
		}

		for idx, e := range reordered {
			if e.kind == "project" {
				if _, err := tx.Exec(ctx,
					`UPDATE projects SET pin_rank = $4
					 WHERE org_id = $1 AND user_id = $2 AND id = $3
					   AND pinned_at IS NOT NULL AND pin_rank IS DISTINCT FROM $4`,
					orgID, userID, e.id, idx,
				); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(ctx,
					`UPDATE chats SET pin_rank = $4
					 WHERE org_id = $1 AND user_id = $2 AND id = $3
					   AND pinned_at IS NOT NULL AND pin_rank IS DISTINCT FROM $4`,
					orgID, userID, e.id, idx,
				); err != nil {
					return err
				}
			}
		}
		return notifyWorkspaceTx(ctx, tx, orgID, userID, []string{"chats", "projects"})
	})
}

// LastEventSeq returns the highest thread_events.seq for chatID, or nil if empty.
func (s *Store) LastEventSeq(ctx context.Context, chatID string) (*int64, error) {
	var seq *int64
	if err := s.pool.QueryRow(ctx, `SELECT MAX(seq) FROM thread_events WHERE chat_id = $1`, chatID).Scan(&seq); err != nil {
		return nil, err
	}
	return seq, nil
}

// ReadSeq returns the user's last_read_seq for chatID, or nil if never read.
func (s *Store) ReadSeq(ctx context.Context, userID, chatID string) (*int64, error) {
	var seq int64
	err := s.pool.QueryRow(ctx, `SELECT last_read_seq FROM chat_reads WHERE chat_id = $1 AND user_id = $2`, chatID, userID).Scan(&seq)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &seq, nil
}

// Watermark returns the global monotonic sequence watermark across thread_events and chats.
func (s *Store) Watermark(ctx context.Context) (int64, error) {
	var seq int64
	err := s.pool.QueryRow(ctx,
		`SELECT GREATEST(
		   COALESCE((SELECT MAX(seq) FROM thread_events), 0),
		   COALESCE((SELECT MAX(state_seq) FROM chats), 0)
		 )`,
	).Scan(&seq)
	return seq, err
}

// LatestTurn returns the highest integer turn number recorded in thread_events for chatID (0 if none).
func (s *Store) LatestTurn(ctx context.Context, chatID string) (int, error) {
	var turn int
	err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX((payload->>'turn')::int), 0)
		 FROM thread_events
		 WHERE chat_id = $1
		   AND payload ? 'turn'
		   AND (payload->>'turn') ~ '^[0-9]+$'`,
		chatID,
	).Scan(&turn)
	return turn, err
}

// AdvanceStateSeq advances chats.state_seq strictly past both its current value
// and the thread's highest event seq so live buffer replacements produce an
// advancing ThreadState watermark.
func (s *Store) AdvanceStateSeq(ctx context.Context, chatID string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		return advanceStateSeqTx(ctx, tx, chatID)
	})
}

// advanceStateSeqTx advances chats.state_seq strictly past both its current value
// and the thread's highest event seq so queue-only and status-only state changes
// produce a strictly increasing snapshot watermark.
func advanceStateSeqTx(ctx context.Context, tx pgx.Tx, chatID string) error {
	_, err := tx.Exec(ctx,
		`UPDATE chats
		 SET state_seq = GREATEST(
		   state_seq,
		   COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
		 ) + 1
		 WHERE id = $1`,
		chatID,
	)
	return err
}

// AppendEvent inserts one durable event idempotently by eventID and notifies guild_thread_committed.
func (s *Store) AppendEvent(ctx context.Context, chatID, eventID, eventType string, payload any) (*ThreadEventRow, bool, error) {
	if eventID == "" {
		eventID = crypto.UUIDv7()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, false, fmt.Errorf("marshal thread event: %w", err)
	}
	var out ThreadEventRow
	var inserted bool
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var row *ThreadEventRow
		var ins bool
		row, ins, err = AppendEventTx(ctx, tx, chatID, eventID, eventType, raw)
		if err != nil {
			return err
		}
		out = *row
		inserted = ins
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return &out, inserted, nil
}

// PostgreSQL jsonb rejects U+0000, which shell tools can return in text.
// Render a visible control picture in the transcript. Skip escaped backslashes
// so literal JSON examples and nested tool arguments keep their exact spelling.
func eventJSONForPostgres(raw []byte) []byte {
	if !bytes.Contains(raw, []byte("\\u0000")) {
		return raw
	}
	out := bytes.Clone(raw)
	for i := 0; i+1 < len(out); i++ {
		if out[i] != '\\' {
			continue
		}
		if bytes.HasPrefix(out[i:], []byte("\\u0000")) {
			copy(out[i:], "\\u2400")
		}
		i++
	}
	return out
}

// AppendEventTx inserts an event inside an existing transaction and emits guild_thread_committed.
func AppendEventTx(ctx context.Context, tx pgx.Tx, chatID, eventID, eventType string, payload []byte) (*ThreadEventRow, bool, error) {
	return AppendEventWithTurnTx(ctx, tx, chatID, eventID, eventType, "", payload)
}

// AppendEventWithTurnTx inserts an event inside an existing transaction and emits
// guild_thread_committed with optional turn/step metadata for live-buffer clearing.
func AppendEventWithTurnTx(ctx context.Context, tx pgx.Tx, chatID, eventID, eventType, turnID string, payload []byte) (*ThreadEventRow, bool, error) {
	if eventID == "" {
		eventID = crypto.UUIDv7()
	}
	payload = eventJSONForPostgres(payload)
	var searchText *string
	if eventType == "user_message" || eventType == "assistant_message" {
		if txt := strings.TrimSpace(ThreadEventText(eventType, payload)); txt != "" {
			searchText = &txt
		}
	}
	tag, err := tx.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload, search_tsv)
		 VALUES ($1, $2, $3, $4::jsonb, guild_fts_tsv($5))
		 ON CONFLICT (id) DO NOTHING`,
		eventID, chatID, eventType, string(payload), searchText,
	)
	if err != nil {
		return nil, false, err
	}
	inserted := tag.RowsAffected() == 1
	var out ThreadEventRow
	var createdAt time.Time
	if err := tx.QueryRow(ctx,
		`SELECT id::text, chat_id::text, seq, payload, created_at FROM thread_events WHERE id = $1`,
		eventID,
	).Scan(&out.ID, &out.ChatID, &out.Seq, &out.Event, &createdAt); err != nil {
		return nil, false, err
	}
	out.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	if inserted {
		if _, err := tx.Exec(ctx,
			`UPDATE chats
			 SET state_seq = GREATEST(state_seq + 1, $2)
			 WHERE id = $1`,
			chatID, out.Seq,
		); err != nil {
			return nil, false, err
		}
		if err := notifyThreadCommittedTx(ctx, tx, chatID, turnID, eventType, payload); err != nil {
			return nil, false, err
		}
	}
	return &out, inserted, nil
}

func notifyThreadCommittedTx(ctx context.Context, tx pgx.Tx, chatID, turnID, eventType string, payload []byte) error {
	if turnID != "" && (eventType == "assistant_message" || eventType == "tool_result") {
		var meta struct {
			Step int `json:"step"`
		}
		if json.Unmarshal(payload, &meta) == nil && meta.Step > 0 {
			body, _ := json.Marshal(map[string]any{
				"chat_id":    chatID,
				"turn_id":    turnID,
				"step":       meta.Step,
				"event_type": eventType,
			})
			return db.Notify(ctx, tx, "guild_thread_committed", string(body))
		}
	}
	return db.Notify(ctx, tx, "guild_thread_committed", chatID)
}

// ListEvents returns all durable thread_events for chatID in ascending seq order.
func (s *Store) ListEvents(ctx context.Context, orgID, chatID string) ([]ThreadEventRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT e.id::text, e.chat_id::text, e.seq, e.payload, e.created_at
		 FROM thread_events e
		 JOIN chats c ON c.id = e.chat_id
		 WHERE c.org_id = $1 AND e.chat_id = $2
		 ORDER BY e.seq ASC`,
		orgID, chatID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEventRows(rows)
}

// ListEventPage returns a bounded page of thread_events (ascending seq order) plus hasMore.
func (s *Store) ListEventPage(ctx context.Context, orgID, chatID string, beforeSeq *int64, limit int) ([]ThreadEventRow, bool, error) {
	if limit < 1 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	var rows pgx.Rows
	var err error
	if beforeSeq != nil {
		rows, err = s.pool.Query(ctx,
			`SELECT e.id::text, e.chat_id::text, e.seq, e.payload, e.created_at
			 FROM thread_events e
			 JOIN chats c ON c.id = e.chat_id
			 WHERE c.org_id = $1 AND e.chat_id = $2 AND e.seq < $3
			 ORDER BY e.seq DESC LIMIT $4`,
			orgID, chatID, *beforeSeq, limit+1,
		)
	} else {
		rows, err = s.pool.Query(ctx,
			`SELECT e.id::text, e.chat_id::text, e.seq, e.payload, e.created_at
			 FROM thread_events e
			 JOIN chats c ON c.id = e.chat_id
			 WHERE c.org_id = $1 AND e.chat_id = $2
			 ORDER BY e.seq DESC LIMIT $3`,
			orgID, chatID, limit+1,
		)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	desc, err := scanEventRows(rows)
	if err != nil {
		return nil, false, err
	}
	hasMore := len(desc) > limit
	if hasMore {
		desc = desc[:limit]
	}
	// Reverse to ascending seq order.
	for i, j := 0, len(desc)-1; i < j; i, j = i+1, j-1 {
		desc[i], desc[j] = desc[j], desc[i]
	}
	return desc, hasMore, nil
}

// EventsAfterSeq returns all durable events on chatID with seq > afterSeq in ascending order.
func (s *Store) EventsAfterSeq(ctx context.Context, orgID, chatID string, afterSeq int64) ([]ThreadEventRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT e.id::text, e.chat_id::text, e.seq, e.payload, e.created_at
		 FROM thread_events e
		 JOIN chats c ON c.id = e.chat_id
		 WHERE c.org_id = $1 AND e.chat_id = $2 AND e.seq > $3
		 ORDER BY e.seq ASC`,
		orgID, chatID, afterSeq,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanEventRows(rows)
}

func scanEventRows(rows pgx.Rows) ([]ThreadEventRow, error) {
	out := make([]ThreadEventRow, 0)
	for rows.Next() {
		var r ThreadEventRow
		var createdAt time.Time
		if err := rows.Scan(&r.ID, &r.ChatID, &r.Seq, &r.Event, &createdAt); err != nil {
			return nil, err
		}
		r.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		out = append(out, r)
	}
	return out, rows.Err()
}

// CaptureThreadState performs a single REPEATABLE READ snapshot transaction reading
// chats, thread_events, pending/unplaced turn_commands, and the global watermark together.
// A queued input whose command is claimed ('running') but whose user_message event is not
// yet committed in thread_events remains visible in Queue — eliminating any visibility gap.
func (s *Store) CaptureThreadState(
	ctx context.Context,
	orgID, chatID string,
	caller *auth.User,
	buffers LiveBuffers,
	compactionAvailable bool,
) (*ThreadStateCapture, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return nil, fmt.Errorf("begin thread state snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var ownerID string
	var internal bool
	var generating bool
	var stateSeq int64
	var approvalRaw []byte
	var projectID, projectName, projectMachineLabel *string
	err = tx.QueryRow(ctx,
		`SELECT c.user_id::text, COALESCE(c.internal, false), c.generating, c.state_seq, c.approval, c.project_id::text, p.name, NULL::text
		 FROM chats c
		 LEFT JOIN projects p ON p.id = c.project_id
		 WHERE c.id = $1 AND c.org_id = $2`,
		chatID, orgID,
	).Scan(&ownerID, &internal, &generating, &stateSeq, &approvalRaw, &projectID, &projectName, &projectMachineLabel)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such thread")
	}
	if err != nil {
		return nil, err
	}
	if caller != nil && caller.Role != "admin" {
		if internal && s.isLinkedInternalChat(ctx, orgID, chatID) {
			if !s.canReadLinkedInternalChat(ctx, orgID, chatID, caller.ID) {
				return nil, ErrNotFound("no such thread")
			}
		} else if ownerID != caller.ID {
			return nil, ErrNotFound("no such thread")
		}
	}

	evRows, err := tx.Query(ctx,
		`SELECT id::text, chat_id::text, seq, payload, created_at
		 FROM thread_events
		 WHERE chat_id = $1
		 ORDER BY seq DESC LIMIT $2`,
		chatID, ThreadStateEventLimit+1,
	)
	if err != nil {
		return nil, err
	}
	descEvents, err := scanEventRows(evRows)
	evRows.Close()
	if err != nil {
		return nil, err
	}
	hasMore := len(descEvents) > ThreadStateEventLimit
	if hasMore {
		descEvents = descEvents[:ThreadStateEventLimit]
	}
	for i, j := 0, len(descEvents)-1; i < j; i, j = i+1, j-1 {
		descEvents[i], descEvents[j] = descEvents[j], descEvents[i]
	}
	windowEvents, hasMore := fitEventWindow(descEvents, hasMore)

	// Read queued AND in-flight-unplaced turn_commands in the SAME snapshot so a
	// message is never missing between queue admission and user_message journaling.
	qRows, err := tx.Query(ctx,
		`SELECT tc.id::text, tc.payload, tc.stop_and_send
		 FROM turn_commands tc
		 WHERE tc.chat_id = $1 AND tc.org_id = $2
		   AND tc.status IN ('pending', 'submitted', 'running')
		   AND tc.finished_at IS NULL
		   AND COALESCE(tc.kind, '') <> 'compaction'
		   AND NOT EXISTS (
		     SELECT 1 FROM thread_events te WHERE te.id = tc.id
		   )
		 ORDER BY tc.position ASC`,
		chatID, orgID,
	)
	if err != nil {
		return nil, err
	}
	var queue []QueuedInput
	var allAttachmentIDs []string
	type rawQ struct {
		id          string
		payload     TurnPayload
		stopAndSend bool
	}
	var rawQueue []rawQ
	for qRows.Next() {
		var id string
		var payloadBytes []byte
		var stopAndSend bool
		if err := qRows.Scan(&id, &payloadBytes, &stopAndSend); err != nil {
			qRows.Close()
			return nil, err
		}
		var p TurnPayload
		_ = json.Unmarshal(payloadBytes, &p)
		rawQueue = append(rawQueue, rawQ{id: id, payload: p, stopAndSend: stopAndSend})
		for _, aid := range p.AttachmentIDs {
			if crypto.IsUUID(aid) {
				allAttachmentIDs = append(allAttachmentIDs, strings.ToLower(aid))
			}
		}
	}
	qRows.Close()
	if err := qRows.Err(); err != nil {
		return nil, err
	}

	attMap := make(map[string]MessageAttachment)
	if len(allAttachmentIDs) > 0 {
		aRows, err := tx.Query(ctx,
			`SELECT id::text, filename, content_type, size_bytes
			 FROM attachments WHERE org_id = $1 AND chat_id = $2 AND id = ANY($3::uuid[])`,
			orgID, chatID, allAttachmentIDs,
		)
		if err != nil {
			return nil, err
		}
		for aRows.Next() {
			var a MessageAttachment
			if err := aRows.Scan(&a.ID, &a.Filename, &a.ContentType, &a.SizeBytes); err != nil {
				aRows.Close()
				return nil, err
			}
			a.Modality = ModalityOf(a.ContentType)
			attMap[a.ID] = a
		}
		aRows.Close()
		if err := aRows.Err(); err != nil {
			return nil, err
		}
	}

	for _, rq := range rawQueue {
		mode := "queue"
		if rq.stopAndSend || rq.payload.SendMode == "stop_and_send" {
			mode = "stop_and_send"
		}
		atts := make([]MessageAttachment, 0, len(rq.payload.AttachmentIDs))
		for _, aid := range rq.payload.AttachmentIDs {
			if a, ok := attMap[strings.ToLower(aid)]; ok {
				atts = append(atts, a)
			}
		}
		queue = append(queue, QueuedInput{
			ID:          rq.id,
			Kind:        "message",
			Mode:        mode,
			Text:        rq.payload.UserMessage,
			Attachments: atts,
			StopAndSend: rq.stopAndSend,
		})
	}

	var maxEventSeq int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM thread_events WHERE chat_id = $1`, chatID).Scan(&maxEventSeq); err != nil {
		return nil, err
	}
	watermark := maxEventSeq
	if stateSeq > watermark {
		watermark = stateSeq
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	text, thinking, phase := "", "", ""
	if generating {
		text = buffers.Text
		thinking = buffers.Thinking
		phase = buffers.Phase
	}
	return &ThreadStateCapture{
		ChatID:              chatID,
		Seq:                 watermark,
		Events:              windowEvents,
		Text:                text,
		Thinking:            thinking,
		Generating:          generating,
		Phase:               phase,
		ProjectID:           projectID,
		ProjectName:         projectName,
		ProjectMachineLabel: projectMachineLabel,
		HasMoreEvents:       hasMore,
		CompactionAvailable: compactionAvailable,
		ApprovalMode:        threadApprovalMode(approvalRaw),
		Queue:               queue,
	}, nil
}

func fitEventWindow(rows []ThreadEventRow, hasMore bool) ([]ThreadEventRow, bool) {
	total := 0
	start := len(rows)
	for i := len(rows) - 1; i >= 0; i-- {
		b, _ := json.Marshal(rows[i])
		if start != len(rows) && total+len(b) > ThreadStateByteBudget {
			break
		}
		total += len(b)
		start = i
	}
	return rows[start:], hasMore || start > 0
}

// GetSession loads a Thread's kagent agent and session binding.
func (s *Store) GetSession(ctx context.Context, orgID, chatID string) (*SessionInfo, error) {
	var info SessionInfo
	err := s.pool.QueryRow(ctx,
		`SELECT id::text, org_id::text, user_id::text, title, kagent_agent, kagent_session_id
		 FROM chats WHERE id = $1 AND org_id = $2`,
		chatID, orgID,
	).Scan(&info.ChatID, &info.OrgID, &info.UserID, &info.Title, &info.Agent, &info.SessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such thread")
	}
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// GetSessionByChatID loads a Thread's kagent binding without org filter (for runtime background tasks).
func (s *Store) GetSessionByChatID(ctx context.Context, chatID string) (*SessionInfo, error) {
	var info SessionInfo
	err := s.pool.QueryRow(ctx,
		`SELECT id::text, org_id::text, user_id::text, title, kagent_agent, kagent_session_id
		 FROM chats WHERE id = $1`,
		chatID,
	).Scan(&info.ChatID, &info.OrgID, &info.UserID, &info.Title, &info.Agent, &info.SessionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such thread")
	}
	if err != nil {
		return nil, err
	}
	return &info, nil
}

// LinkTask binds the kagent Agent, Session ID, and Task ID to the Thread and Turn command.
func (s *Store) LinkTask(ctx context.Context, chatID, orgID, commandID, agent, sessionID, taskID string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE chats SET kagent_agent = $3, kagent_session_id = $4
			 WHERE id = $1 AND org_id = $2`,
			chatID, orgID, agent, sessionID,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE turn_commands SET kagent_task_id = $2
			 WHERE id = $1 AND chat_id = $3`,
			commandID, taskID, chatID,
		); err != nil {
			return err
		}
		return nil
	})
}

// LinkCommandTaskOnly records the upstream kagent Task ID (and command-scoped Session ID)
// on the Turn command without altering chats.kagent_agent or chats.kagent_session_id.
func (s *Store) LinkCommandTaskOnly(ctx context.Context, chatID, commandID, sessionID, taskID string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE turn_commands
		 SET kagent_task_id = $2,
		     payload = CASE
		       WHEN $4::text <> '' THEN payload || jsonb_build_object('kagent_session_id', $4::text)
		       ELSE payload
		     END
		 WHERE id = $1 AND chat_id = $3`,
		commandID, taskID, chatID, sessionID,
	)
	return err
}

// ReplaceKagentSession replaces a Thread's kagent_session_id (e.g. after missing upstream Session)
// and clears stale context occupancy.
func (s *Store) ReplaceKagentSession(ctx context.Context, chatID, agent, newSessionID string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var orgID, userID string
		err := tx.QueryRow(ctx,
			`UPDATE chats
			 SET kagent_agent = $2,
			     kagent_session_id = $3,
			     context_occupied_tokens = NULL,
			     context_limit_tokens = NULL,
			     context_session_id = NULL,
			     context_updated_at = NULL,
			     state_seq = GREATEST(
			       state_seq,
			       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
			     ) + 1
			 WHERE id = $1
			 RETURNING org_id::text, user_id::text`,
			chatID, agent, newSessionID,
		).Scan(&orgID, &userID)
		if err != nil {
			return err
		}
		return notifyContextUsageTx(ctx, tx, orgID, userID, chatID, nil, nil, nil, nil)
	})
}

// RecordSessionRestored persists one durable compaction-style event stating
// "Session was restored from transcript" when a Thread with existing history moves to
// a replacement Session. It is idempotent per (chatID, newSessionID) and a no-op for
// empty Threads with no prior conversation messages.
func (s *Store) RecordSessionRestored(ctx context.Context, chatID, newSessionID string) (*ThreadEventRow, bool, error) {
	if strings.TrimSpace(newSessionID) == "" {
		return nil, false, ErrBadRequest("newSessionID is required")
	}
	var out *ThreadEventRow
	var inserted bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var hasHistory bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(
			   SELECT 1 FROM thread_events
			   WHERE chat_id = $1 AND type IN ('user_message', 'assistant_message')
			 )`,
			chatID,
		).Scan(&hasHistory); err != nil {
			return err
		}
		if !hasHistory {
			return nil
		}
		eventID := KagentEventID("session-restored:" + chatID + ":" + newSessionID)
		payload, _ := json.Marshal(map[string]any{
			"type":       "compaction",
			"summary":    SessionRestoredSummary,
			"session_id": newSessionID,
		})
		row, ins, err := AppendEventTx(ctx, tx, chatID, eventID, "compaction", payload)
		if err != nil {
			return err
		}
		out = row
		inserted = ins

		// Clear stale context occupancy when session changes.
		var orgID, userID string
		if err := tx.QueryRow(ctx,
			`UPDATE chats
			 SET context_occupied_tokens = NULL,
			     context_limit_tokens = NULL,
			     context_session_id = NULL,
			     context_updated_at = NULL
			 WHERE id = $1
			 RETURNING org_id::text, user_id::text`,
			chatID,
		).Scan(&orgID, &userID); err == nil && inserted {
			_ = notifyContextUsageTx(ctx, tx, orgID, userID, chatID, nil, nil, nil, nil)
		}
		return nil
	})
	return out, inserted, err
}

// UpdateContextOccupancy stores context occupancy on chats ONLY if sessionID matches
// the Thread's active actor UID or kagent session ID and occupied >= 0 && limit > 0, then
// emits guild_context_usage PG NOTIFY. Returns true if persisted.
func (s *Store) UpdateContextOccupancy(
	ctx context.Context,
	chatID, sessionID string,
	occupiedTokens, limitTokens int,
	model string,
) (bool, error) {
	if sessionID == "" || occupiedTokens < 0 || limitTokens <= 0 {
		return false, nil
	}
	var updated bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var orgID, userID string
		err := tx.QueryRow(ctx,
			`UPDATE chats
			 SET context_occupied_tokens = $3,
			     context_limit_tokens = $4,
			     context_session_id = $2,
			     context_updated_at = now(),
			     state_seq = GREATEST(
			       state_seq,
			       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
			     ) + 1
			 WHERE id = $1
			   AND (active_actor_uid = $2 OR kagent_session_id = $2)
			 RETURNING org_id::text, user_id::text`,
			chatID, sessionID, occupiedTokens, limitTokens,
		).Scan(&orgID, &userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		updated = true
		occ := occupiedTokens
		lim := limitTokens
		sid := sessionID
		var mdl *string
		if strings.TrimSpace(model) != "" {
			m := strings.TrimSpace(model)
			mdl = &m
		}
		return notifyContextUsageTx(ctx, tx, orgID, userID, chatID, &occ, &lim, &sid, mdl)
	})
	return updated, err
}

// GetContextOccupancy returns the active Session's reported context occupancy.
// When unreported, missing a positive limit, or belonging to a replaced Session,
// Tokens and ContextLimit are nil.
func (s *Store) GetContextOccupancy(ctx context.Context, orgID, chatID string) (*ContextOccupancy, error) {
	var occ, lim *int
	var ctxSession, activeSession *string
	var updatedAt *time.Time
	err := s.pool.QueryRow(ctx,
		`SELECT context_occupied_tokens, context_limit_tokens, context_session_id,
		        COALESCE(active_actor_uid, kagent_session_id), context_updated_at
		 FROM chats WHERE id = $1 AND org_id = $2`,
		chatID, orgID,
	).Scan(&occ, &lim, &ctxSession, &activeSession, &updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound("no such thread")
	}
	if err != nil {
		return nil, err
	}
	if occ == nil || lim == nil || *occ < 0 || *lim <= 0 {
		return &ContextOccupancy{}, nil
	}
	if activeSession != nil && ctxSession != nil && *activeSession != *ctxSession {
		return &ContextOccupancy{}, nil
	}
	out := &ContextOccupancy{
		Tokens:       occ,
		ContextLimit: lim,
		SessionID:    ctxSession,
	}
	if updatedAt != nil {
		ts := updatedAt.UTC().Format(time.RFC3339Nano)
		out.UpdatedAt = &ts
	}
	return out, nil
}

// ClearContextOccupancy resets context occupancy columns on chatID and notifies guild_context_usage.
func (s *Store) ClearContextOccupancy(ctx context.Context, chatID string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var orgID, userID string
		err := tx.QueryRow(ctx,
			`UPDATE chats
			 SET context_occupied_tokens = NULL,
			     context_limit_tokens = NULL,
			     context_session_id = NULL,
			     context_updated_at = NULL,
			     state_seq = GREATEST(
			       state_seq,
			       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
			     ) + 1
			 WHERE id = $1
			 RETURNING org_id::text, user_id::text`,
			chatID,
		).Scan(&orgID, &userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return notifyContextUsageTx(ctx, tx, orgID, userID, chatID, nil, nil, nil, nil)
	})
}

// SetGenerating sets chats.generating and notifies guild_chat_status.
func (s *Store) SetGenerating(ctx context.Context, orgID, userID, chatID string, generating bool) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE chats
			 SET generating = $2,
			     state_seq = GREATEST(
			       state_seq,
			       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
			     ) + 1
			 WHERE id = $1 AND org_id = $3`,
			chatID, generating, orgID,
		); err != nil {
			return err
		}
		return notifyChatStatusTx(ctx, tx, orgID, userID, chatID, generating)
	})
}

// ReconcileGenerating recomputes chats.generating from active running turn_commands.
func (s *Store) ReconcileGenerating(ctx context.Context, orgID, chatID string) (bool, error) {
	var gen bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var userID string
		var prev bool
		if err := tx.QueryRow(ctx,
			`SELECT user_id::text, generating FROM chats WHERE id = $1 AND org_id = $2 FOR UPDATE`,
			chatID, orgID,
		).Scan(&userID, &prev); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS(
			   SELECT 1 FROM turn_commands
			   WHERE chat_id = $1 AND status = 'running' AND finished_at IS NULL
			 )`,
			chatID,
		).Scan(&gen); err != nil {
			return err
		}
		if gen != prev {
			if _, err := tx.Exec(ctx,
				`UPDATE chats
				 SET generating = $2,
				     state_seq = GREATEST(
				       state_seq,
				       COALESCE((SELECT MAX(seq) FROM thread_events WHERE chat_id = chats.id), 0)
				     ) + 1
				 WHERE id = $1`,
				chatID, gen,
			); err != nil {
				return err
			}
			return notifyChatStatusTx(ctx, tx, orgID, userID, chatID, gen)
		}
		return nil
	})
	return gen, err
}

// HasApprovalRequest reports whether an approval_request event exists for (chatID, callID).
func (s *Store) HasApprovalRequest(ctx context.Context, chatID, callID string) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM thread_events
		   WHERE chat_id = $1 AND type = 'approval_request' AND payload->>'call_id' = $2
		 )`,
		chatID, callID,
	).Scan(&exists)
	return exists, err
}

// LatestApprovalDecision returns the settled approval_decision for (chatID, callID), or nil.
func (s *Store) LatestApprovalDecision(ctx context.Context, chatID, callID string) (*ApprovalDecision, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx,
		`SELECT payload FROM thread_events
		 WHERE chat_id = $1 AND type = 'approval_decision' AND payload->>'call_id' = $2
		 ORDER BY seq DESC LIMIT 1`,
		chatID, callID,
	).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var d ApprovalDecision
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// SettleApproval records a single approval_decision event for (chatID, callID) idempotently.
func (s *Store) SettleApproval(ctx context.Context, chatID, callID string, build func(generating bool) ApprovalDecision) (*ApprovalDecision, bool, error) {
	var result ApprovalDecision
	var appended bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var generating bool
		if err := tx.QueryRow(ctx, `SELECT generating FROM chats WHERE id = $1 FOR UPDATE`, chatID).Scan(&generating); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound("no such thread")
			}
			return err
		}
		var existingRaw []byte
		err := tx.QueryRow(ctx,
			`SELECT payload FROM thread_events
			 WHERE chat_id = $1 AND type = 'approval_decision' AND payload->>'call_id' = $2
			 ORDER BY seq DESC LIMIT 1`,
			chatID, callID,
		).Scan(&existingRaw)
		if err == nil {
			return json.Unmarshal(existingRaw, &result)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		dec := build(generating)
		payloadMap := map[string]any{
			"type":     "approval_decision",
			"call_id":  dec.CallID,
			"approved": dec.Approved,
			"expired":  dec.Expired,
		}
		if dec.Reason != nil {
			payloadMap["reason"] = *dec.Reason
		}
		raw, _ := json.Marshal(payloadMap)
		eventID := KagentEventID("approval-decision:" + chatID + ":" + callID)
		_, ins, err := AppendEventTx(ctx, tx, chatID, eventID, "approval_decision", raw)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE dispatch_approvals da SET approved=$3
			WHERE da.consumed_at IS NULL AND da.request_event_id=(SELECT id FROM thread_events
				WHERE chat_id=$1 AND type='approval_request'
				AND payload->>'call_id'=$2 ORDER BY seq DESC LIMIT 1)`, chatID, callID, dec.Approved && !dec.Expired); err != nil {
			return err
		}

		result = dec
		appended = ins
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return &result, appended, nil
}

// QuestionAnswer returns recorded answers for (chatID, requestID), or nil.
func (s *Store) QuestionAnswer(ctx context.Context, chatID, requestID string) ([][]string, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx,
		`SELECT payload FROM thread_events
		 WHERE chat_id = $1 AND type = 'question_answer' AND payload->>'request_id' = $2
		 ORDER BY seq DESC LIMIT 1`,
		chatID, requestID,
	).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Answers [][]string `json:"answers"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	return parsed.Answers, nil
}

// RecordUsageEvent persists one execution's usage row into PostgreSQL usage_events
// deduplicated by execution_key. Returns true if a new row was inserted.
func (s *Store) RecordUsageEvent(ctx context.Context, in UsageEventInput) (bool, error) {
	return recordUsageEvent(ctx, s.pool, in)
}

// RecordUsageEventTx persists one execution's usage row into PostgreSQL usage_events
// within an existing transaction, deduplicated by execution_key. Returns true
// if a new row was inserted.
func RecordUsageEventTx(ctx context.Context, tx pgx.Tx, in UsageEventInput) (bool, error) {
	return recordUsageEvent(ctx, tx, in)
}

func recordUsageEvent(ctx context.Context, q db.Querier, in UsageEventInput) (bool, error) {
	if strings.TrimSpace(in.ExecutionKey) == "" {
		return false, ErrBadRequest("execution_key is required")
	}
	var teamID *string
	if in.TeamID != nil && strings.TrimSpace(*in.TeamID) != "" {
		trimmed := strings.TrimSpace(*in.TeamID)
		teamID = &trimmed
	} else if in.UserID != nil && strings.TrimSpace(*in.UserID) != "" && strings.TrimSpace(in.OrgID) != "" {
		var resolvedTeamID string
		err := q.QueryRow(ctx,
			`SELECT t.id::text
			 FROM teams t
			 JOIN team_members m ON m.team_id = t.id
			 WHERE m.user_id = $1::uuid AND t.org_id = $2::uuid
			 ORDER BY t.created_at ASC, t.id ASC
			 LIMIT 1`,
			strings.TrimSpace(*in.UserID), strings.TrimSpace(in.OrgID),
		).Scan(&resolvedTeamID)
		if err == nil {
			teamID = &resolvedTeamID
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
	}
	tag, err := q.Exec(ctx,
		`INSERT INTO usage_events
		   (id, org_id, user_id, team_id, chat_id, run_id, execution_key, model,
		    input_tokens, output_tokens, reasoning_tokens, cached_tokens, token_known)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		 ON CONFLICT (execution_key) DO NOTHING`,
		crypto.UUIDv7(), in.OrgID, in.UserID, teamID, in.ChatID, in.RunID,
		in.ExecutionKey, in.Model,
		in.InputTokens, in.OutputTokens, in.ReasoningTokens, in.CachedTokens, in.TokenKnown,
	)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() == 1 && strings.TrimSpace(in.OrgID) != "" && in.UserID != nil && strings.TrimSpace(*in.UserID) != "" {
		if body, merr := json.Marshal(map[string]string{"org_id": in.OrgID}); merr == nil {
			_ = db.Notify(ctx, q, "guild_admin_compliance", string(body))
		}
	}
	return tag.RowsAffected() == 1, nil
}

func notifyChatUpdatedTx(ctx context.Context, tx pgx.Tx, orgID, userID, chatID string) error {
	payload, _ := json.Marshal(map[string]string{
		"org_id":  orgID,
		"user_id": userID,
		"chat_id": chatID,
		"action":  "updated",
	})
	return db.Notify(ctx, tx, "guild_chats", string(payload))
}

func notifyWorkspaceTx(ctx context.Context, tx pgx.Tx, orgID, userID string, parts []string) error {
	body, _ := json.Marshal(map[string]any{
		"org_id":  orgID,
		"user_id": userID,
		"parts":   parts,
	})
	return db.Notify(ctx, tx, "guild_workspace", string(body))
}

func notifyChatStatusTx(ctx context.Context, tx pgx.Tx, orgID, userID, chatID string, generating bool) error {
	return notifyChatStatusSettledTx(ctx, tx, orgID, userID, chatID, generating, "")
}

func notifyChatStatusSettledTx(ctx context.Context, tx pgx.Tx, orgID, userID, chatID string, generating bool, settledTurnID string) error {
	payload := map[string]any{
		"org_id":     orgID,
		"user_id":    userID,
		"chat_id":    chatID,
		"generating": generating,
	}
	if settledTurnID != "" {
		payload["settled_turn_id"] = settledTurnID
	}
	body, _ := json.Marshal(payload)
	return db.Notify(ctx, tx, "guild_chat_status", string(body))
}

func notifyContextUsageTx(ctx context.Context, tx pgx.Tx, orgID, userID, chatID string, tokens, limit *int, sessionID, model *string) error {
	body, _ := json.Marshal(map[string]any{
		"org_id":        orgID,
		"user_id":       userID,
		"chat_id":       chatID,
		"tokens":        tokens,
		"context_limit": limit,
		"session_id":    sessionID,
		"model":         model,
	})
	if err := db.Notify(ctx, tx, "guild_context_usage", string(body)); err != nil {
		return err
	}
	return db.Notify(ctx, tx, "guild_compaction", chatID)
}

func nullableJSONString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func notifyChatMetadataTx(ctx context.Context, tx pgx.Tx, orgID, chatID string, titleMoved, flagsMoved bool) error {
	var (
		threadID      string
		agentID       string
		userID        string
		threadType    string
		execRole      string
		parentID      string
		parentAgentID string
		parentRole    string
		internal      bool
	)
	err := tx.QueryRow(ctx, `
		SELECT t.id::text, t.agent_id::text, t.user_id::text, t.type,
		       COALESCE(t.execution_role, ''), COALESCE(t.parent_thread_id::text, ''),
		       COALESCE(p.agent_id::text, ''), COALESCE(p.execution_role, ''),
		       COALESCE(c.internal, false)
		FROM agent_threads t
		JOIN chats c ON c.id = t.chat_id
		LEFT JOIN agent_threads p ON p.id = t.parent_thread_id
		WHERE t.chat_id = $1::uuid
		LIMIT 1
	`, chatID).Scan(&threadID, &agentID, &userID, &threadType, &execRole, &parentID, &parentAgentID, &parentRole, &internal)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := db.Notify(ctx, tx, "guild_subagent_tree", chatID); err != nil {
			return err
		}
		return db.Notify(ctx, tx, "guild_activity_conversation", chatID)
	}
	if err != nil {
		return err
	}

	if !internal && (threadType == "user" || parentRole == "coordinator") {
		if flagsMoved || titleMoved {
			atPayload, _ := json.Marshal(map[string]string{
				"org_id":   orgID,
				"user_id":  userID,
				"agent_id": agentID,
			})
			if err := db.Notify(ctx, tx, "guild_agent_threads", string(atPayload)); err != nil {
				return err
			}
			if parentRole == "coordinator" && parentAgentID != "" && parentAgentID != agentID {
				parentPayload, _ := json.Marshal(map[string]string{
					"org_id":   orgID,
					"user_id":  userID,
					"agent_id": parentAgentID,
				})
				if err := db.Notify(ctx, tx, "guild_agent_threads", string(parentPayload)); err != nil {
					return err
				}
			}
		}
	}

	treeChats := []string{chatID}
	if titleMoved {
		rows, qerr := tx.Query(ctx, `
			WITH RECURSIVE up AS (
				SELECT id, parent_thread_id, chat_id FROM agent_threads WHERE id = $1::uuid
				UNION ALL
				SELECT t.id, t.parent_thread_id, t.chat_id
				FROM agent_threads t JOIN up ON t.id = up.parent_thread_id
			)
			SELECT DISTINCT chat_id::text FROM (
				SELECT chat_id FROM up
				UNION
				SELECT chat_id FROM agent_threads WHERE parent_thread_id = $1::uuid
				UNION
				SELECT chat_id FROM agent_threads WHERE origin_thread_id = $1::uuid
			) c
			WHERE chat_id <> $2::uuid
		`, threadID, chatID)
		if qerr != nil {
			return qerr
		}
		for rows.Next() {
			var cid string
			if err := rows.Scan(&cid); err != nil {
				rows.Close()
				return err
			}
			treeChats = append(treeChats, cid)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	for _, cid := range treeChats {
		if err := db.Notify(ctx, tx, "guild_subagent_tree", cid); err != nil {
			return err
		}
	}

	activityChats := []string{chatID}
	actRows, qerr := tx.Query(ctx, `
		SELECT DISTINCT chat_id::text
		FROM agent_threads
		WHERE chat_id <> $1::uuid
		  AND (
		    ($2 <> '' AND id = NULLIF($2, '')::uuid)
		    OR parent_thread_id = $3::uuid
		    OR ($4 IN ('coordinator', 'reflection') AND agent_id = $5::uuid)
		  )
	`, chatID, parentID, threadID, execRole, agentID)
	if qerr != nil {
		return qerr
	}
	for actRows.Next() {
		var cid string
		if err := actRows.Scan(&cid); err != nil {
			actRows.Close()
			return err
		}
		activityChats = append(activityChats, cid)
	}
	actRows.Close()
	if err := actRows.Err(); err != nil {
		return err
	}
	for _, cid := range activityChats {
		if err := db.Notify(ctx, tx, "guild_activity_conversation", cid); err != nil {
			return err
		}
	}
	return nil
}
