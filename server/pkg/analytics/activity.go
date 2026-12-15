package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
)

// ConversationOwner is the owner summary attached to an Activity conversation.
type ConversationOwner struct {
	ID          string  `json:"id"`
	Email       string  `json:"email"`
	DisplayName *string `json:"display_name"`
	AvatarURL   *string `json:"avatar_url,omitempty"`
}

// ConversationAgent is the optional Agent summary attached to an Activity conversation.
type ConversationAgent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ConversationThread is the optional thread linkage for a conversation or run.
type ConversationThread struct {
	ID             string  `json:"id"`
	ChatID         string  `json:"chat_id"`
	Type           string  `json:"type"`
	ParentThreadID *string `json:"parent_thread_id"`
	ParentChatID   *string `json:"parent_chat_id"`
	ParentTitle    *string `json:"parent_title"`
}

// ConversationRow is one conversation header matching protocol/rest.schema.json#/$defs/ConversationRow.
type ConversationRow struct {
	ID             string              `json:"id"`
	Internal       bool                `json:"internal,omitempty"`
	Title          *string             `json:"title"`
	Owner          ConversationOwner   `json:"owner"`
	Agent          *ConversationAgent  `json:"agent"`
	Thread         *ConversationThread `json:"thread"`
	CreatedAt      string              `json:"created_at"`
	LastActivityAt string              `json:"last_activity_at"`
	Messages       int                 `json:"messages"`
	Runs           int                 `json:"runs"`
	OpenRuns       int                 `json:"open_runs"`
	FailedRuns     int                 `json:"failed_runs"`
	Archived       bool                `json:"archived"`
	Deleted        bool                `json:"deleted"`
}

// ActivityConversationRow is one conversation row with PostgreSQL-computed usage and run totals,
// matching protocol/rest.schema.json#/$defs/ActivityConversationRow.
type ActivityConversationRow struct {
	ID              string              `json:"id"`
	Internal        bool                `json:"internal,omitempty"`
	Title           *string             `json:"title"`
	Owner           ConversationOwner   `json:"owner"`
	Agent           *ConversationAgent  `json:"agent"`
	Thread          *ConversationThread `json:"thread"`
	CreatedAt       string              `json:"created_at"`
	LastActivityAt  string              `json:"last_activity_at"`
	Messages        int                 `json:"messages"`
	RunCount        int                 `json:"-"`
	Runs            int                 `json:"runs"`
	OpenRuns        int                 `json:"open_runs"`
	FailedRuns      int                 `json:"failed_runs"`
	InputTokens     int64               `json:"tokens_in"`
	OutputTokens    int64               `json:"tokens_out"`
	ReasoningTokens int64               `json:"-"`
	CachedTokens    int64               `json:"-"`
	UnknownCount    int64               `json:"-"`
	Calls           int64               `json:"calls"`
	Errors          int64               `json:"errors"`
	ToolCalls       int64               `json:"tool_calls"`
	CostUSD         float64             `json:"cost_usd"`
	Archived        bool                `json:"archived"`
	Deleted         bool                `json:"deleted"`
}

// ToConversationRow strips list-only usage totals for ConversationSnapshot.
func (c ActivityConversationRow) ToConversationRow() ConversationRow {
	return ConversationRow{
		ID:             c.ID,
		Internal:       c.Internal,
		Title:          c.Title,
		Owner:          c.Owner,
		Agent:          c.Agent,
		Thread:         c.Thread,
		CreatedAt:      c.CreatedAt,
		LastActivityAt: c.LastActivityAt,
		Messages:       c.Messages,
		Runs:           c.Runs,
		OpenRuns:       c.OpenRuns,
		FailedRuns:     c.FailedRuns,
		Archived:       c.Archived,
		Deleted:        c.Deleted,
	}
}

// RelatedThread is a child or related conversation shown in conversation detail.
type RelatedThread struct {
	ID       string  `json:"id"`
	Title    *string `json:"title"`
	Internal bool    `json:"internal"`
}

// ThreadEventRow is one durable event from thread_events matching protocol/rest.schema.json#/$defs/ThreadEventRow.
type ThreadEventRow struct {
	ID        string          `json:"id"`
	ChatID    string          `json:"chat_id"`
	Seq       int64           `json:"seq"`
	Type      string          `json:"-"`
	Event     json.RawMessage `json:"event"`
	CreatedAt string          `json:"created_at"`
}

// ConversationMessageItem is a flattened transcript item for Activity views.
type ConversationMessageItem struct {
	Kind string `json:"kind"`
	Seq  int64  `json:"seq"`
	Role string `json:"role"`
	Text string `json:"text"`
	TS   string `json:"ts"`
}

// ConversationFilters filters GET /api/v1/activity/conversations.
type ConversationFilters struct {
	OrgID             string
	UserID            string // non-empty filters to one owner
	IncludeBackground bool
	From              *time.Time
	To                *time.Time
	Before            *time.Time // cursor: strictly older last_activity_at
	AgentID           string
	Query             string
	Limit             int
	Offset            int
}

// ConversationDetail is returned by GET /api/v1/activity/conversations/{id} matching ConversationSnapshot.
type ConversationDetail struct {
	Conversation   ConversationRow           `json:"conversation"`
	RelatedThreads []RelatedThread           `json:"related_threads"`
	Items          []ConversationMessageItem `json:"items"`
	Events         []ThreadEventRow          `json:"events"`
	HasMore        bool                      `json:"has_more"`
}

const conversationSelectExpr = `
	SELECT c.id::text, c.title, c.internal, c.created_at,
	       c.user_id::text, u.email, u.display_name, u.avatar_url,
	       c.archived_at IS NOT NULL AS archived, c.deleted_at IS NOT NULL AS deleted,
	       COALESCE(
	         xt.id::text,
	         CASE WHEN c.parent_chat_id IS NOT NULL OR c.subagent_run_id IS NOT NULL OR sr.id IS NOT NULL THEN c.id::text ELSE NULL END
	       ) AS thread_id,
	       COALESCE(
	         xt.type,
	         CASE WHEN c.parent_chat_id IS NOT NULL OR c.subagent_run_id IS NOT NULL OR sr.id IS NOT NULL THEN 'subagent' ELSE NULL END
	       ) AS thread_type,
	       xt.parent_thread_id::text,
	       COALESCE(pt.chat_id::text, pc.id::text) AS parent_chat_id,
	       COALESCE(pt.title, pc.title) AS parent_title,
	       COALESCE(xt.agent_id::text, c.profile_id::text, sr.profile_id::text, NULLIF(c.kagent_agent, '')) AS agent_id,
	       COALESCE(
	         NULLIF(a.name, ''),
	         NULLIF(pr.label, ''),
	         NULLIF(pr.slug, ''),
	         NULLIF(srp.label, ''),
	         NULLIF(srp.slug, ''),
	         NULLIF(split_part(COALESCE(c.kagent_agent, ''), '/', 2), ''),
	         NULLIF(c.kagent_agent, '')
	       ) AS agent_name,
	       COALESCE(le.created_at, c.created_at) AS last_activity_at,
	       COALESCE(msg.messages, 0)::int AS messages,
	       COALESCE(runs.runs, 0)::int AS runs,
	       COALESCE(runs.open_runs, 0)::int AS open_runs,
	       COALESCE(runs.failed_runs, 0)::int AS failed_runs,
	       COALESCE(ue.input_tokens, 0)::bigint AS input_tokens,
	       COALESCE(ue.output_tokens, 0)::bigint AS output_tokens,
	       COALESCE(ue.reasoning_tokens, 0)::bigint AS reasoning_tokens,
	       COALESCE(ue.cached_tokens, 0)::bigint AS cached_tokens,
	       COALESCE(ue.unknown_count, 0)::bigint AS unknown_count,
	       COALESCE(ue.calls, 0)::bigint AS calls
`

func scanConversationRow(row pgx.Row) (*ActivityConversationRow, error) {
	var c ActivityConversationRow
	var createdAt, lastActivity time.Time
	var threadID, threadType, parentThreadID, parentChatID, parentTitle *string
	var agentID, agentName *string
	err := row.Scan(
		&c.ID, &c.Title, &c.Internal, &createdAt,
		&c.Owner.ID, &c.Owner.Email, &c.Owner.DisplayName, &c.Owner.AvatarURL,
		&c.Archived, &c.Deleted,
		&threadID, &threadType,
		&parentThreadID, &parentChatID, &parentTitle,
		&agentID, &agentName,
		&lastActivity,
		&c.Messages, &c.Runs, &c.OpenRuns, &c.FailedRuns,
		&c.InputTokens, &c.OutputTokens, &c.ReasoningTokens, &c.CachedTokens,
		&c.UnknownCount, &c.Calls,
	)
	if err != nil {
		return nil, err
	}
	c.RunCount = c.Runs
	c.Errors = int64(c.FailedRuns)
	c.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	c.LastActivityAt = lastActivity.UTC().Format(time.RFC3339Nano)
	if agentID != nil {
		name := ""
		if agentName != nil {
			name = *agentName
		}
		c.Agent = &ConversationAgent{ID: *agentID, Name: name}
	}
	if threadID != nil {
		tt := "user"
		if threadType != nil {
			tt = *threadType
		}
		c.Thread = &ConversationThread{
			ID:             *threadID,
			ChatID:         c.ID,
			Type:           tt,
			ParentThreadID: parentThreadID,
			ParentChatID:   parentChatID,
			ParentTitle:    parentTitle,
		}
	}
	return &c, nil
}

// ListConversations queries PostgreSQL chats, usage_events, and agent_runs directly
// with search, date window, owner/admin scoping, and cursor/offset pagination.
func (s *Store) ListConversations(ctx context.Context, filter ConversationFilters) ([]ActivityConversationRow, int, *string, error) {
	if filter.Limit < 1 {
		filter.Limit = 100
	}
	if filter.Limit > 500 {
		filter.Limit = 500
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}

	args := []any{filter.OrgID}
	where := []string{"c.org_id = $1::uuid", "c.deleted_at IS NULL"}
	if !filter.IncludeBackground {
		where = append(where, "NOT c.internal")
	}
	if filter.UserID != "" {
		args = append(args, filter.UserID)
		where = append(where, fmt.Sprintf("c.user_id = $%d::uuid", len(args)))
	}
	if filter.AgentID != "" {
		args = append(args, filter.AgentID)
		if crypto.IsUUID(filter.AgentID) {
			where = append(where, fmt.Sprintf("(xt.agent_id = $%d::uuid OR c.profile_id = $%d::uuid)", len(args), len(args)))
		} else {
			where = append(where, fmt.Sprintf("(c.kagent_agent = $%d OR pr.slug = $%d)", len(args), len(args)))
		}
	}
	if filter.From != nil {
		args = append(args, filter.From.UTC())
		where = append(where, fmt.Sprintf("COALESCE(le.created_at, c.created_at) >= $%d::timestamptz", len(args)))
	}
	if filter.To != nil {
		args = append(args, filter.To.UTC())
		where = append(where, fmt.Sprintf("COALESCE(le.created_at, c.created_at) <= $%d::timestamptz", len(args)))
	}
	if filter.Before != nil {
		args = append(args, filter.Before.UTC())
		where = append(where, fmt.Sprintf("COALESCE(le.created_at, c.created_at) < $%d::timestamptz", len(args)))
	}
	if strings.TrimSpace(filter.Query) != "" {
		args = append(args, "%"+strings.TrimSpace(filter.Query)+"%")
		idx := len(args)
		where = append(where, fmt.Sprintf(
			"(c.title ILIKE $%d OR u.display_name ILIKE $%d OR u.email ILIKE $%d OR a.name ILIKE $%d OR pr.label ILIKE $%d OR pr.slug ILIKE $%d OR c.kagent_agent ILIKE $%d)",
			idx, idx, idx, idx, idx, idx, idx,
		))
	}
	predicate := strings.Join(where, " AND ")

	var total int
	err := s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT COUNT(*)::int
		 FROM chats c
		 JOIN users u ON u.id = c.user_id
		 LEFT JOIN agent_threads xt ON xt.chat_id = c.id
		 LEFT JOIN agents a ON a.id = xt.agent_id
		 LEFT JOIN profiles pr ON pr.id = c.profile_id
		 LEFT JOIN LATERAL (
		   SELECT e.created_at FROM thread_events e WHERE e.chat_id = c.id ORDER BY e.seq DESC LIMIT 1
		 ) le ON true
		 WHERE %s`, predicate),
		args...,
	).Scan(&total)
	if err != nil {
		return nil, 0, nil, err
	}

	args = append(args, filter.Limit, filter.Offset)
	limitIdx := len(args) - 1
	offsetIdx := len(args)

	rows, err := s.pool.Query(ctx,
		fmt.Sprintf(`%s
		 FROM chats c
		 JOIN users u ON u.id = c.user_id
		 LEFT JOIN agent_threads xt ON xt.chat_id = c.id
		 LEFT JOIN agent_threads pt ON pt.id = xt.parent_thread_id AND pt.execution_role <> 'coordinator'
		 LEFT JOIN agents a ON a.id = xt.agent_id
		 LEFT JOIN profiles pr ON pr.id = c.profile_id
		 LEFT JOIN LATERAL (
		   SELECT sr2.id, sr2.parent_chat_id, sr2.parent_subagent_id, sr2.profile_id
		   FROM subagent_runs sr2
		   WHERE sr2.id = c.subagent_run_id OR sr2.child_chat_id = c.id
		   ORDER BY (sr2.id = c.subagent_run_id) DESC, sr2.created_at DESC
		   LIMIT 1
		 ) sr ON true
		 LEFT JOIN subagent_runs psr ON psr.id = sr.parent_subagent_id
		 LEFT JOIN profiles srp ON srp.id = sr.profile_id
		 LEFT JOIN chats pc ON pc.id = COALESCE(psr.child_chat_id, sr.parent_chat_id, c.parent_chat_id) AND NOT pc.internal
		 LEFT JOIN LATERAL (
		   SELECT e.created_at FROM thread_events e WHERE e.chat_id = c.id ORDER BY e.seq DESC LIMIT 1
		 ) le ON true
		 LEFT JOIN LATERAL (
		   SELECT COUNT(*)::int AS messages FROM thread_events e
		   WHERE e.chat_id = c.id AND e.type IN ('user_message', 'assistant_message')
		 ) msg ON true
		 LEFT JOIN LATERAL (
		   SELECT COUNT(*)::int AS runs,
		          COUNT(*) FILTER (WHERE r.status IN ('queued', 'running'))::int AS open_runs,
		          COUNT(*) FILTER (WHERE r.status = 'failed')::int AS failed_runs
		   FROM agent_runs r
		   WHERE r.chat_id = c.id OR (r.chat_id IS NULL AND r.thread_id = xt.id)
		 ) runs ON true
		 LEFT JOIN LATERAL (
		   SELECT COALESCE(SUM(u2.input_tokens) FILTER (WHERE u2.token_known), 0)::bigint AS input_tokens,
		          COALESCE(SUM(u2.output_tokens) FILTER (WHERE u2.token_known), 0)::bigint AS output_tokens,
		          COALESCE(SUM(u2.reasoning_tokens) FILTER (WHERE u2.token_known), 0)::bigint AS reasoning_tokens,
		          COALESCE(SUM(u2.cached_tokens) FILTER (WHERE u2.token_known), 0)::bigint AS cached_tokens,
		          COUNT(*) FILTER (WHERE NOT u2.token_known)::bigint AS unknown_count,
		          COUNT(*)::bigint AS calls
		   FROM usage_events u2
		   WHERE u2.org_id = c.org_id AND u2.chat_id = c.id
		 ) ue ON true
		 WHERE %s
		 ORDER BY COALESCE(le.created_at, c.created_at) DESC, c.id DESC
		 LIMIT $%d OFFSET $%d`,
			conversationSelectExpr, predicate, limitIdx, offsetIdx,
		),
		args...,
	)
	if err != nil {
		return nil, 0, nil, err
	}
	defer rows.Close()

	out := make([]ActivityConversationRow, 0)
	for rows.Next() {
		row, err := scanConversationRow(rows)
		if err != nil {
			return nil, 0, nil, err
		}
		out = append(out, *row)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, nil, err
	}
	var nextCursor *string
	if len(out) == filter.Limit {
		c := out[len(out)-1].LastActivityAt
		nextCursor = &c
	}
	return out, total, nextCursor, nil
}

// GetConversationDetail returns one conversation header (with PG usage_events + runs totals),
// related threads, and a page of durable thread_events (older than beforeSeq if provided).
func (s *Store) GetConversationDetail(ctx context.Context, orgID, viewerID string, isAdmin bool, chatID string, beforeSeq *int64, limit int) (*ConversationDetail, error) {
	if limit < 1 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	row := s.pool.QueryRow(ctx,
		fmt.Sprintf(`%s
		 FROM chats c
		 JOIN users u ON u.id = c.user_id
		 LEFT JOIN agent_threads xt ON xt.chat_id = c.id
		 LEFT JOIN agent_threads pt ON pt.id = xt.parent_thread_id AND ($3::bool OR pt.execution_role <> 'coordinator')
		 LEFT JOIN agents a ON a.id = xt.agent_id
		 LEFT JOIN profiles pr ON pr.id = c.profile_id
		 LEFT JOIN LATERAL (
		   SELECT sr2.id, sr2.parent_chat_id, sr2.parent_subagent_id, sr2.profile_id
		   FROM subagent_runs sr2
		   WHERE sr2.id = c.subagent_run_id OR sr2.child_chat_id = c.id
		   ORDER BY (sr2.id = c.subagent_run_id) DESC, sr2.created_at DESC
		   LIMIT 1
		 ) sr ON true
		 LEFT JOIN subagent_runs psr ON psr.id = sr.parent_subagent_id
		 LEFT JOIN profiles srp ON srp.id = sr.profile_id
		 LEFT JOIN chats pc ON pc.id = COALESCE(psr.child_chat_id, sr.parent_chat_id, c.parent_chat_id) AND ($3::bool OR NOT pc.internal)
		 LEFT JOIN LATERAL (
		   SELECT e.created_at FROM thread_events e WHERE e.chat_id = c.id ORDER BY e.seq DESC LIMIT 1
		 ) le ON true
		 LEFT JOIN LATERAL (
		   SELECT COUNT(*)::int AS messages FROM thread_events e
		   WHERE e.chat_id = c.id AND e.type IN ('user_message', 'assistant_message')
		 ) msg ON true
		 LEFT JOIN LATERAL (
		   SELECT COUNT(*)::int AS runs,
		          COUNT(*) FILTER (WHERE r.status IN ('queued', 'running'))::int AS open_runs,
		          COUNT(*) FILTER (WHERE r.status = 'failed')::int AS failed_runs
		   FROM agent_runs r
		   WHERE r.chat_id = c.id OR (r.chat_id IS NULL AND r.thread_id = xt.id)
		 ) runs ON true
		 LEFT JOIN LATERAL (
		   SELECT COALESCE(SUM(u2.input_tokens) FILTER (WHERE u2.token_known), 0)::bigint AS input_tokens,
		          COALESCE(SUM(u2.output_tokens) FILTER (WHERE u2.token_known), 0)::bigint AS output_tokens,
		          COALESCE(SUM(u2.reasoning_tokens) FILTER (WHERE u2.token_known), 0)::bigint AS reasoning_tokens,
		          COALESCE(SUM(u2.cached_tokens) FILTER (WHERE u2.token_known), 0)::bigint AS cached_tokens,
		          COUNT(*) FILTER (WHERE NOT u2.token_known)::bigint AS unknown_count,
		          COUNT(*)::bigint AS calls
		   FROM usage_events u2
		   WHERE u2.org_id = c.org_id AND u2.chat_id = c.id
		 ) ue ON true
		 WHERE c.org_id = $1::uuid AND c.id = $2::uuid AND ($3::bool OR NOT c.internal)`,
			conversationSelectExpr,
		),
		orgID, chatID, isAdmin,
	)
	conv, err := scanConversationRow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("no such conversation")
	}
	if err != nil {
		return nil, err
	}
	if !isAdmin && conv.Owner.ID != viewerID {
		return nil, errNotFound("no such conversation")
	}

	evRows, err := s.pool.Query(ctx,
		`SELECT e.id::text, e.chat_id::text, e.seq, e.type,
		        CASE WHEN jsonb_typeof(e.payload) = 'object' THEN jsonb_build_object('type', e.type) || e.payload ELSE e.payload END,
		        e.created_at
		 FROM thread_events e
		 WHERE e.chat_id = $1::uuid
		   AND ($2::bigint IS NULL OR e.seq < $2::bigint)
		 ORDER BY e.seq DESC
		 LIMIT $3`,
		chatID, beforeSeq, limit+1,
	)
	if err != nil {
		return nil, err
	}
	var descEvents []ThreadEventRow
	for evRows.Next() {
		var e ThreadEventRow
		var createdAt time.Time
		if err := evRows.Scan(&e.ID, &e.ChatID, &e.Seq, &e.Type, &e.Event, &createdAt); err != nil {
			evRows.Close()
			return nil, err
		}
		e.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		descEvents = append(descEvents, e)
	}
	evRows.Close()
	if err := evRows.Err(); err != nil {
		return nil, err
	}

	hasMore := len(descEvents) > limit
	if hasMore {
		descEvents = descEvents[:limit]
	}
	// Reverse to chronological ascending order.
	events := make([]ThreadEventRow, len(descEvents))
	for i := range descEvents {
		events[len(descEvents)-1-i] = descEvents[i]
	}

	items := flattenMessageItems(events)

	related := make([]RelatedThread, 0)
	if beforeSeq == nil {
		var ownerArg *string
		if !isAdmin {
			ownerArg = &viewerID
		}
		relRows, err := s.pool.Query(ctx,
			`SELECT id, title, internal
			 FROM (
			   SELECT DISTINCT ON (c.id)
			          c.id::text AS id,
			          c.title,
			          c.internal,
			          c.created_at,
			          CASE WHEN t.execution_role = 'coordinator' THEN 0 ELSE 1 END AS coord_rank,
			          CASE WHEN t.parent_thread_id = source.id OR c.parent_chat_id = $2::uuid OR sr.parent_chat_id = $2::uuid OR psr.child_chat_id = $2::uuid THEN 0 ELSE 1 END AS direct_rank
			   FROM chats c
			   LEFT JOIN agent_threads t ON t.chat_id = c.id
			   LEFT JOIN agent_threads source ON source.chat_id = $2::uuid
			   LEFT JOIN subagent_runs sr ON sr.id = c.subagent_run_id OR sr.child_chat_id = c.id
			   LEFT JOIN subagent_runs psr ON psr.id = sr.parent_subagent_id
			   WHERE c.org_id = $1::uuid
			     AND c.id <> $2::uuid
			     AND c.deleted_at IS NULL
			     AND ($3::uuid IS NULL OR (NOT c.internal AND c.user_id = $3::uuid))
			     AND (
			       (source.id IS NOT NULL AND (
			         t.parent_thread_id = source.id
			         OR ($3::uuid IS NULL AND t.agent_id = source.agent_id AND t.execution_role IN ('coordinator', 'reflection'))
			       ))
			       OR c.parent_chat_id = $2::uuid
			       OR sr.parent_chat_id = $2::uuid
			       OR psr.child_chat_id = $2::uuid
			     )
			   ORDER BY c.id, coord_rank ASC, direct_rank ASC
			 ) rel
			 ORDER BY coord_rank ASC, direct_rank ASC, created_at DESC, id
			 LIMIT 40`,
			orgID, chatID, ownerArg,
		)
		if err == nil {
			for relRows.Next() {
				var rt RelatedThread
				if err := relRows.Scan(&rt.ID, &rt.Title, &rt.Internal); err == nil {
					related = append(related, rt)
				}
			}
			relRows.Close()
		}
	}

	return &ConversationDetail{
		Conversation:   conv.ToConversationRow(),
		RelatedThreads: related,
		Items:          items,
		Events:         events,
		HasMore:        hasMore,
	}, nil
}

func flattenMessageItems(events []ThreadEventRow) []ConversationMessageItem {
	items := make([]ConversationMessageItem, 0)
	for _, ev := range events {
		var role string
		switch ev.Type {
		case "user_message":
			role = "user"
		case "assistant_message":
			role = "assistant"
		case "system_message", "child_spawned", "child_result", "child_closed":
			role = "system"
		case "turn_error":
			role = "error"
		case "compaction":
			role = "compaction"
		default:
			continue
		}
		text := extractEventText(ev.Type, ev.Event)
		if role == "assistant" && strings.TrimSpace(text) == "" {
			continue
		}
		if len(text) > 8000 {
			text = text[:8000] + "…"
		}
		items = append(items, ConversationMessageItem{
			Kind: "message",
			Seq:  ev.Seq,
			Role: role,
			Text: text,
			TS:   ev.CreatedAt,
		})
	}
	return items
}

func extractEventText(evType string, raw json.RawMessage) string {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	if evType == "turn_error" {
		if s, ok := m["message"].(string); ok {
			return s
		}
	}
	if s, ok := m["content"].(string); ok && s != "" {
		return s
	}
	if s, ok := m["text"].(string); ok && s != "" {
		return s
	}
	if blocks, ok := m["blocks"].([]any); ok {
		var parts []string
		for _, b := range blocks {
			if bm, ok := b.(map[string]any); ok {
				if bm["type"] == "text" {
					if t, ok := bm["text"].(string); ok && t != "" {
						parts = append(parts, t)
					}
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}
