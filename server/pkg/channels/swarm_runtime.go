package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
)

const (
	SwarmStatusIdle    = "idle"
	SwarmStatusWorking = "working"
	SwarmStatusPaused  = "paused"
	SwarmStatusDone    = "done"
	SwarmStatusFailed  = "failed"

	DefaultActiveIdlePeerWindow = 12
	MaxSwarmPeerListLimit       = 200
)

var reSwarmHandleInvalid = regexp.MustCompile(`[^a-z0-9_-]+`)

// SwarmInstance is the unified live state for direct team, personal, and
// task-assigned swarms.
type SwarmInstance struct {
	ID           string          `json:"id"`
	OrgID        string          `json:"org_id,omitempty"`
	SwarmID      string          `json:"swarm_id,omitempty"`
	TeamID       string          `json:"team_id,omitempty"`
	OwnerUserID  string          `json:"owner_user_id,omitempty"`
	Personal     bool            `json:"personal,omitempty"`
	Slug         string          `json:"slug"`
	Label        string          `json:"label,omitempty"`
	Instructions string          `json:"instructions,omitempty"`
	MachinePool  string          `json:"machine_pool,omitempty"`
	TaskID       string          `json:"task_id,omitempty"`
	Assigned     bool            `json:"assigned"`
	Paused       bool            `json:"paused"`
	TotalTurns   int             `json:"total_turns"`
	TotalPeers   int             `json:"total_peers"`
	DormantCount int             `json:"dormant_count"`
	DMCount      int             `json:"dm_count,omitempty"`
	Workspace    json.RawMessage `json:"workspace,omitempty"`
	Peers        []SwarmPeer     `json:"peers"`
	Posts        []SwarmPost     `json:"posts"`
	CreatedAt    time.Time       `json:"created_at,omitempty"`
	EndedAt      *time.Time      `json:"ended_at,omitempty"`
}

// SwarmPeer is one participant inside a SwarmInstance.
type SwarmPeer struct {
	ID             string             `json:"id"`
	InstanceID     string             `json:"instance_id,omitempty"`
	Handle         string             `json:"handle"`
	ProfileID      string             `json:"profile_id,omitempty"`
	ProfileSlug    string             `json:"profile_slug,omitempty"`
	ProfileLabel   string             `json:"profile_label,omitempty"`
	RoleSummary    string             `json:"role_summary,omitempty"`
	SystemPrompt   string             `json:"system_prompt,omitempty"`
	MachinePool    string             `json:"machine_pool,omitempty"`
	HarnessID      string             `json:"harness_id,omitempty"`
	MCPPolicy      *runtime.MCPPolicy `json:"mcp_policy,omitempty"`
	Working        bool               `json:"working"`
	Status         string             `json:"status"`
	ChatID         *string            `json:"chat_id,omitempty"`
	Brief          string             `json:"brief,omitempty"`
	ModelOverride  string             `json:"model_override,omitempty"`
	ModelRoute     string             `json:"model_route,omitempty"`
	RuntimeKind    string             `json:"runtime_kind,omitempty"`
	Harness        string             `json:"harness,omitempty"`
	MachineID      string             `json:"machine_id,omitempty"`
	TurnCount      int                `json:"turn_count"`
	TurnStartedAt  *time.Time         `json:"turn_started_at,omitempty"`
	LastActivityAt *time.Time         `json:"last_activity_at,omitempty"`
	StatusReason   string             `json:"status_reason,omitempty"`
	CurrentFocus   string             `json:"current_focus,omitempty"`
	Dormant        bool               `json:"dormant,omitempty"`
	CreatedAt      time.Time          `json:"created_at,omitempty"`
	UpdatedAt      time.Time          `json:"updated_at,omitempty"`
}

// SwarmPost is one message in a SwarmInstance's shared conversation or peer DM.
type SwarmPost struct {
	ID               int64     `json:"id"`
	Author           string    `json:"author"`
	AuthorUserID     *string   `json:"author_user_id,omitempty"`
	AuthorProfileID  *string   `json:"author_profile_id,omitempty"`
	SenderHandle     string    `json:"sender_handle,omitempty"`
	RecipientHandle  string    `json:"recipient_handle,omitempty"`
	AddressedHandles []string  `json:"addressed_handles,omitempty"`
	HumanReply       bool      `json:"human_reply,omitempty"`
	Body             string    `json:"body"`
	CreatedAt        time.Time `json:"created_at"`
}

// SwarmPeerQuery configures bounded obsolescence listing for swarm peers.
type SwarmPeerQuery struct {
	Limit          int
	IncludeDormant bool
}

// AddSwarmPeerInput describes a new participant added to a SwarmInstance,
// either by referencing an existing profile (cloned into swarm_instance_id
// with optional inline overrides) or by specifying a pure inline custom peer.
type AddSwarmPeerInput struct {
	ProfileID           string             `json:"profile_id,omitempty"`
	ProfileSlug         string             `json:"profile_slug,omitempty"`
	Handle              string             `json:"handle,omitempty"`
	Label               string             `json:"label,omitempty"`
	RoleSummary         string             `json:"role_summary,omitempty"`
	Description         string             `json:"description,omitempty"`
	SystemPrompt        string             `json:"system_prompt,omitempty"`
	ModelRoute          string             `json:"model_route,omitempty"`
	ModelOverride       string             `json:"model_override,omitempty"`
	RuntimeKind         string             `json:"runtime_kind,omitempty"`
	ExternalHarness     string             `json:"external_harness,omitempty"`
	MachinePool         string             `json:"machine_pool,omitempty"`
	MCPPolicy           *runtime.MCPPolicy `json:"mcp_policy,omitempty"`
	HarnessID           string             `json:"harness_id,omitempty"`
	Brief               string             `json:"brief,omitempty"`
	CallerUserID        string             `json:"-"`
	CallerIsAdmin       bool               `json:"-"`
	Start               bool               `json:"-"`
	InitialConsumedZero bool               `json:"-"`
	SourceTemplateID    string             `json:"-"`
	ExplicitFields      map[string]bool    `json:"-"`
}

func (in *AddSwarmPeerInput) UnmarshalJSON(data []byte) error {
	type alias AddSwarmPeerInput
	var aux alias
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	*in = AddSwarmPeerInput(aux)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err == nil && len(raw) > 0 {
		in.ExplicitFields = make(map[string]bool, len(raw))
		for k, v := range raw {
			if strings.TrimSpace(string(v)) != "null" {
				in.ExplicitFields[k] = true
			}
		}
	}
	return nil
}

func (in AddSwarmPeerInput) hasExplicitField(key string) bool {
	return in.ExplicitFields != nil && in.ExplicitFields[key]
}

func (in AddSwarmPeerInput) hasProfileRef() bool {
	return strings.TrimSpace(in.ProfileID) != "" || strings.TrimSpace(in.ProfileSlug) != ""
}

func (in AddSwarmPeerInput) hasInlineConfig() bool {
	return strings.TrimSpace(in.Label) != "" ||
		strings.TrimSpace(in.RoleSummary) != "" ||
		strings.TrimSpace(in.Description) != "" ||
		strings.TrimSpace(in.SystemPrompt) != "" ||
		strings.TrimSpace(in.ModelRoute) != "" ||
		strings.TrimSpace(in.RuntimeKind) != "" ||
		strings.TrimSpace(in.ExternalHarness) != "" ||
		strings.TrimSpace(in.MachinePool) != "" ||
		strings.TrimSpace(in.HarnessID) != "" ||
		in.MCPPolicy != nil ||
		in.hasExplicitField("role_summary") ||
		in.hasExplicitField("description") ||
		in.hasExplicitField("system_prompt") ||
		in.hasExplicitField("model_route") ||
		in.hasExplicitField("runtime_kind") ||
		in.hasExplicitField("external_harness") ||
		in.hasExplicitField("machine_pool")
}

// CreateAdHocSwarmInput creates a self-contained SwarmInstance with no template.
type CreateAdHocSwarmInput struct {
	Personal        *bool               `json:"personal,omitempty"`
	TeamID          string              `json:"team_id,omitempty"`
	TemplateSwarmID string              `json:"template_swarm_id,omitempty"`
	Label           string              `json:"label"`
	Slug            string              `json:"slug,omitempty"`
	Instructions    string              `json:"instructions,omitempty"`
	MachinePool     string              `json:"machine_pool,omitempty"`
	TaskID          string              `json:"task_id,omitempty"`
	Message         string              `json:"message,omitempty"`
	Body            string              `json:"body,omitempty"`
	Participants    []AddSwarmPeerInput `json:"participants"`
}

// DirectSwarmStartOptions holds optional instance-level overrides when launching from a template.
type DirectSwarmStartOptions struct {
	Label        *string `json:"label,omitempty"`
	Instructions *string `json:"instructions,omitempty"`
	MachinePool  *string `json:"machine_pool,omitempty"`
}

// UpdateSwarmInstanceInput patches live instance-level settings.
type UpdateSwarmInstanceInput struct {
	Label        *string `json:"label,omitempty"`
	Instructions *string `json:"instructions,omitempty"`
	MachinePool  *string `json:"machine_pool,omitempty"`
}

// UpdateSwarmPeerInput patches live peer status, handle, brief, and/or profile config.
type UpdateSwarmPeerInput struct {
	Status          *string            `json:"status,omitempty"`
	Handle          *string            `json:"handle,omitempty"`
	Brief           *string            `json:"brief,omitempty"`
	Label           *string            `json:"label,omitempty"`
	RoleSummary     *string            `json:"role_summary,omitempty"`
	Description     *string            `json:"description,omitempty"`
	SystemPrompt    *string            `json:"system_prompt,omitempty"`
	ModelRoute      *string            `json:"model_route,omitempty"`
	RuntimeKind     *string            `json:"runtime_kind,omitempty"`
	ExternalHarness *string            `json:"external_harness,omitempty"`
	MachinePool     *string            `json:"machine_pool,omitempty"`
	MCPPolicy       *runtime.MCPPolicy `json:"mcp_policy,omitempty"`
	HarnessID       *string            `json:"harness_id,omitempty"`
}

func (in UpdateSwarmPeerInput) hasProfileEdits() bool {
	return in.Label != nil ||
		in.RoleSummary != nil ||
		in.Description != nil ||
		in.SystemPrompt != nil ||
		in.ModelRoute != nil ||
		in.RuntimeKind != nil ||
		in.ExternalHarness != nil ||
		in.MachinePool != nil ||
		in.MCPPolicy != nil ||
		in.HarnessID != nil
}

// SaveSwarmInstanceAsTemplateInput snapshots a live SwarmInstance into a reusable template.
type SaveSwarmInstanceAsTemplateInput struct {
	Label       string `json:"label,omitempty"`
	Slug        string `json:"slug,omitempty"`
	Description string `json:"description,omitempty"`
	TeamID      string `json:"team_id,omitempty"`
}

// SwarmPostInput describes an agent post or private peer DM within a SwarmInstance.
type SwarmPostInput struct {
	Body       string
	Recipients []string
	Broadcast  bool
	ToHandle   string
}

// SwarmInstanceMeta holds authorization and ownership metadata for a SwarmInstance.
type SwarmInstanceMeta struct {
	ID           string
	OrgID        string
	SwarmID      string
	TeamID       string
	OwnerUserID  string
	TaskID       string
	Assigned     bool
	Slug         string
	Label        string
	Instructions string
	MachinePool  string
	Paused       bool
	EndedAt      *time.Time
}

// ActiveSwarmPeerContext identifies an authenticated live peer thread.
type ActiveSwarmPeerContext struct {
	InstanceID string
	PeerID     string
	Handle     string
	ProfileID  string
	ChatID     string
	TaskID     string
	Assigned   bool
	SwarmID    string
}

// SwarmRosterView is returned by the swarm_roster MCP tool.
type SwarmRosterView struct {
	InstanceID   string      `json:"instance_id"`
	Slug         string      `json:"slug"`
	TaskID       string      `json:"task_id,omitempty"`
	Paused       bool        `json:"paused"`
	Peers        []SwarmPeer `json:"peers"`
	TotalPeers   int         `json:"total_peers"`
	DormantCount int         `json:"dormant_count"`
}

func normalizeSwarmHandle(raw string) string {
	s := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(raw, "@")))
	s = reSwarmHandleInvalid.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-_")
	if len(s) > 48 {
		s = s[:48]
	}
	return s
}

// swarmPeerBaseHandles derives clean, instance-local base handles for a swarm's
// participants by stripping any shared hyphen-delimited template/swarm prefix
// while keeping at least the trailing role segment (e.g.
// ["eval-guild-lead", "eval-guild-operator", "eval-guild-verifier"] ->
// ["lead", "operator", "verifier"]).
func swarmPeerBaseHandles(slugs []string, swarmSlug string) []string {
	if len(slugs) == 0 {
		return nil
	}
	norm := make([]string, len(slugs))
	parts := make([][]string, len(slugs))
	for i, raw := range slugs {
		n := normalizeSwarmHandle(raw)
		if n == "" {
			n = "peer"
		}
		norm[i] = n
		parts[i] = strings.Split(n, "-")
	}
	compare := make([][]string, 0, len(parts)+1)
	seen := make(map[string]struct{}, len(parts))
	for i, n := range norm {
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		compare = append(compare, parts[i])
	}
	if len(compare) == 1 {
		if sw := normalizeSwarmHandle(swarmSlug); sw != "" {
			compare = append(compare, strings.Split(sw, "-"))
		}
	}
	prefix := 0
	if len(compare) > 1 {
		for {
			if len(compare[0]) <= prefix+1 {
				break
			}
			tok := compare[0][prefix]
			allMatch := true
			for _, p := range compare[1:] {
				if len(p) <= prefix+1 || p[prefix] != tok {
					allMatch = false
					break
				}
			}
			if !allMatch {
				break
			}
			prefix++
		}
	}
	out := make([]string, len(norm))
	for i, p := range parts {
		if prefix > 0 && len(p) > prefix {
			out[i] = strings.Join(p[prefix:], "-")
		} else {
			out[i] = norm[i]
		}
	}
	return out
}

func isValidSwarmStatus(status string) bool {
	switch status {
	case SwarmStatusIdle, SwarmStatusWorking, SwarmStatusPaused, SwarmStatusDone, SwarmStatusFailed:
		return true
	default:
		return false
	}
}

func isAttentionPeerStatus(status string) bool {
	return status == SwarmStatusWorking || status == SwarmStatusPaused || status == SwarmStatusFailed
}

func peerStatusRank(status string) int {
	switch status {
	case SwarmStatusWorking:
		return 0
	case SwarmStatusFailed:
		return 1
	case SwarmStatusPaused:
		return 2
	case SwarmStatusIdle:
		return 3
	case SwarmStatusDone:
		return 4
	default:
		return 5
	}
}

func peerRecencyTime(p SwarmPeer) time.Time {
	if p.LastActivityAt != nil && !p.LastActivityAt.IsZero() {
		return *p.LastActivityAt
	}
	return p.CreatedAt
}

// SelectVisibleSwarmPeers applies bounded obsolescence listing to a swarm roster:
// all active/attention peers (working, paused, failed) are always surfaced,
// plus the `limit` most recently active idle/done peers (default 12). Older
// dormant peers are counted in dormantCount and included only when includeDormant
// is true.
func SelectVisibleSwarmPeers(all []SwarmPeer, limit int, includeDormant bool) (visible []SwarmPeer, totalPeers int, dormantCount int) {
	totalPeers = len(all)
	if totalPeers == 0 {
		return []SwarmPeer{}, 0, 0
	}
	if limit <= 0 {
		limit = DefaultActiveIdlePeerWindow
	}
	if limit > MaxSwarmPeerListLimit {
		limit = MaxSwarmPeerListLimit
	}

	attention := make([]SwarmPeer, 0, len(all))
	rest := make([]SwarmPeer, 0, len(all))
	for _, p := range all {
		p.Dormant = false
		if isAttentionPeerStatus(p.Status) {
			attention = append(attention, p)
		} else {
			rest = append(rest, p)
		}
	}

	sort.SliceStable(attention, func(i, j int) bool {
		ri, rj := peerStatusRank(attention[i].Status), peerStatusRank(attention[j].Status)
		if ri != rj {
			return ri < rj
		}
		ti, tj := peerRecencyTime(attention[i]), peerRecencyTime(attention[j])
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return attention[i].Handle < attention[j].Handle
	})

	sort.SliceStable(rest, func(i, j int) bool {
		ti, tj := peerRecencyTime(rest[i]), peerRecencyTime(rest[j])
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		if !rest[i].CreatedAt.Equal(rest[j].CreatedAt) {
			return rest[i].CreatedAt.After(rest[j].CreatedAt)
		}
		return rest[i].Handle < rest[j].Handle
	})

	if len(rest) > limit {
		dormantCount = len(rest) - limit
		for i := limit; i < len(rest); i++ {
			rest[i].Dormant = true
		}
	}

	if includeDormant {
		visible = make([]SwarmPeer, 0, len(all))
		visible = append(visible, attention...)
		visible = append(visible, rest...)
		return visible, totalPeers, dormantCount
	}

	kept := rest
	if len(kept) > limit {
		kept = rest[:limit]
	}
	visible = make([]SwarmPeer, 0, len(attention)+len(kept))
	visible = append(visible, attention...)
	visible = append(visible, kept...)
	return visible, totalPeers, dormantCount
}

func (s *Store) checkTeam(ctx context.Context, org, id string) error {
	var valid bool
	if !crypto.IsUUID(id) {
		return errBadRequest("Select a team.")
	}
	if err := s.pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM teams WHERE id=$1 AND org_id=$2)", id, org).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return errBadRequest("Unknown team.")
	}
	return nil
}

func (s *Store) inTeam(ctx context.Context, org, user, id string) bool {
	if !crypto.IsUUID(id) || !crypto.IsUUID(user) {
		return false
	}
	var ok bool
	return s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM teams t JOIN team_members m ON m.team_id=t.id JOIN users u ON u.id=m.user_id AND u.org_id=t.org_id WHERE t.org_id=$1 AND u.active AND m.user_id=$2 AND t.id=$3)`, org, user, id).Scan(&ok) == nil && ok
}

// IsProfileSingletonChat reports whether chatID is the shared singleton chat
// bound to profileID in orgID.
func (s *Store) IsProfileSingletonChat(ctx context.Context, orgID, profileID, chatID string) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(profileID) || !crypto.IsUUID(chatID) {
		return false
	}
	var match bool
	_ = s.pool.QueryRow(ctx,
		`SELECT EXISTS (
			SELECT 1 FROM profiles
			WHERE org_id = $1::uuid AND id = $2::uuid AND singleton_chat_id = $3::uuid
		)`,
		orgID, profileID, chatID,
	).Scan(&match)
	return match
}

// CheckSwarmInstanceAccess verifies that the caller can read (or write when
// requireWrite is true) instanceID. Task-assigned instances inherit Task ACLs;
// personal instances are private to owner_user_id; direct team instances
// inherit Team membership (a non-assigned task_id link grants no access).
func (s *Store) CheckSwarmInstanceAccess(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, requireWrite bool) (*SwarmInstanceMeta, error) {
	if !crypto.IsUUID(instanceID) {
		return nil, errBadRequest("Invalid swarm instance.")
	}
	var m SwarmInstanceMeta
	err := s.pool.QueryRow(ctx, `
		SELECT i.id::text, i.org_id::text, COALESCE(i.swarm_id::text, ''),
		       COALESCE(i.team_id::text, ''), COALESCE(i.owner_user_id::text, ''),
		       COALESCE(i.task_id::text, ''),
		       i.assigned, i.slug, COALESCE(i.label, ''), i.instructions, i.machine_pool, i.paused, i.ended_at
		FROM swarm_instances i
		WHERE i.id = $1 AND i.org_id = $2`,
		instanceID, orgID,
	).Scan(&m.ID, &m.OrgID, &m.SwarmID, &m.TeamID, &m.OwnerUserID, &m.TaskID, &m.Assigned, &m.Slug, &m.Label, &m.Instructions, &m.MachinePool, &m.Paused, &m.EndedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("Swarm unavailable.")
	}
	if err != nil {
		return nil, err
	}
	if m.Assigned {
		if m.TaskID == "" {
			return nil, errNotFound("Swarm unavailable.")
		}
		task, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, m.TaskID)
		if err != nil {
			return nil, err
		}
		if requireWrite {
			if err := s.CheckTaskWritePermission(ctx, orgID, userID, isAdmin, task); err != nil {
				return nil, err
			}
		}
		return &m, nil
	}
	if m.OwnerUserID != "" {
		if m.OwnerUserID != userID {
			return nil, errNotFound("Swarm unavailable.")
		}
		return &m, nil
	}
	if !s.inTeam(ctx, orgID, userID, m.TeamID) {
		return nil, errForbidden("Team membership required.")
	}
	return &m, nil
}

const swarmPeerSelectCols = `
	p.id::text,
	p.instance_id::text,
	p.handle,
	p.profile_id::text,
	COALESCE(pr.slug, ''),
	COALESCE(NULLIF(pr.label, ''), pr.slug, ''),
	COALESCE(pr.description, ''),
	COALESCE(pr.system_prompt, ''),
	COALESCE(pr.machine_pool, ''),
	COALESCE(pr.harness_id::text, ''),
	pr.mcp_policy,
	(p.status = 'working' OR p.running),
	p.status,
	p.chat_id::text,
	COALESCE(p.brief, ''),
	COALESCE(p.model_override, ''),
	COALESCE(pr.model_route, ''),
	COALESCE(pr.runtime_kind, 'guild'),
	COALESCE(NULLIF(p.harness, ''), pr.external_harness, ''),
	COALESCE(NULLIF(p.machine_id, ''), (SELECT ces.machine_id FROM chat_external_sessions ces WHERE ces.chat_id = p.chat_id), ''),
	p.turn_count,
	p.turn_started_at,
	p.last_activity_at,
	COALESCE(p.status_reason, ''),
	COALESCE(p.current_focus, ''),
	p.created_at,
	p.updated_at
`

func scanSwarmPeer(row pgx.Row) (SwarmPeer, error) {
	var p SwarmPeer
	var mcpRaw []byte
	err := row.Scan(
		&p.ID, &p.InstanceID, &p.Handle, &p.ProfileID, &p.ProfileSlug, &p.ProfileLabel,
		&p.RoleSummary, &p.SystemPrompt, &p.MachinePool, &p.HarnessID, &mcpRaw,
		&p.Working, &p.Status, &p.ChatID, &p.Brief, &p.ModelOverride, &p.ModelRoute,
		&p.RuntimeKind, &p.Harness, &p.MachineID, &p.TurnCount, &p.TurnStartedAt,
		&p.LastActivityAt, &p.StatusReason, &p.CurrentFocus, &p.CreatedAt, &p.UpdatedAt,
	)
	if err == nil && len(mcpRaw) > 0 && string(mcpRaw) != "null" {
		var mp runtime.MCPPolicy
		if json.Unmarshal(mcpRaw, &mp) == nil {
			p.MCPPolicy = &mp
		}
	}
	return p, err
}

func (s *Store) listAllSwarmPeersTx(ctx context.Context, q db.Querier, instanceID string) ([]SwarmPeer, error) {
	rows, err := q.Query(ctx, `
		SELECT `+swarmPeerSelectCols+`
		FROM swarm_peers p
		LEFT JOIN profiles pr ON pr.id = p.profile_id
		WHERE p.instance_id = $1
		ORDER BY p.created_at ASC, p.handle ASC`,
		instanceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	peers := make([]SwarmPeer, 0)
	for rows.Next() {
		p, err := scanSwarmPeer(rows)
		if err != nil {
			return nil, err
		}
		peers = append(peers, p)
	}
	return peers, rows.Err()
}

func (s *Store) loadSwarmInstanceByID(ctx context.Context, orgID, instanceID string, query SwarmPeerQuery, viewerUserID string, viewerIsAdmin bool) (*SwarmInstance, error) {
	var inst SwarmInstance
	err := s.pool.QueryRow(ctx, `
		SELECT i.id::text, i.org_id::text, COALESCE(i.swarm_id::text, ''),
		       COALESCE(i.team_id::text, ''), COALESCE(i.owner_user_id::text, ''),
		       i.slug, COALESCE(i.label, ''), i.instructions, i.machine_pool,
		       COALESCE(i.task_id::text, ''),
		       i.assigned, i.paused, i.created_at, i.ended_at,
		       (SELECT workspace FROM swarm_workspace WHERE id = i.id),
		       (SELECT COUNT(*)::int FROM swarm_posts WHERE instance_id = i.id AND topic = '' AND recipient_handle <> '')
		FROM swarm_instances i
		WHERE i.id = $1 AND i.org_id = $2`,
		instanceID, orgID,
	).Scan(
		&inst.ID, &inst.OrgID, &inst.SwarmID, &inst.TeamID, &inst.OwnerUserID,
		&inst.Slug, &inst.Label, &inst.Instructions, &inst.MachinePool,
		&inst.TaskID,
		&inst.Assigned, &inst.Paused, &inst.CreatedAt, &inst.EndedAt,
		&inst.Workspace, &inst.DMCount,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("Swarm unavailable.")
	}
	if err != nil {
		return nil, err
	}
	inst.Personal = inst.OwnerUserID != ""

	allPeers, err := s.listAllSwarmPeersTx(ctx, s.pool, instanceID)
	if err != nil {
		return nil, err
	}
	for _, p := range allPeers {
		inst.TotalTurns += p.TurnCount
	}
	inst.Peers, inst.TotalPeers, inst.DormantCount = SelectVisibleSwarmPeers(allPeers, query.Limit, query.IncludeDormant)

	postRows, err := s.pool.Query(ctx, `
		SELECT id, author, author_user_id::text, author_profile_id::text,
		       sender_handle, addressed_handles, human_reply, body, created_at
		FROM swarm_posts
		WHERE instance_id = $1 AND topic = '' AND recipient_handle = ''
		ORDER BY id ASC`,
		instanceID,
	)
	if err != nil {
		return nil, err
	}
	defer postRows.Close()
	inst.Posts = make([]SwarmPost, 0)
	for postRows.Next() {
		var p SwarmPost
		if err := postRows.Scan(
			&p.ID, &p.Author, &p.AuthorUserID, &p.AuthorProfileID,
			&p.SenderHandle, &p.AddressedHandles, &p.HumanReply, &p.Body, &p.CreatedAt,
		); err != nil {
			return nil, err
		}
		inst.Posts = append(inst.Posts, p)
	}
	if err := postRows.Err(); err != nil {
		return nil, err
	}

	for i := range inst.Posts {
		post := &inst.Posts[i]
		if i > 0 && post.AddressedHandles == nil {
			post.AddressedHandles = addressedPeerHandles(post.Body, strings.TrimPrefix(post.Author, "@"), allPeers)
		}
	}

	// Non-assigned task link must be hidden if viewer cannot access that task.
	if !inst.Assigned && inst.TaskID != "" && viewerUserID != "" {
		if _, err := s.GetTaskByID(ctx, orgID, viewerUserID, viewerIsAdmin, inst.TaskID); err != nil {
			inst.TaskID = ""
		}
	}
	return &inst, nil
}

// GetSwarmInstance returns the unified SwarmInstance snapshot after verifying
// read access.
func (s *Store) GetSwarmInstance(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, query SwarmPeerQuery) (*SwarmInstance, error) {
	if _, err := s.CheckSwarmInstanceAccess(ctx, orgID, userID, isAdmin, instanceID, false); err != nil {
		return nil, err
	}
	return s.loadSwarmInstanceByID(ctx, orgID, instanceID, query, userID, isAdmin)
}

// GetSwarmInstanceInternal returns the unified SwarmInstance snapshot without
// user ACL checks (for internal dispatch and already-authenticated MCP calls).
func (s *Store) GetSwarmInstanceInternal(ctx context.Context, orgID, instanceID string, query SwarmPeerQuery) (*SwarmInstance, error) {
	return s.loadSwarmInstanceByID(ctx, orgID, instanceID, query, "", false)
}

// GetTaskSwarmInstance resolves taskID's optional swarm_instance_id pointer and
// returns its unified SwarmInstance snapshot (or nil if no swarm is assigned).
func (s *Store) GetTaskSwarmInstance(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, query SwarmPeerQuery) (*SwarmInstance, error) {
	task, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID)
	if err != nil {
		return nil, err
	}
	if task.SwarmInstanceID == nil || !crypto.IsUUID(*task.SwarmInstanceID) {
		return nil, nil
	}
	inst, err := s.loadSwarmInstanceByID(ctx, orgID, *task.SwarmInstanceID, query, userID, isAdmin)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == 404 {
			return nil, nil
		}
		return nil, err
	}
	return inst, nil
}

// GetSwarmInstanceUsage returns aggregated model/token/cost/tool usage across
// all internal peer threads of instanceID.
func (s *Store) GetSwarmInstanceUsage(ctx context.Context, orgID, instanceID string) (json.RawMessage, error) {
	var usage json.RawMessage
	err := s.pool.QueryRow(ctx, `WITH peers AS (
 SELECT DISTINCT p.chat_id FROM swarm_peers p
 JOIN swarm_instances i ON i.id = p.instance_id
 JOIN chats c ON c.id = p.chat_id AND c.org_id = i.org_id
 WHERE i.org_id = $1 AND i.id = $2 AND c.internal
 ), u AS (
 SELECT count(*) calls, bool_and(token_known) known, sum(input_tokens) inputs, sum(output_tokens) outputs, sum(cached_tokens) cached, sum(cost_usd) cost
 FROM usage_events WHERE org_id = $1 AND chat_id IN (SELECT chat_id FROM peers)
 ) SELECT json_build_object('model_calls', calls, 'input_tokens', CASE WHEN known THEN inputs END,
 'output_tokens', CASE WHEN known THEN outputs END, 'cached_tokens', cached, 'cost_usd', nullif(cost, 0),
 'tool_calls', (SELECT count(*) FROM thread_events WHERE chat_id IN (SELECT chat_id FROM peers) AND type = 'tool_result')) FROM u`, orgID, instanceID).Scan(&usage)
	return usage, err
}

// VisibleSwarms returns agent swarm templates visible to user along with their
// active direct instances (with bounded peer listings).
func (s *Store) VisibleSwarms(ctx context.Context, org, user string) ([]AgentSwarm, error) {
	if !crypto.IsUUID(user) {
		return []AgentSwarm{}, nil
	}
	all, err := s.listSwarmsForUser(ctx, org, user)
	if err != nil {
		return nil, err
	}
	var admin bool
	var teams []string
	if err = s.pool.QueryRow(ctx, `SELECT role='admin', ARRAY(SELECT team_id::text FROM team_members WHERE user_id=$2) FROM users WHERE org_id=$1 AND id=$2 AND active`, org, user).Scan(&admin, &teams); err != nil {
		return nil, err
	}
	result := []AgentSwarm{}
	idx := map[string]int{}
	for _, sw := range all {
		if sw.Personal {
			if sw.OwnerUserID != user {
				continue
			}
			sw.CanStart = true
		} else {
			for _, id := range teams {
				if id == sw.TeamID {
					sw.CanStart = true
					break
				}
			}
			if !admin && !sw.CanStart {
				continue
			}
		}
		idx[sw.ID] = len(result)
		result = append(result, sw)
	}

	rows, err := s.pool.Query(ctx, `
		SELECT i.swarm_id::text, i.id::text
		FROM swarm_instances i
		WHERE NOT i.assigned AND i.swarm_id IS NOT NULL
		  AND i.org_id = $1 AND i.ended_at IS NULL
		  AND (
			i.owner_user_id = $2
			OR (i.owner_user_id IS NULL AND EXISTS (
			  SELECT 1 FROM teams t
			  JOIN team_members tm ON tm.team_id = t.id
			  WHERE t.id = i.team_id AND t.org_id = $1 AND tm.user_id = $2
			))
		  )
		ORDER BY i.created_at DESC`,
		org, user,
	)
	if err != nil {
		return nil, err
	}
	type pair struct {
		swarmID    string
		instanceID string
	}
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.swarmID, &p.instanceID); err != nil {
			rows.Close()
			return nil, err
		}
		pairs = append(pairs, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, p := range pairs {
		j, ok := idx[p.swarmID]
		if !ok || !result[j].CanStart {
			continue
		}
		inst, err := s.loadSwarmInstanceByID(ctx, org, p.instanceID, SwarmPeerQuery{}, user, admin)
		if err != nil {
			continue
		}
		result[j].Instances = append(result[j].Instances, *inst)
	}
	return result, nil
}

// ListVisibleSwarmInstances returns all active direct SwarmInstances visible to
// user in org (both template-backed and ad-hoc/detached instances where swarm_id IS NULL).
func (s *Store) ListVisibleSwarmInstances(ctx context.Context, org, user string) ([]SwarmInstance, error) {
	if !crypto.IsUUID(org) || !crypto.IsUUID(user) {
		return []SwarmInstance{}, nil
	}
	var admin bool
	if err := s.pool.QueryRow(ctx, `SELECT role = 'admin' FROM users WHERE org_id = $1 AND id = $2 AND active`, org, user).Scan(&admin); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []SwarmInstance{}, nil
		}
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `
		SELECT i.id::text
		FROM swarm_instances i
		WHERE NOT i.assigned
		  AND i.org_id = $1 AND i.ended_at IS NULL
		  AND (
			i.owner_user_id = $2
			OR (i.owner_user_id IS NULL AND EXISTS (
			  SELECT 1 FROM teams t
			  JOIN team_members tm ON tm.team_id = t.id
			  WHERE t.id = i.team_id AND t.org_id = $1 AND tm.user_id = $2
			))
		  )
		ORDER BY i.created_at DESC`,
		org, user,
	)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make([]SwarmInstance, 0, len(ids))
	for _, id := range ids {
		inst, err := s.loadSwarmInstanceByID(ctx, org, id, SwarmPeerQuery{}, user, admin)
		if err != nil {
			continue
		}
		out = append(out, *inst)
	}
	return out, nil
}

// StartDirectSwarm allocates a new direct team or personal SwarmInstance,
// snapshots template label/instructions/machine_pool, clones participant
// profiles into swarm_instance_id, posts the opening brief, and marks peers pending.
func (s *Store) StartDirectSwarm(ctx context.Context, orgID, userID string, isAdmin bool, swarmID, body, taskID string) (string, error) {
	return s.StartDirectSwarmWithOptions(ctx, orgID, userID, isAdmin, swarmID, body, taskID, DirectSwarmStartOptions{})
}

// StartDirectSwarmWithOptions allocates a new direct SwarmInstance from a
// template with optional instance-level label/instructions/machine_pool overrides.
func (s *Store) StartDirectSwarmWithOptions(ctx context.Context, orgID, userID string, isAdmin bool, swarmID, body, taskID string, opts DirectSwarmStartOptions) (string, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return "", errBadRequest("Enter a message.")
	}
	if taskID != "" {
		if _, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID); err != nil {
			return "", err
		}
	}
	sw, err := s.GetAgentSwarm(ctx, orgID, swarmID)
	if err != nil {
		return "", err
	}
	if sw.Personal {
		if sw.OwnerUserID != userID {
			return "", errNotFound("swarm not found")
		}
	} else if !s.inTeam(ctx, orgID, userID, sw.TeamID) {
		return "", errForbidden("Join the owning team to start this swarm.")
	}
	if len(sw.Participants) < 2 || len(sw.Participants) != len(sw.ParticipantProfileIDs) {
		return "", errBadRequest("Check participant profiles.")
	}
	for _, p := range sw.Participants {
		if err := s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, p.ID, ""); err != nil {
			return "", err
		}
	}

	label := strings.TrimSpace(sw.Label)
	if opts.Label != nil {
		if v := strings.TrimSpace(*opts.Label); v != "" {
			if utf8.RuneCountInString(v) > maxAgentSwarmLabelRunes {
				return "", errBadRequest(fmt.Sprintf("label exceeds %d characters", maxAgentSwarmLabelRunes))
			}
			label = v
		}
	}
	instructions := sw.Instructions
	if opts.Instructions != nil {
		instructions = strings.TrimSpace(*opts.Instructions)
	}
	machinePool := sw.MachinePool
	if opts.MachinePool != nil {
		machinePool = strings.TrimSpace(*opts.MachinePool)
	}

	id := crypto.UUIDv7()
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var slug string
		if sw.Personal {
			if err := tx.QueryRow(ctx, `UPDATE agent_swarms SET next_instance_seq=next_instance_seq+1 WHERE id=$1 AND org_id=$2 AND owner_user_id=$3 RETURNING slug||'-'||next_instance_seq`, sw.ID, orgID, userID).Scan(&slug); err != nil {
				return err
			}
			if label == "" {
				label = slug
			}
			if _, err := tx.Exec(ctx, `INSERT INTO swarm_instances(id,org_id,swarm_id,team_id,owner_user_id,slug,label,instructions,machine_pool,task_id,assigned) VALUES($1,$2,$3,NULL,$4,$5,$6,$7,$8,NULLIF($9,'')::uuid,false)`, id, orgID, sw.ID, userID, slug, label, instructions, machinePool, taskID); err != nil {
				return err
			}
		} else {
			if err := tx.QueryRow(ctx, `UPDATE agent_swarms SET next_instance_seq=next_instance_seq+1 WHERE id=$1 AND org_id=$2 AND team_id=$3 RETURNING slug||'-'||next_instance_seq`, sw.ID, orgID, sw.TeamID).Scan(&slug); err != nil {
				return err
			}
			if label == "" {
				label = slug
			}
			if _, err := tx.Exec(ctx, `INSERT INTO swarm_instances(id,org_id,swarm_id,team_id,owner_user_id,slug,label,instructions,machine_pool,task_id,assigned) VALUES($1,$2,$3,$4,NULL,$5,$6,$7,$8,NULLIF($9,'')::uuid,false)`, id, orgID, sw.ID, sw.TeamID, slug, label, instructions, machinePool, taskID); err != nil {
				return err
			}
		}
		participantSlugs := make([]string, len(sw.Participants))
		for i, p := range sw.Participants {
			participantSlugs[i] = p.Slug
		}
		bases := swarmPeerBaseHandles(participantSlugs, sw.Slug)
		counts := map[string]int{}
		rtStore := runtime.NewStore(s.pool)
		for i, p := range sw.Participants {
			base := bases[i]
			counts[base]++
			handle := fmt.Sprintf("%s-%d", base, counts[base])
			cloned, cErr := rtStore.CloneProfileForSwarmInstance(ctx, tx, orgID, id, p.ID, handle)
			if cErr != nil {
				return cErr
			}
			if _, err := tx.Exec(ctx, `INSERT INTO swarm_peers(instance_id,handle,profile_id,status) VALUES($1,$2,$3,'idle')`, id, handle, cloned.ID); err != nil {
				return err
			}
		}
		var author string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(NULLIF(display_name,''),email) FROM users WHERE id=$1 AND org_id=$2 AND active`, userID, orgID).Scan(&author); err != nil {
			return errForbidden("Account unavailable.")
		}
		if _, err := postToPeersTx(ctx, tx, id, author, &userID, nil, "", body, userID, isAdmin, true); err != nil {
			return err
		}
		return notifySwarmInstanceChanged(ctx, tx, orgID, id)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// CreateAdHocSwarmInstance launches a self-contained SwarmInstance directly
// without requiring a reusable template (swarm_id = NULL).
func (s *Store) CreateAdHocSwarmInstance(ctx context.Context, orgID, userID string, isAdmin bool, in CreateAdHocSwarmInput) (*SwarmInstance, bool, error) {
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(userID) {
		return nil, false, errBadRequest("valid org and signed-in user are required")
	}
	teamID := strings.TrimSpace(in.TeamID)
	personal := teamID == ""
	if in.Personal != nil {
		personal = *in.Personal
	}
	if personal {
		if teamID != "" {
			return nil, false, errBadRequest("Personal swarms cannot belong to a team.")
		}
	} else {
		if teamID == "" {
			return nil, false, errBadRequest("Select a team or set personal=true.")
		}
		if err := s.checkTeam(ctx, orgID, teamID); err != nil {
			return nil, false, err
		}
		if !s.inTeam(ctx, orgID, userID, teamID) {
			return nil, false, errForbidden("Join the owning team to start a team swarm.")
		}
	}

	if len(in.Participants) == 0 {
		return nil, false, errBadRequest("Add at least one participant to start a swarm.")
	}

	label := strings.TrimSpace(in.Label)
	if label == "" {
		label = "Ad-hoc Swarm"
	}
	if utf8.RuneCountInString(label) > maxAgentSwarmLabelRunes {
		return nil, false, errBadRequest(fmt.Sprintf("label exceeds %d characters", maxAgentSwarmLabelRunes))
	}
	slug, err := normalizeSwarmSlug(in.Slug, label)
	if err != nil {
		return nil, false, err
	}

	taskID := strings.TrimSpace(in.TaskID)
	if taskID != "" {
		if _, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID); err != nil {
			return nil, false, err
		}
	}

	var sourceTemplateID string
	if tplRef := strings.TrimSpace(in.TemplateSwarmID); tplRef != "" {
		tpl, err := s.CheckSwarmAccess(ctx, orgID, userID, isAdmin, tplRef, false)
		if err != nil {
			return nil, false, err
		}
		sourceTemplateID = tpl.ID
	}

	for _, part := range in.Participants {
		if part.hasProfileRef() {
			if err := s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, part.ProfileID, part.ProfileSlug); err != nil {
				return nil, false, err
			}
		} else if strings.TrimSpace(part.Handle) == "" && strings.TrimSpace(part.Label) == "" {
			return nil, false, errBadRequest("Each participant requires profile_id, profile_slug, or an inline handle/label.")
		}
	}

	message := strings.TrimSpace(in.Message)
	if message == "" {
		message = strings.TrimSpace(in.Body)
	}
	instructions := strings.TrimSpace(in.Instructions)
	machinePool := strings.TrimSpace(in.MachinePool)

	instanceID := crypto.UUIDv7()
	shouldDispatch := false
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var author string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(NULLIF(display_name,''),email) FROM users WHERE id=$1 AND org_id=$2 AND active`, userID, orgID).Scan(&author); err != nil {
			return errForbidden("Account unavailable.")
		}
		if personal {
			if _, err := tx.Exec(ctx, `
				INSERT INTO swarm_instances(id, org_id, swarm_id, team_id, owner_user_id, slug, label, instructions, machine_pool, task_id, assigned)
				VALUES($1, $2, NULL, NULL, $3, $4, $5, $6, $7, NULLIF($8,'')::uuid, false)`,
				instanceID, orgID, userID, slug, label, instructions, machinePool, taskID,
			); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `
				INSERT INTO swarm_instances(id, org_id, swarm_id, team_id, owner_user_id, slug, label, instructions, machine_pool, task_id, assigned)
				VALUES($1, $2, NULL, $3, NULL, $4, $5, $6, $7, NULLIF($8,'')::uuid, false)`,
				instanceID, orgID, teamID, slug, label, instructions, machinePool, taskID,
			); err != nil {
				return err
			}
		}

		for _, part := range in.Participants {
			part.CallerUserID = userID
			part.CallerIsAdmin = isAdmin
			part.InitialConsumedZero = true
			part.SourceTemplateID = sourceTemplateID
			if message == "" && strings.TrimSpace(part.Brief) != "" {
				part.Start = true
				shouldDispatch = true
			} else if message != "" {
				part.Start = false
			}
			if _, err := s.insertSwarmPeerTx(ctx, tx, orgID, instanceID, part); err != nil {
				return err
			}
		}

		if message != "" {
			if _, err := postToPeersTx(ctx, tx, instanceID, author, &userID, nil, "", message, userID, isAdmin, true); err != nil {
				return err
			}
			shouldDispatch = true
		}
		return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
	})
	if err != nil {
		return nil, false, err
	}
	inst, err := s.loadSwarmInstanceByID(ctx, orgID, instanceID, SwarmPeerQuery{}, userID, isAdmin)
	return inst, shouldDispatch, err
}

// UpdateSwarmInstance mutates a live SwarmInstance's label, instructions, and/or
// machine_pool, merging only provided fields under the row lock and posting a
// concise system event when instructions or machine_pool changes.
func (s *Store) UpdateSwarmInstance(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, in UpdateSwarmInstanceInput) (*SwarmInstance, error) {
	meta, err := s.CheckSwarmInstanceAccess(ctx, orgID, userID, isAdmin, instanceID, true)
	if err != nil {
		return nil, err
	}
	if meta.EndedAt != nil {
		return nil, errNotFound("Swarm unavailable.")
	}
	if in.Label != nil {
		if utf8.RuneCountInString(strings.TrimSpace(*in.Label)) > maxAgentSwarmLabelRunes {
			return nil, errBadRequest(fmt.Sprintf("label exceeds %d characters", maxAgentSwarmLabelRunes))
		}
	}

	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var curLabel, curInstructions, curPool string
		var endedAt *time.Time
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(label, ''), instructions, machine_pool, ended_at
			FROM swarm_instances
			WHERE id = $1 AND org_id = $2
			FOR UPDATE`,
			instanceID, orgID,
		).Scan(&curLabel, &curInstructions, &curPool, &endedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("Swarm unavailable.")
			}
			return err
		}
		if endedAt != nil {
			return errNotFound("Swarm unavailable.")
		}

		nextLabel := curLabel
		nextInstructions := curInstructions
		nextPool := curPool
		var notices []string

		if in.Label != nil {
			nextLabel = strings.TrimSpace(*in.Label)
		}
		if in.Instructions != nil {
			v := strings.TrimSpace(*in.Instructions)
			if v != curInstructions {
				if v == "" {
					notices = append(notices, "cleared swarm instructions")
				} else {
					notices = append(notices, "updated swarm instructions")
				}
			}
			nextInstructions = v
		}
		if in.MachinePool != nil {
			v := strings.TrimSpace(*in.MachinePool)
			if v != curPool {
				if v == "" {
					notices = append(notices, "cleared machine pool")
				} else {
					notices = append(notices, fmt.Sprintf("updated machine pool to %s", v))
				}
			}
			nextPool = v
		}

		if _, err := tx.Exec(ctx, `
			UPDATE swarm_instances
			SET label = $2, instructions = $3, machine_pool = $4, updated_at = now()
			WHERE id = $1 AND org_id = $5`,
			instanceID, nextLabel, nextInstructions, nextPool, orgID,
		); err != nil {
			return err
		}
		if len(notices) > 0 {
			body := "Swarm settings updated: " + strings.Join(notices, ", ") + "."
			if _, err := tx.Exec(ctx, `
				INSERT INTO swarm_posts(instance_id, author, author_user_id, addressed_handles, human_reply, body)
				VALUES($1, 'System', NULLIF($2,'')::uuid, ARRAY[]::text[], false, $3)`,
				instanceID, userID, body,
			); err != nil {
				return err
			}
		}
		return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
	})
	if err != nil {
		return nil, err
	}
	return s.loadSwarmInstanceByID(ctx, orgID, instanceID, SwarmPeerQuery{}, userID, isAdmin)
}

// PostHumanSwarmMessage posts a human message to any active SwarmInstance
// (direct or task-assigned), optionally updating the linked task_id (direct
// instances only) or adding a new participant with an opening brief.
func (s *Store) PostHumanSwarmMessage(ctx context.Context, orgID, userID string, isAdmin bool, instanceID, body, taskID, addProfileID string) (SwarmPost, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return SwarmPost{}, errBadRequest("Enter a message.")
	}
	meta, err := s.CheckSwarmInstanceAccess(ctx, orgID, userID, isAdmin, instanceID, true)
	if err != nil {
		return SwarmPost{}, err
	}
	if meta.EndedAt != nil {
		return SwarmPost{}, errNotFound("Swarm unavailable.")
	}
	if taskID != "" {
		if meta.Assigned {
			return SwarmPost{}, errBadRequest("Cannot change the assigned task of a task swarm.")
		}
		if _, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID); err != nil {
			return SwarmPost{}, err
		}
	}
	if addProfileID != "" {
		if !crypto.IsUUID(addProfileID) {
			return SwarmPost{}, errBadRequest("Choose a participant for an active swarm.")
		}
		if err := s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, addProfileID, ""); err != nil {
			return SwarmPost{}, err
		}
	}

	var created SwarmPost
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var endedAt *time.Time
		if err := tx.QueryRow(ctx, `SELECT ended_at FROM swarm_instances WHERE id=$1 AND org_id=$2 FOR UPDATE`, instanceID, orgID).Scan(&endedAt); err != nil {
			return errNotFound("Swarm unavailable.")
		}
		if endedAt != nil {
			return errNotFound("Swarm unavailable.")
		}
		var author string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(NULLIF(display_name,''),email) FROM users WHERE id=$1 AND org_id=$2 AND active`, userID, orgID).Scan(&author); err != nil {
			return errForbidden("Account unavailable.")
		}
		if taskID != "" && !meta.Assigned {
			if _, err := tx.Exec(ctx, `UPDATE swarm_instances SET task_id=$2, updated_at=now() WHERE id=$1`, instanceID, taskID); err != nil {
				return err
			}
		}
		if addProfileID != "" {
			peer, err := s.insertSwarmPeerTx(ctx, tx, orgID, instanceID, AddSwarmPeerInput{
				ProfileID:     addProfileID,
				Brief:         body,
				CallerUserID:  userID,
				CallerIsAdmin: isAdmin,
				Start:         true,
			})
			if err != nil {
				return err
			}
			err = tx.QueryRow(ctx, `INSERT INTO swarm_posts(instance_id,author,author_user_id,body,addressed_handles)
				VALUES($1,$2,$3,$4,ARRAY[$5::text])
				RETURNING id, author, author_user_id::text, author_profile_id::text, sender_handle, addressed_handles, human_reply, body, created_at`,
				instanceID, author, userID, "@"+peer.Handle+" "+body, peer.Handle,
			).Scan(&created.ID, &created.Author, &created.AuthorUserID, &created.AuthorProfileID, &created.SenderHandle, &created.AddressedHandles, &created.HumanReply, &created.Body, &created.CreatedAt)
			if err != nil {
				return err
			}
			return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
		}
		var pErr error
		created, pErr = postToPeersTx(ctx, tx, instanceID, author, &userID, nil, "", body, userID, isAdmin, false)
		if pErr != nil {
			return pErr
		}
		return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
	})
	return created, err
}

func postToPeersTx(ctx context.Context, tx pgx.Tx, instanceID, author string, authorUserID, authorProfileID *string, senderHandle, body, wakeUserID string, wakeIsAdmin, start bool) (SwarmPost, error) {
	rows, err := tx.Query(ctx, `SELECT handle, status FROM swarm_peers WHERE instance_id=$1`, instanceID)
	if err != nil {
		return SwarmPost{}, err
	}
	var allPeers []SwarmPeer
	var otherNonPaused []string
	for rows.Next() {
		var p SwarmPeer
		if err := rows.Scan(&p.Handle, &p.Status); err != nil {
			rows.Close()
			return SwarmPost{}, err
		}
		allPeers = append(allPeers, p)
		if p.Handle != senderHandle && p.Status != SwarmStatusPaused && p.Status != SwarmStatusDone {
			otherNonPaused = append(otherNonPaused, p.Handle)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return SwarmPost{}, err
	}

	targets := addressedPeerHandles(body, senderHandle, allPeers)
	if start || targets == nil {
		targets = []string{}
	}
	humanReply := senderHandle != "" && len(targets) == 0

	var created SwarmPost
	err = tx.QueryRow(ctx, `
		INSERT INTO swarm_posts(instance_id, author, author_user_id, author_profile_id, sender_handle, addressed_handles, human_reply, body)
		VALUES($1, $2, $3, $4, $5, $6, $7, $8)
		RETURNING id, author, author_user_id::text, author_profile_id::text, sender_handle, addressed_handles, human_reply, body, created_at`,
		instanceID, author, authorUserID, authorProfileID, senderHandle, targets, humanReply, body,
	).Scan(&created.ID, &created.Author, &created.AuthorUserID, &created.AuthorProfileID, &created.SenderHandle, &created.AddressedHandles, &created.HumanReply, &created.Body, &created.CreatedAt)
	if err != nil {
		return SwarmPost{}, err
	}

	wakeTargets := targets
	if senderHandle == "" && len(wakeTargets) == 0 {
		wakeTargets = otherNonPaused
	}
	if len(wakeTargets) > 0 && crypto.IsUUID(wakeUserID) {
		// Never auto-wake paused or retired ('done') peers; explicit PATCH status:'idle' re-activates retired peers.
		if _, err := tx.Exec(ctx, `
			UPDATE swarm_peers
			SET pending_by = $2,
			    pending_is_admin = $3,
			    updated_at = now()
			WHERE instance_id = $1 AND handle = ANY($4) AND status NOT IN ('paused', 'done')`,
			instanceID, wakeUserID, wakeIsAdmin, wakeTargets,
		); err != nil {
			return SwarmPost{}, err
		}
	}
	return created, nil
}

// AddSwarmPeer adds a new participant to any active SwarmInstance (direct or
// task-assigned), auto-allocating a unique handle when omitted or taken.
func (s *Store) AddSwarmPeer(ctx context.Context, orgID, instanceID string, in AddSwarmPeerInput) (SwarmPeer, error) {
	var created SwarmPeer
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var endedAt *time.Time
		if err := tx.QueryRow(ctx, `SELECT ended_at FROM swarm_instances WHERE id=$1 AND org_id=$2 FOR UPDATE`, instanceID, orgID).Scan(&endedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("Swarm unavailable.")
			}
			return err
		}
		if endedAt != nil {
			return errNotFound("Swarm unavailable.")
		}
		p, err := s.insertSwarmPeerTx(ctx, tx, orgID, instanceID, in)
		if err != nil {
			return err
		}
		if err := notifySwarmInstanceChanged(ctx, tx, orgID, instanceID); err != nil {
			return err
		}
		created = p
		return nil
	})
	return created, err
}

func mapRuntimeErr(err error) error {
	if err == nil {
		return nil
	}
	var api *runtime.APIError
	if errors.As(err, &api) {
		switch api.Status {
		case 400:
			return errBadRequest(api.Message)
		case 403:
			return errForbidden(api.Message)
		case 404:
			return errNotFound(api.Message)
		case 409:
			return errConflict(api.Code, api.Message)
		}
	}
	return err
}

func (s *Store) insertSwarmPeerTx(ctx context.Context, tx pgx.Tx, orgID, instanceID string, in AddSwarmPeerInput) (SwarmPeer, error) {
	rows, err := tx.Query(ctx, `SELECT lower(handle) FROM swarm_peers WHERE instance_id=$1`, instanceID)
	if err != nil {
		return SwarmPeer{}, err
	}
	used := map[string]struct{}{}
	for rows.Next() {
		var h string
		if scanErr := rows.Scan(&h); scanErr != nil {
			rows.Close()
			return SwarmPeer{}, scanErr
		}
		used[h] = struct{}{}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return SwarmPeer{}, err
	}

	rtStore := runtime.NewStore(s.pool)
	explicit := normalizeSwarmHandle(in.Handle)
	var instanceProfileID string
	var baseSlug string

	if in.hasProfileRef() {
		prof, err := s.LookupProfile(ctx, orgID, in.ProfileID, in.ProfileSlug)
		if err != nil {
			return SwarmPeer{}, err
		}
		if prof == nil {
			return SwarmPeer{}, errNotFound("No such agent profile.")
		}

		// Allow standalone org profiles, members of the same template (or an
		// explicitly authorized blueprint template_swarm_id), or profiles
		// already owned by this swarm instance; reject foreign template/instance profiles.
		var validProfile bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM profiles p
				JOIN swarm_instances i ON i.id = $3 AND i.org_id = $1
				WHERE p.org_id = $1 AND p.id = $2
				  AND (
					(p.swarm_id IS NULL AND p.swarm_instance_id IS NULL)
					OR (p.swarm_id IS NOT NULL AND (
						(i.swarm_id IS NOT NULL AND p.swarm_id = i.swarm_id)
						OR (NULLIF($4, '')::uuid IS NOT NULL AND p.swarm_id = NULLIF($4, '')::uuid)
					))
					OR (p.swarm_instance_id = i.id)
				  )
			)`,
			orgID, prof.ID, instanceID, strings.TrimSpace(in.SourceTemplateID),
		).Scan(&validProfile); err != nil {
			return SwarmPeer{}, err
		}
		if !validProfile {
			return SwarmPeer{}, errBadRequest("Choose a global agent or a member of this swarm.")
		}
		baseSlug = prof.Slug

		desiredSlug := explicit
		if desiredSlug == "" {
			desiredSlug = prof.Slug
		}
		cloned, err := rtStore.CloneProfileForSwarmInstance(ctx, tx, orgID, instanceID, prof.ID, desiredSlug)
		if err != nil {
			return SwarmPeer{}, mapRuntimeErr(err)
		}
		if in.hasInlineConfig() {
			patched := *cloned
			if v := strings.TrimSpace(in.Label); v != "" {
				patched.Label = v
			}
			if in.hasExplicitField("role_summary") || strings.TrimSpace(in.RoleSummary) != "" {
				patched.Description = strings.TrimSpace(in.RoleSummary)
			} else if in.hasExplicitField("description") || strings.TrimSpace(in.Description) != "" {
				patched.Description = strings.TrimSpace(in.Description)
			}
			if in.hasExplicitField("system_prompt") || strings.TrimSpace(in.SystemPrompt) != "" {
				patched.SystemPrompt = strings.TrimSpace(in.SystemPrompt)
			}
			if in.hasExplicitField("model_route") || strings.TrimSpace(in.ModelRoute) != "" {
				patched.ModelRoute = strings.TrimSpace(in.ModelRoute)
			}
			if in.hasExplicitField("runtime_kind") || strings.TrimSpace(in.RuntimeKind) != "" {
				rk := strings.TrimSpace(in.RuntimeKind)
				if rk == "" {
					rk = "guild"
				}
				patched.RuntimeKind = rk
				if rk != "external_harness" {
					patched.ExternalHarness = ""
				}
			}
			if in.hasExplicitField("external_harness") || strings.TrimSpace(in.ExternalHarness) != "" {
				eh := strings.TrimSpace(in.ExternalHarness)
				patched.ExternalHarness = eh
				if eh != "" && strings.TrimSpace(in.RuntimeKind) == "" && !in.hasExplicitField("runtime_kind") {
					patched.RuntimeKind = "external_harness"
				}
			}
			if in.hasExplicitField("machine_pool") || strings.TrimSpace(in.MachinePool) != "" {
				patched.MachinePool = strings.TrimSpace(in.MachinePool)
			}
			if v := strings.TrimSpace(in.HarnessID); v != "" {
				patched.HarnessID = v
			}
			if in.MCPPolicy != nil {
				patched.MCPPolicy = *in.MCPPolicy
			}
			if err := rtStore.UpdateSwarmInstanceProfile(ctx, tx, orgID, instanceID, cloned.ID, patched); err != nil {
				return SwarmPeer{}, mapRuntimeErr(err)
			}
		}
		instanceProfileID = cloned.ID
	} else {
		// Pure inline ad-hoc custom peer spec.
		label := strings.TrimSpace(in.Label)
		if label == "" && explicit != "" {
			label = explicit
		}
		if label == "" {
			return SwarmPeer{}, errBadRequest("Provide profile_id, profile_slug, or an inline handle/label.")
		}
		slugSeed := explicit
		if slugSeed == "" {
			slugSeed = normalizeSwarmHandle(label)
		}
		if slugSeed == "" {
			slugSeed = "peer"
		}
		baseSlug = slugSeed
		roleSummary := strings.TrimSpace(in.RoleSummary)
		if roleSummary == "" {
			roleSummary = strings.TrimSpace(in.Description)
		}
		runtimeKind := strings.TrimSpace(in.RuntimeKind)
		extHarness := strings.TrimSpace(in.ExternalHarness)
		if runtimeKind == "" {
			if extHarness != "" {
				runtimeKind = "external_harness"
			} else {
				runtimeKind = "guild"
			}
		}
		mcpPolicy := runtime.MCPPolicy{Mode: "all_allowed"}
		if in.MCPPolicy != nil {
			mcpPolicy = *in.MCPPolicy
		}
		createdProf, err := rtStore.CreateSwarmInstanceProfile(ctx, tx, orgID, instanceID, runtime.ProfileRow{
			Slug:            slugSeed,
			Label:           label,
			Description:     roleSummary,
			HarnessID:       strings.TrimSpace(in.HarnessID),
			ModelRoute:      strings.TrimSpace(in.ModelRoute),
			SystemPrompt:    strings.TrimSpace(in.SystemPrompt),
			MCPPolicy:       mcpPolicy,
			RuntimeKind:     runtimeKind,
			ExternalHarness: extHarness,
			MachinePool:     strings.TrimSpace(in.MachinePool),
			SessionMode:     "per_task",
		})
		if err != nil {
			return SwarmPeer{}, mapRuntimeErr(err)
		}
		instanceProfileID = createdProf.ID
	}

	base := explicit
	if base == "" {
		var swarmSlug string
		var templateSlugs []string
		_ = tx.QueryRow(ctx, `
			SELECT COALESCE(sw.slug, ''),
			       COALESCE(ARRAY(
			         SELECT pr.slug FROM profiles pr
			         WHERE pr.id = ANY(sw.participant_profile_ids)
			       ), ARRAY[]::text[])
			FROM swarm_instances i
			LEFT JOIN agent_swarms sw ON sw.id = i.swarm_id
			WHERE i.id = $1`,
			instanceID,
		).Scan(&swarmSlug, &templateSlugs)
		slugs := append([]string{baseSlug}, templateSlugs...)
		bases := swarmPeerBaseHandles(slugs, swarmSlug)
		if len(bases) > 0 {
			base = bases[0]
		}
	}
	if base == "" {
		base = "peer"
	}
	var handle string
	if explicit != "" {
		if _, taken := used[explicit]; !taken {
			handle = explicit
		}
	}
	if handle == "" {
		start := 1
		if explicit != "" {
			start = 2
		}
		for n := start; ; n++ {
			suffix := fmt.Sprintf("-%d", n)
			prefix := base
			if len(prefix)+len(suffix) > 48 {
				prefix = strings.TrimRight(prefix[:48-len(suffix)], "-")
			}
			cand := prefix + suffix
			if _, taken := used[cand]; !taken {
				handle = cand
				break
			}
		}
	}

	var pendingBy *string
	if in.Start && crypto.IsUUID(in.CallerUserID) {
		uid := strings.TrimSpace(in.CallerUserID)
		pendingBy = &uid
	}
	peerID := crypto.UUIDv7()
	if in.InitialConsumedZero {
		_, err = tx.Exec(ctx, `
			INSERT INTO swarm_peers (
				id, instance_id, handle, profile_id, status, brief, model_override,
				consumed, pending_by, pending_is_admin, pending_note, last_activity_at
			) VALUES (
				$1, $2, $3, $4, 'idle', $5, $6,
				0, $7, $8, $9, now()
			)`,
			peerID, instanceID, handle, instanceProfileID,
			strings.TrimSpace(in.Brief),
			strings.TrimSpace(in.ModelOverride),
			pendingBy, in.CallerIsAdmin, strings.TrimSpace(in.Brief),
		)
	} else {
		_, err = tx.Exec(ctx, `
			INSERT INTO swarm_peers (
				id, instance_id, handle, profile_id, status, brief, model_override,
				consumed, pending_by, pending_is_admin, pending_note, last_activity_at
			) VALUES (
				$1, $2, $3, $4, 'idle', $5, $6,
				COALESCE((SELECT MAX(id) FROM swarm_posts WHERE instance_id = $2), 0),
				$7, $8, $9, now()
			)`,
			peerID, instanceID, handle, instanceProfileID,
			strings.TrimSpace(in.Brief),
			strings.TrimSpace(in.ModelOverride),
			pendingBy, in.CallerIsAdmin, strings.TrimSpace(in.Brief),
		)
	}
	if err != nil {
		return SwarmPeer{}, err
	}

	return scanSwarmPeer(tx.QueryRow(ctx, `
		SELECT `+swarmPeerSelectCols+`
		FROM swarm_peers p
		LEFT JOIN profiles pr ON pr.id = p.profile_id
		WHERE p.id = $1`,
		peerID,
	))
}

type turnCancelTarget struct {
	chatID string
	turnID string
}

// SetSwarmInstancePaused pauses or resumes the entire SwarmInstance (direct or
// task-assigned), cancelling in-flight turns on pause and returning true when
// pending peers should be dispatched on resume.
func (s *Store) SetSwarmInstancePaused(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, paused bool) (*SwarmInstance, bool, error) {
	meta, err := s.CheckSwarmInstanceAccess(ctx, orgID, userID, isAdmin, instanceID, true)
	if err != nil {
		return nil, false, err
	}
	if meta.EndedAt != nil {
		return nil, false, errNotFound("Swarm unavailable.")
	}

	var cancelTargets []turnCancelTarget
	shouldDispatch := false

	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE swarm_instances SET paused=$2, updated_at=now() WHERE id=$1 AND org_id=$3`, instanceID, paused, orgID); err != nil {
			return err
		}
		if paused {
			if _, err := tx.Exec(ctx, `
				UPDATE swarm_peers
				SET status = 'paused',
				    running = false,
				    turn_started_at = NULL,
				    status_reason = 'Swarm paused',
				    pending_by = CASE WHEN status = 'working' OR pending_by IS NOT NULL THEN COALESCE(pending_by, active_caller_user_id, NULLIF($2,'')::uuid) ELSE NULL END,
				    pending_is_admin = CASE WHEN status = 'working' OR pending_by IS NOT NULL THEN COALESCE(pending_is_admin, active_caller_is_admin, $3) ELSE false END,
				    pending_note = CASE
				      WHEN pending_note <> '' THEN pending_note
				      WHEN status = 'working' THEN 'Swarm resumed after being paused. Continue your work.'
				      ELSE ''
				    END,
				    updated_at = now()
				WHERE instance_id = $1 AND status IN ('idle', 'working')`,
				instanceID, userID, isAdmin,
			); err != nil {
				return err
			}
			rows, qErr := tx.Query(ctx, `
				SELECT tc.chat_id::text, tc.id::text
				FROM turn_commands tc
				WHERE tc.org_id = $2::uuid
				  AND tc.status IN ('pending', 'submitted', 'running') AND tc.finished_at IS NULL
				  AND tc.chat_id IN (SELECT chat_id FROM swarm_peers WHERE instance_id = $1::uuid AND chat_id IS NOT NULL)
				  AND (
				    tc.request->'metadata'->>'swarm_instance_id' = $1::text
				    OR COALESCE(tc.request->'metadata'->>'swarm_instance_id', '') = ''
				  )`,
				instanceID, orgID,
			)
			if qErr != nil {
				return qErr
			}
			for rows.Next() {
				var cid, tid string
				if sErr := rows.Scan(&cid, &tid); sErr == nil && crypto.IsUUID(cid) && crypto.IsUUID(tid) {
					cancelTargets = append(cancelTargets, turnCancelTarget{chatID: cid, turnID: tid})
				}
			}
			rows.Close()
		} else {
			var pendingCount int
			if err := tx.QueryRow(ctx, `
				WITH upd AS (
					UPDATE swarm_peers
					SET status = 'idle',
					    running = false,
					    turn_started_at = NULL,
					    status_reason = '',
					    updated_at = now()
					WHERE instance_id = $1 AND status = 'paused'
					RETURNING pending_by
				)
				SELECT COUNT(*) FROM upd WHERE pending_by IS NOT NULL`,
				instanceID,
			).Scan(&pendingCount); err != nil {
				return err
			}
			shouldDispatch = pendingCount > 0
		}
		if meta.Assigned && meta.TaskID != "" {
			action := "resumed the swarm"
			if paused {
				action = "paused the swarm"
			}
			if err := s.recordTaskEventTx(ctx, tx, orgID, meta.TaskID, &userID, nil, "", action, nil); err != nil {
				return err
			}
		}
		return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
	})
	if err != nil {
		return nil, false, err
	}

	if paused {
		s.cancelTurnTargets(orgID, cancelTargets)
	}
	inst, err := s.GetSwarmInstance(ctx, orgID, userID, isAdmin, instanceID, SwarmPeerQuery{})
	return inst, shouldDispatch, err
}

// SetSwarmPeerStatus updates a single peer's status ('paused', 'idle', 'done')
// on any SwarmInstance (direct or task-assigned), accepting either peer UUID or
// handle as peerRef.
func (s *Store) SetSwarmPeerStatus(ctx context.Context, orgID, userID string, isAdmin bool, instanceID, peerRef, targetStatus string) (SwarmPeer, bool, error) {
	st := strings.TrimSpace(targetStatus)
	return s.UpdateSwarmPeer(ctx, orgID, userID, isAdmin, instanceID, peerRef, UpdateSwarmPeerInput{Status: &st})
}

// UpdateSwarmPeer mutates any subset of a live peer's status, handle, brief,
// and profile configuration. Performs copy-on-write cloning into
// profiles.swarm_instance_id if a legacy pre-migration peer still points at a
// non-instance profile.
func (s *Store) UpdateSwarmPeer(ctx context.Context, orgID, userID string, isAdmin bool, instanceID, peerRef string, in UpdateSwarmPeerInput) (SwarmPeer, bool, error) {
	if in.Status != nil {
		st := strings.TrimSpace(*in.Status)
		if st != SwarmStatusPaused && st != SwarmStatusIdle && st != SwarmStatusDone {
			return SwarmPeer{}, false, errBadRequest("status must be 'idle', 'paused', or 'done'")
		}
		in.Status = &st
	}
	var newHandle string
	if in.Handle != nil {
		newHandle = normalizeSwarmHandle(*in.Handle)
		if newHandle == "" {
			return SwarmPeer{}, false, errBadRequest("handle must contain at least one letter or digit")
		}
	}
	meta, err := s.CheckSwarmInstanceAccess(ctx, orgID, userID, isAdmin, instanceID, true)
	if err != nil {
		return SwarmPeer{}, false, err
	}
	if meta.EndedAt != nil {
		return SwarmPeer{}, false, errNotFound("Swarm unavailable.")
	}

	var cancelTargets []turnCancelTarget
	var updated SwarmPeer
	shouldDispatch := false
	rtStore := runtime.NewStore(s.pool)

	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var peerID, prevHandle, profileID, prevStatus string
		var chatID *string
		var prevPending *string
		refNorm := normalizeSwarmHandle(peerRef)
		var qErr error
		if crypto.IsUUID(peerRef) {
			qErr = tx.QueryRow(ctx, `SELECT id::text, handle, profile_id::text, status, chat_id::text, pending_by::text FROM swarm_peers WHERE instance_id=$1 AND id=$2 FOR UPDATE`, instanceID, peerRef).Scan(&peerID, &prevHandle, &profileID, &prevStatus, &chatID, &prevPending)
		} else {
			qErr = tx.QueryRow(ctx, `SELECT id::text, handle, profile_id::text, status, chat_id::text, pending_by::text FROM swarm_peers WHERE instance_id=$1 AND lower(handle)=$2 FOR UPDATE`, instanceID, refNorm).Scan(&peerID, &prevHandle, &profileID, &prevStatus, &chatID, &prevPending)
		}
		if errors.Is(qErr, pgx.ErrNoRows) {
			return errNotFound("No such swarm participant.")
		}
		if qErr != nil {
			return qErr
		}

		curHandle := prevHandle
		var configChanges []string

		if in.Handle != nil && newHandle != prevHandle {
			var taken bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM swarm_peers WHERE instance_id = $1 AND lower(handle) = $2 AND id <> $3)`, instanceID, strings.ToLower(newHandle), peerID).Scan(&taken); err != nil {
				return err
			}
			if taken {
				return errConflict("handle_taken", fmt.Sprintf("handle @%s is already in use in this swarm", newHandle))
			}
			if _, err := tx.Exec(ctx, `UPDATE swarm_peers SET handle = $2, updated_at = now() WHERE id = $1`, peerID, newHandle); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE swarm_posts
				SET author = CASE WHEN sender_handle = $2 AND author = '@' || $2 THEN '@' || $3 ELSE author END,
				    sender_handle = CASE WHEN sender_handle = $2 THEN $3 ELSE sender_handle END,
				    recipient_handle = CASE WHEN recipient_handle = $2 THEN $3 ELSE recipient_handle END,
				    addressed_handles = array_replace(addressed_handles, $2, $3)
				WHERE instance_id = $1
				  AND (sender_handle = $2 OR recipient_handle = $2 OR $2 = ANY(addressed_handles))`,
				instanceID, prevHandle, newHandle,
			); err != nil {
				return err
			}
			configChanges = append(configChanges, fmt.Sprintf("renamed @%s to @%s", prevHandle, newHandle))
			curHandle = newHandle
		}

		if in.Brief != nil {
			if _, err := tx.Exec(ctx, `UPDATE swarm_peers SET brief = $2, updated_at = now() WHERE id = $1`, peerID, strings.TrimSpace(*in.Brief)); err != nil {
				return err
			}
			configChanges = append(configChanges, "brief")
		}

		if in.hasProfileEdits() {
			prof, pErr := rtStore.GetProfileTx(ctx, tx, orgID, profileID)
			if pErr != nil {
				return mapRuntimeErr(pErr)
			}
			// Copy-on-write for legacy pre-migration peers still pointing at a template/global profile.
			if prof.SwarmInstanceID == nil || *prof.SwarmInstanceID != instanceID {
				cloned, cErr := rtStore.CloneProfileForSwarmInstance(ctx, tx, orgID, instanceID, prof.ID, curHandle)
				if cErr != nil {
					return mapRuntimeErr(cErr)
				}
				if _, uErr := tx.Exec(ctx, `UPDATE swarm_peers SET profile_id = $2::uuid, updated_at = now() WHERE id = $1`, peerID, cloned.ID); uErr != nil {
					return uErr
				}
				prof = cloned
			}
			if in.Label != nil {
				v := strings.TrimSpace(*in.Label)
				if v == "" {
					return errBadRequest("label cannot be empty")
				}
				if v != prof.Label {
					configChanges = append(configChanges, "name")
				}
				prof.Label = v
			}
			if in.RoleSummary != nil {
				v := strings.TrimSpace(*in.RoleSummary)
				if v != prof.Description {
					configChanges = append(configChanges, "role summary")
				}
				prof.Description = v
			} else if in.Description != nil {
				v := strings.TrimSpace(*in.Description)
				if v != prof.Description {
					configChanges = append(configChanges, "role summary")
				}
				prof.Description = v
			}
			if in.SystemPrompt != nil {
				v := strings.TrimSpace(*in.SystemPrompt)
				if v != prof.SystemPrompt {
					configChanges = append(configChanges, "instructions")
				}
				prof.SystemPrompt = v
			}
			clearModelOverride := false
			if in.ModelRoute != nil {
				v := strings.TrimSpace(*in.ModelRoute)
				if v != prof.ModelRoute {
					configChanges = append(configChanges, "model")
				}
				prof.ModelRoute = v
				clearModelOverride = true
			}
			clearPeerHarness := false
			if in.RuntimeKind != nil {
				v := strings.TrimSpace(*in.RuntimeKind)
				if v == "" {
					v = "guild"
				}
				if v != prof.RuntimeKind {
					configChanges = append(configChanges, "runtime")
				}
				prof.RuntimeKind = v
				if v == "guild" && in.ExternalHarness == nil {
					prof.ExternalHarness = ""
				}
				clearPeerHarness = true
			}
			if in.ExternalHarness != nil {
				v := strings.TrimSpace(*in.ExternalHarness)
				if v != prof.ExternalHarness {
					configChanges = append(configChanges, "harness")
				}
				prof.ExternalHarness = v
				if v != "" && in.RuntimeKind == nil {
					prof.RuntimeKind = "external_harness"
				}
				clearPeerHarness = true
			}
			if in.MachinePool != nil {
				v := strings.TrimSpace(*in.MachinePool)
				if v != prof.MachinePool {
					configChanges = append(configChanges, "machine pool")
				}
				prof.MachinePool = v
			}
			if in.HarnessID != nil {
				v := strings.TrimSpace(*in.HarnessID)
				if v != "" {
					if v != prof.HarnessID {
						configChanges = append(configChanges, "harness")
					}
					prof.HarnessID = v
				}
			}
			if in.MCPPolicy != nil {
				prof.MCPPolicy = *in.MCPPolicy
				configChanges = append(configChanges, "tools")
			}
			if err := rtStore.UpdateSwarmInstanceProfile(ctx, tx, orgID, instanceID, prof.ID, *prof); err != nil {
				return mapRuntimeErr(err)
			}
			if clearModelOverride {
				if _, err := tx.Exec(ctx, `UPDATE swarm_peers SET model_override = '', updated_at = now() WHERE id = $1`, peerID); err != nil {
					return err
				}
			}
			if clearPeerHarness {
				if _, err := tx.Exec(ctx, `UPDATE swarm_peers SET harness = '', updated_at = now() WHERE id = $1`, peerID); err != nil {
					return err
				}
			}
		}

		if in.Status != nil {
			targetStatus := *in.Status
			switch targetStatus {
			case SwarmStatusPaused:
				if _, err := tx.Exec(ctx, `
					UPDATE swarm_peers
					SET status = 'paused',
					    running = false,
					    turn_started_at = NULL,
					    status_reason = CASE WHEN status = 'working' OR pending_by IS NOT NULL THEN 'Paused with queued work' ELSE 'Paused' END,
					    pending_by = CASE WHEN status = 'working' OR pending_by IS NOT NULL THEN COALESCE(pending_by, active_caller_user_id, NULLIF($2,'')::uuid) ELSE NULL END,
					    pending_is_admin = CASE WHEN status = 'working' OR pending_by IS NOT NULL THEN COALESCE(pending_is_admin, active_caller_is_admin, $3) ELSE false END,
					    pending_note = CASE
					      WHEN pending_note <> '' THEN pending_note
					      WHEN status = 'working' THEN 'Participant resumed after being paused. Continue your work.'
					      ELSE ''
					    END,
					    last_activity_at = now(),
					    updated_at = now()
					WHERE id = $1`,
					peerID, userID, isAdmin,
				); err != nil {
					return err
				}
			case SwarmStatusIdle:
				if _, err := tx.Exec(ctx, `
					UPDATE swarm_peers
					SET status = 'idle',
					    running = false,
					    turn_started_at = NULL,
					    status_reason = '',
					    last_activity_at = now(),
					    updated_at = now()
					WHERE id = $1`,
					peerID,
				); err != nil {
					return err
				}
				shouldDispatch = prevPending != nil && !meta.Paused
			case SwarmStatusDone:
				if _, err := tx.Exec(ctx, `
					UPDATE swarm_peers
					SET status = 'done',
					    running = false,
					    turn_started_at = NULL,
					    status_reason = 'Retired',
					    pending_by = NULL,
					    pending_note = '',
					    pending_is_admin = false,
					    last_activity_at = now(),
					    updated_at = now()
					WHERE id = $1`,
					peerID,
				); err != nil {
					return err
				}
			}

			if (targetStatus == SwarmStatusPaused || targetStatus == SwarmStatusDone) && chatID != nil && crypto.IsUUID(*chatID) {
				rows, tErr := tx.Query(ctx, `
					SELECT tc.chat_id::text, tc.id::text
					FROM turn_commands tc
					WHERE tc.org_id = $1::uuid AND tc.chat_id = $2::uuid
					  AND tc.status IN ('pending', 'submitted', 'running') AND tc.finished_at IS NULL`,
					orgID, *chatID,
				)
				if tErr != nil {
					return tErr
				}
				for rows.Next() {
					var cid, tid string
					if sErr := rows.Scan(&cid, &tid); sErr == nil && crypto.IsUUID(cid) && crypto.IsUUID(tid) {
						cancelTargets = append(cancelTargets, turnCancelTarget{chatID: cid, turnID: tid})
					}
				}
				rows.Close()
			}
		}

		if len(configChanges) > 0 {
			body := fmt.Sprintf("Updated @%s (%s).", curHandle, strings.Join(configChanges, ", "))
			if _, err := tx.Exec(ctx, `
				INSERT INTO swarm_posts(instance_id, author, author_user_id, addressed_handles, human_reply, body)
				VALUES($1, 'System', NULLIF($2,'')::uuid, ARRAY[]::text[], false, $3)`,
				instanceID, userID, body,
			); err != nil {
				return err
			}
		}

		var scanErr error
		updated, scanErr = scanSwarmPeer(tx.QueryRow(ctx, `
			SELECT `+swarmPeerSelectCols+`
			FROM swarm_peers p
			LEFT JOIN profiles pr ON pr.id = p.profile_id
			WHERE p.id = $1`,
			peerID,
		))
		if scanErr != nil {
			return scanErr
		}
		return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
	})
	if err != nil {
		return SwarmPeer{}, false, err
	}
	if len(cancelTargets) > 0 {
		s.cancelTurnTargets(orgID, cancelTargets)
	}
	return updated, shouldDispatch, nil
}

// RetireSwarmPeer retires a live peer (status='done', status_reason='Retired',
// cancels active turns, clears pending_by, and preserves thread history).
func (s *Store) RetireSwarmPeer(ctx context.Context, orgID, userID string, isAdmin bool, instanceID, peerRef string) (SwarmPeer, error) {
	done := SwarmStatusDone
	peer, _, err := s.UpdateSwarmPeer(ctx, orgID, userID, isAdmin, instanceID, peerRef, UpdateSwarmPeerInput{Status: &done})
	return peer, err
}

// SaveSwarmInstanceAsTemplate snapshots a live SwarmInstance (label,
// instructions, machine_pool, and all active non-done peers' profiles) into a
// new reusable agent_swarms template.
func (s *Store) SaveSwarmInstanceAsTemplate(ctx context.Context, orgID, userID string, isAdmin bool, instanceID string, in SaveSwarmInstanceAsTemplateInput) (*AgentSwarm, error) {
	meta, err := s.CheckSwarmInstanceAccess(ctx, orgID, userID, isAdmin, instanceID, false)
	if err != nil {
		return nil, err
	}
	personal := meta.OwnerUserID != ""
	teamID := meta.TeamID
	if personal {
		if meta.OwnerUserID != userID {
			return nil, errNotFound("Swarm unavailable.")
		}
		teamID = ""
	} else {
		if !isAdmin {
			return nil, errForbidden("only organization admins can save team swarm templates")
		}
		if teamID == "" && strings.TrimSpace(in.TeamID) != "" {
			teamID = strings.TrimSpace(in.TeamID)
		}
		if teamID != "" {
			if err := s.checkTeam(ctx, orgID, teamID); err != nil {
				return nil, err
			}
		}
	}

	allPeers, err := s.listAllSwarmPeersTx(ctx, s.pool, instanceID)
	if err != nil {
		return nil, err
	}
	rtStore := runtime.NewStore(s.pool)
	var newParticipants []runtime.ProfileRow
	usedSlugs := map[string]struct{}{}
	for _, peer := range allPeers {
		if peer.Status == SwarmStatusDone {
			continue
		}
		prof, pErr := rtStore.GetProfile(ctx, orgID, peer.ProfileID)
		if pErr != nil {
			return nil, mapRuntimeErr(pErr)
		}
		row := *prof
		row.ID = ""
		row.SwarmID = nil
		row.SwarmInstanceID = nil
		row.AvailableInWork = false
		row.IsDefaultThread = false
		row.IsDefaultRoutine = false
		row.SessionMode = "per_task"
		row.SingletonChatID = nil
		if override := strings.TrimSpace(peer.ModelOverride); override != "" {
			row.ModelRoute = override
		}
		base := normalizeSwarmHandle(peer.Handle)
		if base == "" {
			base = normalizeSwarmHandle(row.Slug)
		}
		if base == "" {
			base = "peer"
		}
		slug := base
		for n := 2; ; n++ {
			if _, taken := usedSlugs[slug]; !taken {
				break
			}
			tail := fmt.Sprintf("-%d", n)
			prefix := base
			if len(prefix)+len(tail) > 64 {
				prefix = strings.TrimRight(prefix[:64-len(tail)], "-_")
			}
			slug = prefix + tail
		}
		usedSlugs[slug] = struct{}{}
		row.Slug = slug
		newParticipants = append(newParticipants, row)
	}
	if len(newParticipants) < 2 {
		return nil, errBadRequest("At least two active participants are required to save a swarm template.")
	}

	label := strings.TrimSpace(in.Label)
	if label == "" {
		label = strings.TrimSpace(meta.Label)
	}
	if label == "" {
		label = meta.Slug
	}
	if label == "" {
		label = "Saved Swarm"
	}
	explicitSlug := strings.TrimSpace(in.Slug)
	slug := explicitSlug
	if slug == "" {
		base := slugifySwarmLabel(label)
		cand := base
		for suffix := 2; ; suffix++ {
			var exists bool
			if personal {
				_ = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM agent_swarms WHERE org_id=$1 AND owner_user_id=$2 AND slug=$3)`, orgID, userID, cand).Scan(&exists)
			} else {
				_ = s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM agent_swarms WHERE org_id=$1 AND owner_user_id IS NULL AND slug=$2)`, orgID, cand).Scan(&exists)
			}
			if !exists {
				slug = cand
				break
			}
			tail := fmt.Sprintf("-%d", suffix)
			prefix := base
			if len(prefix)+len(tail) > maxAgentSwarmSlugLen {
				prefix = strings.TrimRight(prefix[:maxAgentSwarmSlugLen-len(tail)], "-")
			}
			cand = prefix + tail
		}
	}

	return s.CreateAgentSwarm(ctx, orgID, userID, CreateAgentSwarmInput{
		Personal:        personal,
		TeamID:          teamID,
		Label:           label,
		Slug:            slug,
		Description:     strings.TrimSpace(in.Description),
		Instructions:    meta.Instructions,
		MachinePool:     meta.MachinePool,
		NewParticipants: newParticipants,
	})
}

func (s *Store) cancelTurnTargets(orgID string, targets []turnCancelTarget) {
	if len(targets) == 0 || (s.runTurnCanceller == nil && s.runCanceller == nil) {
		return
	}
	if s.runTurnCanceller != nil {
		turnCanceller := s.runTurnCanceller
		for _, target := range targets {
			t := target
			go func() {
				cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				turnCanceller(cancelCtx, orgID, t.chatID, t.turnID)
			}()
		}
		return
	}
	canceller := s.runCanceller
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		if !crypto.IsUUID(target.chatID) {
			continue
		}
		if _, dup := seen[target.chatID]; dup {
			continue
		}
		seen[target.chatID] = struct{}{}
		chatID := target.chatID
		go func() {
			cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			canceller(cancelCtx, orgID, chatID)
		}()
	}
}

// EndDirectSwarm ends an idle direct team or personal swarm conversation.
func (s *Store) EndDirectSwarm(ctx context.Context, orgID, userID, instanceID string) error {
	if !crypto.IsUUID(instanceID) {
		return errBadRequest("Invalid swarm instance.")
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE swarm_instances i
		SET ended_at = now(), updated_at = now()
		WHERE NOT i.assigned AND i.id = $1 AND i.org_id = $2
		  AND i.ended_at IS NULL
		  AND (
			i.owner_user_id = $3
			OR (i.owner_user_id IS NULL AND EXISTS (
			  SELECT 1 FROM teams t
			  JOIN team_members m ON t.id = m.team_id
			  WHERE t.id = i.team_id AND t.org_id = $2 AND m.user_id = $3
			))
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM swarm_peers p
			WHERE p.instance_id = i.id AND (p.status = 'working' OR p.running OR p.pending_by IS NOT NULL)
		  )`,
		instanceID, orgID, userID,
	)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errConflict("not_idle", "Only an idle swarm conversation can be ended.")
	}
	notifyWorkspaceSync(ctx, s.pool, orgID, "swarms", instanceID)
	return nil
}

// EnsureTaskSwarmInstance guarantees an assigned SwarmInstance exists for
// taskID and returns its instance UUID.
func (s *Store) EnsureTaskSwarmInstance(ctx context.Context, orgID, taskID string, swarm *AgentSwarm) (string, error) {
	var instanceID string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var existing *string
		var taskSlug, taskKey string
		if err := tx.QueryRow(ctx, `
			SELECT swarm_instance_id::text, COALESCE(swarm_instance_slug, ''), COALESCE(task_key, '')
			FROM channel_tasks
			WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL
			FOR UPDATE`,
			taskID, orgID,
		).Scan(&existing, &taskSlug, &taskKey); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such task")
			}
			return err
		}
		if existing != nil && crypto.IsUUID(*existing) {
			var found bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM swarm_instances WHERE id = $1)`, *existing).Scan(&found); err != nil {
				return err
			}
			if found {
				instanceID = *existing
				return nil
			}
			instanceID = *existing
		} else {
			instanceID = crypto.UUIDv7()
			if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET swarm_instance_id = $2 WHERE id = $1 AND org_id = $3`, taskID, instanceID, orgID); err != nil {
				return err
			}
		}

		var swarmID, teamID *string
		slug := strings.TrimSpace(taskSlug)
		if slug == "" {
			slug = strings.TrimSpace(taskKey)
		}
		if slug == "" {
			slug = "swarm"
		}
		instructions := ""
		pool := ""
		label := slug
		if swarm != nil {
			sid := swarm.ID
			swarmID = &sid
			if crypto.IsUUID(swarm.TeamID) {
				tid := swarm.TeamID
				teamID = &tid
			}
			if strings.TrimSpace(swarm.Label) != "" {
				label = strings.TrimSpace(swarm.Label)
			}
			instructions = swarm.Instructions
			pool = swarm.MachinePool
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO swarm_instances(id, org_id, swarm_id, team_id, slug, label, instructions, machine_pool, task_id, assigned)
			VALUES($1, $2, $3, $4, $5, $6, $7, $8, $9, true)
			ON CONFLICT (id) DO NOTHING`,
			instanceID, orgID, swarmID, teamID, slug, label, instructions, pool, taskID,
		)
		return err
	})
	return instanceID, err
}

// WakeSwarmForTaskComment is the narrow task-to-swarm bridge hook: when a human
// posts a comment on a Task assigned to an active swarm, it records the comment
// in the linked swarm_instance_id's conversation and wakes either the
// @mentioned peers or all non-paused peers.
func (s *Store) WakeSwarmForTaskComment(ctx context.Context, orgID, taskID, callerUserID string, callerIsAdmin bool, comment TaskComment, hasExternalProfileMention bool) (string, *SwarmPost, bool) {
	if comment.AuthorUserID == nil || comment.AuthorProfileID != nil || comment.Kind != "comment" {
		return "", nil, false
	}
	var instanceID string
	var paused bool
	var endedAt *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT i.id::text, i.paused, i.ended_at
		FROM channel_tasks t
		JOIN swarm_instances i ON i.id = t.swarm_instance_id AND i.assigned
		WHERE t.id = $1 AND t.org_id = $2 AND t.deleted_at IS NULL`,
		taskID, orgID,
	).Scan(&instanceID, &paused, &endedAt)
	if err != nil || paused || endedAt != nil || !crypto.IsUUID(instanceID) {
		return "", nil, false
	}

	var created *SwarmPost
	var woken bool
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		allPeers, err := s.listAllSwarmPeersTx(ctx, tx, instanceID)
		if err != nil || len(allPeers) == 0 {
			return err
		}
		mentioned := addressedPeerHandles(comment.Body, "", allPeers)
		if len(mentioned) == 0 && hasExternalProfileMention {
			return nil
		}
		author := strings.TrimSpace(comment.AuthorLabel)
		if author == "" {
			author = "Member"
		}
		post, err := postToPeersTx(ctx, tx, instanceID, author, comment.AuthorUserID, nil, "", comment.Body, callerUserID, callerIsAdmin, false)
		if err != nil {
			return err
		}
		created = &post
		woken = true
		return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
	})
	if err != nil || !woken {
		return "", nil, false
	}
	return instanceID, created, true
}

// --- Instance-Bound MCP Operations (scoped automatically by authenticated thread) ---

func resolveActivePeerTx(ctx context.Context, tx pgx.Tx, orgID, userID, chatID, profileID string) (*ActiveSwarmPeerContext, error) {
	denied := errors.New("an active swarm member thread is required")
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(userID) || !crypto.IsUUID(chatID) || !crypto.IsUUID(profileID) {
		return nil, denied
	}
	var out ActiveSwarmPeerContext
	err := tx.QueryRow(ctx, `
		SELECT i.id::text, p.id::text, p.handle, p.profile_id::text, p.chat_id::text,
		       COALESCE(i.task_id::text, ''), i.assigned, COALESCE(i.swarm_id::text, '')
		FROM swarm_peers p
		JOIN swarm_instances i ON i.id = p.instance_id
		JOIN users u ON u.id = $2 AND u.org_id = i.org_id AND u.active
		WHERE i.org_id = $1 AND p.chat_id = $3
		  AND (
			p.profile_id = $4
			OR (p.status = 'working' AND EXISTS (
			  SELECT 1 FROM turn_commands tc
			  WHERE tc.chat_id = $3 AND tc.org_id = $1 AND tc.profile_id = $4 AND tc.status = 'running'
			))
		  )
		  AND p.status = 'working' AND NOT i.paused AND i.ended_at IS NULL
		  AND (
			(i.assigned AND EXISTS (
			  SELECT 1 FROM channel_tasks t
			  WHERE t.id = i.task_id AND t.org_id = i.org_id AND t.deleted_at IS NULL
			))
			OR (NOT i.assigned AND i.owner_user_id = u.id)
			OR (NOT i.assigned AND i.owner_user_id IS NULL AND EXISTS (
			  SELECT 1 FROM team_members tm
			  JOIN teams t ON t.id = tm.team_id
			  WHERE tm.team_id = i.team_id AND tm.user_id = u.id AND t.org_id = i.org_id
			))
		  )
		FOR SHARE OF i, p, u`,
		orgID, userID, chatID, profileID,
	).Scan(&out.InstanceID, &out.PeerID, &out.Handle, &out.ProfileID, &out.ChatID, &out.TaskID, &out.Assigned, &out.SwarmID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, denied
	}
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// PostAgentSwarmMessage posts a targeted, broadcast, or private DM message from
// an authenticated active swarm participant into its bound SwarmInstance.
func (s *Store) PostAgentSwarmMessage(ctx context.Context, orgID, userID string, isAdmin bool, chatID, profileID string, in SwarmPostInput) (string, SwarmPost, error) {
	body := strings.TrimSpace(in.Body)
	if body == "" {
		return "", SwarmPost{}, errBadRequest("body is required")
	}
	if utf8.RuneCountInString(body) > maxTaskCommentRunes {
		return "", SwarmPost{}, errBadRequest("message body is too long")
	}
	hasTargets := len(in.Recipients) > 0
	dmHandle := normalizeSwarmHandle(in.ToHandle)
	hasDM := dmHandle != ""
	modes := 0
	if hasTargets {
		modes++
	}
	if in.Broadcast {
		modes++
	}
	if hasDM {
		modes++
	}
	if modes > 1 {
		return "", SwarmPost{}, errBadRequest("Choose at most one of recipients, broadcast=true, or to_handle for a private DM.")
	}

	var instanceID string
	var created SwarmPost
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		peer, err := resolveActivePeerTx(ctx, tx, orgID, userID, chatID, profileID)
		if err != nil {
			return err
		}
		instanceID = peer.InstanceID
		allPeers, err := s.listAllSwarmPeersTx(ctx, tx, instanceID)
		if err != nil {
			return err
		}
		byHandle := make(map[string]SwarmPeer, len(allPeers))
		for _, p := range allPeers {
			byHandle[strings.ToLower(p.Handle)] = p
		}

		var addressed []string
		var recipientHandle string
		var wakeTargets []string
		if hasDM {
			target, ok := byHandle[dmHandle]
			if !ok || target.Handle == peer.Handle {
				return errBadRequest("Unknown peer handle: " + in.ToHandle)
			}
			recipientHandle = target.Handle
			addressed = []string{target.Handle}
			wakeTargets = []string{target.Handle}
		} else if hasTargets {
			seen := map[string]struct{}{}
			for _, raw := range in.Recipients {
				norm := normalizeSwarmHandle(raw)
				target, ok := byHandle[norm]
				if !ok || target.Handle == peer.Handle {
					return errBadRequest("Expected a peer handle from swarm_roster: " + raw)
				}
				if _, dup := seen[target.Handle]; dup {
					continue
				}
				seen[target.Handle] = struct{}{}
				addressed = append(addressed, target.Handle)
				wakeTargets = append(wakeTargets, target.Handle)
			}
			sort.Strings(addressed)
		} else if in.Broadcast {
			// Broadcast to all non-paused, non-retired peers except sender.
			addressed = []string{}
			for _, p := range allPeers {
				if p.Handle != peer.Handle && p.Status != SwarmStatusPaused && p.Status != SwarmStatusDone {
					wakeTargets = append(wakeTargets, p.Handle)
				}
			}
		} else {
			// Unified addressing: parse body @mentions outside code spans/fences.
			// Matched peers are addressed and woken; an unaddressed post enters
			// the shared room history quietly without waking every peer.
			targets := addressedPeerHandles(body, peer.Handle, allPeers)
			if len(targets) > 0 {
				sort.Strings(targets)
				addressed = targets
				wakeTargets = targets
			} else {
				addressed = []string{}
			}
		}

		err = tx.QueryRow(ctx, `
			INSERT INTO swarm_posts (
				instance_id, author, author_profile_id, sender_handle,
				recipient_handle, addressed_handles, human_reply, body
			) VALUES ($1, $2, $3, $4, $5, $6, false, $7)
			RETURNING id, author, author_user_id::text, author_profile_id::text, sender_handle, recipient_handle, addressed_handles, human_reply, body, created_at`,
			instanceID, "@"+peer.Handle, peer.ProfileID, peer.Handle,
			recipientHandle, addressed, body,
		).Scan(
			&created.ID, &created.Author, &created.AuthorUserID, &created.AuthorProfileID,
			&created.SenderHandle, &created.RecipientHandle, &created.AddressedHandles,
			&created.HumanReply, &created.Body, &created.CreatedAt,
		)
		if err != nil {
			return err
		}

		if len(wakeTargets) > 0 && crypto.IsUUID(userID) {
			if _, err := tx.Exec(ctx, `
				UPDATE swarm_peers
				SET pending_by = $2,
				    pending_is_admin = $3,
				    updated_at = now()
				WHERE instance_id = $1 AND handle = ANY($4) AND status NOT IN ('paused', 'done')`,
				instanceID, userID, isAdmin, wakeTargets,
			); err != nil {
				return err
			}
		}
		return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
	})
	return instanceID, created, err
}

// ReadSwarmPosts reads recent main-conversation posts and (optionally) private
// DMs involving the authenticated peer, scoped automatically to its SwarmInstance.
func (s *Store) ReadSwarmPosts(ctx context.Context, orgID, userID, chatID, profileID string, includeDMs bool, beforeID int64, limit int) ([]SwarmPost, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var out []SwarmPost
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		peer, err := resolveActivePeerTx(ctx, tx, orgID, userID, chatID, profileID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT id, author, author_user_id::text, author_profile_id::text,
			       sender_handle, recipient_handle, addressed_handles, human_reply, body, created_at
			FROM (
				SELECT id, author, author_user_id, author_profile_id,
				       sender_handle, recipient_handle, addressed_handles, human_reply, body, created_at
				FROM swarm_posts
				WHERE instance_id = $1 AND topic = ''
				  AND ($2::bigint = 0 OR id < $2)
				  AND (
					recipient_handle = ''
					OR ($4 AND recipient_handle <> '' AND (recipient_handle = $3 OR sender_handle = $3))
				  )
				ORDER BY id DESC
				LIMIT $5
			) sub
			ORDER BY id ASC`,
			peer.InstanceID, beforeID, peer.Handle, includeDMs, limit,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = make([]SwarmPost, 0)
		for rows.Next() {
			var p SwarmPost
			if err := rows.Scan(
				&p.ID, &p.Author, &p.AuthorUserID, &p.AuthorProfileID,
				&p.SenderHandle, &p.RecipientHandle, &p.AddressedHandles,
				&p.HumanReply, &p.Body, &p.CreatedAt,
			); err != nil {
				return err
			}
			out = append(out, p)
		}
		return rows.Err()
	})
	return out, err
}

// GetSwarmRosterForPeer returns the bounded peer roster for the authenticated
// participant's SwarmInstance.
func (s *Store) GetSwarmRosterForPeer(ctx context.Context, orgID, userID, chatID, profileID string, query SwarmPeerQuery) (*SwarmRosterView, error) {
	var out *SwarmRosterView
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		peer, err := resolveActivePeerTx(ctx, tx, orgID, userID, chatID, profileID)
		if err != nil {
			return err
		}
		var slug string
		var paused bool
		if err := tx.QueryRow(ctx, `SELECT slug, paused FROM swarm_instances WHERE id=$1`, peer.InstanceID).Scan(&slug, &paused); err != nil {
			return err
		}
		allPeers, err := s.listAllSwarmPeersTx(ctx, tx, peer.InstanceID)
		if err != nil {
			return err
		}
		visible, total, dormant := SelectVisibleSwarmPeers(allPeers, query.Limit, query.IncludeDormant)
		out = &SwarmRosterView{
			InstanceID:   peer.InstanceID,
			Slug:         slug,
			TaskID:       peer.TaskID,
			Paused:       paused,
			Peers:        visible,
			TotalPeers:   total,
			DormantCount: dormant,
		}
		return nil
	})
	return out, err
}

// AddSwarmPeerFromAgent adds a new peer to the authenticated participant's
// SwarmInstance (either from an existing profile ref, a pure inline custom
// peer spec, or defaulting to cloning the caller's own profile).
func (s *Store) AddSwarmPeerFromAgent(ctx context.Context, orgID, userID string, isAdmin bool, chatID, profileID string, in AddSwarmPeerInput) (string, SwarmPeer, error) {
	if strings.TrimSpace(in.Brief) == "" {
		return "", SwarmPeer{}, errBadRequest("brief is required")
	}
	if !in.hasProfileRef() && !in.hasInlineConfig() {
		in.ProfileID = profileID
	}
	if in.hasProfileRef() {
		if !isAdmin && strings.TrimSpace(userID) != "" {
			if err := s.CanUserAccessProfile(ctx, orgID, userID, isAdmin, in.ProfileID, in.ProfileSlug); err != nil {
				return "", SwarmPeer{}, err
			}
		}
		if strings.TrimSpace(profileID) != "" && in.ProfileID != profileID {
			if err := s.CanProfileInvoke(ctx, orgID, profileID, in.ProfileID, in.ProfileSlug); err != nil {
				return "", SwarmPeer{}, err
			}
		}
	}

	in.CallerUserID = userID
	in.CallerIsAdmin = isAdmin
	in.Start = true

	var instanceID string
	var created SwarmPeer
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		peer, err := resolveActivePeerTx(ctx, tx, orgID, userID, chatID, profileID)
		if err != nil {
			return err
		}
		instanceID = peer.InstanceID
		p, err := s.insertSwarmPeerTx(ctx, tx, orgID, instanceID, in)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO swarm_posts (instance_id, author, author_profile_id, sender_handle, addressed_handles, body)
			VALUES ($1, $2, $3, $4, ARRAY[$5::text], $6)`,
			instanceID, "@"+peer.Handle, peer.ProfileID, peer.Handle, p.Handle,
			"@"+p.Handle+" "+strings.TrimSpace(in.Brief),
		); err != nil {
			return err
		}
		if err := notifySwarmInstanceChanged(ctx, tx, orgID, instanceID); err != nil {
			return err
		}
		created = p
		return nil
	})
	return instanceID, created, err
}

// IsActiveAssignedTaskSwarmPeer reports whether chatID is an active peer of the
// swarm assigned to taskID (direct swarms linked via task_id without assignment
// return false so linking and assignment keep distinct access boundaries).
func (s *Store) IsActiveAssignedTaskSwarmPeer(ctx context.Context, orgID, taskID, chatID, profileID string) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(taskID) || !crypto.IsUUID(chatID) {
		return false
	}
	var ok bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM swarm_peers sp
			JOIN swarm_instances si ON si.id = sp.instance_id
			JOIN channel_tasks ct ON ct.swarm_instance_id = si.id
			WHERE si.org_id = $1::uuid
			  AND ct.id = $2::uuid
			  AND ct.deleted_at IS NULL
			  AND si.assigned = true
			  AND si.ended_at IS NULL
			  AND sp.chat_id = $3::uuid
			  AND sp.status NOT IN ('paused', 'done')
			  AND ($4 = '' OR sp.profile_id = $4::uuid)
		)`,
		orgID, taskID, chatID, strings.TrimSpace(profileID),
	).Scan(&ok)
	return err == nil && ok
}

// ValidateSwarmAdmissionTx checks that the claimed swarm peer and instance are
// still active and on the expected turn count before admitting a Turn.
func (s *Store) ValidateSwarmAdmissionTx(ctx context.Context, tx pgx.Tx, orgID, instanceID, peerID, expectedTurnCount string) error {
	if !crypto.IsUUID(instanceID) || !crypto.IsUUID(peerID) {
		return nil
	}
	var status string
	var turnCount int
	var swarmPaused bool
	err := tx.QueryRow(ctx,
		`SELECT p.status, p.turn_count, i.paused
		 FROM swarm_peers p
		 JOIN swarm_instances i ON i.id = p.instance_id
		 WHERE p.id = $1::uuid AND p.instance_id = $2::uuid AND i.org_id = $3::uuid
		   AND i.ended_at IS NULL
		 FOR UPDATE OF p`,
		peerID, instanceID, orgID,
	).Scan(&status, &turnCount, &swarmPaused)
	if errors.Is(err, pgx.ErrNoRows) {
		return errConflict("swarm_peer_inactive", "swarm peer or instance is no longer active")
	}
	if err != nil {
		return err
	}
	if swarmPaused || status != SwarmStatusWorking {
		return errConflict("swarm_peer_paused", "swarm peer is paused or stopped")
	}
	if expectedTurnCount != "" {
		if expected, pErr := strconv.Atoi(expectedTurnCount); pErr == nil && expected != turnCount {
			return errConflict("swarm_turn_superseded", "swarm turn claim superseded")
		}
	}
	return nil
}

// BindSwarmPeerChat binds an active working swarm peer to its internal execution
// chat immediately before Turn admission so live inspection and first-turn MCP
// tools resolve the peer from second zero. peerRef may be the immutable peer UUID
// or legacy handle.
func (s *Store) BindSwarmPeerChat(ctx context.Context, orgID, instanceID, profileID, peerRef, chatID string) error {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(instanceID) || !crypto.IsUUID(profileID) || !crypto.IsUUID(chatID) {
		return errForbidden("swarm peer unavailable")
	}
	var (
		tag pgconn.CommandTag
		err error
	)
	if crypto.IsUUID(peerRef) {
		tag, err = s.pool.Exec(ctx, `UPDATE swarm_peers p SET chat_id = $1, updated_at = now()
			FROM swarm_instances i
			WHERE p.instance_id = i.id AND i.id = $2::uuid AND i.org_id = $3::uuid
			  AND p.profile_id = $4::uuid AND p.id = $5::uuid
			  AND p.status = 'working' AND NOT i.paused AND i.ended_at IS NULL
			  AND (p.chat_id IS NULL OR p.chat_id = $1::uuid)`,
			chatID, instanceID, orgID, profileID, peerRef)
	} else {
		tag, err = s.pool.Exec(ctx, `UPDATE swarm_peers p SET chat_id = $1, updated_at = now()
			FROM swarm_instances i
			WHERE p.instance_id = i.id AND i.id = $2::uuid AND i.org_id = $3::uuid
			  AND p.profile_id = $4::uuid AND p.handle = $5
			  AND p.status = 'working' AND NOT i.paused AND i.ended_at IS NULL
			  AND (p.chat_id IS NULL OR p.chat_id = $1::uuid)`,
			chatID, instanceID, orgID, profileID, peerRef)
	}
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errForbidden("swarm peer unavailable")
	}
	return nil
}

// ClearSwarmPeerAdmissionPending marks a claimed swarm peer's Turn as durably
// admitted and advances its consumed post watermark only after admission succeeds.
func (s *Store) ClearSwarmPeerAdmissionPending(ctx context.Context, peerID string, consumedSeq int64) error {
	if s == nil || s.pool == nil || !crypto.IsUUID(peerID) {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE swarm_peers
		SET admission_pending = FALSE,
		    consumed = GREATEST(consumed, $2)
		WHERE id = $1::uuid`,
		peerID, consumedSeq,
	)
	return err
}

// IsPersonalSwarmRun reports whether an external-harness turn belongs to an
// active personal swarm owned by userID in orgID. Used to route personal swarm
// execution onto the owner's connected personal machines while keeping org/team
// headless runs strictly on org machines.
func (s *Store) IsPersonalSwarmRun(ctx context.Context, orgID, userID, instanceID, chatID string) bool {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(userID) {
		return false
	}
	var ok bool
	if crypto.IsUUID(chatID) {
		if err := s.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM swarm_peers p
				JOIN swarm_instances i ON i.id = p.instance_id
				WHERE i.org_id = $1::uuid
				  AND i.owner_user_id = $2::uuid
				  AND NOT i.assigned
				  AND i.ended_at IS NULL
				  AND p.chat_id = $3::uuid
			)`,
			orgID, userID, chatID,
		).Scan(&ok); err == nil && ok {
			return true
		}
	}
	if crypto.IsUUID(instanceID) {
		if err := s.pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM swarm_instances i
				WHERE i.id = $1::uuid
				  AND i.org_id = $2::uuid
				  AND i.owner_user_id = $3::uuid
				  AND NOT i.assigned
				  AND i.ended_at IS NULL
			)`,
			instanceID, orgID, userID,
		).Scan(&ok); err == nil && ok {
			return true
		}
	}
	return false
}

// BindSwarmPeerMachine records the Machine executing a swarm peer's
// external-harness session so SwarmMonitor can probe live runner telemetry.
func (s *Store) BindSwarmPeerMachine(ctx context.Context, orgID, peerID, chatID, machineID string) {
	if s == nil || s.pool == nil || !crypto.IsUUID(orgID) || strings.TrimSpace(machineID) == "" {
		return
	}
	machineID = strings.TrimSpace(machineID)
	if crypto.IsUUID(peerID) {
		_, _ = s.pool.Exec(ctx,
			`UPDATE swarm_peers p SET machine_id = $2, updated_at = now()
			 FROM swarm_instances i
			 WHERE p.instance_id = i.id AND p.id = $1::uuid AND i.org_id = $3::uuid`,
			peerID, machineID, orgID,
		)
		return
	}
	if crypto.IsUUID(chatID) {
		_, _ = s.pool.Exec(ctx,
			`UPDATE swarm_peers p SET machine_id = $2, updated_at = now()
			 FROM swarm_instances i
			 WHERE p.instance_id = i.id AND p.chat_id = $1::uuid AND i.org_id = $3::uuid`,
			chatID, machineID, orgID,
		)
	}
}

// MarkSwarmPeerFailedIfWorking atomically marks a working peer failed if it is
// still on expectedTurnCount (used by SwarmMonitor liveness probes).
func (s *Store) MarkSwarmPeerFailedIfWorking(ctx context.Context, orgID, instanceID, peerID string, expectedTurnCount int, reason string) (bool, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "Turn failed"
	}
	var updated bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE swarm_peers p
			SET status = 'failed',
			    running = false,
			    last_failed = true,
			    turn_started_at = NULL,
			    status_reason = $4,
			    admission_pending = false,
			    pending_by = NULL,
			    pending_note = '',
			    last_activity_at = now(),
			    updated_at = now()
			FROM swarm_instances i
			WHERE p.instance_id = i.id AND i.org_id = $1 AND p.instance_id = $2
			  AND p.id = $3 AND p.status = 'working' AND p.turn_count = $5`,
			orgID, instanceID, peerID, reason, expectedTurnCount,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		updated = true
		return notifySwarmInstanceChanged(ctx, tx, orgID, instanceID)
	})
	return updated, err
}

// cancelSwarmInstanceRuns cancels active turns belonging to any peer of
// instanceID (used when deleting or reassigning a task).
func (s *Store) cancelSwarmInstanceRuns(orgID, instanceID string) {
	if s == nil || s.pool == nil || !crypto.IsUUID(instanceID) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := s.pool.Query(ctx, `
		SELECT tc.chat_id::text, tc.id::text
		FROM turn_commands tc
		WHERE tc.org_id = $1::uuid
		  AND tc.status IN ('pending', 'submitted', 'running') AND tc.finished_at IS NULL
		  AND tc.chat_id IN (SELECT chat_id FROM swarm_peers WHERE instance_id = $2::uuid AND chat_id IS NOT NULL)`,
		orgID, instanceID,
	)
	if err != nil {
		return
	}
	var targets []turnCancelTarget
	for rows.Next() {
		var cid, tid string
		if sErr := rows.Scan(&cid, &tid); sErr == nil && crypto.IsUUID(cid) && crypto.IsUUID(tid) {
			targets = append(targets, turnCancelTarget{chatID: cid, turnID: tid})
		}
	}
	rows.Close()
	s.cancelTurnTargets(orgID, targets)
}

// stripMarkdownCode removes fenced code blocks (```...```) and inline code spans (`...`)
// from body so quoted @handles in narrative text or logs do not trigger mention wakeups.
func stripMarkdownCode(body string) string {
	if !strings.ContainsRune(body, '`') {
		return body
	}
	var b strings.Builder
	b.Grow(len(body))
	n := len(body)
	for i := 0; i < n; {
		if body[i] != '`' {
			b.WriteByte(body[i])
			i++
			continue
		}
		ticks := 0
		for i+ticks < n && body[i+ticks] == '`' {
			ticks++
		}
		if ticks >= 3 {
			j := i + ticks
			closed := false
			for j < n {
				if body[j] != '`' {
					j++
					continue
				}
				closeTicks := 0
				for j+closeTicks < n && body[j+closeTicks] == '`' {
					closeTicks++
				}
				if closeTicks >= ticks {
					b.WriteByte(' ')
					i = j + closeTicks
					closed = true
					break
				}
				j += closeTicks
			}
			if !closed {
				b.WriteByte(' ')
				break
			}
			continue
		}
		j := i + ticks
		closed := false
		for j < n {
			if body[j] != '`' {
				j++
				continue
			}
			closeTicks := 0
			for j+closeTicks < n && body[j+closeTicks] == '`' {
				closeTicks++
			}
			if closeTicks == ticks {
				b.WriteByte(' ')
				i = j + closeTicks
				closed = true
				break
			}
			j += closeTicks
		}
		if !closed {
			b.WriteString(body[i : i+ticks])
			i += ticks
		}
	}
	return b.String()
}

func addressedPeerHandles(body, sender string, peers []SwarmPeer) []string {
	stripped := stripMarkdownCode(body)
	if !strings.Contains(stripped, "@") || len(peers) == 0 {
		return nil
	}
	var handles []string
	seen := map[string]struct{}{}
	for _, p := range peers {
		if strings.EqualFold(sender, p.Handle) {
			continue
		}
		if _, dup := seen[p.Handle]; dup {
			continue
		}
		if bodyMentionsToken(stripped, p.Handle) {
			seen[p.Handle] = struct{}{}
			handles = append(handles, p.Handle)
		}
	}
	return handles
}
