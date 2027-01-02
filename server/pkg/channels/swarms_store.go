package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
)

const (
	maxAgentSwarmLabelRunes = 120
	maxAgentSwarmSlugLen    = 64
)

var reSwarmSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// SwarmProfileSummary is the participant profile representation hydrated onto an AgentSwarm.
type SwarmProfileSummary struct {
	ID                 string                  `json:"id"`
	Slug               string                  `json:"slug"`
	Label              string                  `json:"label"`
	RoleSummary        string                  `json:"role_summary"`
	RuntimeKind        string                  `json:"runtime_kind"`
	Harness            string                  `json:"harness"`
	ModelRoute         string                  `json:"model_route"`
	SwarmID            *string                 `json:"swarm_id,omitempty"`
	HarnessID          string                  `json:"harness_id,omitempty"`
	ExternalHarness    string                  `json:"external_harness,omitempty"`
	MachinePool        string                  `json:"machine_pool,omitempty"`
	SystemPrompt       string                  `json:"system_prompt,omitempty"`
	MCPPolicy          *runtime.MCPPolicy      `json:"mcp_policy,omitempty"`
	EgressProfile      *runtime.EgressProfileConfig `json:"egress_profile,omitempty"`
	SubagentPolicy     *runtime.SubagentPolicy `json:"subagent_policy,omitempty"`
	DefaultSpaceIDs    []string                `json:"default_space_ids,omitempty"`
	CanInvoke          []string                `json:"can_invoke,omitempty"`
	SponsorID          *string                 `json:"sponsor_id,omitempty"`
	AllowedTeams       []string                `json:"allowed_teams,omitempty"`
	DreamEnabled       bool                    `json:"dream_enabled,omitempty"`
	DreamIntervalHours int                     `json:"dream_interval_hours,omitempty"`
	DreamMinEvents     int                     `json:"dream_min_events,omitempty"`
}

// AgentSwarm describes the configured instances that start together.
type AgentSwarm struct {
	TeamID                string                `json:"team_id"`
	TeamName              string                `json:"team_name"`
	OwnerUserID           string                `json:"owner_user_id,omitempty"`
	Personal              bool                  `json:"personal"`
	Instances             []SwarmInstance       `json:"instances,omitempty"`
	CanStart              bool                  `json:"can_start"`
	ID                    string                `json:"id"`
	OrgID                 string                `json:"org_id"`
	Slug                  string                `json:"slug"`
	Label                 string                `json:"label"`
	Description           string                `json:"description"`
	ParticipantProfileIDs []string              `json:"participant_profile_ids"`
	Participants          []SwarmProfileSummary `json:"participants"`
	Instructions          string                `json:"instructions"`
	MaxTurns              int                   `json:"max_turns"` // Deprecated: ignored on input, always zero on output.
	MachinePool           string                `json:"machine_pool"`
	NextInstanceSeq       int64                 `json:"next_instance_seq"`
	CreatedAt             time.Time             `json:"created_at"`
	UpdatedAt             time.Time             `json:"updated_at"`
}

// CreateAgentSwarmInput holds parameters for creating an AgentSwarm (team or personal).
type CreateAgentSwarmInput struct {
	NewParticipants       []runtime.ProfileRow `json:"new_participants,omitempty"`
	TeamID                string               `json:"team_id"`
	Personal              bool                 `json:"personal"`
	Slug                  string               `json:"slug"`
	Label                 string               `json:"label"`
	Description           string               `json:"description"`
	ParticipantProfileIDs []string             `json:"participant_profile_ids"`
	Instructions          string               `json:"instructions"`
	MaxTurns              int                  `json:"max_turns"` // Deprecated: ignored on input, always zero on output.
	MachinePool           string               `json:"machine_pool"`
}

// UpdateAgentSwarmInput holds optional patch fields for updating an org-level AgentSwarm.
type UpdateAgentSwarmInput struct {
	ParticipantUpdates    map[string]runtime.ProfileRow `json:"participant_updates,omitempty"`
	NewParticipants       []runtime.ProfileRow          `json:"new_participants,omitempty"`
	TeamID                *string                       `json:"team_id"`
	Slug                  *string                       `json:"slug,omitempty"`
	Label                 *string                       `json:"label,omitempty"`
	Description           *string                       `json:"description,omitempty"`
	ParticipantProfileIDs *[]string                     `json:"participant_profile_ids,omitempty"`
	Instructions          *string                       `json:"instructions,omitempty"`
	MaxTurns              *int                          `json:"max_turns,omitempty"` // Deprecated: ignored on input, always zero on output.
	MachinePool           *string                       `json:"machine_pool,omitempty"`
}

const agentSwarmSelectCols = `
	id::text,
	org_id::text,COALESCE(team_id::text,''),COALESCE((SELECT name FROM teams WHERE teams.id=agent_swarms.team_id),''),
	COALESCE(owner_user_id::text,''),
	slug,
	label,
	description,
	COALESCE(participant_profile_ids, '{}'::uuid[])::text[],
	instructions,
	COALESCE(machine_pool, ''),
	next_instance_seq,
	created_at,
	updated_at
`

func scanAgentSwarm(row pgx.Row) (AgentSwarm, error) {
	var sw AgentSwarm
	err := row.Scan(
		&sw.ID,
		&sw.OrgID, &sw.TeamID, &sw.TeamName,
		&sw.OwnerUserID,
		&sw.Slug,
		&sw.Label,
		&sw.Description,
		&sw.ParticipantProfileIDs,
		&sw.Instructions,
		&sw.MachinePool,
		&sw.NextInstanceSeq,
		&sw.CreatedAt,
		&sw.UpdatedAt,
	)
	sw.Personal = sw.OwnerUserID != ""
	if sw.ParticipantProfileIDs == nil {
		sw.ParticipantProfileIDs = []string{}
	}
	sw.Participants = []SwarmProfileSummary{}
	return sw, err
}

func slugifySwarmLabel(label string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(strings.TrimSpace(label)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= maxAgentSwarmSlugLen {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "swarm"
	}
	if len(slug) > maxAgentSwarmSlugLen {
		slug = strings.TrimRight(slug[:maxAgentSwarmSlugLen], "-")
	}
	return slug
}

func normalizeSwarmSlug(raw, fallbackLabel string) (string, error) {
	slug := strings.ToLower(strings.TrimSpace(raw))
	if slug == "" {
		slug = slugifySwarmLabel(fallbackLabel)
	}
	if !reSwarmSlug.MatchString(slug) {
		return "", errBadRequest("slug must start with a lowercase letter or digit and contain only lowercase letters, digits, hyphens, or underscores (max 64 chars)")
	}
	return slug, nil
}

func normalizeParticipantProfileIDs(ids []string) ([]string, error) {
	if len(ids) == 0 {
		return []string{}, nil
	}
	// Each occurrence requests a separate participant session.
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if !crypto.IsUUID(id) {
			return nil, errBadRequest("invalid participant_profile_id: " + id)
		}
		out = append(out, id)
	}
	return out, nil
}

func (s *Store) verifyOrgProfilesExist(ctx context.Context, orgID string, profileIDs []string) error {
	if len(profileIDs) == 0 {
		return nil
	}
	uniq := make(map[string]struct{}, len(profileIDs))
	list := make([]string, 0, len(profileIDs))
	for _, id := range profileIDs {
		if _, ok := uniq[id]; !ok {
			uniq[id] = struct{}{}
			list = append(list, id)
		}
	}
	var count int
	if err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM profiles
		WHERE org_id = $1::uuid AND swarm_id IS NULL AND swarm_instance_id IS NULL AND id = ANY($2::uuid[])
	`, orgID, list).Scan(&count); err != nil {
		return err
	}
	if count != len(list) {
		return errBadRequest("one or more referenced profiles were not found in this organization")
	}
	return nil
}

func (s *Store) hydrateAgentSwarms(ctx context.Context, orgID string, swarms []AgentSwarm) error {
	if len(swarms) == 0 {
		return nil
	}
	idSet := make(map[string]struct{})
	for i := range swarms {
		for _, pid := range swarms[i].ParticipantProfileIDs {
			if pid != "" {
				idSet[pid] = struct{}{}
			}
		}
	}
	if len(idSet) == 0 {
		return nil
	}
	ids := make([]string, 0, len(idSet))
	for id := range idSet {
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
			COALESCE(p.model_route, ''),
			p.swarm_id::text,
			COALESCE(p.harness_id::text, ''),
			COALESCE(p.external_harness, ''),
			COALESCE(p.machine_pool, ''),
			COALESCE(p.system_prompt, ''),
			p.mcp_policy,
			p.egress_profile,
			p.subagent_policy,
			COALESCE(p.default_space_ids, '{}'::uuid[])::text[],
			COALESCE(p.can_invoke, '{}'::text[]),
			p.sponsor_id::text,
			COALESCE(p.allowed_teams, '{}'::text[]),
			p.dream_enabled,
			p.dream_interval_hours,
			p.dream_min_events
		FROM profiles p
		LEFT JOIN harnesses h ON h.id = p.harness_id
		WHERE p.org_id = $1::uuid AND p.id = ANY($2::uuid[])
	`, orgID, ids)
	if err != nil {
		return err
	}
	defer rows.Close()

	byID := make(map[string]SwarmProfileSummary, len(ids))
	for rows.Next() {
		var ps SwarmProfileSummary
		var mcpRaw, egressRaw, subRaw []byte
		if err := rows.Scan(
			&ps.ID,
			&ps.Slug,
			&ps.Label,
			&ps.RoleSummary,
			&ps.RuntimeKind,
			&ps.Harness,
			&ps.ModelRoute,
			&ps.SwarmID,
			&ps.HarnessID,
			&ps.ExternalHarness,
			&ps.MachinePool,
			&ps.SystemPrompt,
			&mcpRaw,
			&egressRaw,
			&subRaw,
			&ps.DefaultSpaceIDs,
			&ps.CanInvoke,
			&ps.SponsorID,
			&ps.AllowedTeams,
			&ps.DreamEnabled,
			&ps.DreamIntervalHours,
			&ps.DreamMinEvents,
		); err != nil {
			return err
		}
		if len(mcpRaw) > 0 && string(mcpRaw) != "null" {
			var mp runtime.MCPPolicy
			if json.Unmarshal(mcpRaw, &mp) == nil {
				ps.MCPPolicy = &mp
			}
		}
		if len(egressRaw) > 0 && string(egressRaw) != "null" {
			var ep runtime.EgressProfileConfig
			if json.Unmarshal(egressRaw, &ep) == nil {
				ps.EgressProfile = &ep
			}
		}
		if len(subRaw) > 0 && string(subRaw) != "null" {
			var sp runtime.SubagentPolicy
			if json.Unmarshal(subRaw, &sp) == nil {
				ps.SubagentPolicy = &sp
			}
		}
		byID[ps.ID] = ps
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for i := range swarms {
		participants := make([]SwarmProfileSummary, 0, len(swarms[i].ParticipantProfileIDs))
		for _, pid := range swarms[i].ParticipantProfileIDs {
			if ps, ok := byID[pid]; ok {
				participants = append(participants, ps)
			}
		}
		swarms[i].Participants = participants
	}
	return nil
}

// ListAgentSwarms returns all organization/team Agent Swarms configured for an
// organization (excluding private personal swarms), hydrated with profile summaries.
func (s *Store) ListAgentSwarms(ctx context.Context, orgID string) ([]AgentSwarm, error) {
	if !crypto.IsUUID(orgID) {
		return nil, errBadRequest("invalid org id")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+agentSwarmSelectCols+`
		FROM agent_swarms
		WHERE org_id = $1::uuid AND owner_user_id IS NULL
		ORDER BY created_at ASC, id ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []AgentSwarm{}
	for rows.Next() {
		sw, err := scanAgentSwarm(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sw)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.hydrateAgentSwarms(ctx, orgID, out); err != nil {
		return nil, err
	}
	return out, nil
}

// listSwarmsForUser returns organization/team swarms plus userID's own personal swarms.
func (s *Store) listSwarmsForUser(ctx context.Context, orgID, userID string) ([]AgentSwarm, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(userID) {
		return nil, errBadRequest("invalid org or user id")
	}
	rows, err := s.pool.Query(ctx, `
		SELECT `+agentSwarmSelectCols+`
		FROM agent_swarms
		WHERE org_id = $1::uuid AND (owner_user_id IS NULL OR owner_user_id = $2::uuid)
		ORDER BY created_at ASC, id ASC
	`, orgID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []AgentSwarm{}
	for rows.Next() {
		sw, err := scanAgentSwarm(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sw)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.hydrateAgentSwarms(ctx, orgID, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetAgentSwarm fetches a single Agent Swarm by ID for an organization.
func (s *Store) GetAgentSwarm(ctx context.Context, orgID, swarmID string) (*AgentSwarm, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(swarmID) {
		return nil, errBadRequest("invalid org or swarm id")
	}
	sw, err := scanAgentSwarm(s.pool.QueryRow(ctx, `
		SELECT `+agentSwarmSelectCols+`
		FROM agent_swarms
		WHERE org_id = $1::uuid AND id = $2::uuid
	`, orgID, swarmID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("swarm not found")
	}
	if err != nil {
		return nil, err
	}
	slice := []AgentSwarm{sw}
	if err := s.hydrateAgentSwarms(ctx, orgID, slice); err != nil {
		return nil, err
	}
	return &slice[0], nil
}

// GetAgentSwarmBySlug fetches a single org/team Agent Swarm by slug.
func (s *Store) GetAgentSwarmBySlug(ctx context.Context, orgID, slug string) (*AgentSwarm, error) {
	if !crypto.IsUUID(orgID) {
		return nil, errBadRequest("invalid org id")
	}
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" {
		return nil, errBadRequest("slug is required")
	}
	sw, err := scanAgentSwarm(s.pool.QueryRow(ctx, `
		SELECT `+agentSwarmSelectCols+`
		FROM agent_swarms
		WHERE org_id = $1::uuid AND owner_user_id IS NULL AND slug = $2
	`, orgID, slug))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("swarm not found")
	}
	if err != nil {
		return nil, err
	}
	slice := []AgentSwarm{sw}
	if err := s.hydrateAgentSwarms(ctx, orgID, slice); err != nil {
		return nil, err
	}
	return &slice[0], nil
}

// CheckSwarmAccess resolves a swarm by UUID or slug and verifies read or
// management access (personal swarms are private to owner_user_id; team swarms
// allow org admins to manage and team members or admins to read).
func (s *Store) CheckSwarmAccess(ctx context.Context, orgID, userID string, isAdmin bool, swarmIDOrSlug string, requireManage bool) (*AgentSwarm, error) {
	swarmIDOrSlug = strings.TrimSpace(swarmIDOrSlug)
	if swarmIDOrSlug == "" {
		return nil, errBadRequest("swarm_id is required")
	}
	var (
		sw  *AgentSwarm
		err error
	)
	if crypto.IsUUID(swarmIDOrSlug) {
		sw, err = s.GetAgentSwarm(ctx, orgID, swarmIDOrSlug)
	} else {
		sw, err = s.GetAgentSwarmBySlugForUser(ctx, orgID, userID, swarmIDOrSlug)
	}
	if err != nil {
		return nil, err
	}
	if sw.Personal {
		if sw.OwnerUserID != userID {
			return nil, errNotFound("swarm not found")
		}
		return sw, nil
	}
	if requireManage {
		if !isAdmin {
			return nil, errForbidden("only organization admins can manage team agent swarms")
		}
		return sw, nil
	}
	if !isAdmin && !s.inTeam(ctx, orgID, userID, sw.TeamID) {
		return nil, errNotFound("swarm not found")
	}
	return sw, nil
}

// GetAgentSwarmBySlugForUser fetches an Agent Swarm by slug visible to userID,
// preferring an org/team swarm when present or the user's own personal swarm.
func (s *Store) GetAgentSwarmBySlugForUser(ctx context.Context, orgID, userID, slug string) (*AgentSwarm, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(userID) {
		return nil, errBadRequest("invalid org or user id")
	}
	slug = strings.ToLower(strings.TrimSpace(slug))
	if slug == "" {
		return nil, errBadRequest("slug is required")
	}
	sw, err := scanAgentSwarm(s.pool.QueryRow(ctx, `
		SELECT `+agentSwarmSelectCols+`
		FROM agent_swarms
		WHERE org_id = $1::uuid AND slug = $3
		  AND (owner_user_id = $2::uuid OR owner_user_id IS NULL)
		ORDER BY (owner_user_id IS NOT NULL) DESC
		LIMIT 1
	`, orgID, userID, slug))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("swarm not found")
	}
	if err != nil {
		return nil, err
	}
	slice := []AgentSwarm{sw}
	if err := s.hydrateAgentSwarms(ctx, orgID, slice); err != nil {
		return nil, err
	}
	return &slice[0], nil
}

// bindParticipants runs under the template row lock. Repeat occurrences of
// one definition share a profile but start distinct sessions.
func (s *Store) bindParticipants(ctx context.Context, tx pgx.Tx, sw *AgentSwarm, additions []runtime.ProfileRow) error {
	ids := sw.ParticipantProfileIDs
	copies := map[string]string{}
	for i, pid := range ids {
		if id, ok := copies[pid]; ok {
			ids[i] = id
			continue
		}
		var id string
		err := tx.QueryRow(ctx, `SELECT CASE WHEN swarm_id IS NULL THEN copy_swarm_profile($1,id) ELSE id END::text FROM profiles WHERE org_id=$2 AND id=$3 AND swarm_instance_id IS NULL AND (swarm_id IS NULL OR swarm_id=$1)`, sw.ID, sw.OrgID, pid).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return errBadRequest("Choose a global agent or one belonging to this swarm.")
		}
		if err != nil {
			return err
		}
		ids[i], copies[pid] = id, id
	}
	store := runtime.NewStore(s.pool)
	bySlug := map[string]int{}
	start := len(ids)
	for i, def := range additions {
		if j, ok := bySlug[def.Slug]; ok {
			if !reflect.DeepEqual(additions[j], def) {
				return errBadRequest("Choose a distinct slug for each participant definition.")
			}
			ids = append(ids, ids[start+j])
			continue
		}
		profile, err := store.CreateSwarmProfile(ctx, tx, sw.OrgID, sw.ID, def)
		if err != nil {
			var api *runtime.APIError
			if errors.As(err, &api) {
				return errBadRequest(api.Message)
			}
			return err
		}
		bySlug[def.Slug] = i
		ids = append(ids, profile.ID)
	}
	sw.ParticipantProfileIDs = ids
	_, err := tx.Exec(ctx, `UPDATE agent_swarms SET participant_profile_ids=$2::uuid[] WHERE id=$1`, sw.ID, ids)
	return err
}

// CreateAgentSwarm creates a new org-level Agent Swarm.
func (s *Store) CreateAgentSwarm(ctx context.Context, orgID, userID string, in CreateAgentSwarmInput) (*AgentSwarm, error) {
	if !crypto.IsUUID(orgID) {
		return nil, errBadRequest("invalid org id")
	}
	label := strings.TrimSpace(in.Label)
	if label == "" {
		return nil, errBadRequest("label is required")
	}
	if utf8.RuneCountInString(label) > maxAgentSwarmLabelRunes {
		return nil, errBadRequest(fmt.Sprintf("label exceeds %d characters", maxAgentSwarmLabelRunes))
	}
	slug, err := normalizeSwarmSlug(in.Slug, label)
	if err != nil {
		return nil, err
	}

	participants, err := normalizeParticipantProfileIDs(in.ParticipantProfileIDs)
	if err != nil {
		return nil, err
	}

	if len(participants)+len(in.NewParticipants) < 2 {
		return nil, errBadRequest("Choose at least two participants, or assign the task directly to an agent.")
	}

	var ownerUserID *string
	if in.Personal {
		if !crypto.IsUUID(userID) {
			return nil, errBadRequest("a signed-in member is required to create a personal swarm")
		}
		if strings.TrimSpace(in.TeamID) != "" {
			return nil, errBadRequest("Personal swarms cannot belong to a team.")
		}
		uid := userID
		ownerUserID = &uid
		in.TeamID = ""
	} else if in.TeamID != "" {
		if err := s.checkTeam(ctx, orgID, in.TeamID); err != nil {
			return nil, err
		}
	}
	var createdBy *string
	if crypto.IsUUID(userID) {
		createdBy = &userID
	}

	var sw AgentSwarm
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var scanErr error
		sw, scanErr = scanAgentSwarm(tx.QueryRow(ctx, `
		INSERT INTO agent_swarms (
			org_id, slug, label, description,
			participant_profile_ids, instructions, machine_pool, created_by_user_id, team_id, owner_user_id
		)
		VALUES ($1::uuid, $2, $3, $4, $5::uuid[], $6, $7, $8::uuid, NULLIF($9,'')::uuid, $10::uuid)
		RETURNING `+agentSwarmSelectCols,
			orgID,
			slug,
			label,
			strings.TrimSpace(in.Description),
			participants,
			strings.TrimSpace(in.Instructions),
			strings.TrimSpace(in.MachinePool),
			createdBy, in.TeamID, ownerUserID,
		))
		if scanErr != nil {
			if isUniqueViolation(scanErr) {
				return errConflict("slug_taken", "a swarm with this slug already exists")
			}
			return scanErr
		}
		return s.bindParticipants(ctx, tx, &sw, in.NewParticipants)
	})
	if err != nil {
		return nil, err
	}
	slice := []AgentSwarm{sw}
	if err := s.hydrateAgentSwarms(ctx, orgID, slice); err != nil {
		return nil, err
	}
	notifyWorkspaceSync(ctx, s.pool, orgID, "swarms", sw.ID)
	return &slice[0], nil
}

// UpdateAgentSwarm patches an existing Agent Swarm.
func (s *Store) UpdateAgentSwarm(ctx context.Context, orgID, swarmID string, in UpdateAgentSwarmInput) (*AgentSwarm, error) {
	existing, err := s.GetAgentSwarm(ctx, orgID, swarmID)
	if err != nil {
		return nil, err
	}
	if in.TeamID != nil {
		trimmedTeam := strings.TrimSpace(*in.TeamID)
		if existing.Personal {
			if trimmedTeam != "" {
				return nil, errBadRequest("Personal swarms cannot belong to a team.")
			}
			in.TeamID = nil
		} else {
			if err := s.checkTeam(ctx, orgID, trimmedTeam); err != nil {
				return nil, err
			}
			in.TeamID = &trimmedTeam
		}
	}

	slug := existing.Slug
	label := existing.Label
	description := existing.Description
	participants := existing.ParticipantProfileIDs
	instructions := existing.Instructions

	machinePool := existing.MachinePool

	if in.Label != nil {
		trimmed := strings.TrimSpace(*in.Label)
		if trimmed == "" {
			return nil, errBadRequest("label cannot be empty")
		}
		if utf8.RuneCountInString(trimmed) > maxAgentSwarmLabelRunes {
			return nil, errBadRequest(fmt.Sprintf("label exceeds %d characters", maxAgentSwarmLabelRunes))
		}
		label = trimmed
	}
	if in.Slug != nil {
		normalized, err := normalizeSwarmSlug(*in.Slug, label)
		if err != nil {
			return nil, err
		}
		slug = normalized
	}
	if in.Description != nil {
		description = strings.TrimSpace(*in.Description)
	}
	if in.Instructions != nil {
		instructions = strings.TrimSpace(*in.Instructions)
	}
	if in.MachinePool != nil {
		machinePool = strings.TrimSpace(*in.MachinePool)
	}

	if in.ParticipantProfileIDs != nil {
		normalized, err := normalizeParticipantProfileIDs(*in.ParticipantProfileIDs)
		if err != nil {
			return nil, err
		}
		participants = normalized

	}

	if len(participants)+len(in.NewParticipants) < 2 {
		return nil, errBadRequest("Choose at least two participants, or assign the task directly to an agent.")
	}

	if in.TeamID != nil && existing.TeamID != "" && existing.TeamID != *in.TeamID {
		return nil, errBadRequest("A swarm stays in its owning team.")
	}
	var sw AgentSwarm
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var scanErr error
		sw, scanErr = scanAgentSwarm(tx.QueryRow(ctx, `
		UPDATE agent_swarms
		SET slug = $3,
		    label = $4,
		    description = $5,
		    participant_profile_ids = $6::uuid[],
		    instructions = $7,
		    machine_pool = $8,team_id=COALESCE($9::uuid,team_id),
		    updated_at = now()
		WHERE org_id = $1::uuid AND id = $2::uuid
		RETURNING `+agentSwarmSelectCols,
			orgID,
			swarmID,
			slug,
			label,
			description,
			participants,
			instructions,
			machinePool, in.TeamID,
		))
		if errors.Is(scanErr, pgx.ErrNoRows) {
			return errNotFound("swarm not found")
		}
		if scanErr != nil {
			if isUniqueViolation(scanErr) {
				return errConflict("slug_taken", "a swarm with this slug already exists")
			}
			return scanErr
		}
		for id, input := range in.ParticipantUpdates {
			if !slices.Contains(sw.ParticipantProfileIDs, id) {
				return errBadRequest("Edited agent is outside this roster.")
			}
			if err := runtime.NewStore(s.pool).UpdateSwarmProfile(ctx, tx, orgID, sw.ID, id, input); err != nil {
				var api *runtime.APIError
				if errors.As(err, &api) {
					return errBadRequest(api.Message)
				}
				return err
			}
		}
		return s.bindParticipants(ctx, tx, &sw, in.NewParticipants)
	})
	if err != nil {
		return nil, err
	}
	slice := []AgentSwarm{sw}
	if err := s.hydrateAgentSwarms(ctx, orgID, slice); err != nil {
		return nil, err
	}
	notifyWorkspaceSync(ctx, s.pool, orgID, "swarms", sw.ID)
	return &slice[0], nil
}

// DeleteAgentSwarm deletes an Agent Swarm template. Running and historical
// swarm instances are decoupled (swarm_instances.swarm_id ON DELETE SET NULL);
// any legacy pre-migration peers still pointing at a template-owned profile are
// cloned into their owning swarm_instance_id first so deletion never destroys
// running or historical swarm peers.
func (s *Store) DeleteAgentSwarm(ctx context.Context, orgID, swarmID string) error {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(swarmID) {
		return errBadRequest("invalid org or swarm id")
	}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		type legacyPeer struct {
			peerID      string
			instanceID  string
			profileID   string
			profileSlug string
			handle      string
			status      string
		}
		rows, err := tx.Query(ctx, `
			SELECT sp.id::text, sp.instance_id::text, sp.profile_id::text, p.slug, sp.handle, sp.status
			FROM swarm_peers sp
			JOIN profiles p ON p.id = sp.profile_id
			WHERE p.org_id = $1::uuid AND p.swarm_id = $2::uuid
			ORDER BY (sp.status = 'working') DESC, sp.id ASC
			FOR UPDATE OF sp, p`,
			orgID, swarmID,
		)
		if err != nil {
			return err
		}
		var legacy []legacyPeer
		for rows.Next() {
			var lp legacyPeer
			if sErr := rows.Scan(&lp.peerID, &lp.instanceID, &lp.profileID, &lp.profileSlug, &lp.handle, &lp.status); sErr != nil {
				rows.Close()
				return sErr
			}
			legacy = append(legacy, lp)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(legacy) > 0 {
			rtStore := runtime.NewStore(s.pool)
			reparented := make(map[string]bool)
			for _, lp := range legacy {
				if !reparented[lp.profileID] {
					// Re-parent the first peer's legacy profile in place (preferring working peers
					// first) so its exact profile UUID stays alive for any in-flight turn.
					baseSlug := normalizeSwarmHandle(lp.handle)
					if baseSlug == "" {
						baseSlug = normalizeSwarmHandle(lp.profileSlug)
					}
					if baseSlug == "" {
						baseSlug = "peer"
					}
					slug := baseSlug
					for n := 2; ; n++ {
						var taken bool
						if err := tx.QueryRow(ctx, `
							SELECT EXISTS(
								SELECT 1 FROM profiles
								WHERE swarm_instance_id = $1::uuid AND slug = $2 AND id <> $3::uuid
							)`, lp.instanceID, slug, lp.profileID).Scan(&taken); err != nil {
							return err
						}
						if !taken {
							break
						}
						tail := fmt.Sprintf("-%d", n)
						prefix := baseSlug
						if len(prefix)+len(tail) > 64 {
							prefix = strings.TrimRight(prefix[:64-len(tail)], "-_")
						}
						slug = prefix + tail
					}
					if _, uErr := tx.Exec(ctx, `
						UPDATE profiles
						SET swarm_id = NULL, swarm_instance_id = $2::uuid, slug = $3, updated_at = now()
						WHERE id = $1::uuid AND org_id = $4::uuid AND swarm_id = $5::uuid`,
						lp.profileID, lp.instanceID, slug, orgID, swarmID,
					); uErr != nil {
						return uErr
					}
					reparented[lp.profileID] = true
					continue
				}
				if lp.status == SwarmStatusWorking {
					return errConflict("active_turn", "wait for active swarm turns using this template to settle before deleting it")
				}
				cloned, cErr := rtStore.CloneProfileForSwarmInstance(ctx, tx, orgID, lp.instanceID, lp.profileID, lp.handle)
				if cErr != nil {
					return cErr
				}
				if _, uErr := tx.Exec(ctx, `UPDATE swarm_peers SET profile_id = $2::uuid, updated_at = now() WHERE id = $1::uuid`, lp.peerID, cloned.ID); uErr != nil {
					return uErr
				}
			}
		}

		// Guard against any other running turn still referencing a remaining template-owned profile.
		var hasActiveTurn bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1
				FROM turn_commands tc
				JOIN profiles p ON p.id = tc.profile_id
				WHERE p.org_id = $1::uuid AND p.swarm_id = $2::uuid AND tc.status = 'running'
			)`, orgID, swarmID).Scan(&hasActiveTurn); err != nil {
			return err
		}
		if hasActiveTurn {
			return errConflict("active_turn", "wait for active swarm turns using this template to settle before deleting it")
		}

		tag, err := tx.Exec(ctx, `DELETE FROM agent_swarms WHERE org_id = $1::uuid AND id = $2::uuid`, orgID, swarmID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotFound("swarm not found")
		}
		return nil
	})
	if err != nil {
		return err
	}
	notifyWorkspaceSync(ctx, s.pool, orgID, "swarms", swarmID)
	return nil
}

// NextSwarmInstanceSlug atomically increments next_instance_seq for a swarm and
// returns the monotonically numbered instance slug (e.g. "delivery-swarm-1").
func (s *Store) NextSwarmInstanceSlug(ctx context.Context, orgID, swarmID string) (string, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(swarmID) {
		return "", errBadRequest("invalid org or swarm id")
	}
	var slug string
	var seq int64
	err := s.pool.QueryRow(ctx, `
		UPDATE agent_swarms
		SET next_instance_seq = next_instance_seq + 1,
		    updated_at = now()
		WHERE org_id = $1::uuid AND id = $2::uuid
		RETURNING slug, next_instance_seq
	`, orgID, swarmID).Scan(&slug, &seq)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNotFound("swarm not found")
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%d", slug, seq), nil
}
