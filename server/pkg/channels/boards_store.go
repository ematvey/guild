package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const NotifyWorkspaceSync = "guild_workspace_sync"

func notifyWorkspaceSync(ctx context.Context, exec db.Querier, orgID, resource, entityID string) {
	if orgID == "" || resource == "" {
		return
	}
	payload := map[string]any{
		"org_id":   orgID,
		"resource": resource,
	}
	if entityID != "" {
		payload["entity_id"] = entityID
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = db.Notify(ctx, exec, NotifyWorkspaceSync, string(raw))
}

const (
	maxBoardNameRunes        = 120
	maxBoardDescriptionRunes = 4000
)

// BoardSwarmSummary is a compact AgentSwarm representation hydrated onto a Board.
type BoardSwarmSummary struct {
	ID               string `json:"id"`
	Slug             string `json:"slug"`
	Label            string `json:"label"`
	Description      string `json:"description"`
	LeadLabel        string `json:"lead_label,omitempty"`
	ParticipantCount int    `json:"participant_count"`
}

// Board is a first-class task board decoupled from Channels, owning its
// board_key, serial task numbering, and collective membership.
type Board struct {
	ID               string                `json:"id"`
	OrgID            string                `json:"org_id"`
	BoardKey         string                `json:"board_key"`
	Name             string                `json:"name"`
	Description      string                `json:"description"`
	NextTaskNumber   int                   `json:"next_task_number"`
	MemberProfileIDs []string              `json:"member_profile_ids"`
	MemberSwarmIDs   []string              `json:"member_swarm_ids"`
	MemberProfiles   []SwarmProfileSummary `json:"member_profiles"`
	MemberSwarms     []BoardSwarmSummary   `json:"member_swarms"`
	TaskCount        int                   `json:"task_count"`
	CreatedAt        time.Time             `json:"created_at"`
	UpdatedAt        time.Time             `json:"updated_at"`
}

// CreateBoardInput holds parameters for creating a first-class Board.
type CreateBoardInput struct {
	BoardKey         string   `json:"board_key"`
	Name             string   `json:"name"`
	Description      string   `json:"description"`
	MemberProfileIDs []string `json:"member_profile_ids"`
	MemberSwarmIDs   []string `json:"member_swarm_ids"`
}

// UpdateBoardInput holds optional patch fields for updating a Board.
type UpdateBoardInput struct {
	BoardKey         *string   `json:"board_key,omitempty"`
	Name             *string   `json:"name,omitempty"`
	Description      *string   `json:"description,omitempty"`
	MemberProfileIDs *[]string `json:"member_profile_ids,omitempty"`
	MemberSwarmIDs   *[]string `json:"member_swarm_ids,omitempty"`
}

const boardSelectCols = `
	id::text,
	org_id::text,
	board_key,
	name,
	description,
	next_task_number,
	COALESCE(member_profile_ids, '{}'::uuid[])::text[],
	COALESCE(member_swarm_ids, '{}'::uuid[])::text[],
	created_at,
	updated_at
`

func scanBoard(row pgx.Row) (Board, error) {
	var b Board
	err := row.Scan(
		&b.ID,
		&b.OrgID,
		&b.BoardKey,
		&b.Name,
		&b.Description,
		&b.NextTaskNumber,
		&b.MemberProfileIDs,
		&b.MemberSwarmIDs,
		&b.CreatedAt,
		&b.UpdatedAt,
	)
	if b.MemberProfileIDs == nil {
		b.MemberProfileIDs = []string{}
	}
	if b.MemberSwarmIDs == nil {
		b.MemberSwarmIDs = []string{}
	}
	b.MemberProfiles = []SwarmProfileSummary{}
	b.MemberSwarms = []BoardSwarmSummary{}
	return b, err
}

func normalizeUUIDSlice(ids []string, fieldName string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if !crypto.IsUUID(id) {
			return nil, errBadRequest("invalid " + fieldName + ": " + id)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

func (s *Store) verifyOrgSwarmsExist(ctx context.Context, orgID string, swarmIDs []string) error {
	if len(swarmIDs) == 0 {
		return nil
	}
	uniq := make(map[string]struct{}, len(swarmIDs))
	list := make([]string, 0, len(swarmIDs))
	for _, id := range swarmIDs {
		if _, ok := uniq[id]; !ok {
			uniq[id] = struct{}{}
			list = append(list, id)
		}
	}
	var count int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM agent_swarms
		WHERE org_id = $1::uuid AND id = ANY($2::uuid[])
	`, orgID, list).Scan(&count); err != nil {
		return err
	}
	if count != len(list) {
		return errBadRequest("one or more referenced swarms were not found in this organization")
	}
	return nil
}

// allocateUniqueBoardEntityKey derives a board_key from name that is unique
// across the shared task-key namespace (boards, channels, and projects) within
// orgID. Must be called inside a transaction.
func allocateUniqueBoardEntityKey(ctx context.Context, tx pgx.Tx, orgID, name string) (string, error) {
	if err := lockBoardKeyNamespace(ctx, tx, orgID); err != nil {
		return "", err
	}
	base := deriveBoardKey(name)
	candidate := base
	for suffix := 2; ; suffix++ {
		taken, err := boardKeyTaken(ctx, tx, orgID, candidate, nil, nil, nil)
		if err != nil {
			return "", err
		}
		if !taken {
			return candidate, nil
		}
		suffixStr := fmt.Sprintf("%d", suffix)
		prefix := base
		if len(prefix)+len(suffixStr) > 10 {
			maxPrefix := 10 - len(suffixStr)
			if maxPrefix < 1 {
				maxPrefix = 1
			}
			prefix = prefix[:maxPrefix]
		}
		candidate = prefix + suffixStr
	}
}

func (s *Store) hydrateBoards(ctx context.Context, orgID string, boards []Board) error {
	if len(boards) == 0 {
		return nil
	}
	profileIDSet := make(map[string]struct{})
	swarmIDSet := make(map[string]struct{})
	boardIDs := make([]string, 0, len(boards))

	for i := range boards {
		boardIDs = append(boardIDs, boards[i].ID)
		for _, pid := range boards[i].MemberProfileIDs {
			if pid != "" {
				profileIDSet[pid] = struct{}{}
			}
		}
		for _, sid := range boards[i].MemberSwarmIDs {
			if sid != "" {
				swarmIDSet[sid] = struct{}{}
			}
		}
	}

	profilesByID := make(map[string]SwarmProfileSummary, len(profileIDSet))
	if len(profileIDSet) > 0 {
		ids := make([]string, 0, len(profileIDSet))
		for id := range profileIDSet {
			ids = append(ids, id)
		}
		rows, err := s.pool.Query(ctx, `
			SELECT
				p.id::text,
				p.slug,
				COALESCE(NULLIF(p.label, ''), p.slug, ''),
				COALESCE(p.description, ''),
				COALESCE(p.runtime_kind, 'guild'),
				COALESCE(NULLIF(p.external_harness, ''), h.slug, ''),
				COALESCE(p.model_route, '')
			FROM profiles p
			LEFT JOIN harnesses h ON h.id = p.harness_id
			WHERE p.org_id = $1::uuid AND p.id = ANY($2::uuid[])
		`, orgID, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			var ps SwarmProfileSummary
			if err := rows.Scan(
				&ps.ID,
				&ps.Slug,
				&ps.Label,
				&ps.RoleSummary,
				&ps.RuntimeKind,
				&ps.Harness,
				&ps.ModelRoute,
			); err != nil {
				rows.Close()
				return err
			}
			profilesByID[ps.ID] = ps
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	swarmsByID := make(map[string]BoardSwarmSummary, len(swarmIDSet))
	if len(swarmIDSet) > 0 {
		ids := make([]string, 0, len(swarmIDSet))
		for id := range swarmIDSet {
			ids = append(ids, id)
		}
		rows, err := s.pool.Query(ctx, `
			SELECT
				sw.id::text,
				sw.slug,
				sw.label,
				COALESCE(sw.description, ''),
				COALESCE(NULLIF(lp.label, ''), lp.slug, ''),
				COALESCE(array_length(sw.participant_profile_ids, 1), 0)
			FROM agent_swarms sw
			LEFT JOIN profiles lp ON lp.id = sw.lead_profile_id
			WHERE sw.org_id = $1::uuid AND sw.id = ANY($2::uuid[])
		`, orgID, ids)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sw BoardSwarmSummary
			if err := rows.Scan(&sw.ID, &sw.Slug, &sw.Label, &sw.Description, &sw.LeadLabel, &sw.ParticipantCount); err != nil {
				rows.Close()
				return err
			}
			swarmsByID[sw.ID] = sw
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}

	taskCounts := make(map[string]int, len(boardIDs))
	rows, err := s.pool.Query(ctx, `
		SELECT board_id::text, COUNT(*)::int
		FROM channel_tasks
		WHERE org_id = $1::uuid
		  AND board_id = ANY($2::uuid[])
		  AND deleted_at IS NULL
		GROUP BY board_id
	`, orgID, boardIDs)
	if err != nil {
		return err
	}
	for rows.Next() {
		var bid string
		var cnt int
		if err := rows.Scan(&bid, &cnt); err != nil {
			rows.Close()
			return err
		}
		taskCounts[bid] = cnt
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	for i := range boards {
		mProfiles := make([]SwarmProfileSummary, 0, len(boards[i].MemberProfileIDs))
		for _, pid := range boards[i].MemberProfileIDs {
			if ps, ok := profilesByID[pid]; ok {
				mProfiles = append(mProfiles, ps)
			}
		}
		boards[i].MemberProfiles = mProfiles

		mSwarms := make([]BoardSwarmSummary, 0, len(boards[i].MemberSwarmIDs))
		for _, sid := range boards[i].MemberSwarmIDs {
			if sw, ok := swarmsByID[sid]; ok {
				mSwarms = append(mSwarms, sw)
			}
		}
		boards[i].MemberSwarms = mSwarms
		boards[i].TaskCount = taskCounts[boards[i].ID]
	}

	return nil
}

// ListBoards returns all boards for an organization, optionally filtered to boards
// where filterProfileID is a direct member or part of a member swarm.
func (s *Store) ListBoards(ctx context.Context, orgID, filterProfileID string) ([]Board, error) {
	if !crypto.IsUUID(orgID) {
		return nil, errBadRequest("invalid org id")
	}
	filterProfileID = strings.TrimSpace(filterProfileID)
	var (
		rows pgx.Rows
		err  error
	)
	if filterProfileID != "" {
		if !crypto.IsUUID(filterProfileID) {
			return nil, errBadRequest("invalid profile_id")
		}
		rows, err = s.pool.Query(ctx, `
			SELECT `+boardSelectCols+`
			FROM boards
			WHERE org_id = $1::uuid
			  AND (
			      $2::uuid = ANY(member_profile_ids)
			      OR EXISTS (
			          SELECT 1
			          FROM agent_swarms sw
			          WHERE sw.org_id = boards.org_id
			            AND sw.id = ANY(boards.member_swarm_ids)
			            AND (sw.lead_profile_id = $2::uuid OR $2::uuid = ANY(sw.participant_profile_ids))
			      )
			  )
			ORDER BY created_at ASC, id ASC
		`, orgID, filterProfileID)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT `+boardSelectCols+`
			FROM boards
			WHERE org_id = $1::uuid
			ORDER BY created_at ASC, id ASC
		`, orgID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []Board{}
	for rows.Next() {
		b, err := scanBoard(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.hydrateBoards(ctx, orgID, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetBoard fetches a single Board by UUID or board_key (case-insensitive) within orgID.
func (s *Store) GetBoard(ctx context.Context, orgID, idOrKey string) (*Board, error) {
	if !crypto.IsUUID(orgID) {
		return nil, errBadRequest("invalid org id")
	}
	idOrKey = strings.TrimSpace(idOrKey)
	if idOrKey == "" {
		return nil, errBadRequest("board id or key is required")
	}

	var (
		b   Board
		err error
	)
	if crypto.IsUUID(idOrKey) {
		b, err = scanBoard(s.pool.QueryRow(ctx, `
			SELECT `+boardSelectCols+`
			FROM boards
			WHERE org_id = $1::uuid AND id = $2::uuid
		`, orgID, idOrKey))
	} else {
		b, err = scanBoard(s.pool.QueryRow(ctx, `
			SELECT `+boardSelectCols+`
			FROM boards
			WHERE org_id = $1::uuid AND UPPER(board_key) = UPPER($2)
		`, orgID, idOrKey))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("board not found")
	}
	if err != nil {
		return nil, err
	}
	slice := []Board{b}
	if err := s.hydrateBoards(ctx, orgID, slice); err != nil {
		return nil, err
	}
	return &slice[0], nil
}

// CreateBoard creates a new first-class Board in orgID.
func (s *Store) CreateBoard(ctx context.Context, orgID, userID string, in CreateBoardInput) (*Board, error) {
	if !crypto.IsUUID(orgID) {
		return nil, errBadRequest("invalid org id")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, errBadRequest("name is required")
	}
	if utf8.RuneCountInString(name) > maxBoardNameRunes {
		return nil, errBadRequest(fmt.Sprintf("name exceeds %d characters", maxBoardNameRunes))
	}
	desc := strings.TrimSpace(in.Description)
	if utf8.RuneCountInString(desc) > maxBoardDescriptionRunes {
		return nil, errBadRequest(fmt.Sprintf("description exceeds %d characters", maxBoardDescriptionRunes))
	}

	explicitKey := strings.TrimSpace(in.BoardKey)
	if explicitKey != "" {
		norm, err := normalizeBoardKey(explicitKey)
		if err != nil {
			return nil, err
		}
		explicitKey = norm
	}

	memberProfiles, err := normalizeUUIDSlice(in.MemberProfileIDs, "member_profile_id")
	if err != nil {
		return nil, err
	}
	memberSwarms, err := normalizeUUIDSlice(in.MemberSwarmIDs, "member_swarm_id")
	if err != nil {
		return nil, err
	}
	if err := s.verifyOrgProfilesExist(ctx, orgID, memberProfiles); err != nil {
		return nil, err
	}
	if err := s.verifyOrgSwarmsExist(ctx, orgID, memberSwarms); err != nil {
		return nil, err
	}

	var createdBy *string
	if crypto.IsUUID(userID) {
		createdBy = &userID
	}

	var created Board
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		boardKey := explicitKey
		if boardKey == "" {
			var err error
			boardKey, err = allocateUniqueBoardEntityKey(ctx, tx, orgID, name)
			if err != nil {
				return err
			}
		} else {
			if err := lockBoardKeyNamespace(ctx, tx, orgID); err != nil {
				return err
			}
			taken, err := boardKeyTaken(ctx, tx, orgID, boardKey, nil, nil, nil)
			if err != nil {
				return err
			}
			if taken {
				return errConflict("board_key_taken", "a board with this key already exists")
			}
		}
		b, err := scanBoard(tx.QueryRow(ctx, `
			INSERT INTO boards (
				org_id, board_key, name, description,
				member_profile_ids, member_swarm_ids, created_by_user_id
			)
			VALUES ($1::uuid, $2, $3, $4, $5::uuid[], $6::uuid[], $7::uuid)
			RETURNING `+boardSelectCols,
			orgID, boardKey, name, desc, memberProfiles, memberSwarms, createdBy,
		))
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("board_key_taken", "a board with this key already exists")
			}
			return err
		}
		created = b
		return nil
	})
	if err != nil {
		return nil, err
	}

	slice := []Board{created}
	if err := s.hydrateBoards(ctx, orgID, slice); err != nil {
		return nil, err
	}
	notifyWorkspaceSync(ctx, s.pool, orgID, "boards", created.ID)
	return &slice[0], nil
}

// UpdateBoard patches an existing Board identified by UUID or board_key.
func (s *Store) UpdateBoard(ctx context.Context, orgID, idOrKey string, in UpdateBoardInput) (*Board, error) {
	existing, err := s.GetBoard(ctx, orgID, idOrKey)
	if err != nil {
		return nil, err
	}

	boardKey := existing.BoardKey
	name := existing.Name
	desc := existing.Description
	memberProfiles := existing.MemberProfileIDs
	memberSwarms := existing.MemberSwarmIDs

	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if trimmed == "" {
			return nil, errBadRequest("name cannot be empty")
		}
		if utf8.RuneCountInString(trimmed) > maxBoardNameRunes {
			return nil, errBadRequest(fmt.Sprintf("name exceeds %d characters", maxBoardNameRunes))
		}
		name = trimmed
	}
	if in.Description != nil {
		trimmed := strings.TrimSpace(*in.Description)
		if utf8.RuneCountInString(trimmed) > maxBoardDescriptionRunes {
			return nil, errBadRequest(fmt.Sprintf("description exceeds %d characters", maxBoardDescriptionRunes))
		}
		desc = trimmed
	}
	if in.BoardKey != nil {
		norm, err := normalizeBoardKey(*in.BoardKey)
		if err != nil {
			return nil, err
		}
		boardKey = norm
	}
	if in.MemberProfileIDs != nil {
		norm, err := normalizeUUIDSlice(*in.MemberProfileIDs, "member_profile_id")
		if err != nil {
			return nil, err
		}
		if err := s.verifyOrgProfilesExist(ctx, orgID, norm); err != nil {
			return nil, err
		}
		memberProfiles = norm
	}
	if in.MemberSwarmIDs != nil {
		norm, err := normalizeUUIDSlice(*in.MemberSwarmIDs, "member_swarm_id")
		if err != nil {
			return nil, err
		}
		if err := s.verifyOrgSwarmsExist(ctx, orgID, norm); err != nil {
			return nil, err
		}
		memberSwarms = norm
	}

	var updated Board
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if !strings.EqualFold(boardKey, existing.BoardKey) {
			if err := lockBoardKeyNamespace(ctx, tx, orgID); err != nil {
				return err
			}
			excludeID := existing.ID
			taken, err := boardKeyTaken(ctx, tx, orgID, boardKey, &excludeID, nil, nil)
			if err != nil {
				return err
			}
			if taken {
				return errConflict("board_key_taken", "a board with this key already exists")
			}
		}
		b, err := scanBoard(tx.QueryRow(ctx, `
			UPDATE boards
			SET board_key = $3,
			    name = $4,
			    description = $5,
			    member_profile_ids = $6::uuid[],
			    member_swarm_ids = $7::uuid[],
			    updated_at = now()
			WHERE org_id = $1::uuid AND id = $2::uuid
			RETURNING `+boardSelectCols,
			orgID, existing.ID, boardKey, name, desc, memberProfiles, memberSwarms,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("board not found")
		}
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("board_key_taken", "a board with this key already exists")
			}
			return err
		}
		if !strings.EqualFold(boardKey, existing.BoardKey) {
			if _, err := tx.Exec(ctx, `
				UPDATE channels
				SET board_key = $3,
				    next_task_number = GREATEST(next_task_number, $4)
				WHERE org_id = $1::uuid AND UPPER(board_key) = UPPER($2)
			`, orgID, existing.BoardKey, boardKey, b.NextTaskNumber); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE projects
				SET board_key = $3,
				    next_task_number = GREATEST(next_task_number, $4)
				WHERE org_id = $1::uuid AND UPPER(board_key) = UPPER($2)
			`, orgID, existing.BoardKey, boardKey, b.NextTaskNumber); err != nil {
				return err
			}
		}
		updated = b
		return nil
	})
	if err != nil {
		return nil, err
	}

	slice := []Board{updated}
	if err := s.hydrateBoards(ctx, orgID, slice); err != nil {
		return nil, err
	}
	notifyWorkspaceSync(ctx, s.pool, orgID, "boards", updated.ID)
	return &slice[0], nil
}

// DeleteBoard deletes a Board identified by UUID or board_key and cancels any
// active swarm or task executions whose bindings cascade away with the board.
func (s *Store) DeleteBoard(ctx context.Context, orgID, idOrKey string) error {
	existing, err := s.GetBoard(ctx, orgID, idOrKey)
	if err != nil {
		return err
	}
	type boardCancelTarget struct {
		chatID string
		turnID string
	}
	var cancelTargets []boardCancelTarget
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		rows, qErr := tx.Query(ctx, `
			WITH board_tasks AS (
				SELECT id, chat_id
				FROM channel_tasks
				WHERE org_id = $1::uuid AND board_id = $2::uuid
			),
			board_chats AS (
				SELECT DISTINCT tsm.chat_id
				FROM task_swarm_members tsm
				JOIN board_tasks bt ON bt.id = tsm.task_id
				WHERE tsm.org_id = $1::uuid AND tsm.chat_id IS NOT NULL
				UNION
				SELECT DISTINCT bt.chat_id
				FROM board_tasks bt
				WHERE bt.chat_id IS NOT NULL
			)
			SELECT tc.chat_id::text, tc.id::text
			FROM turn_commands tc
			WHERE tc.org_id = $1::uuid
			  AND tc.status IN ('pending', 'submitted', 'running')
			  AND tc.finished_at IS NULL
			  AND tc.chat_id IN (SELECT chat_id FROM board_chats)
			  AND (
			    tc.request->'metadata'->>'task_id' IN (SELECT id::text FROM board_tasks)
			    OR (
			      COALESCE(tc.request->'metadata'->>'task_id', '') = ''
			      AND NOT EXISTS (
			        SELECT 1 FROM task_swarm_members other
			        WHERE other.org_id = $1::uuid
			          AND other.chat_id = tc.chat_id
			          AND other.task_id NOT IN (SELECT id FROM board_tasks)
			      )
			      AND NOT EXISTS (
			        SELECT 1 FROM channel_tasks other_t
			        WHERE other_t.org_id = $1::uuid
			          AND other_t.chat_id = tc.chat_id
			          AND other_t.id NOT IN (SELECT id FROM board_tasks)
			      )
			    )
			  )`,
			orgID, existing.ID,
		)
		if qErr != nil {
			return qErr
		}
		for rows.Next() {
			var cid, tid string
			if scanErr := rows.Scan(&cid, &tid); scanErr == nil && crypto.IsUUID(cid) && crypto.IsUUID(tid) {
				cancelTargets = append(cancelTargets, boardCancelTarget{chatID: cid, turnID: tid})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		tag, err := tx.Exec(ctx, `
			DELETE FROM boards
			WHERE org_id = $1::uuid AND id = $2::uuid
		`, orgID, existing.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("board not found")
		}
		return notifyTasksChanged(ctx, tx, orgID, nil, nil, "")
	})
	if err != nil {
		return err
	}
	if len(cancelTargets) > 0 && (s.runTurnCanceller != nil || s.runCanceller != nil) {
		if s.runTurnCanceller != nil {
			turnCanceller := s.runTurnCanceller
			targets := cancelTargets
			go func() {
				cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				for _, target := range targets {
					turnCanceller(cancelCtx, orgID, target.chatID, target.turnID)
				}
			}()
		} else {
			canceller := s.runCanceller
			targets := cancelTargets
			go func() {
				cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				seen := make(map[string]struct{}, len(targets))
				for _, target := range targets {
					if _, dup := seen[target.chatID]; dup {
						continue
					}
					seen[target.chatID] = struct{}{}
					canceller(cancelCtx, orgID, target.chatID)
				}
			}()
		}
	}
	notifyWorkspaceSync(ctx, s.pool, orgID, "boards", existing.ID)
	return nil
}
