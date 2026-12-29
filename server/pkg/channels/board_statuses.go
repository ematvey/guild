package channels

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
)

// BoardStatus describes one workflow column on a Channel or Project task board
// along with any Agent Profiles subscribed to listen when tasks enter it.
type BoardStatus struct {
	ID                 string             `json:"id,omitempty"`
	Slug               string             `json:"slug"`
	Label              string             `json:"label"`
	Color              string             `json:"color"`
	Position           float64            `json:"position"`
	ListenerProfileIDs []string           `json:"listener_profile_ids"`
	Listeners          []ProfileCandidate `json:"listeners"`
}

// UpsertBoardStatusInput creates or updates one column on a board.
type UpsertBoardStatusInput struct {
	Slug               string   `json:"slug"`
	Label              string   `json:"label"`
	Color              string   `json:"color"`
	Position           *float64 `json:"position,omitempty"`
	ListenerProfileIDs []string `json:"listener_profile_ids"`
}

var boardStatusSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func normalizeBoardStatusSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, " ", "_")
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// DefaultBoardStatuses returns the built-in 5 workflow columns used when a
// board has not customized its columns yet.
func DefaultBoardStatuses() []BoardStatus {
	return []BoardStatus{
		{Slug: "queued", Label: "Queued", Color: "muted", Position: 1000, ListenerProfileIDs: []string{}, Listeners: []ProfileCandidate{}},
		{Slug: "in_progress", Label: "In Progress", Color: "blue", Position: 2000, ListenerProfileIDs: []string{}, Listeners: []ProfileCandidate{}},
		{Slug: "blocked", Label: "Blocked", Color: "amber", Position: 3000, ListenerProfileIDs: []string{}, Listeners: []ProfileCandidate{}},
		{Slug: "needs_review", Label: "Needs Review", Color: "violet", Position: 4000, ListenerProfileIDs: []string{}, Listeners: []ProfileCandidate{}},
		{Slug: "done", Label: "Done", Color: "emerald", Position: 5000, ListenerProfileIDs: []string{}, Listeners: []ProfileCandidate{}},
	}
}

func (s *Store) hydrateBoardStatusListeners(ctx context.Context, orgID string, statuses []BoardStatus) error {
	idSet := make(map[string]struct{})
	for _, st := range statuses {
		for _, pid := range st.ListenerProfileIDs {
			if crypto.IsUUID(pid) {
				idSet[pid] = struct{}{}
			}
		}
	}
	if len(idSet) == 0 {
		for i := range statuses {
			if statuses[i].Listeners == nil {
				statuses[i].Listeners = []ProfileCandidate{}
			}
		}
		return nil
	}
	ids := make([]string, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, slug, label, COALESCE(session_mode, 'per_task'), COALESCE(singleton_chat_id::text, '')
		FROM profiles
		WHERE org_id = $1::uuid AND id = ANY($2::uuid[])`,
		orgID, ids,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	byID := make(map[string]ProfileCandidate, len(ids))
	for rows.Next() {
		var p ProfileCandidate
		if err := rows.Scan(&p.ID, &p.Slug, &p.Label, &p.SessionMode, &p.SingletonChatID); err != nil {
			return err
		}
		byID[p.ID] = p
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range statuses {
		listeners := make([]ProfileCandidate, 0, len(statuses[i].ListenerProfileIDs))
		for _, pid := range statuses[i].ListenerProfileIDs {
			if p, ok := byID[pid]; ok {
				listeners = append(listeners, p)
			}
		}
		statuses[i].Listeners = listeners
	}
	return nil
}

// ListBoardStatuses returns the ordered workflow statuses and attached agent
// listeners for a Channel (or Project) board. Falls back to DefaultBoardStatuses
// when no custom statuses have been saved for that board yet.
func (s *Store) ListBoardStatuses(ctx context.Context, orgID, channelID, projectID string) ([]BoardStatus, error) {
	if s == nil || s.pool == nil {
		return DefaultBoardStatuses(), nil
	}
	var rows pgx.Rows
	var err error
	if channelID != "" {
		rows, err = s.pool.Query(ctx, `
			SELECT id::text, slug, label, color, position, COALESCE(listener_profile_ids, '{}')::text[]
			FROM board_statuses
			WHERE org_id = $1::uuid AND channel_id = $2::uuid
			ORDER BY position ASC, created_at ASC`,
			orgID, channelID,
		)
	} else if projectID != "" {
		rows, err = s.pool.Query(ctx, `
			SELECT id::text, slug, label, color, position, COALESCE(listener_profile_ids, '{}')::text[]
			FROM board_statuses
			WHERE org_id = $1::uuid AND project_id = $2::uuid
			ORDER BY position ASC, created_at ASC`,
			orgID, projectID,
		)
	} else {
		return DefaultBoardStatuses(), nil
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BoardStatus
	for rows.Next() {
		var st BoardStatus
		if err := rows.Scan(&st.ID, &st.Slug, &st.Label, &st.Color, &st.Position, &st.ListenerProfileIDs); err != nil {
			return nil, err
		}
		if st.ListenerProfileIDs == nil {
			st.ListenerProfileIDs = []string{}
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return DefaultBoardStatuses(), nil
	}
	if err := s.hydrateBoardStatusListeners(ctx, orgID, out); err != nil {
		return nil, err
	}
	return out, nil
}

// ensureBoardStatusesSeeded inserts the 5 default columns if the board has no rows yet.
func (s *Store) ensureBoardStatusesSeeded(ctx context.Context, orgID, channelID, projectID string) error {
	var count int
	var err error
	if channelID != "" {
		err = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM board_statuses WHERE org_id = $1::uuid AND channel_id = $2::uuid`, orgID, channelID).Scan(&count)
	} else {
		err = s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM board_statuses WHERE org_id = $1::uuid AND project_id = $2::uuid`, orgID, projectID).Scan(&count)
	}
	if err != nil || count > 0 {
		return err
	}
	var chPtr, prPtr *string
	if channelID != "" {
		chPtr = &channelID
	} else {
		prPtr = &projectID
	}
	for _, d := range DefaultBoardStatuses() {
		_, err := s.pool.Exec(ctx, `
			INSERT INTO board_statuses (org_id, channel_id, project_id, slug, label, color, position, listener_profile_ids)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, '{}'::uuid[])
			ON CONFLICT DO NOTHING`,
			orgID, chPtr, prPtr, d.Slug, d.Label, d.Color, d.Position,
		)
		if err != nil {
			return err
		}
	}
	return nil
}

// UpsertBoardStatus creates or updates a status column and its listener profiles.
func (s *Store) UpsertBoardStatus(ctx context.Context, orgID, channelID, projectID string, in UpsertBoardStatusInput) (*BoardStatus, error) {
	if channelID == "" && projectID == "" {
		return nil, errBadRequest("channel_id or project_id is required")
	}
	label := strings.TrimSpace(in.Label)
	slug := normalizeBoardStatusSlug(in.Slug)
	if slug == "" && label != "" {
		slug = normalizeBoardStatusSlug(label)
	}
	if !boardStatusSlugRe.MatchString(slug) {
		return nil, errBadRequest("invalid status slug")
	}
	if label == "" {
		label = taskStatusDisplayLabel(slug)
	}
	color := strings.TrimSpace(in.Color)
	if color == "" {
		color = "muted"
	}
	cleanListeners := make([]string, 0, len(in.ListenerProfileIDs))
	seen := make(map[string]struct{})
	for _, pid := range in.ListenerProfileIDs {
		pid = strings.TrimSpace(pid)
		if !crypto.IsUUID(pid) {
			continue
		}
		if _, dup := seen[pid]; dup {
			continue
		}
		seen[pid] = struct{}{}
		cleanListeners = append(cleanListeners, pid)
	}

	if err := s.ensureBoardStatusesSeeded(ctx, orgID, channelID, projectID); err != nil {
		return nil, err
	}

	pos := 4500.0
	if in.Position != nil {
		pos = *in.Position
	}

	var st BoardStatus
	var err error
	if channelID != "" {
		err = s.pool.QueryRow(ctx, `
			INSERT INTO board_statuses (org_id, channel_id, slug, label, color, position, listener_profile_ids)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7::uuid[])
			ON CONFLICT (channel_id, lower(slug)) WHERE channel_id IS NOT NULL DO UPDATE
				SET label = EXCLUDED.label,
				    color = EXCLUDED.color,
				    position = CASE WHEN $8 THEN EXCLUDED.position ELSE board_statuses.position END,
				    listener_profile_ids = EXCLUDED.listener_profile_ids,
				    updated_at = now()
			RETURNING id::text, slug, label, color, position, COALESCE(listener_profile_ids, '{}')::text[]`,
			orgID, channelID, slug, label, color, pos, cleanListeners, in.Position != nil,
		).Scan(&st.ID, &st.Slug, &st.Label, &st.Color, &st.Position, &st.ListenerProfileIDs)
	} else {
		err = s.pool.QueryRow(ctx, `
			INSERT INTO board_statuses (org_id, project_id, slug, label, color, position, listener_profile_ids)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7::uuid[])
			ON CONFLICT (project_id, lower(slug)) WHERE project_id IS NOT NULL DO UPDATE
				SET label = EXCLUDED.label,
				    color = EXCLUDED.color,
				    position = CASE WHEN $8 THEN EXCLUDED.position ELSE board_statuses.position END,
				    listener_profile_ids = EXCLUDED.listener_profile_ids,
				    updated_at = now()
			RETURNING id::text, slug, label, color, position, COALESCE(listener_profile_ids, '{}')::text[]`,
			orgID, projectID, slug, label, color, pos, cleanListeners, in.Position != nil,
		).Scan(&st.ID, &st.Slug, &st.Label, &st.Color, &st.Position, &st.ListenerProfileIDs)
	}
	if err != nil {
		return nil, err
	}
	list := []BoardStatus{st}
	if err := s.hydrateBoardStatusListeners(ctx, orgID, list); err != nil {
		return nil, err
	}
	return &list[0], nil
}

// DeleteBoardStatus removes a status column and moves any tasks in it back to "queued".
func (s *Store) DeleteBoardStatus(ctx context.Context, orgID, channelID, projectID, slug string) error {
	slug = normalizeBoardStatusSlug(slug)
	if slug == "" || slug == "queued" || slug == "done" {
		return errBadRequest("cannot delete core status " + slug)
	}
	if err := s.ensureBoardStatusesSeeded(ctx, orgID, channelID, projectID); err != nil {
		return err
	}
	if channelID != "" {
		_, _ = s.pool.Exec(ctx, `UPDATE channel_tasks SET status = 'queued', updated_at = now() WHERE org_id = $1::uuid AND channel_id = $2::uuid AND lower(status) = $3`, orgID, channelID, slug)
		_, err := s.pool.Exec(ctx, `DELETE FROM board_statuses WHERE org_id = $1::uuid AND channel_id = $2::uuid AND lower(slug) = $3`, orgID, channelID, slug)
		return err
	}
	_, _ = s.pool.Exec(ctx, `UPDATE channel_tasks SET status = 'queued', updated_at = now() WHERE org_id = $1::uuid AND project_id = $2::uuid AND lower(status) = $3`, orgID, projectID, slug)
	_, err := s.pool.Exec(ctx, `DELETE FROM board_statuses WHERE org_id = $1::uuid AND project_id = $2::uuid AND lower(slug) = $3`, orgID, projectID, slug)
	return err
}

// ListenersForStatus returns all Agent Profiles subscribed to status on a board.
func (s *Store) ListenersForStatus(ctx context.Context, orgID, channelID, projectID, status string) ([]ProfileCandidate, error) {
	if s == nil || s.pool == nil || strings.TrimSpace(status) == "" {
		return nil, nil
	}
	slug := normalizeBoardStatusSlug(status)
	var rows pgx.Rows
	var err error
	if channelID != "" {
		rows, err = s.pool.Query(ctx, `
			SELECT p.id::text, p.slug, p.label, COALESCE(p.session_mode, 'per_task'), COALESCE(p.singleton_chat_id::text, '')
			FROM board_statuses bs
			JOIN profiles p ON p.id = ANY(bs.listener_profile_ids) AND p.org_id = bs.org_id
			WHERE bs.org_id = $1::uuid AND bs.channel_id = $2::uuid AND lower(bs.slug) = $3`,
			orgID, channelID, slug,
		)
	} else if projectID != "" {
		rows, err = s.pool.Query(ctx, `
			SELECT p.id::text, p.slug, p.label, COALESCE(p.session_mode, 'per_task'), COALESCE(p.singleton_chat_id::text, '')
			FROM board_statuses bs
			JOIN profiles p ON p.id = ANY(bs.listener_profile_ids) AND p.org_id = bs.org_id
			WHERE bs.org_id = $1::uuid AND bs.project_id = $2::uuid AND lower(bs.slug) = $3`,
			orgID, projectID, slug,
		)
	} else {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProfileCandidate
	for rows.Next() {
		var p ProfileCandidate
		if err := rows.Scan(&p.ID, &p.Slug, &p.Label, &p.SessionMode, &p.SingletonChatID); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// formatCustomStatusLabel converts "needs_testing" -> "Needs Testing".
func formatCustomStatusLabel(slug string) string {
	parts := strings.FieldsFunc(slug, func(r rune) bool { return r == '_' || r == '-' })
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%s", slug)
	}
	return strings.Join(parts, " ")
}
