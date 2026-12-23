package threads

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
)

const (
	defaultHistoryPage     = 40
	maxHistoryPage         = 100
	maxEventChars          = 4000
	defaultSearchHits      = 15
	maxSearchHits          = 30
	maxHitsPerChat         = 3
	defaultRecentThreads   = 10
	maxRecentThreads       = 30
	previewMaxChars        = 240
	snippetRadius          = 90
	previewRadius          = 360
	minQueryChars          = 2
	fallbackEventScanLimit = 2000
)

// HistoryOptions filters and paginates ThreadHistory reads.
type HistoryOptions struct {
	TargetChatID string
	Role         string // "", "user", or "assistant"
	Text         string
	BeforeSeq    *int64
	AfterSeq     *int64
	AroundSeq    *int64
	Limit        int
}

// HistoryEvent is one bounded event entry returned by ThreadHistory.
type HistoryEvent struct {
	Seq  int64  `json:"seq"`
	Type string `json:"type"`
	TS   string `json:"ts"`
	Text string `json:"text"`
}

// HistoryResult is the cursor-paginated output of ThreadHistory.
type HistoryResult struct {
	Events        []HistoryEvent `json:"events"`
	NextBeforeSeq *int64         `json:"nextBeforeSeq"`
	NextAfterSeq  *int64         `json:"nextAfterSeq,omitempty"`
}

// SearchOptions bounds and filters ThreadSearch results.
type SearchOptions struct {
	Limit         int
	ProjectID     string
	After         *time.Time
	Before        *time.Time
	TargetChatID  string
	ExcludeChatID string
}

// SearchHit is one snippet or title hit returned by ThreadSearch.
type SearchHit struct {
	ChatID    string  `json:"chat_id"`
	ChatTitle *string `json:"chat_title"`
	Seq       int64   `json:"seq"`
	Type      string  `json:"type"`
	TS        string  `json:"ts"`
	Snippet   string  `json:"snippet"`
	Preview   string  `json:"preview,omitempty"`
	Archived  bool    `json:"archived"`
	ProjectID *string `json:"project_id"`
}

// SearchResult is the bounded output of ThreadSearch.
type SearchResult struct {
	Hits      []SearchHit `json:"hits"`
	Truncated bool        `json:"truncated"`
}

// RecentThreadsOptions filters and bounds RecentThreads reads.
type RecentThreadsOptions struct {
	ProjectID       string
	After           *time.Time
	Before          *time.Time
	IncludeArchived bool
	ExcludeChatID   string
	Limit           int
}

// RecentThreadSummary is one Thread overview entry returned by RecentThreads.
type RecentThreadSummary struct {
	ChatID               string  `json:"chat_id"`
	Title                *string `json:"title"`
	ProjectID            *string `json:"project_id"`
	ProjectName          *string `json:"project_name"`
	Archived             bool    `json:"archived"`
	CreatedAt            string  `json:"created_at"`
	LastActivityAt       string  `json:"last_activity_at"`
	MessageCount         int     `json:"message_count"`
	FirstUserPreview     string  `json:"first_user_preview,omitempty"`
	LastAssistantPreview string  `json:"last_assistant_preview,omitempty"`
}

// RecentThreadsResult is the bounded output of RecentThreads.
type RecentThreadsResult struct {
	Threads   []RecentThreadSummary `json:"threads"`
	Truncated bool                  `json:"truncated"`
}

// ThreadHistory reads past messages for chatID (or opts.TargetChatID within the same owner scope),
// with server-side role/text filtering, backward (BeforeSeq), forward (AfterSeq), or centered
// (AroundSeq) cursor pagination, and legacy Pi fallback.
func (s *Store) ThreadHistory(ctx context.Context, orgID, userID, chatID string, opts HistoryOptions) (*HistoryResult, error) {
	if opts.AroundSeq != nil && (opts.BeforeSeq != nil || opts.AfterSeq != nil) {
		return nil, ErrBadRequest("around_seq cannot be combined with before_seq or after_seq")
	}
	if opts.BeforeSeq != nil && opts.AfterSeq != nil {
		return nil, ErrBadRequest("before_seq and after_seq cannot be combined")
	}

	targetID := chatID
	if opts.TargetChatID != "" && opts.TargetChatID != chatID {
		if !crypto.IsUUID(opts.TargetChatID) {
			return nil, ErrBadRequest("invalid target_chat_id")
		}
		same, err := s.sameOwner(ctx, orgID, userID, chatID, opts.TargetChatID)
		if err != nil {
			return nil, err
		}
		if !same {
			return nil, ErrNotFound("not_found")
		}
		targetID = opts.TargetChatID
	} else {
		ok, err := s.ownsChat(ctx, orgID, userID, chatID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrNotFound("not_found")
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultHistoryPage
	}
	if limit > maxHistoryPage {
		limit = maxHistoryPage
	}

	types := []string{"user_message", "assistant_message"}
	switch opts.Role {
	case "user":
		types = []string{"user_message"}
	case "assistant":
		types = []string{"assistant_message"}
	case "":
	default:
		return nil, ErrBadRequest("role must be user or assistant")
	}

	textFilter := strings.TrimSpace(opts.Text)
	var likePattern *string
	if textFilter != "" {
		p := "%" + escapeLike(strings.ToLower(textFilter)) + "%"
		likePattern = &p
	}

	// Mode 1: AroundSeq — returns chronological events before and at/after AroundSeq.
	if opts.AroundSeq != nil {
		beforeBudget := limit / 2
		var beforeEvents []HistoryEvent
		hasBefore := false
		if beforeBudget > 0 {
			var err error
			beforeEvents, err = s.queryHistoryEvents(ctx, targetID, types, likePattern, "<", *opts.AroundSeq, false, beforeBudget+1)
			if err != nil {
				return nil, err
			}
			if len(beforeEvents) > beforeBudget {
				hasBefore = true
				beforeEvents = beforeEvents[:beforeBudget]
			}
			// Reverse DESC slice to chronological ASC order.
			for i, j := 0, len(beforeEvents)-1; i < j; i, j = i+1, j-1 {
				beforeEvents[i], beforeEvents[j] = beforeEvents[j], beforeEvents[i]
			}
		}

		afterBudget := limit - len(beforeEvents)
		afterEvents, err := s.queryHistoryEvents(ctx, targetID, types, likePattern, ">=", *opts.AroundSeq, true, afterBudget+1)
		if err != nil {
			return nil, err
		}
		hasAfter := len(afterEvents) > afterBudget
		if hasAfter {
			afterEvents = afterEvents[:afterBudget]
		}

		events := make([]HistoryEvent, 0, len(beforeEvents)+len(afterEvents))
		events = append(events, beforeEvents...)
		events = append(events, afterEvents...)

		if len(events) == 0 {
			if legacy, lerr := s.legacyPiHistoryAround(ctx, targetID, opts.Role, textFilter, *opts.AroundSeq, limit); lerr == nil && legacy != nil {
				return legacy, nil
			}
		}

		var nextBeforeSeq, nextAfterSeq *int64
		if hasBefore && len(events) > 0 {
			first := events[0].Seq
			nextBeforeSeq = &first
		}
		if hasAfter && len(events) > 0 {
			last := events[len(events)-1].Seq
			nextAfterSeq = &last
		}
		return &HistoryResult{
			Events:        events,
			NextBeforeSeq: nextBeforeSeq,
			NextAfterSeq:  nextAfterSeq,
		}, nil
	}

	// Mode 2: AfterSeq — chronological forward pagination.
	if opts.AfterSeq != nil {
		events, err := s.queryHistoryEvents(ctx, targetID, types, likePattern, ">", *opts.AfterSeq, true, limit+1)
		if err != nil {
			return nil, err
		}
		if len(events) == 0 {
			if legacy, legacyMore, lerr := s.legacyPiHistoryRange(ctx, targetID, opts.Role, textFilter, ">", *opts.AfterSeq, true, limit); lerr == nil && len(legacy) > 0 {
				var next *int64
				if legacyMore {
					last := legacy[len(legacy)-1].Seq
					next = &last
				}
				return &HistoryResult{Events: legacy, NextAfterSeq: next}, nil
			}
		}
		more := len(events) > limit
		if more {
			events = events[:limit]
		}
		var nextAfterSeq *int64
		if more && len(events) > 0 {
			last := events[len(events)-1].Seq
			nextAfterSeq = &last
		}
		return &HistoryResult{
			Events:       events,
			NextAfterSeq: nextAfterSeq,
		}, nil
	}

	// Mode 3: Default or BeforeSeq — newest-first backward pagination.
	var events []HistoryEvent
	var err error
	if opts.BeforeSeq != nil {
		events, err = s.queryHistoryEvents(ctx, targetID, types, likePattern, "<", *opts.BeforeSeq, false, limit+1)
	} else {
		events, err = s.queryHistoryEvents(ctx, targetID, types, likePattern, "", 0, false, limit+1)
	}
	if err != nil {
		return nil, err
	}

	// Fallback to readable legacy Pi durable entries when thread_events has no rows.
	if len(events) == 0 {
		legacy, legacyMore, lerr := s.legacyPiHistory(ctx, targetID, opts.Role, textFilter, opts.BeforeSeq, limit)
		if lerr == nil && len(legacy) > 0 {
			var next *int64
			if legacyMore {
				last := legacy[len(legacy)-1].Seq
				next = &last
			}
			return &HistoryResult{Events: legacy, NextBeforeSeq: next}, nil
		}
	}

	more := len(events) > limit
	if more {
		events = events[:limit]
	}
	var nextBeforeSeq *int64
	if more && len(events) > 0 {
		last := events[len(events)-1].Seq
		nextBeforeSeq = &last
	}
	return &HistoryResult{
		Events:        events,
		NextBeforeSeq: nextBeforeSeq,
	}, nil
}

func (s *Store) queryHistoryEvents(
	ctx context.Context,
	chatID string,
	types []string,
	likePattern *string,
	seqOp string,
	seqBound int64,
	asc bool,
	limit int,
) ([]HistoryEvent, error) {
	order := "DESC"
	if asc {
		order = "ASC"
	}
	args := []any{chatID, types}
	var sb strings.Builder
	sb.WriteString(`SELECT seq, type, payload, created_at FROM thread_events WHERE chat_id = $1 AND type = ANY($2::text[])`)
	if seqOp != "" {
		args = append(args, seqBound)
		sb.WriteString(" AND seq ")
		sb.WriteString(seqOp)
		sb.WriteString(" $3")
	}
	if likePattern != nil {
		args = append(args, *likePattern)
		idx := len(args)
		sb.WriteString(" AND lower(guild_thread_event_text(type, payload)) LIKE $")
		sb.WriteString(intArgNum(idx))
		sb.WriteString(` ESCAPE '\'`)
	}
	args = append(args, limit)
	sb.WriteString(" ORDER BY seq ")
	sb.WriteString(order)
	sb.WriteString(" LIMIT $")
	sb.WriteString(intArgNum(len(args)))

	rows, err := s.pool.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	events := make([]HistoryEvent, 0)
	for rows.Next() {
		var seq int64
		var evType string
		var payload []byte
		var createdAt time.Time
		if err := rows.Scan(&seq, &evType, &payload, &createdAt); err != nil {
			return nil, err
		}
		events = append(events, HistoryEvent{
			Seq:  seq,
			Type: evType,
			TS:   createdAt.UTC().Format(time.RFC3339Nano),
			Text: clipRunes(ThreadEventText(evType, payload), maxEventChars),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}

func intArgNum(n int) string {
	switch n {
	case 3:
		return "3"
	case 4:
		return "4"
	case 5:
		return "5"
	case 6:
		return "6"
	default:
		return "7"
	}
}

// ThreadSearch searches messages and titles across non-deleted, non-internal Threads
// owned by (orgID, userID) using indexed PostgreSQL full-text search (simple + english + russian),
// with graceful fallback to extracted-text substring search for symbol-only queries.
func (s *Store) ThreadSearch(ctx context.Context, orgID, userID, chatID, query string, opts SearchOptions) (*SearchResult, error) {
	// Verify the caller's anchor chat belongs to (orgID, userID) when supplied.
	if chatID != "" {
		ok, err := s.ownsChat(ctx, orgID, userID, chatID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrNotFound("not_found")
		}
	}

	q := strings.TrimSpace(query)
	if utf8.RuneCountInString(q) < minQueryChars {
		return nil, ErrBadRequest("query needs at least 2 characters")
	}

	projectID, err := optionalUUIDArg(opts.ProjectID, "project_id")
	if err != nil {
		return nil, err
	}
	targetChatID, err := optionalUUIDArg(opts.TargetChatID, "target_chat_id")
	if err != nil {
		return nil, err
	}
	excludeChatID, err := optionalUUIDArg(opts.ExcludeChatID, "exclude_chat_id")
	if err != nil {
		return nil, err
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultSearchHits
	}
	if limit > maxSearchHits {
		limit = maxSearchHits
	}

	perChatCap := maxHitsPerChat
	if targetChatID != nil {
		perChatCap = limit + 1
	}

	lowerQ := strings.ToLower(q)
	hits, err := s.ftsSearch(ctx, orgID, userID, q, lowerQ, projectID, opts.After, opts.Before, targetChatID, excludeChatID, perChatCap, limit+1)
	if err != nil {
		return nil, err
	}

	// If FTS produced no hits, check whether websearch_to_tsquery stripped the query
	// completely (e.g. code punctuation like "::" or "->"). Fall back gracefully to
	// a bounded substring match on extracted message text and titles.
	if len(hits) == 0 {
		var hasFTS bool
		if qerr := s.pool.QueryRow(ctx,
			`SELECT numnode(websearch_to_tsquery('public.guild_fts'::regconfig, $1)) > 0`,
			q,
		).Scan(&hasFTS); qerr == nil && !hasFTS {
			likePattern := "%" + escapeLike(lowerQ) + "%"
			hits, err = s.substringFallbackSearch(ctx, orgID, userID, lowerQ, likePattern, projectID, opts.After, opts.Before, targetChatID, excludeChatID, perChatCap, limit+1)
			if err != nil {
				return nil, err
			}
		}
	}

	// Include readable legacy Pi entries if needed and room remains.
	if len(hits) <= limit {
		likePattern := "%" + escapeLike(lowerQ) + "%"
		legacyHits, lerr := s.legacyPiSearch(ctx, orgID, userID, lowerQ, likePattern, projectID, opts.After, opts.Before, targetChatID, excludeChatID, limit+1-len(hits))
		if lerr == nil && len(legacyHits) > 0 {
			hits = append(hits, legacyHits...)
		}
	}

	truncated := len(hits) > limit
	if truncated {
		hits = hits[:limit]
	}
	s.hydrateTitleHitPreviews(ctx, hits)
	return &SearchResult{Hits: hits, Truncated: truncated}, nil
}

// hydrateTitleHitPreviews populates Preview on title-matched threads with up
// to the latest three non-empty user/assistant messages in a single batched query.
func (s *Store) hydrateTitleHitPreviews(ctx context.Context, hits []SearchHit) {
	if s.pool == nil || len(hits) == 0 {
		return
	}
	seen := make(map[string]struct{})
	chatIDs := make([]string, 0)
	for _, h := range hits {
		if h.Type != "title" || h.Preview != "" || h.ChatID == "" {
			continue
		}
		if _, ok := seen[h.ChatID]; ok {
			continue
		}
		seen[h.ChatID] = struct{}{}
		chatIDs = append(chatIDs, h.ChatID)
	}
	if len(chatIDs) == 0 {
		return
	}

	rows, err := s.pool.Query(ctx,
		`WITH ranked AS (
		   SELECT
		     e.chat_id::text AS chat_id,
		     e.type,
		     btrim(guild_thread_event_text(e.type, e.payload)) AS body,
		     e.seq,
		     ROW_NUMBER() OVER (PARTITION BY e.chat_id ORDER BY e.seq DESC) AS rn
		   FROM thread_events e
		   WHERE e.chat_id = ANY($1::uuid[])
		     AND e.type IN ('user_message', 'assistant_message')
		     AND btrim(guild_thread_event_text(e.type, e.payload)) <> ''
		 )
		 SELECT chat_id, type, body
		 FROM ranked
		 WHERE rn <= 3
		 ORDER BY chat_id, seq ASC`,
		chatIDs,
	)
	if err != nil {
		return
	}
	defer rows.Close()

	byChat := make(map[string][]string, len(chatIDs))
	for rows.Next() {
		var cid, evType, body string
		if err := rows.Scan(&cid, &evType, &body); err != nil {
			continue
		}
		body = strings.TrimSpace(body)
		if body == "" {
			continue
		}
		if runes := []rune(body); len(runes) > 320 {
			body = strings.TrimSpace(string(runes[:320])) + "…"
		}
		prefix := "Assistant: "
		if evType == "user_message" {
			prefix = "You: "
		}
		byChat[cid] = append(byChat[cid], prefix+body)
	}
	for i := range hits {
		if hits[i].Type != "title" || hits[i].Preview != "" {
			continue
		}
		if parts := byChat[hits[i].ChatID]; len(parts) > 0 {
			hits[i].Preview = strings.Join(parts, "\n\n")
		}
	}
}

func (s *Store) ftsSearch(
	ctx context.Context,
	orgID, userID, query, lowerQ string,
	projectID *string,
	after, before *time.Time,
	targetChatID, excludeChatID *string,
	perChatCap, limit int,
) ([]SearchHit, error) {
	rows, err := s.pool.Query(ctx,
		`WITH tsq AS (
		   SELECT websearch_to_tsquery('public.guild_fts'::regconfig, $3) AS q
		 ),
		 event_hits AS (
		   SELECT
		     e.chat_id,
		     c.title,
		     e.seq,
		     e.type,
		     e.payload,
		     e.created_at AS ts,
		     (c.archived_at IS NOT NULL) AS archived,
		     c.project_id,
		     (
		       ts_rank_cd(e.search_tsv, tsq.q)
		       + CASE WHEN c.title IS NOT NULL AND guild_fts_tsv(c.title) @@ tsq.q THEN 0.25 ELSE 0.0 END
		       + 0.05
		     ) * (1.0 + 0.25 / (1.0 + GREATEST(0.0, EXTRACT(EPOCH FROM (now() - e.created_at))) / 2592000.0)) AS score
		   FROM thread_events e
		   JOIN chats c ON c.id = e.chat_id
		   CROSS JOIN tsq
		   WHERE numnode(tsq.q) > 0
		     AND c.org_id = $1::uuid
		     AND c.user_id = $2::uuid
		     AND c.deleted_at IS NULL
		     AND c.internal = FALSE
		     AND e.type IN ('user_message', 'assistant_message')
		     AND e.search_tsv IS NOT NULL
		     AND e.search_tsv @@ tsq.q
		     AND ($4::uuid IS NULL OR c.project_id = $4::uuid)
		     AND ($5::timestamptz IS NULL OR e.created_at >= $5::timestamptz)
		     AND ($6::timestamptz IS NULL OR e.created_at <= $6::timestamptz)
		     AND ($7::uuid IS NULL OR c.id = $7::uuid)
		     AND ($8::uuid IS NULL OR c.id <> $8::uuid)
		 ),
		 capped_events AS (
		   SELECT
		     chat_id, title, seq, type, payload, ts, archived, project_id, score,
		     ROW_NUMBER() OVER (PARTITION BY chat_id ORDER BY score DESC, seq DESC) AS chat_rn
		   FROM event_hits
		 ),
		 title_hits AS (
		   SELECT
		     c.id AS chat_id,
		     c.title,
		     0::bigint AS seq,
		     'title'::text AS type,
		     NULL::jsonb AS payload,
		     COALESCE((SELECT MAX(te.created_at) FROM thread_events te WHERE te.chat_id = c.id), c.created_at) AS ts,
		     (c.archived_at IS NOT NULL) AS archived,
		     c.project_id,
		     (ts_rank_cd(guild_fts_tsv(c.title), tsq.q) + 0.1)
		       * (1.0 + 0.25 / (1.0 + GREATEST(0.0, EXTRACT(EPOCH FROM (now() - COALESCE((SELECT MAX(te.created_at) FROM thread_events te WHERE te.chat_id = c.id), c.created_at)))) / 2592000.0)) AS score
		   FROM chats c
		   CROSS JOIN tsq
		   WHERE numnode(tsq.q) > 0
		     AND c.org_id = $1::uuid
		     AND c.user_id = $2::uuid
		     AND c.deleted_at IS NULL
		     AND c.internal = FALSE
		     AND c.title IS NOT NULL
		     AND guild_fts_tsv(c.title) @@ tsq.q
		     AND NOT EXISTS (SELECT 1 FROM event_hits eh WHERE eh.chat_id = c.id)
		     AND ($4::uuid IS NULL OR c.project_id = $4::uuid)
		     AND ($7::uuid IS NULL OR c.id = $7::uuid)
		     AND ($8::uuid IS NULL OR c.id <> $8::uuid)
		 ),
		 filtered_titles AS (
		   SELECT chat_id, title, seq, type, payload, ts, archived, project_id, score
		   FROM title_hits
		   WHERE ($5::timestamptz IS NULL OR ts >= $5::timestamptz)
		     AND ($6::timestamptz IS NULL OR ts <= $6::timestamptz)
		 ),
		 combined AS (
		   SELECT chat_id, title, seq, type, payload, ts, archived, project_id, score
		   FROM capped_events
		   WHERE chat_rn <= $9
		   UNION ALL
		   SELECT chat_id, title, seq, type, payload, ts, archived, project_id, score
		   FROM filtered_titles
		 )
		 SELECT chat_id::text, title, seq, type, payload, ts, archived, project_id::text
		 FROM combined
		 ORDER BY score DESC, ts DESC, seq DESC
		 LIMIT $10`,
		orgID, userID, query, projectID, after, before, targetChatID, excludeChatID, perChatCap, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanSearchHits(rows, lowerQ)
}

func (s *Store) substringFallbackSearch(
	ctx context.Context,
	orgID, userID, lowerQ, likePattern string,
	projectID *string,
	after, before *time.Time,
	targetChatID, excludeChatID *string,
	perChatCap, limit int,
) ([]SearchHit, error) {
	rows, err := s.pool.Query(ctx,
		`WITH scoped_events AS (
		   SELECT
		     e.chat_id,
		     c.title,
		     e.seq,
		     e.type,
		     e.payload,
		     e.created_at AS ts,
		     (c.archived_at IS NOT NULL) AS archived,
		     c.project_id
		   FROM thread_events e
		   JOIN chats c ON c.id = e.chat_id
		   WHERE c.org_id = $1::uuid
		     AND c.user_id = $2::uuid
		     AND c.deleted_at IS NULL
		     AND c.internal = FALSE
		     AND e.type IN ('user_message', 'assistant_message')
		     AND ($4::uuid IS NULL OR c.project_id = $4::uuid)
		     AND ($5::timestamptz IS NULL OR e.created_at >= $5::timestamptz)
		     AND ($6::timestamptz IS NULL OR e.created_at <= $6::timestamptz)
		     AND ($7::uuid IS NULL OR c.id = $7::uuid)
		     AND ($8::uuid IS NULL OR c.id <> $8::uuid)
		   ORDER BY e.seq DESC
		   LIMIT $11
		 ),
		 matched_events AS (
		   SELECT
		     chat_id, title, seq, type, payload, ts, archived, project_id,
		     ROW_NUMBER() OVER (PARTITION BY chat_id ORDER BY seq DESC) AS chat_rn
		   FROM scoped_events
		   WHERE lower(guild_thread_event_text(type, payload)) LIKE $3 ESCAPE '\'
		 ),
		 title_hits AS (
		   SELECT
		     c.id AS chat_id,
		     c.title,
		     0::bigint AS seq,
		     'title'::text AS type,
		     NULL::jsonb AS payload,
		     COALESCE((SELECT MAX(te.created_at) FROM thread_events te WHERE te.chat_id = c.id), c.created_at) AS ts,
		     (c.archived_at IS NOT NULL) AS archived,
		     c.project_id
		   FROM chats c
		   WHERE c.org_id = $1::uuid
		     AND c.user_id = $2::uuid
		     AND c.deleted_at IS NULL
		     AND c.internal = FALSE
		     AND c.title IS NOT NULL
		     AND lower(c.title) LIKE $3 ESCAPE '\'
		     AND NOT EXISTS (SELECT 1 FROM matched_events me WHERE me.chat_id = c.id)
		     AND ($4::uuid IS NULL OR c.project_id = $4::uuid)
		     AND ($7::uuid IS NULL OR c.id = $7::uuid)
		     AND ($8::uuid IS NULL OR c.id <> $8::uuid)
		 ),
		 combined AS (
		   SELECT chat_id, title, seq, type, payload, ts, archived, project_id
		   FROM matched_events
		   WHERE chat_rn <= $9
		   UNION ALL
		   SELECT chat_id, title, seq, type, payload, ts, archived, project_id
		   FROM title_hits
		   WHERE ($5::timestamptz IS NULL OR ts >= $5::timestamptz)
		     AND ($6::timestamptz IS NULL OR ts <= $6::timestamptz)
		 )
		 SELECT chat_id::text, title, seq, type, payload, ts, archived, project_id::text
		 FROM combined
		 ORDER BY ts DESC, seq DESC
		 LIMIT $10`,
		orgID, userID, likePattern, projectID, after, before, targetChatID, excludeChatID, perChatCap, limit, fallbackEventScanLimit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanSearchHits(rows, lowerQ)
}

func scanSearchHits(rows pgx.Rows, lowerQ string) ([]SearchHit, error) {
	hits := make([]SearchHit, 0)
	for rows.Next() {
		var cid string
		var title *string
		var seq int64
		var evType string
		var payload []byte
		var ts time.Time
		var archived bool
		var projectID *string
		if err := rows.Scan(&cid, &title, &seq, &evType, &payload, &ts, &archived, &projectID); err != nil {
			return nil, err
		}
		var snippet, preview string
		if evType == "title" {
			if title != nil {
				snippet = clipRunes(strings.TrimSpace(*title), snippetRadius*2)
			}
		} else {
			txt := clipRunes(ThreadEventText(evType, payload), 8*maxEventChars)
			snippet = snippetOf(txt, lowerQ)
			preview = snippetOfWithRadius(txt, lowerQ, previewRadius)
		}
		hits = append(hits, SearchHit{
			ChatID:    cid,
			ChatTitle: title,
			Seq:       seq,
			Type:      evType,
			TS:        ts.UTC().Format(time.RFC3339Nano),
			Snippet:   snippet,
			Preview:   preview,
			Archived:  archived,
			ProjectID: projectID,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return hits, nil
}

// RecentThreads returns non-deleted, non-internal Threads owned by (orgID, userID)
// ordered by last_activity_at DESC with message counts and short opening/latest previews.
func (s *Store) RecentThreads(ctx context.Context, orgID, userID string, opts RecentThreadsOptions) (*RecentThreadsResult, error) {
	projectID, err := optionalUUIDArg(opts.ProjectID, "project_id")
	if err != nil {
		return nil, err
	}
	excludeChatID, err := optionalUUIDArg(opts.ExcludeChatID, "exclude_chat_id")
	if err != nil {
		return nil, err
	}

	limit := opts.Limit
	if limit <= 0 {
		limit = defaultRecentThreads
	}
	if limit > maxRecentThreads {
		limit = maxRecentThreads
	}

	rows, err := s.pool.Query(ctx,
		`WITH scoped AS (
		   SELECT
		     c.id,
		     c.title,
		     c.project_id,
		     p.name AS project_name,
		     (c.archived_at IS NOT NULL) AS archived,
		     c.created_at,
		     COALESCE((SELECT MAX(e.created_at) FROM thread_events e WHERE e.chat_id = c.id), c.created_at) AS last_activity_at
		   FROM chats c
		   LEFT JOIN projects p ON p.id = c.project_id
		   WHERE c.org_id = $1::uuid
		     AND c.user_id = $2::uuid
		     AND c.deleted_at IS NULL
		     AND c.internal = FALSE
		     AND ($3::boolean OR c.archived_at IS NULL)
		     AND ($4::uuid IS NULL OR c.project_id = $4::uuid)
		     AND ($5::uuid IS NULL OR c.id <> $5::uuid)
		 ),
		 filtered AS (
		   SELECT *
		   FROM scoped
		   WHERE ($6::timestamptz IS NULL OR last_activity_at >= $6::timestamptz)
		     AND ($7::timestamptz IS NULL OR last_activity_at <= $7::timestamptz)
		   ORDER BY last_activity_at DESC, created_at DESC
		   LIMIT $8
		 )
		 SELECT
		   f.id::text,
		   f.title,
		   f.project_id::text,
		   f.project_name,
		   f.archived,
		   f.created_at,
		   f.last_activity_at,
		   (SELECT COUNT(*)::int FROM thread_events e
		    WHERE e.chat_id = f.id AND e.type IN ('user_message', 'assistant_message')) AS message_count,
		   COALESCE((
		     SELECT guild_thread_event_text(e.type, e.payload)
		     FROM thread_events e
		     WHERE e.chat_id = f.id AND e.type = 'user_message'
		       AND btrim(guild_thread_event_text(e.type, e.payload)) <> ''
		     ORDER BY e.seq ASC LIMIT 1
		   ), '') AS first_user_text,
		   COALESCE((
		     SELECT guild_thread_event_text(e.type, e.payload)
		     FROM thread_events e
		     WHERE e.chat_id = f.id AND e.type = 'assistant_message'
		       AND btrim(guild_thread_event_text(e.type, e.payload)) <> ''
		     ORDER BY e.seq DESC LIMIT 1
		   ), '') AS last_assistant_text
		 FROM filtered f
		 ORDER BY f.last_activity_at DESC, f.created_at DESC`,
		orgID, userID, opts.IncludeArchived, projectID, excludeChatID, opts.After, opts.Before, limit+1,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	threads := make([]RecentThreadSummary, 0)
	for rows.Next() {
		var item RecentThreadSummary
		var createdAt, lastActivity time.Time
		var firstUser, lastAssistant string
		if err := rows.Scan(
			&item.ChatID,
			&item.Title,
			&item.ProjectID,
			&item.ProjectName,
			&item.Archived,
			&createdAt,
			&lastActivity,
			&item.MessageCount,
			&firstUser,
			&lastAssistant,
		); err != nil {
			return nil, err
		}
		item.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
		item.LastActivityAt = lastActivity.UTC().Format(time.RFC3339Nano)
		item.FirstUserPreview = clipRunes(compactPreview(firstUser), previewMaxChars)
		item.LastAssistantPreview = clipRunes(compactPreview(lastAssistant), previewMaxChars)
		threads = append(threads, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	truncated := len(threads) > limit
	if truncated {
		threads = threads[:limit]
	}
	return &RecentThreadsResult{
		Threads:   threads,
		Truncated: truncated,
	}, nil
}

func optionalUUIDArg(raw, name string) (*string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return nil, nil
	}
	if !crypto.IsUUID(v) {
		return nil, ErrBadRequest("invalid " + name)
	}
	return &v, nil
}

func compactPreview(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func (s *Store) ownsChat(ctx context.Context, orgID, userID, chatID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM chats
		   WHERE id = $1 AND org_id = $2 AND user_id = $3 AND deleted_at IS NULL
		 )`,
		chatID, orgID, userID,
	).Scan(&ok)
	return ok, err
}

func (s *Store) sameOwner(ctx context.Context, orgID, userID, ownChatID, targetChatID string) (bool, error) {
	var ok bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(
		   SELECT 1 FROM chats a
		   JOIN chats b ON b.org_id = a.org_id AND b.user_id = a.user_id
		   WHERE a.id = $1 AND b.id = $2
		     AND a.org_id = $3 AND a.user_id = $4
		     AND a.deleted_at IS NULL AND b.deleted_at IS NULL
		 )`,
		ownChatID, targetChatID, orgID, userID,
	).Scan(&ok)
	return ok, err
}

func (s *Store) legacyPiConversationID(ctx context.Context, chatID string) (int64, bool, error) {
	var convID int64
	err := s.pool.QueryRow(ctx,
		`SELECT conversation_id
		 FROM chat_conversations
		 WHERE chat_id = $1
		   AND NOT EXISTS (SELECT 1 FROM thread_events te WHERE te.chat_id = $1)`,
		chatID,
	).Scan(&convID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return convID, true, nil
}

func legacyPiKinds(role string) []string {
	switch role {
	case "user":
		return []string{"pi.user"}
	case "assistant":
		return []string{"pi.assistant"}
	default:
		return []string{"pi.user", "pi.assistant"}
	}
}

func (s *Store) queryLegacyPiEntries(
	ctx context.Context,
	convID int64,
	kinds []string,
	textFilter string,
	seqOp string,
	seqBound int64,
	asc bool,
	limit int,
) ([]HistoryEvent, bool, error) {
	order := "DESC"
	if asc {
		order = "ASC"
	}
	args := []any{convID, kinds}
	var sb strings.Builder
	sb.WriteString(`SELECT id, kind, record FROM entries WHERE conversation_id = $1 AND kind = ANY($2::text[])`)
	if seqOp != "" {
		args = append(args, seqBound)
		sb.WriteString(" AND id ")
		sb.WriteString(seqOp)
		sb.WriteString(" $")
		sb.WriteString(intArgNum(len(args)))
	}
	if textFilter != "" {
		args = append(args, "%"+escapeLike(strings.ToLower(textFilter))+"%")
		sb.WriteString(" AND lower(record) LIKE $")
		sb.WriteString(intArgNum(len(args)))
		sb.WriteString(` ESCAPE '\'`)
	}
	sb.WriteString(" ORDER BY id ")
	sb.WriteString(order)
	if textFilter == "" {
		args = append(args, limit+1)
		sb.WriteString(" LIMIT $")
		sb.WriteString(intArgNum(len(args)))
	}

	rows, err := s.pool.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	lowerFilter := strings.ToLower(textFilter)
	out := make([]HistoryEvent, 0)
	for rows.Next() {
		var id int64
		var kind, record string
		if err := rows.Scan(&id, &kind, &record); err != nil {
			return nil, false, err
		}
		txt := extractPiRecordText(record)
		if lowerFilter != "" && !strings.Contains(strings.ToLower(txt), lowerFilter) {
			continue
		}
		evType := "user_message"
		if kind == "pi.assistant" {
			evType = "assistant_message"
		}
		out = append(out, HistoryEvent{
			Seq:  id,
			Type: evType,
			TS:   time.Now().UTC().Format(time.RFC3339Nano),
			Text: clipRunes(txt, maxEventChars),
		})
		if len(out) > limit {
			break
		}
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, rows.Err()
}

// legacyPiHistory reads historical imported Pi durable entries when a chat has no thread_events.
func (s *Store) legacyPiHistory(ctx context.Context, chatID, role, textFilter string, beforeSeq *int64, limit int) ([]HistoryEvent, bool, error) {
	if beforeSeq != nil {
		return s.legacyPiHistoryRange(ctx, chatID, role, textFilter, "<", *beforeSeq, false, limit)
	}
	return s.legacyPiHistoryRange(ctx, chatID, role, textFilter, "", 0, false, limit)
}

func (s *Store) legacyPiHistoryRange(ctx context.Context, chatID, role, textFilter, seqOp string, seqBound int64, asc bool, limit int) ([]HistoryEvent, bool, error) {
	convID, ok, err := s.legacyPiConversationID(ctx, chatID)
	if err != nil || !ok {
		return nil, false, err
	}
	return s.queryLegacyPiEntries(ctx, convID, legacyPiKinds(role), textFilter, seqOp, seqBound, asc, limit)
}

func (s *Store) legacyPiHistoryAround(ctx context.Context, chatID, role, textFilter string, aroundSeq int64, limit int) (*HistoryResult, error) {
	convID, ok, err := s.legacyPiConversationID(ctx, chatID)
	if err != nil || !ok {
		return nil, err
	}
	kinds := legacyPiKinds(role)
	beforeBudget := limit / 2
	var beforeEvents []HistoryEvent
	hasBefore := false
	if beforeBudget > 0 {
		beforeEvents, hasBefore, err = s.queryLegacyPiEntries(ctx, convID, kinds, textFilter, "<", aroundSeq, false, beforeBudget)
		if err != nil {
			return nil, err
		}
		for i, j := 0, len(beforeEvents)-1; i < j; i, j = i+1, j-1 {
			beforeEvents[i], beforeEvents[j] = beforeEvents[j], beforeEvents[i]
		}
	}
	afterBudget := limit - len(beforeEvents)
	afterEvents, hasAfter, err := s.queryLegacyPiEntries(ctx, convID, kinds, textFilter, ">=", aroundSeq, true, afterBudget)
	if err != nil {
		return nil, err
	}
	events := make([]HistoryEvent, 0, len(beforeEvents)+len(afterEvents))
	events = append(events, beforeEvents...)
	events = append(events, afterEvents...)
	if len(events) == 0 {
		return nil, nil
	}
	var nextBeforeSeq, nextAfterSeq *int64
	if hasBefore {
		first := events[0].Seq
		nextBeforeSeq = &first
	}
	if hasAfter {
		last := events[len(events)-1].Seq
		nextAfterSeq = &last
	}
	return &HistoryResult{
		Events:        events,
		NextBeforeSeq: nextBeforeSeq,
		NextAfterSeq:  nextAfterSeq,
	}, nil
}

func (s *Store) legacyPiSearch(
	ctx context.Context,
	orgID, userID, lowerQ, likePattern string,
	projectID *string,
	after, before *time.Time,
	targetChatID, excludeChatID *string,
	limit int,
) ([]SearchHit, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT cc.chat_id::text, c.title, e.id, e.kind, e.record,
		        (c.archived_at IS NOT NULL) AS archived, c.project_id::text, c.created_at
		 FROM entries e
		 JOIN chat_conversations cc ON cc.conversation_id = e.conversation_id
		 JOIN chats c ON c.id = cc.chat_id
		 WHERE c.org_id = $1::uuid AND c.user_id = $2::uuid AND c.deleted_at IS NULL AND c.internal = FALSE
		   AND e.kind IN ('pi.user', 'pi.assistant')
		   AND lower(e.record) LIKE $3 ESCAPE '\'
		   AND NOT EXISTS (SELECT 1 FROM thread_events te WHERE te.chat_id = c.id)
		   AND ($4::uuid IS NULL OR c.project_id = $4::uuid)
		   AND ($5::timestamptz IS NULL OR c.created_at >= $5::timestamptz)
		   AND ($6::timestamptz IS NULL OR c.created_at <= $6::timestamptz)
		   AND ($7::uuid IS NULL OR c.id = $7::uuid)
		   AND ($8::uuid IS NULL OR c.id <> $8::uuid)
		 ORDER BY e.id DESC LIMIT $9`,
		orgID, userID, likePattern, projectID, after, before, targetChatID, excludeChatID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SearchHit, 0)
	for rows.Next() {
		var cid string
		var title *string
		var id int64
		var kind, record string
		var archived bool
		var projID *string
		var createdAt time.Time
		if err := rows.Scan(&cid, &title, &id, &kind, &record, &archived, &projID, &createdAt); err != nil {
			return nil, err
		}
		evType := "user_message"
		if kind == "pi.assistant" {
			evType = "assistant_message"
		}
		txt := clipRunes(extractPiRecordText(record), 8*maxEventChars)
		if !strings.Contains(strings.ToLower(txt), lowerQ) {
			continue
		}
		out = append(out, SearchHit{
			ChatID:    cid,
			ChatTitle: title,
			Seq:       id,
			Type:      evType,
			TS:        createdAt.UTC().Format(time.RFC3339Nano),
			Snippet:   snippetOf(txt, lowerQ),
			Archived:  archived,
			ProjectID: projID,
		})
	}
	return out, rows.Err()
}

// ThreadEventText extracts readable message text from a thread_events payload.
func ThreadEventText(eventType string, raw []byte) string {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	switch eventType {
	case "user_message", "system_message":
		if s, ok := obj["content"].(string); ok {
			return s
		}
	case "assistant_message":
		if blocks, ok := obj["blocks"].([]any); ok {
			var parts []string
			for _, b := range blocks {
				m, ok := b.(map[string]any)
				if !ok {
					continue
				}
				if m["type"] == "text" {
					if t, ok := m["text"].(string); ok && t != "" {
						parts = append(parts, t)
					}
				}
			}
			return strings.Join(parts, "\n")
		}
		if s, ok := obj["content"].(string); ok {
			return s
		}
	case "compaction":
		if s, ok := obj["summary"].(string); ok {
			return s
		}
	}
	return ""
}

func extractPiRecordText(record string) string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(record), &obj); err != nil {
		return record
	}
	if text, ok := obj["text"].(string); ok && text != "" {
		return text
	}
	if content, ok := obj["content"].(string); ok && content != "" {
		return content
	}
	if msg, ok := obj["message"].(map[string]any); ok {
		if text, ok := msg["text"].(string); ok && text != "" {
			return text
		}
		if content, ok := msg["content"].(string); ok && content != "" {
			return content
		}
	}
	return record
}

func clipRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}

func snippetOf(text, lowerQuery string) string {
	return snippetOfWithRadius(text, lowerQuery, snippetRadius)
}

func snippetOfWithRadius(text, lowerQuery string, radius int) string {
	if text == "" {
		return ""
	}
	lowerText := strings.ToLower(text)
	byteIdx, matchLen := locateSnippetMatch(lowerText, lowerQuery)
	if byteIdx < 0 {
		return clipRunes(text, radius*2)
	}
	// Convert byte offsets to rune offsets for clean UTF-8 slicing.
	runes := []rune(text)
	runeStart := utf8.RuneCountInString(lowerText[:byteIdx])
	queryRunes := utf8.RuneCountInString(lowerText[byteIdx : byteIdx+matchLen])
	start := runeStart - radius
	if start < 0 {
		start = 0
	}
	end := runeStart + queryRunes + radius
	if end > len(runes) {
		end = len(runes)
	}
	var b strings.Builder
	if start > 0 {
		b.WriteString("…")
	}
	b.WriteString(string(runes[start:end]))
	if end < len(runes) {
		b.WriteString("…")
	}
	return b.String()
}

func locateSnippetMatch(lowerText, lowerQuery string) (int, int) {
	if idx := strings.Index(lowerText, lowerQuery); idx >= 0 {
		return idx, len(lowerQuery)
	}
	// Try individual tokens (and stem prefixes for English/Russian morphological hits).
	tokens := strings.FieldsFunc(lowerQuery, func(r rune) bool {
		return unicode.IsSpace(r) || r == '"' || r == '(' || r == ')'
	})
	bestIdx := -1
	bestLen := 0
	for _, tok := range tokens {
		tok = strings.TrimPrefix(tok, "-")
		if tok == "" || tok == "or" {
			continue
		}
		if idx := strings.Index(lowerText, tok); idx >= 0 {
			if bestIdx < 0 || idx < bestIdx {
				bestIdx, bestLen = idx, len(tok)
			}
			continue
		}
		// Fallback for stemmed words: check a 4+ rune prefix.
		tr := []rune(tok)
		if len(tr) >= 5 {
			stemLen := len(tr) - 2
			if stemLen < 4 {
				stemLen = 4
			}
			stem := string(tr[:stemLen])
			if idx := strings.Index(lowerText, stem); idx >= 0 {
				if bestIdx < 0 || idx < bestIdx {
					bestIdx, bestLen = idx, len(stem)
				}
			}
		}
	}
	return bestIdx, bestLen
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
