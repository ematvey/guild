package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

// ColumnWorkflowRule defines a conditional agent workflow rule attached to a
// board status column.
type ColumnWorkflowRule struct {
	ID                      string `json:"id"`
	ProfileID               string `json:"profile_id"`
	Enabled                 bool   `json:"enabled"`
	Trigger                 string `json:"trigger"` // "on_enter" | "on_create" | "on_enter_or_create" | "on_comment"
	ConditionUnassignedOnly bool   `json:"condition_unassigned_only"`
	ConditionTitleContains  string `json:"condition_title_contains"`
	ConditionSourceStatus   string `json:"condition_source_status"`
	ExecutionMode           string `json:"execution_mode"` // "auto_claim" | "spawn_swarm_worker" | "notify_only"
	AutoMoveToStatus        string `json:"auto_move_to_status"`
	Instructions            string `json:"instructions"`
}

// BoardStatus describes one workflow column on a Channel or Project task board
// along with any Agent Profiles subscribed to listen when tasks enter it.
type BoardStatus struct {
	ID                 string               `json:"id,omitempty"`
	Slug               string               `json:"slug"`
	Label              string               `json:"label"`
	Description        string               `json:"description"`
	Color              string               `json:"color"`
	Position           float64              `json:"position"`
	ListenerProfileIDs []string             `json:"listener_profile_ids"`
	Listeners          []ProfileCandidate   `json:"listeners"`
	WorkflowRules      []ColumnWorkflowRule `json:"workflow_rules"`
}

// UpsertBoardStatusInput creates or updates one column on a board.
type UpsertBoardStatusInput struct {
	Slug               string               `json:"slug"`
	Label              string               `json:"label"`
	Description        string               `json:"description"`
	Color              string               `json:"color"`
	Position           *float64             `json:"position,omitempty"`
	ListenerProfileIDs []string             `json:"listener_profile_ids"`
	WorkflowRules      []ColumnWorkflowRule `json:"workflow_rules"`
}

// NormalizeColumnWorkflowRules validates and normalizes column workflow rules:
// drops entries without a valid UUID profile_id, defaults trigger to
// "on_enter_or_create" and execution_mode to "auto_claim", and generates an ID
// when missing.
func NormalizeColumnWorkflowRules(rules []ColumnWorkflowRule) []ColumnWorkflowRule {
	out := make([]ColumnWorkflowRule, 0, len(rules))
	for _, r := range rules {
		pid := strings.TrimSpace(r.ProfileID)
		if !crypto.IsUUID(pid) {
			continue
		}
		id := strings.TrimSpace(r.ID)
		if id == "" {
			id = crypto.UUIDv7()
		}
		trigger := strings.TrimSpace(r.Trigger)
		switch trigger {
		case "on_enter", "on_create", "on_enter_or_create", "on_comment":
		default:
			trigger = "on_enter_or_create"
		}
		execMode := strings.TrimSpace(r.ExecutionMode)
		switch execMode {
		case "auto_claim", "spawn_swarm_worker", "notify_only":
		default:
			execMode = "auto_claim"
		}
		out = append(out, ColumnWorkflowRule{
			ID:                      id,
			ProfileID:               pid,
			Enabled:                 r.Enabled,
			Trigger:                 trigger,
			ConditionUnassignedOnly: r.ConditionUnassignedOnly,
			ConditionTitleContains:  strings.TrimSpace(r.ConditionTitleContains),
			ConditionSourceStatus:   normalizeBoardStatusSlug(r.ConditionSourceStatus),
			ExecutionMode:           execMode,
			AutoMoveToStatus:        normalizeBoardStatusSlug(r.AutoMoveToStatus),
			Instructions:            strings.TrimSpace(r.Instructions),
		})
	}
	return out
}

func decodeWorkflowRules(raw []byte) []ColumnWorkflowRule {
	if len(raw) == 0 {
		return []ColumnWorkflowRule{}
	}
	var rules []ColumnWorkflowRule
	if err := json.Unmarshal(raw, &rules); err != nil || rules == nil {
		return []ColumnWorkflowRule{}
	}
	return rules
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
		{Slug: "queued", Label: "Queued", Description: "", Color: "muted", Position: 1000, ListenerProfileIDs: []string{}, Listeners: []ProfileCandidate{}, WorkflowRules: []ColumnWorkflowRule{}},
		{Slug: "in_progress", Label: "In Progress", Description: "", Color: "blue", Position: 2000, ListenerProfileIDs: []string{}, Listeners: []ProfileCandidate{}, WorkflowRules: []ColumnWorkflowRule{}},
		{Slug: "blocked", Label: "Blocked", Description: "", Color: "amber", Position: 3000, ListenerProfileIDs: []string{}, Listeners: []ProfileCandidate{}, WorkflowRules: []ColumnWorkflowRule{}},
		{Slug: "needs_review", Label: "Needs Review", Description: "", Color: "violet", Position: 4000, ListenerProfileIDs: []string{}, Listeners: []ProfileCandidate{}, WorkflowRules: []ColumnWorkflowRule{}},
		{Slug: "done", Label: "Done", Description: "", Color: "emerald", Position: 5000, ListenerProfileIDs: []string{}, Listeners: []ProfileCandidate{}, WorkflowRules: []ColumnWorkflowRule{}},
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
		WHERE swarm_id IS NULL AND swarm_instance_id IS NULL AND org_id = $1::uuid AND id = ANY($2::uuid[])`,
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
			SELECT id::text, slug, label, COALESCE(description, ''), color, position,
			       COALESCE(listener_profile_ids, '{}')::text[],
			       COALESCE(workflow_rules, '[]'::jsonb)
			FROM board_statuses
			WHERE org_id = $1::uuid AND channel_id = $2::uuid
			ORDER BY position ASC, created_at ASC`,
			orgID, channelID,
		)
	} else if projectID != "" {
		rows, err = s.pool.Query(ctx, `
			SELECT id::text, slug, label, COALESCE(description, ''), color, position,
			       COALESCE(listener_profile_ids, '{}')::text[],
			       COALESCE(workflow_rules, '[]'::jsonb)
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
		var rulesRaw []byte
		if err := rows.Scan(&st.ID, &st.Slug, &st.Label, &st.Description, &st.Color, &st.Position, &st.ListenerProfileIDs, &rulesRaw); err != nil {
			return nil, err
		}
		if st.ListenerProfileIDs == nil {
			st.ListenerProfileIDs = []string{}
		}
		st.WorkflowRules = decodeWorkflowRules(rulesRaw)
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

type preparedBoardStatus struct {
	slug             string
	label            string
	description      string
	color            string
	pos              float64
	hasPosition      bool
	hasWorkflowRules bool
	cleanListeners   []string
	rulesJSON        []byte
}

func prepareUpsertBoardStatus(in UpsertBoardStatusInput) (*preparedBoardStatus, error) {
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
	description := strings.TrimSpace(in.Description)

	hasWorkflowRules := in.WorkflowRules != nil
	var cleanRules []ColumnWorkflowRule
	cleanListeners := make([]string, 0, len(in.ListenerProfileIDs)+len(in.WorkflowRules))
	seen := make(map[string]struct{})
	addListener := func(pid string) {
		pid = strings.TrimSpace(pid)
		if !crypto.IsUUID(pid) {
			return
		}
		if _, dup := seen[pid]; dup {
			return
		}
		seen[pid] = struct{}{}
		cleanListeners = append(cleanListeners, pid)
	}

	if hasWorkflowRules {
		cleanRules = NormalizeColumnWorkflowRules(in.WorkflowRules)
		disabledOnly := make(map[string]bool)
		for _, r := range cleanRules {
			if r.Enabled {
				addListener(r.ProfileID)
				disabledOnly[r.ProfileID] = false
			} else if _, exists := disabledOnly[r.ProfileID]; !exists {
				disabledOnly[r.ProfileID] = true
			}
		}
		for _, pid := range in.ListenerProfileIDs {
			pid = strings.TrimSpace(pid)
			if disabledOnly[pid] {
				continue
			}
			addListener(pid)
		}
	} else {
		cleanRules = []ColumnWorkflowRule{}
		for _, pid := range in.ListenerProfileIDs {
			addListener(pid)
		}
	}

	rulesJSON, err := json.Marshal(cleanRules)
	if err != nil {
		return nil, err
	}

	pos := 4500.0
	if in.Position != nil {
		pos = *in.Position
	}

	return &preparedBoardStatus{
		slug:             slug,
		label:            label,
		description:      description,
		color:            color,
		pos:              pos,
		hasPosition:      in.Position != nil,
		hasWorkflowRules: hasWorkflowRules,
		cleanListeners:   cleanListeners,
		rulesJSON:        rulesJSON,
	}, nil
}

func (s *Store) notifyBoardStatusesChanged(ctx context.Context, exec db.Querier, orgID, channelID, projectID, boardID string) error {
	scopeKey := ""
	if strings.TrimSpace(boardID) != "" {
		scopeKey = "board:" + strings.TrimSpace(boardID)
	} else if strings.TrimSpace(channelID) != "" {
		scopeKey = "channel:" + strings.TrimSpace(channelID)
	}
	if scopeKey != "" {
		syncRaw, err := json.Marshal(map[string]string{
			"org_id":    orgID,
			"resource":  "board_statuses",
			"entity_id": scopeKey,
		})
		if err != nil {
			return err
		}
		return db.Notify(ctx, exec, "guild_workspace_sync", string(syncRaw))
	}
	raw, err := json.Marshal(map[string]any{
		"org_id":     orgID,
		"channel_id": channelID,
		"project_id": projectID,
		"board_id":   boardID,
		"task_id":    "",
	})
	if err != nil {
		return err
	}
	return db.Notify(ctx, exec, NotifyChannelTasks, string(raw))
}

// ValidateBoardStatusProfiles verifies that (userID, isAdmin) is permitted to
// reference every profile in in.ListenerProfileIDs and in.WorkflowRules.
func (s *Store) ValidateBoardStatusProfiles(ctx context.Context, orgID, userID string, isAdmin bool, in UpsertBoardStatusInput) error {
	seen := make(map[string]struct{}, len(in.ListenerProfileIDs)+len(in.WorkflowRules))
	check := func(raw string) error {
		pid := strings.TrimSpace(raw)
		if pid == "" {
			return nil
		}
		if _, dup := seen[pid]; dup {
			return nil
		}
		seen[pid] = struct{}{}
		return s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, pid, "")
	}
	for _, pid := range in.ListenerProfileIDs {
		if err := check(pid); err != nil {
			return err
		}
	}
	for _, rule := range in.WorkflowRules {
		if err := check(rule.ProfileID); err != nil {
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
	prep, err := prepareUpsertBoardStatus(in)
	if err != nil {
		return nil, err
	}

	if err := s.ensureBoardStatusesSeeded(ctx, orgID, channelID, projectID); err != nil {
		return nil, err
	}

	var st BoardStatus
	var rulesRaw []byte
	if channelID != "" {
		err = s.pool.QueryRow(ctx, `
			INSERT INTO board_statuses (org_id, channel_id, slug, label, description, color, position, listener_profile_ids, workflow_rules)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8::uuid[], $9::jsonb)
			ON CONFLICT (channel_id, lower(slug)) WHERE channel_id IS NOT NULL DO UPDATE
				SET label = EXCLUDED.label,
				    description = EXCLUDED.description,
				    color = EXCLUDED.color,
				    position = CASE WHEN $10 THEN EXCLUDED.position ELSE board_statuses.position END,
				    listener_profile_ids = EXCLUDED.listener_profile_ids,
				    workflow_rules = CASE WHEN $11 THEN EXCLUDED.workflow_rules ELSE board_statuses.workflow_rules END,
				    updated_at = now()
			RETURNING id::text, slug, label, COALESCE(description, ''), color, position,
			          COALESCE(listener_profile_ids, '{}')::text[],
			          COALESCE(workflow_rules, '[]'::jsonb)`,
			orgID, channelID, prep.slug, prep.label, prep.description, prep.color, prep.pos, prep.cleanListeners, prep.rulesJSON, prep.hasPosition, prep.hasWorkflowRules,
		).Scan(&st.ID, &st.Slug, &st.Label, &st.Description, &st.Color, &st.Position, &st.ListenerProfileIDs, &rulesRaw)
	} else {
		err = s.pool.QueryRow(ctx, `
			INSERT INTO board_statuses (org_id, project_id, slug, label, description, color, position, listener_profile_ids, workflow_rules)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8::uuid[], $9::jsonb)
			ON CONFLICT (project_id, lower(slug)) WHERE project_id IS NOT NULL DO UPDATE
				SET label = EXCLUDED.label,
				    description = EXCLUDED.description,
				    color = EXCLUDED.color,
				    position = CASE WHEN $10 THEN EXCLUDED.position ELSE board_statuses.position END,
				    listener_profile_ids = EXCLUDED.listener_profile_ids,
				    workflow_rules = CASE WHEN $11 THEN EXCLUDED.workflow_rules ELSE board_statuses.workflow_rules END,
				    updated_at = now()
			RETURNING id::text, slug, label, COALESCE(description, ''), color, position,
			          COALESCE(listener_profile_ids, '{}')::text[],
			          COALESCE(workflow_rules, '[]'::jsonb)`,
			orgID, projectID, prep.slug, prep.label, prep.description, prep.color, prep.pos, prep.cleanListeners, prep.rulesJSON, prep.hasPosition, prep.hasWorkflowRules,
		).Scan(&st.ID, &st.Slug, &st.Label, &st.Description, &st.Color, &st.Position, &st.ListenerProfileIDs, &rulesRaw)
	}
	if err != nil {
		return nil, err
	}
	if st.ListenerProfileIDs == nil {
		st.ListenerProfileIDs = []string{}
	}
	st.WorkflowRules = decodeWorkflowRules(rulesRaw)
	list := []BoardStatus{st}
	if err := s.hydrateBoardStatusListeners(ctx, orgID, list); err != nil {
		return nil, err
	}
	if err := s.notifyBoardStatusesChanged(ctx, s.pool, orgID, channelID, projectID, ""); err != nil {
		return nil, err
	}
	return &list[0], nil
}

// ListBoardStatusesByBoard returns the ordered workflow statuses and attached
// agent listeners for a first-class Board. Falls back to DefaultBoardStatuses
// when no custom statuses have been saved for that board yet.
func (s *Store) ListBoardStatusesByBoard(ctx context.Context, orgID, boardID string) ([]BoardStatus, error) {
	if s == nil || s.pool == nil || strings.TrimSpace(boardID) == "" {
		return DefaultBoardStatuses(), nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, slug, label, COALESCE(description, ''), color, position,
		       COALESCE(listener_profile_ids, '{}')::text[],
		       COALESCE(workflow_rules, '[]'::jsonb)
		FROM board_statuses
		WHERE org_id = $1::uuid AND board_id = $2::uuid
		ORDER BY position ASC, created_at ASC`,
		orgID, boardID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BoardStatus
	for rows.Next() {
		var st BoardStatus
		var rulesRaw []byte
		if err := rows.Scan(&st.ID, &st.Slug, &st.Label, &st.Description, &st.Color, &st.Position, &st.ListenerProfileIDs, &rulesRaw); err != nil {
			return nil, err
		}
		if st.ListenerProfileIDs == nil {
			st.ListenerProfileIDs = []string{}
		}
		st.WorkflowRules = decodeWorkflowRules(rulesRaw)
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

func (s *Store) ensureBoardStatusesSeededForBoard(ctx context.Context, orgID, boardID string) error {
	var count int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM board_statuses WHERE org_id = $1::uuid AND board_id = $2::uuid`, orgID, boardID).Scan(&count); err != nil || count > 0 {
		return err
	}
	for _, d := range DefaultBoardStatuses() {
		_, err := s.pool.Exec(ctx, `
			INSERT INTO board_statuses (org_id, board_id, slug, label, color, position, listener_profile_ids)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, '{}'::uuid[])
			ON CONFLICT DO NOTHING`,
			orgID, boardID, d.Slug, d.Label, d.Color, d.Position,
		)
		if err != nil {
			return err
		}
	}
	return nil
}

// UpsertBoardStatusForBoard creates or updates a status column on a first-class Board.
func (s *Store) UpsertBoardStatusForBoard(ctx context.Context, orgID, boardID string, in UpsertBoardStatusInput) (*BoardStatus, error) {
	if !crypto.IsUUID(boardID) {
		return nil, errBadRequest("invalid board_id")
	}
	prep, err := prepareUpsertBoardStatus(in)
	if err != nil {
		return nil, err
	}
	if err := s.ensureBoardStatusesSeededForBoard(ctx, orgID, boardID); err != nil {
		return nil, err
	}

	var st BoardStatus
	var rulesRaw []byte
	err = s.pool.QueryRow(ctx, `
		INSERT INTO board_statuses (org_id, board_id, slug, label, description, color, position, listener_profile_ids, workflow_rules)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8::uuid[], $9::jsonb)
		ON CONFLICT (org_id, board_id, slug) WHERE board_id IS NOT NULL DO UPDATE
			SET label = EXCLUDED.label,
			    description = EXCLUDED.description,
			    color = EXCLUDED.color,
			    position = CASE WHEN $10 THEN EXCLUDED.position ELSE board_statuses.position END,
			    listener_profile_ids = EXCLUDED.listener_profile_ids,
			    workflow_rules = CASE WHEN $11 THEN EXCLUDED.workflow_rules ELSE board_statuses.workflow_rules END,
			    updated_at = now()
		RETURNING id::text, slug, label, COALESCE(description, ''), color, position,
		          COALESCE(listener_profile_ids, '{}')::text[],
		          COALESCE(workflow_rules, '[]'::jsonb)`,
		orgID, boardID, prep.slug, prep.label, prep.description, prep.color, prep.pos, prep.cleanListeners, prep.rulesJSON, prep.hasPosition, prep.hasWorkflowRules,
	).Scan(&st.ID, &st.Slug, &st.Label, &st.Description, &st.Color, &st.Position, &st.ListenerProfileIDs, &rulesRaw)
	if err != nil {
		return nil, err
	}
	if st.ListenerProfileIDs == nil {
		st.ListenerProfileIDs = []string{}
	}
	st.WorkflowRules = decodeWorkflowRules(rulesRaw)
	list := []BoardStatus{st}
	if err := s.hydrateBoardStatusListeners(ctx, orgID, list); err != nil {
		return nil, err
	}
	if err := s.notifyBoardStatusesChanged(ctx, s.pool, orgID, "", "", boardID); err != nil {
		return nil, err
	}
	return &list[0], nil
}

// DeleteBoardStatusForBoard removes a status column on a first-class Board and
// moves any tasks in it back to "queued".
func (s *Store) DeleteBoardStatusForBoard(ctx context.Context, orgID, boardID, slug string) error {
	if !crypto.IsUUID(boardID) {
		return errBadRequest("invalid board_id")
	}
	slug = normalizeBoardStatusSlug(slug)
	if slug == "" || slug == "queued" || slug == "done" {
		return errBadRequest("cannot delete core status " + slug)
	}
	if err := s.ensureBoardStatusesSeededForBoard(ctx, orgID, boardID); err != nil {
		return err
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET status = 'queued', updated_at = now() WHERE org_id = $1::uuid AND board_id = $2::uuid AND lower(status) = $3`, orgID, boardID, slug); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM board_statuses WHERE org_id = $1::uuid AND board_id = $2::uuid AND lower(slug) = $3`, orgID, boardID, slug); err != nil {
			return err
		}
		if err := s.notifyBoardStatusesChanged(ctx, tx, orgID, "", "", boardID); err != nil {
			return err
		}
		return notifyTasksChanged(ctx, tx, orgID, nil, nil, "")
	})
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
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if channelID != "" {
			if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET status = 'queued', updated_at = now() WHERE org_id = $1::uuid AND channel_id = $2::uuid AND lower(status) = $3`, orgID, channelID, slug); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM board_statuses WHERE org_id = $1::uuid AND channel_id = $2::uuid AND lower(slug) = $3`, orgID, channelID, slug); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET status = 'queued', updated_at = now() WHERE org_id = $1::uuid AND project_id = $2::uuid AND lower(status) = $3`, orgID, projectID, slug); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM board_statuses WHERE org_id = $1::uuid AND project_id = $2::uuid AND lower(slug) = $3`, orgID, projectID, slug); err != nil {
				return err
			}
		}
		if err := s.notifyBoardStatusesChanged(ctx, tx, orgID, channelID, projectID, ""); err != nil {
			return err
		}
		var chPtr, projPtr *string
		if channelID != "" {
			chPtr = &channelID
		}
		if projectID != "" {
			projPtr = &projectID
		}
		return notifyTasksChanged(ctx, tx, orgID, chPtr, projPtr, "")
	})
}

// WorkflowRulesForStatus returns the workflow rules configured for a board
// status column using scope precedence board_id > channel_id > project_id.
// Returns nil, nil when no custom row or rules exist.
func (s *Store) WorkflowRulesForStatus(ctx context.Context, orgID, boardID, channelID, projectID, statusSlug string) ([]ColumnWorkflowRule, error) {
	if s == nil || s.pool == nil || strings.TrimSpace(statusSlug) == "" {
		return nil, nil
	}
	slug := normalizeBoardStatusSlug(statusSlug)
	scopes := []struct {
		col string
		id  string
	}{
		{col: "board_id", id: strings.TrimSpace(boardID)},
		{col: "channel_id", id: strings.TrimSpace(channelID)},
		{col: "project_id", id: strings.TrimSpace(projectID)},
	}
	for _, sc := range scopes {
		if sc.id == "" {
			continue
		}
		var rulesRaw []byte
		err := s.pool.QueryRow(ctx,
			`SELECT COALESCE(workflow_rules, '[]'::jsonb)
			 FROM board_statuses
			 WHERE org_id = $1::uuid AND `+sc.col+` = $2::uuid AND lower(slug) = $3`,
			orgID, sc.id, slug,
		).Scan(&rulesRaw)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return decodeWorkflowRules(rulesRaw), nil
	}
	return nil, nil
}

// ListenersForStatus returns all Agent Profiles subscribed to status on a board
// (combining listener_profile_ids and enabled workflow_rules profile IDs),
// using scope precedence board_id > channel_id > project_id.
func (s *Store) ListenersForStatus(ctx context.Context, orgID, boardID, channelID, projectID, status string) ([]ProfileCandidate, error) {
	if s == nil || s.pool == nil || strings.TrimSpace(status) == "" {
		return nil, nil
	}
	slug := normalizeBoardStatusSlug(status)
	var listenerIDs []string
	var rulesRaw []byte
	found := false
	scopes := []struct {
		col string
		id  string
	}{
		{col: "board_id", id: strings.TrimSpace(boardID)},
		{col: "channel_id", id: strings.TrimSpace(channelID)},
		{col: "project_id", id: strings.TrimSpace(projectID)},
	}
	for _, sc := range scopes {
		if sc.id == "" {
			continue
		}
		err := s.pool.QueryRow(ctx,
			`SELECT COALESCE(listener_profile_ids, '{}')::text[], COALESCE(workflow_rules, '[]'::jsonb)
			 FROM board_statuses
			 WHERE org_id = $1::uuid AND `+sc.col+` = $2::uuid AND lower(slug) = $3`,
			orgID, sc.id, slug,
		).Scan(&listenerIDs, &rulesRaw)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		found = true
		break
	}
	if !found {
		return nil, nil
	}

	seen := make(map[string]struct{})
	ids := make([]string, 0, len(listenerIDs))
	for _, pid := range listenerIDs {
		pid = strings.TrimSpace(pid)
		if !crypto.IsUUID(pid) {
			continue
		}
		if _, dup := seen[pid]; dup {
			continue
		}
		seen[pid] = struct{}{}
		ids = append(ids, pid)
	}
	for _, r := range decodeWorkflowRules(rulesRaw) {
		if !r.Enabled {
			continue
		}
		pid := strings.TrimSpace(r.ProfileID)
		if !crypto.IsUUID(pid) {
			continue
		}
		if _, dup := seen[pid]; dup {
			continue
		}
		seen[pid] = struct{}{}
		ids = append(ids, pid)
	}
	if len(ids) == 0 {
		return nil, nil
	}

	rows, err := s.pool.Query(ctx, `
		SELECT id::text, slug, label, COALESCE(session_mode, 'per_task'), COALESCE(singleton_chat_id::text, '')
		FROM profiles
		WHERE swarm_id IS NULL AND swarm_instance_id IS NULL AND org_id = $1::uuid AND id = ANY($2::uuid[])`,
		orgID, ids,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := make(map[string]ProfileCandidate, len(ids))
	for rows.Next() {
		var p ProfileCandidate
		if err := rows.Scan(&p.ID, &p.Slug, &p.Label, &p.SessionMode, &p.SingletonChatID); err != nil {
			return nil, err
		}
		byID[p.ID] = p
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ProfileCandidate, 0, len(ids))
	for _, id := range ids {
		if p, ok := byID[id]; ok {
			out = append(out, p)
		}
	}
	return out, nil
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
