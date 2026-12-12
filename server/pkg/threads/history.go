package threads

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const (
	defaultHistoryPage = 40
	maxHistoryPage     = 100
	maxEventChars      = 4000
	defaultSearchHits  = 15
	maxSearchHits      = 30
	snippetRadius      = 90
	minQueryChars      = 2
)

// HistoryOptions filters and paginates ThreadHistory reads (G05).
type HistoryOptions struct {
	TargetChatID string
	Role         string // "", "user", or "assistant"
	Text         string
	BeforeSeq    *int64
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
}

// SearchOptions bounds ThreadSearch results.
type SearchOptions struct {
	Limit int
}

// SearchHit is one snippet hit returned by ThreadSearch.
type SearchHit struct {
	ChatID    string  `json:"chatId"`
	ChatTitle *string `json:"chatTitle"`
	Seq       int64   `json:"seq"`
	Type      string  `json:"type"`
	TS        string  `json:"ts"`
	Snippet   string  `json:"snippet"`
}

// SearchResult is the bounded output of ThreadSearch.
type SearchResult struct {
	Hits      []SearchHit `json:"hits"`
	Truncated bool        `json:"truncated"`
}

// ThreadHistory reads past messages for chatID (or opts.TargetChatID within the same owner scope),
// newest first, with server-side role/text filtering, cursor pagination, and legacy Pi fallback (G05).
func (s *Store) ThreadHistory(ctx context.Context, orgID, userID, chatID string, opts HistoryOptions) (*HistoryResult, error) {
	targetID := chatID
	if opts.TargetChatID != "" && opts.TargetChatID != chatID {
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

	var rows pgx.Rows
	var err error
	textFilter := strings.TrimSpace(opts.Text)
	if textFilter != "" {
		likePattern := "%" + escapeLike(strings.ToLower(textFilter)) + "%"
		if opts.BeforeSeq != nil {
			rows, err = s.pool.Query(ctx,
				`SELECT seq, type, payload, created_at
				 FROM thread_events
				 WHERE chat_id = $1 AND type = ANY($2::text[]) AND seq < $3
				   AND lower(payload::text) LIKE $4 ESCAPE '\'
				 ORDER BY seq DESC LIMIT $5`,
				targetID, types, *opts.BeforeSeq, likePattern, limit+1,
			)
		} else {
			rows, err = s.pool.Query(ctx,
				`SELECT seq, type, payload, created_at
				 FROM thread_events
				 WHERE chat_id = $1 AND type = ANY($2::text[])
				   AND lower(payload::text) LIKE $3 ESCAPE '\'
				 ORDER BY seq DESC LIMIT $4`,
				targetID, types, likePattern, limit+1,
			)
		}
	} else {
		if opts.BeforeSeq != nil {
			rows, err = s.pool.Query(ctx,
				`SELECT seq, type, payload, created_at
				 FROM thread_events
				 WHERE chat_id = $1 AND type = ANY($2::text[]) AND seq < $3
				 ORDER BY seq DESC LIMIT $4`,
				targetID, types, *opts.BeforeSeq, limit+1,
			)
		} else {
			rows, err = s.pool.Query(ctx,
				`SELECT seq, type, payload, created_at
				 FROM thread_events
				 WHERE chat_id = $1 AND type = ANY($2::text[])
				 ORDER BY seq DESC LIMIT $3`,
				targetID, types, limit+1,
			)
		}
	}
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

// ThreadSearch searches messages across every non-deleted Thread owned by (orgID, userID) (G05).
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
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultSearchHits
	}
	if limit > maxSearchHits {
		limit = maxSearchHits
	}

	likePattern := "%" + escapeLike(strings.ToLower(q)) + "%"
	rows, err := s.pool.Query(ctx,
		`SELECT e.chat_id::text, c.title, e.seq, e.type, e.payload, e.created_at
		 FROM thread_events e
		 JOIN chats c ON c.id = e.chat_id
		 WHERE c.org_id = $1 AND c.user_id = $2 AND c.deleted_at IS NULL AND c.internal = FALSE
		   AND e.type IN ('user_message', 'assistant_message')
		   AND lower(e.payload::text) LIKE $3 ESCAPE '\'
		 ORDER BY e.seq DESC
		 LIMIT $4`,
		orgID, userID, likePattern, limit+1,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	lowerQ := strings.ToLower(q)
	hits := make([]SearchHit, 0)
	for rows.Next() {
		var cid string
		var title *string
		var seq int64
		var evType string
		var payload []byte
		var createdAt time.Time
		if err := rows.Scan(&cid, &title, &seq, &evType, &payload, &createdAt); err != nil {
			return nil, err
		}
		txt := clipRunes(ThreadEventText(evType, payload), 8*maxEventChars)
		hits = append(hits, SearchHit{
			ChatID:    cid,
			ChatTitle: title,
			Seq:       seq,
			Type:      evType,
			TS:        createdAt.UTC().Format(time.RFC3339Nano),
			Snippet:   snippetOf(txt, lowerQ),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Include readable legacy Pi entries if needed and room remains.
	if len(hits) <= limit {
		legacyHits, lerr := s.legacyPiSearch(ctx, orgID, userID, lowerQ, likePattern, limit+1-len(hits))
		if lerr == nil && len(legacyHits) > 0 {
			hits = append(hits, legacyHits...)
		}
	}

	truncated := len(hits) > limit
	if truncated {
		hits = hits[:limit]
	}
	return &SearchResult{Hits: hits, Truncated: truncated}, nil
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

// legacyPiHistory reads historical imported Pi durable entries when a chat has no thread_events.
func (s *Store) legacyPiHistory(ctx context.Context, chatID, role, textFilter string, beforeSeq *int64, limit int) ([]HistoryEvent, bool, error) {
	var convID int64
	err := s.pool.QueryRow(ctx,
		`SELECT conversation_id
		 FROM chat_conversations
		 WHERE chat_id = $1
		   AND NOT EXISTS (SELECT 1 FROM thread_events te WHERE te.chat_id = $1)`,
		chatID,
	).Scan(&convID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	kinds := []string{"pi.user", "pi.assistant"}
	if role == "user" {
		kinds = []string{"pi.user"}
	} else if role == "assistant" {
		kinds = []string{"pi.assistant"}
	}

	var rows pgx.Rows
	if textFilter != "" {
		likePattern := "%" + escapeLike(strings.ToLower(textFilter)) + "%"
		if beforeSeq != nil {
			rows, err = s.pool.Query(ctx,
				`SELECT id, kind, record FROM entries
				 WHERE conversation_id = $1 AND kind = ANY($2::text[]) AND id < $3
				   AND lower(record) LIKE $4 ESCAPE '\'
				 ORDER BY id DESC`,
				convID, kinds, *beforeSeq, likePattern,
			)
		} else {
			rows, err = s.pool.Query(ctx,
				`SELECT id, kind, record FROM entries
				 WHERE conversation_id = $1 AND kind = ANY($2::text[])
				   AND lower(record) LIKE $3 ESCAPE '\'
				 ORDER BY id DESC`,
				convID, kinds, likePattern,
			)
		}
	} else {
		if beforeSeq != nil {
			rows, err = s.pool.Query(ctx,
				`SELECT id, kind, record FROM entries
				 WHERE conversation_id = $1 AND kind = ANY($2::text[]) AND id < $3
				 ORDER BY id DESC LIMIT $4`,
				convID, kinds, *beforeSeq, limit+1,
			)
		} else {
			rows, err = s.pool.Query(ctx,
				`SELECT id, kind, record FROM entries
				 WHERE conversation_id = $1 AND kind = ANY($2::text[])
				 ORDER BY id DESC LIMIT $3`,
				convID, kinds, limit+1,
			)
		}
	}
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

func (s *Store) legacyPiSearch(ctx context.Context, orgID, userID, lowerQ, likePattern string, limit int) ([]SearchHit, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx,
		`SELECT cc.chat_id::text, c.title, e.id, e.kind, e.record
		 FROM entries e
		 JOIN chat_conversations cc ON cc.conversation_id = e.conversation_id
		 JOIN chats c ON c.id = cc.chat_id
		 WHERE c.org_id = $1 AND c.user_id = $2 AND c.deleted_at IS NULL AND c.internal = FALSE
		   AND e.kind IN ('pi.user', 'pi.assistant')
		   AND lower(e.record) LIKE $3 ESCAPE '\'
		   AND NOT EXISTS (SELECT 1 FROM thread_events te WHERE te.chat_id = c.id)
		 ORDER BY e.id DESC LIMIT $4`,
		orgID, userID, likePattern, limit,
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
		if err := rows.Scan(&cid, &title, &id, &kind, &record); err != nil {
			return nil, err
		}
		evType := "user_message"
		if kind == "pi.assistant" {
			evType = "assistant_message"
		}
		txt := clipRunes(extractPiRecordText(record), 8*maxEventChars)
		out = append(out, SearchHit{
			ChatID:    cid,
			ChatTitle: title,
			Seq:       id,
			Type:      evType,
			TS:        time.Now().UTC().Format(time.RFC3339Nano),
			Snippet:   snippetOf(txt, lowerQ),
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
	if text == "" {
		return ""
	}
	lowerText := strings.ToLower(text)
	byteIdx := strings.Index(lowerText, lowerQuery)
	if byteIdx < 0 {
		return clipRunes(text, snippetRadius*2)
	}
	// Convert byte offsets to rune offsets for clean UTF-8 slicing.
	runes := []rune(text)
	runeStart := utf8.RuneCountInString(lowerText[:byteIdx])
	queryRunes := utf8.RuneCountInString(lowerQuery)
	start := runeStart - snippetRadius
	if start < 0 {
		start = 0
	}
	end := runeStart + queryRunes + snippetRadius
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

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}
