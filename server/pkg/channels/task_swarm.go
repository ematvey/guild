package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	SwarmRoleWorker = "worker"

	SwarmStatusIdle    = "idle"
	SwarmStatusWorking = "working"
	SwarmStatusPaused  = "paused"
	SwarmStatusDone    = "done"
	SwarmStatusFailed  = "failed"

	maxSwarmThreadTitleRunes  = 160
	swarmThreadTitleSeparator = " · "
)

var (
	reSwarmHandleInvalid     = regexp.MustCompile(`[^a-z0-9_-]+`)
	pendingSwarmThreadTitles sync.Map // map[memberID string]string
)

// TaskSwarmMember is one agent in a Task's Swarm Roster.
type TaskSwarmMember struct {
	Steering              string     `json:"-"`
	OutputContract        string     `json:"-"`
	DecisionAnswer        string     `json:"-"`
	DestinationMachine    string     `json:"-"`
	WorktreeBase          string     `json:"worktree_base,omitempty"`
	SupervisorID          string     `json:"supervisor_id,omitempty"`
	DelegationID          string     `json:"delegation_id,omitempty"`
	ID                    string     `json:"id"`
	OrgID                 string     `json:"org_id,omitempty"`
	TaskID                string     `json:"task_id"`
	ProfileID             string     `json:"profile_id"`
	ProfileSlug           string     `json:"profile_slug"`
	ProfileLabel          string     `json:"profile_label"`
	Handle                string     `json:"handle"`
	ThreadTitle           string     `json:"thread_title,omitempty"`
	Role                  string     `json:"role"`
	Status                string     `json:"status"`
	ChatID                *string    `json:"chat_id"`
	Brief                 string     `json:"brief"`
	ModelOverride         string     `json:"model_override"`
	ModelRoute            string     `json:"model_route"`
	RuntimeKind           string     `json:"runtime_kind"`
	Harness               string     `json:"harness"`
	MachineID             string     `json:"machine_id"`
	TurnCount             int        `json:"turn_count"`
	TurnStartedAt         *time.Time `json:"turn_started_at,omitempty"`
	StatusReason          string     `json:"status_reason,omitempty"`
	CurrentFocus          string     `json:"current_focus,omitempty"`
	PendingWakeup         bool       `json:"pending_wakeup,omitempty"`
	PendingWakeupNote     string     `json:"-"`
	LastConsumedMessageAt *time.Time `json:"last_consumed_message_at,omitempty"`
	LastActivityAt        time.Time  `json:"last_activity_at"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

// TaskSwarmState is the full Swarm Roster + controls snapshot for a Task.
type TaskSwarmState struct {
	Workspace  json.RawMessage   `json:"workspace,omitempty"`
	WorkItems  json.RawMessage   `json:"work_items"`
	Artifacts  json.RawMessage   `json:"artifacts"`
	Review     json.RawMessage   `json:"review,omitempty"`
	TaskID     string            `json:"task_id"`
	Paused     bool              `json:"paused"`
	MaxTurns   int               `json:"max_turns"` // Deprecated: ignored on input, always zero on output.
	TotalTurns int               `json:"total_turns"`
	DMCount    int               `json:"dm_count"`
	Messages   []TaskComment     `json:"messages"`
	Members    []TaskSwarmMember `json:"members"`
}

// AddSwarmMemberInput describes a participant being added to a Task's Swarm Roster.
type AddSwarmMemberInput struct {
	Persistent         bool `json:"-"`
	initialTeam        *AgentSwarm
	initialIDs         *[]string
	SourceAssignment   string          `json:"-"`
	DestinationMachine string          `json:"-"`
	WorktreeBase       string          `json:"-"`
	SupervisorID       string          `json:"-"`
	OutputSchema       json.RawMessage `json:"-"`
	CallerUserID       string          `json:"-"`
	CallerIsAdmin      bool            `json:"-"`
	ProfileID          string          `json:"profile_id"`
	ProfileSlug        string          `json:"profile_slug"`
	Handle             string          `json:"handle"`
	Title              string          `json:"title"`
	Role               string          `json:"role"`
	Brief              string          `json:"brief"`
	ModelOverride      string          `json:"model_override"`
	MachineID          string          `json:"machine_id"`
	Harness            string          `json:"harness"`
	ChatID             string          `json:"chat_id"`
}

const taskSwarmMemberSelect = `
	m.id::text,
	m.org_id::text,
	m.task_id::text,
	m.profile_id::text,
	COALESCE(p.slug, ''),
	COALESCE(NULLIF(p.label, ''), p.slug, ''),
	m.handle,
	m.role,
	m.status,
	m.chat_id::text,
	m.brief,
	m.model_override,
	COALESCE(p.model_route, ''),
	COALESCE(p.runtime_kind, 'guild'),
	COALESCE(NULLIF(m.harness, ''), p.external_harness, ''),
	COALESCE(NULLIF(m.machine_id, ''), (SELECT ces.machine_id FROM chat_external_sessions ces WHERE ces.chat_id = m.chat_id), ''),
	m.turn_count,
	m.turn_started_at,
	COALESCE(m.status_reason, ''),
	COALESCE((SELECT w.title FROM swarm_work w WHERE w.owner_id = m.id AND w.result IS NULL ORDER BY w.updated_at DESC LIMIT 1), ''),
	COALESCE(m.pending_wakeup, false),
	COALESCE(m.pending_wakeup_note, ''),
	m.last_consumed_message_at,
	m.last_activity_at,
	m.created_at,
	m.updated_at,
 COALESCE((SELECT destination_machine FROM swarm_delegations WHERE worker_id=m.id AND outcome IS NULL),''),
 m.worktree_base,COALESCE(m.supervisor_id::text,''),
 COALESCE((SELECT id::text FROM swarm_delegations WHERE worker_id=m.id AND outcome IS NULL),'')
`

const taskSwarmMemberWithTitleSelect = taskSwarmMemberSelect + `,
	COALESCE((SELECT c.title FROM chats c WHERE c.id = m.chat_id), '')
`

func normalizeSwarmThreadTitle(raw string) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if utf8.RuneCountInString(s) > maxSwarmThreadTitleRunes {
		runes := []rune(s)
		s = strings.TrimSpace(string(runes[:maxSwarmThreadTitleRunes]))
	}
	return s
}

func extractSwarmThreadTitle(chatTitle string) string {
	idx := strings.Index(chatTitle, swarmThreadTitleSeparator)
	if idx <= 0 {
		return ""
	}
	return strings.TrimSpace(chatTitle[idx+len(swarmThreadTitleSeparator):])
}

func formatSwarmChatTitle(handle, threadTitle string) string {
	title := normalizeSwarmThreadTitle(threadTitle)
	h := strings.TrimSpace(handle)
	if title == "" {
		return h
	}
	if h == "" || strings.EqualFold(h, title) {
		return title
	}
	return h + swarmThreadTitleSeparator + title
}

func scanTaskSwarmMember(row pgx.Row) (TaskSwarmMember, error) {
	var m TaskSwarmMember
	var chatTitle string
	err := row.Scan(
		&m.ID,
		&m.OrgID,
		&m.TaskID,
		&m.ProfileID,
		&m.ProfileSlug,
		&m.ProfileLabel,
		&m.Handle,
		&m.Role,
		&m.Status,
		&m.ChatID,
		&m.Brief,
		&m.ModelOverride,
		&m.ModelRoute,
		&m.RuntimeKind,
		&m.Harness,
		&m.MachineID,
		&m.TurnCount,
		&m.TurnStartedAt,
		&m.StatusReason,
		&m.CurrentFocus,
		&m.PendingWakeup,
		&m.PendingWakeupNote,
		&m.LastConsumedMessageAt,
		&m.LastActivityAt,
		&m.CreatedAt,
		&m.UpdatedAt,
		&m.DestinationMachine, &m.WorktreeBase, &m.SupervisorID, &m.DelegationID,
		&chatTitle,
	)
	if err == nil {
		m.ThreadTitle = extractSwarmThreadTitle(chatTitle)
		if m.ThreadTitle == "" {
			if pending, ok := pendingSwarmThreadTitles.Load(m.ID); ok {
				if s, ok := pending.(string); ok {
					m.ThreadTitle = s
				}
			}
		}
	}
	return m, err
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

func isValidSwarmRole(role string) bool {
	return role == SwarmRoleWorker
}

func isValidSwarmStatus(status string) bool {
	switch status {
	case SwarmStatusIdle, SwarmStatusWorking, SwarmStatusPaused, SwarmStatusDone, SwarmStatusFailed:
		return true
	default:
		return false
	}
}

// GetTaskSwarm returns the Swarm Roster and state for taskID after verifying read access.
func (s *Store) GetTaskSwarm(ctx context.Context, orgID, userID string, isAdmin bool, taskID string) (TaskSwarmState, error) {
	task, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID)
	if err != nil {
		return TaskSwarmState{}, err
	}
	state, err := s.GetTaskSwarmInternal(ctx, orgID, taskID)
	if err != nil {
		return TaskSwarmState{}, err
	}
	if err := s.pool.QueryRow(ctx, "SELECT (SELECT workspace FROM swarm_workspace WHERE task_id=$1 AND assigned)", taskID).Scan(&state.Workspace); err != nil {
		return TaskSwarmState{}, err
	}
	state.Messages, err = s.listPublicTaskPosts(ctx, orgID, taskID, true)
	if err != nil {
		return TaskSwarmState{}, err
	}
	for i := range state.Messages {
		msg := &state.Messages[i]
		if msg.Metadata["swarm_targets"] == nil && msg.Metadata["swarm_broadcast"] != true {
			msg.AddressedHandles = addressedHandles(msg.Body, msg.SenderHandle, state.Members)
		}
	}
	if s.CheckTaskWritePermission(ctx, orgID, userID, isAdmin, task) == nil {
		if err := s.loadSwarmReview(ctx, orgID, taskID, userID, &state); err != nil {
			return TaskSwarmState{}, err
		}
	}
	return state, nil
}

// GetTaskSwarmInternal returns the Swarm Roster and state for taskID without user ACL checks
// (for internal agent dispatch and MCP tools that already authorized the task).
func (s *Store) GetTaskSwarmInternal(ctx context.Context, orgID, taskID string) (TaskSwarmState, error) {
	state := TaskSwarmState{
		TaskID:  taskID,
		Members: make([]TaskSwarmMember, 0),
	}
	if err := s.pool.QueryRow(ctx,
		`SELECT swarm_paused, `+workSnapshotSQL+`, `+artifactSnapshotSQL+`
		 FROM channel_tasks
		 WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL`,
		taskID, orgID,
	).Scan(&state.Paused, &state.WorkItems, &state.Artifacts); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return TaskSwarmState{}, errNotFound("no such task")
		}
		return TaskSwarmState{}, err
	}

	_ = s.pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM channel_task_comments
		 WHERE org_id = $1 AND task_id = $2 AND recipient_member_id IS NOT NULL`,
		orgID, taskID,
	).Scan(&state.DMCount)

	rows, err := s.pool.Query(ctx,
		`SELECT `+taskSwarmMemberWithTitleSelect+`
		 FROM task_swarm_members m
		 LEFT JOIN profiles p ON p.id = m.profile_id
		 WHERE m.org_id = $1 AND m.task_id = $2
		 ORDER BY m.created_at ASC, m.id ASC`,
		orgID, taskID,
	)
	if err != nil {
		return TaskSwarmState{}, err
	}
	defer rows.Close()

	for rows.Next() {
		m, err := scanTaskSwarmMember(rows)
		if err != nil {
			return TaskSwarmState{}, err
		}
		state.TotalTurns += m.TurnCount
		state.Members = append(state.Members, m)
	}
	return state, rows.Err()
}

// LookupSwarmMemberByHandle finds a swarm member on taskID by handle (case-insensitive, optional leading @).
func (s *Store) LookupSwarmMemberByHandle(ctx context.Context, orgID, taskID, handle string) (*TaskSwarmMember, error) {
	norm := normalizeSwarmHandle(handle)
	if norm == "" {
		return nil, nil
	}
	m, err := scanTaskSwarmMember(s.pool.QueryRow(ctx,
		`SELECT `+taskSwarmMemberWithTitleSelect+`
		 FROM task_swarm_members m
		 LEFT JOIN profiles p ON p.id = m.profile_id
		 WHERE m.org_id = $1 AND m.task_id = $2 AND lower(m.handle) = $3`,
		orgID, taskID, norm,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// LookupSwarmMemberByID finds a swarm member on taskID by member UUID.
func (s *Store) LookupSwarmMemberByID(ctx context.Context, orgID, taskID, memberID string) (*TaskSwarmMember, error) {
	if !crypto.IsUUID(memberID) {
		return nil, nil
	}
	m, err := scanTaskSwarmMember(s.pool.QueryRow(ctx,
		`SELECT `+taskSwarmMemberWithTitleSelect+`
		 FROM task_swarm_members m
		 LEFT JOIN profiles p ON p.id = m.profile_id
		 WHERE m.org_id = $1 AND m.task_id = $2 AND m.id = $3`,
		orgID, taskID, memberID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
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

// LookupSwarmMemberByTaskAndChatID resolves a swarm member within taskID from
// its inner execution chat_id. Scoping by task_id is required because a
// singleton profile's chat_id may be bound across multiple tasks.
func (s *Store) LookupSwarmMemberByTaskAndChatID(ctx context.Context, orgID, taskID, chatID string) (*TaskSwarmMember, error) {
	if !crypto.IsUUID(taskID) || !crypto.IsUUID(chatID) {
		return nil, nil
	}
	m, err := scanTaskSwarmMember(s.pool.QueryRow(ctx,
		`SELECT `+taskSwarmMemberWithTitleSelect+`
		 FROM task_swarm_members m
		 LEFT JOIN profiles p ON p.id = m.profile_id
		 WHERE m.org_id = $1 AND m.task_id = $2 AND m.chat_id = $3
		 ORDER BY m.updated_at DESC
		 LIMIT 1`,
		orgID, taskID, chatID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// LookupSwarmMemberByChatID resolves a swarm member from its inner execution chat_id.
func (s *Store) LookupSwarmMemberByChatID(ctx context.Context, orgID, chatID string) (*TaskSwarmMember, error) {
	if !crypto.IsUUID(chatID) {
		return nil, nil
	}
	m, err := scanTaskSwarmMember(s.pool.QueryRow(ctx,
		`SELECT `+taskSwarmMemberWithTitleSelect+`
		 FROM task_swarm_members m
		 LEFT JOIN profiles p ON p.id = m.profile_id
		 WHERE m.org_id = $1 AND m.chat_id = $2
		 ORDER BY m.updated_at DESC
		 LIMIT 1`,
		orgID, chatID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// lookupIndividual returns the individual executor of taskID, if one is registered.
func (s *Store) lookupIndividual(ctx context.Context, orgID, taskID, profileID string) (*TaskSwarmMember, error) {
	m, err := scanTaskSwarmMember(s.pool.QueryRow(ctx,
		`SELECT `+taskSwarmMemberWithTitleSelect+`
		 FROM task_swarm_members m
		 LEFT JOIN profiles p ON p.id = m.profile_id
		 WHERE m.org_id = $1 AND m.task_id = $2 AND m.profile_id=$3 AND m.supervisor_id IS NULL
		 ORDER BY m.created_at ASC, m.id ASC
		 LIMIT 1`,
		orgID, taskID, profileID,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// AddSwarmMember adds a participant to taskID's Swarm Roster, auto-assigning a unique handle
// (e.g. "<slug>-1", "<slug>-2") when handle is omitted or collides, and notifies live subscribers.
func (s *Store) AddSwarmMember(ctx context.Context, orgID, taskID string, in AddSwarmMemberInput) (TaskSwarmMember, error) {
	if in.OutputSchema != nil {
		if _, err := compileOutput(in.OutputSchema); err != nil {
			return TaskSwarmMember{}, err
		}
	}
	role := strings.ToLower(strings.TrimSpace(in.Role))
	if role == "" {
		role = SwarmRoleWorker
	}
	if !isValidSwarmRole(role) {
		return TaskSwarmMember{}, errBadRequest("invalid swarm role")
	}

	prof, err := s.LookupProfile(ctx, orgID, in.ProfileID, in.ProfileSlug)
	if err != nil {
		return TaskSwarmMember{}, err
	}
	if prof == nil {
		return TaskSwarmMember{}, errNotFound("no such agent profile")
	}

	baseHandle := normalizeSwarmHandle(in.Handle)
	if baseHandle == "" {
		baseHandle = normalizeSwarmHandle(prof.Slug)
	}
	if baseHandle == "" {
		baseHandle = role
	}

	var chatIDPtr *string
	if cid := strings.TrimSpace(in.ChatID); cid != "" && crypto.IsUUID(cid) {
		chatIDPtr = &cid
	}
	threadTitle := normalizeSwarmThreadTitle(in.Title)

	var created TaskSwarmMember
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channelID, projectID *string
		if err := tx.QueryRow(ctx,
			`SELECT channel_id::text, project_id::text
			 FROM channel_tasks
			 WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL
			 FOR UPDATE`,
			taskID, orgID,
		).Scan(&channelID, &projectID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such task")
			}
			return err
		}

		var validProfile bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
   SELECT FROM profiles p WHERE p.org_id=$1 AND p.id=$2 AND (
    p.swarm_id IS NULL OR EXISTS (
     SELECT FROM channel_tasks t JOIN agent_swarms sw ON sw.id=p.swarm_id
     WHERE t.id=$3 AND t.assignee_type='swarm' AND t.assignee_id=sw.id AND p.id=ANY(sw.participant_profile_ids)
    )))`, orgID, prof.ID, taskID).Scan(&validProfile); err != nil {
			return err
		}
		if !validProfile {
			return errBadRequest("Participant does not belong to this task's swarm.")
		}
		if in.initialTeam != nil {
			if len(in.initialTeam.Participants) != len(in.initialTeam.ParticipantProfileIDs) {
				return errBadRequest("missing swarm participant profile")
			}
			var current bool
			if err := tx.QueryRow(ctx, `SELECT coalesce(assignee_type='swarm' AND assignee_id::text=$2,false) AND NOT EXISTS (SELECT 1 FROM task_swarm_members WHERE task_id=$1 AND supervisor_id IS NULL) FROM channel_tasks WHERE id=$1`, taskID, in.initialTeam.ID).Scan(&current); err != nil {
				return err
			}
			if !current {
				return errBadRequest("task roster already started or reassigned")
			}
		}
		// Pick a unique handle within the task without an arbitrary ceiling.
		rows, qErr := tx.Query(ctx,
			`SELECT lower(handle) FROM task_swarm_members WHERE task_id = $1`,
			taskID,
		)
		if qErr != nil {
			return qErr
		}
		used := make(map[string]struct{})
		for rows.Next() {
			var h string
			if scanErr := rows.Scan(&h); scanErr != nil {
				rows.Close()
				return scanErr
			}
			used[h] = struct{}{}
		}
		rows.Close()
		if rowsErr := rows.Err(); rowsErr != nil {
			return rowsErr
		}
		allocate := func(base string, explicit bool) string {
			start := 1
			if explicit {
				start = 2
				if _, taken := used[base]; !taken {
					used[base] = struct{}{}
					return base
				}
			}
			for n := start; ; n++ {
				suffix := fmt.Sprintf("-%d", n)
				prefix := base
				if len(prefix)+len(suffix) > 48 {
					prefix = strings.TrimRight(prefix[:48-len(suffix)], "-")
				}
				candidate := prefix + suffix
				if _, exists := used[candidate]; !exists {
					used[candidate] = struct{}{}
					return candidate
				}
			}
		}
		handle := allocate(baseHandle, normalizeSwarmHandle(in.Handle) != "")
		if in.WorktreeBase != "" || in.DestinationMachine != "" {
			var external bool
			if err := tx.QueryRow(ctx, `SELECT runtime_kind='external_harness' FROM profiles WHERE org_id=$1 AND id=$2`, orgID, prof.ID).Scan(&external); err != nil {
				return err
			}
			if !external {
				return errBadRequest("workspace selection requires an external harness")
			}
		}
		if in.SupervisorID != "" {
			var allowed bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_swarm_members m JOIN channel_tasks t ON t.id=m.task_id
 WHERE m.org_id=$1 AND m.task_id=$2 AND m.id=$3 AND m.status IN ('working','idle')
 AND NOT t.swarm_paused
 AND (t.assignee_type IS DISTINCT FROM 'swarm' OR EXISTS(SELECT 1 FROM agent_swarms a WHERE a.id=t.assignee_id AND a.org_id=t.org_id AND $4=ANY(a.participant_profile_ids))))`, orgID, taskID, in.SupervisorID, prof.ID).Scan(&allowed); err != nil {
				return err
			}
			if !allowed {
				return errBadRequest("inactive supervisor or profile outside swarm participants")
			}
		}
		if in.SourceAssignment != "" {
			var snapshot bool
			if err := tx.QueryRow(ctx, `SELECT true FROM swarm_delegations WHERE org_id=$1 AND task_id=$2 AND supervisor_id=$3 AND id=$4 AND outcome='completed'`, orgID, taskID, in.SupervisorID, in.SourceAssignment).Scan(&snapshot); err != nil {
				return errBadRequest("source must be a completed assignment you supervised on this task")
			}
			in.Brief += "\nRead the prior assignment result in source_result via task_swarm_assignment."
		}
		// A member can admit a peer without becoming its supervisor.
		supervisorID := in.SupervisorID
		if in.Persistent {
			supervisorID = ""
		}
		memberID := crypto.UUIDv7()
		_, err := tx.Exec(ctx,
			`INSERT INTO task_swarm_members (
				id, org_id, task_id, profile_id, handle, role, status, chat_id,
				brief, model_override, machine_id, harness, supervisor_id,worktree_base
			) VALUES ($1, $2, $3, $4, $5, $6, 'idle', $7, $8, $9, $10, $11,NULLIF($12,'')::uuid,$13)`,
			memberID, orgID, taskID, prof.ID, handle, role, chatIDPtr,
			strings.TrimSpace(in.Brief),
			strings.TrimSpace(in.ModelOverride),
			strings.TrimSpace(in.MachineID),
			strings.TrimSpace(in.Harness), supervisorID, in.WorktreeBase,
		)
		if err != nil {
			return err
		}

		if in.initialTeam != nil {
			if _, err := tx.Exec(ctx, "UPDATE channel_tasks SET status='in_progress' WHERE id=$1 AND status='queued'", taskID); err != nil {
				return err
			}
			*in.initialIDs = append(*in.initialIDs, memberID)
			for _, participant := range in.initialTeam.Participants[1:] {
				id := crypto.UUIDv7()
				peerHandle := allocate(normalizeSwarmHandle(participant.Slug), false)
				if _, err := tx.Exec(ctx, `INSERT INTO task_swarm_members(id,org_id,task_id,profile_id,handle,role,status,brief) VALUES($1,$2,$3,$4,$5,'worker','idle',$6)`, id, orgID, taskID, participant.ID, peerHandle, in.initialTeam.Instructions); err != nil {
					return err
				}
				*in.initialIDs = append(*in.initialIDs, id)
			}
		}
		if supervisorID != "" {
			if _, err := tx.Exec(ctx, `INSERT INTO swarm_delegations(org_id,task_id,supervisor_id,worker_id,brief,output_schema,source_assignment,destination_machine,caller_user_id,caller_is_admin) VALUES($1,$2,$3,$4,$5,$6,NULLIF($7,'')::uuid,$8,NULLIF($9,'')::uuid,$10)`, orgID, taskID, in.SupervisorID, memberID, in.Brief, in.OutputSchema, in.SourceAssignment, in.DestinationMachine, strings.TrimSpace(in.CallerUserID), in.CallerIsAdmin); err != nil {
				return err
			}
		}
		if chatIDPtr != nil && threadTitle != "" {
			combined := formatSwarmChatTitle(handle, threadTitle)
			if _, err := tx.Exec(ctx,
				setSwarmChatTitleSQL,
				*chatIDPtr, orgID, combined, threadTitle, swarmThreadTitleSeparator,
			); err != nil {
				return err
			}
		}

		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET updated_at = now() WHERE id = $1 AND org_id = $2`, taskID, orgID); err != nil {
			return err
		}

		m, err := scanTaskSwarmMember(tx.QueryRow(ctx,
			`SELECT `+taskSwarmMemberWithTitleSelect+`
			 FROM task_swarm_members m
			 LEFT JOIN profiles p ON p.id = m.profile_id
			 WHERE m.id = $1`,
			memberID,
		))
		if err != nil {
			return err
		}
		if err := notifyTasksChanged(ctx, tx, orgID, channelID, projectID, taskID); err != nil {
			return err
		}
		created = m
		return nil
	})
	if err != nil {
		return TaskSwarmMember{}, err
	}
	if threadTitle != "" {
		if created.ChatID == nil {
			pendingSwarmThreadTitles.Store(created.ID, threadTitle)
		}
		created.ThreadTitle = threadTitle
	}
	return created, nil
}

const setSwarmChatTitleSQL = `UPDATE chats
		 SET title = CASE
		       WHEN COALESCE(title, '') = '' THEN $3
		       WHEN position($5 in title) > 0 THEN split_part(title, $5, 1) || $5 || $4
		       WHEN lower(title) = lower($4) THEN $3
		       ELSE title || $5 || $4
		     END
		 WHERE id = $1 AND org_id = $2`

// SetSwarmChatThreadTitle stores a spawner-provided thread title alongside the
// worker's task-local handle on chats.title so thread provenance headers
// can display both the handle and the distinct subtitle.
func (s *Store) SetSwarmChatThreadTitle(ctx context.Context, orgID, chatID, memberID, handle, threadTitle string) error {
	title := normalizeSwarmThreadTitle(threadTitle)
	if title == "" || !crypto.IsUUID(chatID) {
		return nil
	}
	combined := formatSwarmChatTitle(handle, title)
	_, err := s.pool.Exec(ctx,
		setSwarmChatTitleSQL,
		chatID, orgID, combined, title, swarmThreadTitleSeparator,
	)
	if err == nil && memberID != "" {
		pendingSwarmThreadTitles.Delete(memberID)
	}
	return err
}

// EnsureIndividual returns or registers the individual executor.
func (s *Store) EnsureIndividual(ctx context.Context, orgID, taskID, profileID, chatID string) (TaskSwarmMember, error) {
	if existing, err := s.lookupIndividual(ctx, orgID, taskID, profileID); err == nil && existing != nil {
		if chatID != "" && crypto.IsUUID(chatID) && (existing.ChatID == nil || *existing.ChatID != chatID) {
			if updated, uerr := s.UpdateSwarmMemberState(ctx, orgID, taskID, existing.ID, "", chatID, false); uerr == nil {
				return updated, nil
			}
		}
		return *existing, nil
	}
	return s.AddSwarmMember(ctx, orgID, taskID, AddSwarmMemberInput{
		ProfileID: profileID,
		Role:      SwarmRoleWorker,
		ChatID:    chatID,
	})
}

// ClaimSwarmMemberForTurn atomically transitions a non-working, non-paused, non-done
// swarm member to 'working', increments turn_count, and clears pending_wakeup.
// Returns (member, true, nil) if claimed, or (nil, false, nil) if already working/paused/done.
func (s *Store) ClaimSwarmMemberForTurn(ctx context.Context, orgID, taskID, memberID string) (*TaskSwarmMember, bool, error) {
	return s.ClaimSwarmMemberForTurnWithCaller(ctx, orgID, taskID, memberID, "", false)
}

// ClaimSwarmMemberForTurnWithCaller atomically transitions a swarm member to
// 'working' while persisting the invoking caller's identity on the claim so
// restart recovery retries under the same principal.
func (s *Store) ClaimSwarmMemberForTurnWithCaller(ctx context.Context, orgID, taskID, memberID, callerUserID string, callerIsAdmin bool) (*TaskSwarmMember, bool, error) {
	return s.claimMemberTurn(ctx, orgID, taskID, memberID, callerUserID, callerIsAdmin, nil)
}

func (s *Store) claimMemberTurn(ctx context.Context, orgID, taskID, memberID, callerUserID string, callerIsAdmin bool, requestAt *time.Time) (*TaskSwarmMember, bool, error) {
	caller := strings.TrimSpace(callerUserID)
	if !crypto.IsUUID(caller) {
		caller = ""
		callerIsAdmin = false
	}
	var claimed *TaskSwarmMember
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channelID, projectID *string
		var swarmPaused bool

		if err := tx.QueryRow(ctx,
			`SELECT channel_id::text, project_id::text, swarm_paused
			 FROM channel_tasks
			 WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL FOR UPDATE`,
			taskID, orgID,
		).Scan(&channelID, &projectID, &swarmPaused); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such task")
			}
			return err
		}
		if swarmPaused {
			return nil
		}

		tag, err := tx.Exec(ctx,
			`UPDATE task_swarm_members
			 SET status = 'working',
			     turn_count = turn_count + 1,
			     turn_started_at = now(),
			     status_reason = '',
			     admission_pending = TRUE,
			     active_caller_user_id = NULLIF($4, '')::uuid,
			     active_caller_is_admin = CASE WHEN NULLIF($4, '') IS NOT NULL THEN $5 ELSE FALSE END,
			     pending_wakeup = FALSE,
			     pending_wakeup_note = '',
			     pending_wakeup_caller_user_id = NULL,
			     pending_wakeup_caller_is_admin = FALSE,
			     last_activity_at = now(),
			     updated_at = now()
			 WHERE id = $1 AND task_id = $2 AND org_id = $3
			   AND status NOT IN ('working','paused')
               AND (status <> 'done' OR ($6::timestamptz IS NOT NULL AND supervisor_id IS NULL))
               AND ($6 IS NULL OR last_consumed_message_at IS NULL OR last_consumed_message_at < $6)
               AND (NOT EXISTS (SELECT 1 FROM swarm_delegations WHERE worker_id=$1)
                    OR EXISTS (SELECT 1 FROM swarm_delegations WHERE worker_id=$1 AND outcome IS NULL))`,
			memberID, taskID, orgID, caller, callerIsAdmin, requestAt,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		var answer string
		err = tx.QueryRow(ctx, `UPDATE swarm_delegations d SET started_at=coalesce(started_at,now()), answer_pending=false,resume_pending=false
 WHERE worker_id=$1 AND outcome IS NULL AND (started_at IS NULL OR answer_pending OR resume_pending)
 RETURNING coalesce((SELECT body FROM channel_task_comments WHERE id=d.answer_id),'')`, memberID).Scan(&answer)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET updated_at = now() WHERE id = $1 AND org_id = $2`, taskID, orgID); err != nil {
			return err
		}
		m, err := scanTaskSwarmMember(tx.QueryRow(ctx,
			`SELECT `+taskSwarmMemberWithTitleSelect+`
			 FROM task_swarm_members m
			 LEFT JOIN profiles p ON p.id = m.profile_id
			 WHERE m.id = $1`,
			memberID,
		))
		if err != nil {
			return err
		}
		if err := notifyTasksChanged(ctx, tx, orgID, channelID, projectID, taskID); err != nil {
			return err
		}
		if m.DelegationID != "" {
			if err := tx.QueryRow(ctx, `SELECT coalesce(output_schema::text,'') FROM swarm_delegations WHERE id=$1`, m.DelegationID).Scan(&m.OutputContract); err != nil {
				return err
			}
		}
		if err := claimSteers(ctx, tx, &m); err != nil {
			return err
		}
		m.DecisionAnswer = answer
		claimed = &m
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return claimed, claimed != nil, nil
}

// MarkSwarmMemberPendingWakeup atomically records a coalesced pending wakeup on
// a member that is currently 'working'. Returns true if the member was working
// and marked pending, or false if it is no longer working.
func (s *Store) MarkSwarmMemberPendingWakeup(ctx context.Context, orgID, taskID, memberID, note string) (bool, error) {
	return s.MarkSwarmMemberPendingWakeupWithCaller(ctx, orgID, taskID, memberID, note, "", false)
}

// MarkSwarmMemberPendingWakeupWithCaller atomically records a coalesced pending
// wakeup on a working member along with the triggering caller's identity so the
// follow-up turn is authorized as the triggering principal rather than
// inheriting the previous turn's caller.
func (s *Store) MarkSwarmMemberPendingWakeupWithCaller(ctx context.Context, orgID, taskID, memberID, note, callerUserID string, callerIsAdmin bool) (bool, error) {
	trimmed := strings.TrimSpace(note)
	if runes := []rune(trimmed); len(runes) > 500 {
		trimmed = string(runes[:500])
	}
	callerID := strings.TrimSpace(callerUserID)
	if !crypto.IsUUID(callerID) {
		callerID = ""
		callerIsAdmin = false
	}
	tag, err := s.pool.Exec(ctx,
		`UPDATE task_swarm_members
		 SET pending_wakeup = TRUE,
		     pending_wakeup_note = CASE
		       WHEN $4 = '' THEN pending_wakeup_note
		       WHEN pending_wakeup_note = '' THEN $4
		       WHEN position($4 in pending_wakeup_note) > 0 THEN pending_wakeup_note
		       ELSE left(pending_wakeup_note || E'\n' || $4, 2000)
		     END,
		     pending_wakeup_caller_user_id = CASE
		       WHEN $5 <> '' THEN $5::uuid
		       ELSE pending_wakeup_caller_user_id
		     END,
		     pending_wakeup_caller_is_admin = CASE
		       WHEN $5 <> '' THEN $6
		       ELSE pending_wakeup_caller_is_admin
		     END,
		     updated_at = now()
		 WHERE id = $1 AND task_id = $2 AND org_id = $3 AND status = 'working'`,
		memberID, taskID, orgID, trimmed, callerID, callerIsAdmin,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// AdvanceSwarmMemberConsumedAt monotonically advances the member's
// last_consumed_message_at watermark to consumedAt so coalesced follow-up turns
// include every message received while the member was working.
func (s *Store) AdvanceSwarmMemberConsumedAt(ctx context.Context, orgID, taskID, memberID string, consumedAt time.Time) error {
	if s == nil || s.pool == nil || consumedAt.IsZero() {
		return nil
	}
	_, err := s.pool.Exec(ctx,
		`UPDATE task_swarm_members
		 SET last_consumed_message_at = GREATEST(COALESCE(last_consumed_message_at, to_timestamp(0)), $4)
		 WHERE id = $1 AND task_id = $2 AND org_id = $3`,
		memberID, taskID, orgID, consumedAt,
	)
	return err
}

// CompleteSwarmMemberTurn atomically transitions a member at turn end under a
// row lock, preserving 'done'/'paused' if changed mid-turn, clearing and returning
// any coalesced pending_wakeup flag and note.
func (s *Store) CompleteSwarmMemberTurn(ctx context.Context, orgID, taskID, memberID, targetStatus, chatID string, expectedTurn int) (TaskSwarmMember, bool, string, error) {
	updated, pendingWakeup, pendingNote, _, _, err := s.CompleteSwarmMemberTurnWithCaller(ctx, orgID, taskID, memberID, targetStatus, chatID, expectedTurn)
	return updated, pendingWakeup, pendingNote, err
}

// CompleteSwarmMemberTurnWithCaller atomically transitions a member at turn end
// and also returns any persisted caller identity for a coalesced pending wakeup.
func (s *Store) CompleteSwarmMemberTurnWithCaller(ctx context.Context, orgID, taskID, memberID, targetStatus, chatID string, expectedTurn int) (TaskSwarmMember, bool, string, string, bool, error) {
	if targetStatus != "" && !isValidSwarmStatus(targetStatus) {
		return TaskSwarmMember{}, false, "", "", false, errBadRequest("invalid swarm status")
	}
	var (
		updated              TaskSwarmMember
		pendingWakeup        bool
		pendingNote          string
		pendingCallerUserID  string
		pendingCallerIsAdmin bool
	)
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channelID, projectID *string
		if err := tx.QueryRow(ctx,
			`SELECT channel_id::text, project_id::text
			 FROM channel_tasks
			 WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL
			 FOR UPDATE`,
			taskID, orgID,
		).Scan(&channelID, &projectID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such task")
			}
			return err
		}

		var curStatus string
		var turn int
		var curPending bool
		var curNote string
		var curCallerID string
		var curCallerAdmin bool
		if err := tx.QueryRow(ctx,
			`SELECT status, turn_count, COALESCE(pending_wakeup, false), COALESCE(pending_wakeup_note, ''),
			        COALESCE(pending_wakeup_caller_user_id::text, ''), COALESCE(pending_wakeup_caller_is_admin, false)
			 FROM task_swarm_members
			 WHERE id = $1 AND task_id = $2 AND org_id = $3
			 FOR UPDATE`,
			memberID, taskID, orgID,
		).Scan(&curStatus, &turn, &curPending, &curNote, &curCallerID, &curCallerAdmin); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such swarm member")
			}
			return err
		}

		// Resume returns the member to idle before the next claim increments
		// turn_count. The interrupted turn no longer owns that idle member.
		if turn != expectedTurn || curStatus == SwarmStatusIdle || curStatus == SwarmStatusFailed {
			return errBadRequest("superseded swarm turn")
		}
		finalStatus := targetStatus
		if finalStatus == "" {
			finalStatus = curStatus
		} else if (finalStatus == SwarmStatusIdle || finalStatus == SwarmStatusFailed) && (curStatus == SwarmStatusDone || curStatus == SwarmStatusPaused) {
			finalStatus = curStatus
		}

		var chatIDPtr *string
		if cid := strings.TrimSpace(chatID); cid != "" && crypto.IsUUID(cid) {
			chatIDPtr = &cid
		}

		if _, err := tx.Exec(ctx,
			`UPDATE task_swarm_members
			 SET status = $4,
			     chat_id = COALESCE($5, chat_id),
			     turn_started_at = NULL,
			     status_reason = CASE
			       WHEN $4 = 'failed' THEN 'Turn failed'
			       WHEN $4 = 'paused' THEN COALESCE(NULLIF(status_reason, ''), 'Paused')
			       WHEN $4 = 'done' THEN COALESCE(NULLIF(status_reason, ''), 'Stopped')
			       ELSE ''
			     END,
			     admission_pending = FALSE,
			     pending_wakeup = CASE WHEN $4 = 'paused' THEN pending_wakeup ELSE FALSE END,
			     pending_wakeup_note = CASE WHEN $4 = 'paused' THEN pending_wakeup_note ELSE '' END,
			     pending_wakeup_caller_user_id = CASE WHEN $4 = 'paused' THEN pending_wakeup_caller_user_id ELSE NULL END,
			     pending_wakeup_caller_is_admin = CASE WHEN $4 = 'paused' THEN pending_wakeup_caller_is_admin ELSE FALSE END,
			     last_activity_at = now(),
			     updated_at = now()
			 WHERE id = $1 AND task_id = $2 AND org_id = $3`,
			memberID, taskID, orgID, finalStatus, chatIDPtr,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET updated_at = now() WHERE id = $1 AND org_id = $2`, taskID, orgID); err != nil {
			return err
		}
		m, err := scanTaskSwarmMember(tx.QueryRow(ctx,
			`SELECT `+taskSwarmMemberWithTitleSelect+`
			 FROM task_swarm_members m
			 LEFT JOIN profiles p ON p.id = m.profile_id
			 WHERE m.id = $1`,
			memberID,
		))
		if err != nil {
			return err
		}
		if err := notifyTasksChanged(ctx, tx, orgID, channelID, projectID, taskID); err != nil {
			return err
		}
		updated = m
		if finalStatus == SwarmStatusIdle && curPending {
			pendingWakeup = true
			pendingNote = curNote
			pendingCallerUserID = curCallerID
			pendingCallerIsAdmin = curCallerAdmin
		}
		return nil
	})
	if err != nil {
		return TaskSwarmMember{}, false, "", "", false, err
	}
	return updated, pendingWakeup, pendingNote, pendingCallerUserID, pendingCallerIsAdmin, nil
}

// UpdateSwarmMemberState updates a swarm member's status and/or chat_id and optionally increments turn_count.
func (s *Store) UpdateSwarmMemberState(ctx context.Context, orgID, taskID, memberID, status, chatID string, incrementTurn bool) (TaskSwarmMember, error) {
	updated, _, err := s.UpdateSwarmMemberStateWithWakeups(ctx, orgID, taskID, memberID, status, chatID, incrementTurn)
	return updated, err
}

// UpdateSwarmMemberStateWithWakeups updates a swarm member's status and/or chat_id,
// preserving pending_wakeup for interrupted working members on pause and returning
// resumed wakeups when transitioning paused members back to idle.
func (s *Store) UpdateSwarmMemberStateWithWakeups(ctx context.Context, orgID, taskID, memberID, status, chatID string, incrementTurn bool) (TaskSwarmMember, []SwarmResumeWakeup, error) {
	if status != "" && !isValidSwarmStatus(status) {
		return TaskSwarmMember{}, nil, errBadRequest("invalid swarm status")
	}
	var updated TaskSwarmMember
	var cancelled []string
	type cancelTurnTarget struct {
		chatID string
		turnID string
	}
	var cancelTargets []cancelTurnTarget
	var wakeups []SwarmResumeWakeup
	var taskChatID *string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channelID, projectID *string
		if err := tx.QueryRow(ctx,
			`SELECT channel_id::text, project_id::text, chat_id::text
			 FROM channel_tasks
			 WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL
			 FOR UPDATE`,
			taskID, orgID,
		).Scan(&channelID, &projectID, &taskChatID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such task")
			}
			return err
		}

		var chatIDPtr *string
		if cid := strings.TrimSpace(chatID); cid != "" && crypto.IsUUID(cid) {
			chatIDPtr = &cid
		}
		turnInc := 0
		if incrementTurn {
			turnInc = 1
		}

		var prevStatus, prevRole, prevNote string
		var prevPending bool
		if err := tx.QueryRow(ctx,
			`SELECT status, role, (pending_wakeup OR `+queuedSwarmWork+`), COALESCE(pending_wakeup_note, '')
			 FROM task_swarm_members m
			 WHERE id = $1 AND task_id = $2 AND org_id = $3
			 FOR UPDATE`,
			memberID, taskID, orgID,
		).Scan(&prevStatus, &prevRole, &prevPending, &prevNote); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("no such swarm member")
			}
			return err
		}

		switch status {
		case SwarmStatusPaused:
			if _, err := tx.Exec(ctx,
				`UPDATE task_swarm_members
				 SET status = 'paused',
				     chat_id = COALESCE($4, chat_id),
				     turn_count = turn_count + $5,
				     turn_started_at = NULL,
				     status_reason = CASE WHEN status = 'working' OR pending_wakeup THEN 'Paused with queued work' ELSE 'Paused' END,
				     pending_wakeup = CASE WHEN status = 'working' OR pending_wakeup THEN TRUE ELSE FALSE END,
				     pending_wakeup_note = CASE
				       WHEN pending_wakeup AND pending_wakeup_note <> '' THEN pending_wakeup_note
				       WHEN status = 'working' THEN 'Swarm member resumed after your previous turn was paused. Continue your work on the task.'
				       ELSE ''
				     END,
				     last_activity_at = now(),
				     updated_at = now()
				 WHERE id = $1 AND task_id = $2 AND org_id = $3`,
				memberID, taskID, orgID, chatIDPtr, turnInc,
			); err != nil {
				return err
			}
		case SwarmStatusIdle:
			if _, err := tx.Exec(ctx,
				`UPDATE task_swarm_members
				 SET status = 'idle',
				     chat_id = COALESCE($4, chat_id),
				     turn_count = turn_count + $5,
				     turn_started_at = NULL,
				     status_reason = '',
				     pending_wakeup = FALSE,
				     pending_wakeup_note = '',
				     last_activity_at = now(),
				     updated_at = now()
				 WHERE id = $1 AND task_id = $2 AND org_id = $3`,
				memberID, taskID, orgID, chatIDPtr, turnInc,
			); err != nil {
				return err
			}
			if prevStatus == SwarmStatusPaused && prevPending {
				wakeups = append(wakeups, SwarmResumeWakeup{
					MemberID: memberID,
					Role:     prevRole,
					Note:     prevNote,
				})
			}
		default:
			if _, err := tx.Exec(ctx,
				`UPDATE task_swarm_members
				 SET status = CASE WHEN $4 <> '' THEN $4 ELSE status END,
				     chat_id = COALESCE($5, chat_id),
				     turn_count = turn_count + $6,
				     turn_started_at = CASE WHEN $4 = 'working' THEN COALESCE(turn_started_at, now()) WHEN $4 <> '' THEN NULL ELSE turn_started_at END,
				     status_reason = CASE WHEN $4 = 'done' THEN 'Stopped' WHEN $4 = 'failed' THEN 'Turn failed' WHEN $4 = 'working' THEN '' ELSE status_reason END,
				     last_activity_at = now(),
				     updated_at = now()
				 WHERE id = $1 AND task_id = $2 AND org_id = $3`,
				memberID, taskID, orgID, status, chatIDPtr, turnInc,
			); err != nil {
				return err
			}
		}

		var affectedMemberIDs []string
		affectedMemberIDs = append(affectedMemberIDs, memberID)
		if status == "paused" || status == "done" || status == "idle" {
			switch status {
			case "paused":
				rows, err := tx.Query(ctx, `WITH RECURSIVE subtree(id) AS (
 SELECT id FROM task_swarm_members WHERE supervisor_id=$1 AND task_id=$2 AND org_id=$3
 UNION SELECT m.id FROM task_swarm_members m JOIN subtree s ON m.supervisor_id=s.id
 ) UPDATE task_swarm_members
 SET status='paused',
     turn_started_at = NULL,
     status_reason = CASE WHEN status = 'working' OR pending_wakeup THEN 'Paused with queued work' ELSE 'Paused' END,
     pending_wakeup = CASE WHEN status = 'working' OR pending_wakeup THEN TRUE ELSE FALSE END,
     pending_wakeup_note = CASE
       WHEN pending_wakeup AND pending_wakeup_note <> '' THEN pending_wakeup_note
       WHEN status = 'working' THEN 'Swarm member resumed after your previous turn was paused. Continue your work on the task.'
       ELSE ''
     END,
     updated_at=now()
 WHERE id IN (SELECT id FROM subtree) AND status NOT IN ('done','failed')
 RETURNING id::text, coalesce(chat_id::text,'')`, memberID, taskID, orgID)
				if err != nil {
					return err
				}
				for rows.Next() {
					var mid, cid string
					if err := rows.Scan(&mid, &cid); err != nil {
						rows.Close()
						return err
					}
					if crypto.IsUUID(mid) {
						affectedMemberIDs = append(affectedMemberIDs, mid)
					}
					if cid != "" {
						cancelled = append(cancelled, cid)
					}
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
			case "idle":
				rows, err := tx.Query(ctx, `WITH RECURSIVE subtree(id) AS (
 SELECT id FROM task_swarm_members WHERE supervisor_id=$1 AND task_id=$2 AND org_id=$3
 UNION SELECT m.id FROM task_swarm_members m JOIN subtree s ON m.supervisor_id=s.id
 ), prev AS (
 SELECT id, role, (pending_wakeup OR `+queuedSwarmWork+`) AS pending_wakeup, COALESCE(pending_wakeup_note, '') AS note
 FROM task_swarm_members m
 WHERE id IN (SELECT id FROM subtree) AND status = 'paused'
 FOR UPDATE
 ), upd AS (
 UPDATE task_swarm_members m
 SET status='idle', turn_started_at=NULL, status_reason='', pending_wakeup=false, pending_wakeup_note='',
     pending_wakeup_caller_user_id=NULL, pending_wakeup_caller_is_admin=false, updated_at=now()
 FROM prev
 WHERE m.id = prev.id
 RETURNING prev.id::text, prev.role, prev.pending_wakeup, prev.note
 )
 SELECT id, role, pending_wakeup, note FROM upd`, memberID, taskID, orgID)
				if err != nil {
					return err
				}
				defer rows.Close()
				for rows.Next() {
					var id, role, note string
					var hadWakeup bool
					if err := rows.Scan(&id, &role, &hadWakeup, &note); err != nil {
						return err
					}
					if hadWakeup {
						wakeups = append(wakeups, SwarmResumeWakeup{
							MemberID: id,
							Role:     role,
							Note:     note,
						})
					}
				}
				if err := rows.Err(); err != nil {
					return err
				}
			default:
				rows, err := tx.Query(ctx, `WITH RECURSIVE subtree(id) AS (
 SELECT id FROM task_swarm_members WHERE supervisor_id=$1 AND task_id=$2 AND org_id=$3
 UNION SELECT m.id FROM task_swarm_members m JOIN subtree s ON m.supervisor_id=s.id
 ) UPDATE task_swarm_members SET status=$4, turn_started_at=NULL,
     status_reason = CASE WHEN $4 = 'done' THEN 'Stopped' WHEN $4 = 'failed' THEN 'Turn failed' ELSE '' END,
     pending_wakeup=false, pending_wakeup_note='',
     pending_wakeup_caller_user_id=NULL, pending_wakeup_caller_is_admin=false, updated_at=now()
 WHERE id IN (SELECT id FROM subtree) AND status NOT IN ('done','failed') RETURNING id::text, coalesce(chat_id::text,'')`, memberID, taskID, orgID, status)
				if err != nil {
					return err
				}
				for rows.Next() {
					var mid, cid string
					if err := rows.Scan(&mid, &cid); err != nil {
						rows.Close()
						return err
					}
					if crypto.IsUUID(mid) {
						affectedMemberIDs = append(affectedMemberIDs, mid)
					}
					if cid != "" {
						cancelled = append(cancelled, cid)
					}
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
			}
			if status == "done" {
				var unread bool
				if err := tx.QueryRow(ctx, `WITH RECURSIVE subtree(id) AS (
 SELECT $1::uuid UNION SELECT m.id FROM task_swarm_members m JOIN subtree s ON m.supervisor_id=s.id
 ) SELECT EXISTS (SELECT 1 FROM swarm_delegations WHERE supervisor_id IN (SELECT id FROM subtree)
 AND outcome IN ('completed','failed') AND acknowledged_at IS NULL)`, memberID).Scan(&unread); err != nil {
					return err
				}
				if unread {
					return errBadRequest("direct supervisors must acknowledge outstanding results before retirement")
				}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET updated_at = now() WHERE id = $1 AND org_id = $2`, taskID, orgID); err != nil {
			return err
		}
		m, err := scanTaskSwarmMember(tx.QueryRow(ctx,
			`SELECT `+taskSwarmMemberWithTitleSelect+`
			 FROM task_swarm_members m
			 LEFT JOIN profiles p ON p.id = m.profile_id
			 WHERE m.id = $1`,
			memberID,
		))
		if err != nil {
			return err
		}
		if err := notifyTasksChanged(ctx, tx, orgID, channelID, projectID, taskID); err != nil {
			return err
		}
		updated = m
		if status == "paused" || status == "done" {
			targetChats := make([]string, 0, len(cancelled)+1)
			for _, cid := range cancelled {
				if crypto.IsUUID(cid) {
					targetChats = append(targetChats, cid)
				}
			}
			if updated.ChatID != nil && crypto.IsUUID(*updated.ChatID) {
				targetChats = append(targetChats, *updated.ChatID)
			}
			if len(targetChats) > 0 {
				tRows, tErr := tx.Query(ctx,
					`SELECT tc.chat_id::text, tc.id::text
					 FROM turn_commands tc
					 WHERE tc.org_id = $1::uuid
					   AND tc.chat_id = ANY($2::uuid[])
					   AND tc.status IN ('pending', 'submitted', 'running') AND tc.finished_at IS NULL
					   AND (
					     (tc.request->'metadata'->>'task_id' = $3::text AND (
					       COALESCE(tc.request->'metadata'->>'swarm_member_id', '') = ''
					       OR tc.request->'metadata'->>'swarm_member_id' = ANY($4::text[])
					     ))
					     OR (
					       COALESCE(tc.request->'metadata'->>'task_id', '') = ''
					       AND NOT EXISTS (
					         SELECT 1 FROM task_swarm_members other
					         WHERE other.org_id = $1::uuid AND other.chat_id = tc.chat_id AND other.task_id <> $3::uuid
					       )
					     )
					   )`,
					orgID, targetChats, taskID, affectedMemberIDs,
				)
				if tErr != nil {
					return tErr
				}
				for tRows.Next() {
					var cid, tid string
					if sErr := tRows.Scan(&cid, &tid); sErr == nil && crypto.IsUUID(cid) && crypto.IsUUID(tid) {
						cancelTargets = append(cancelTargets, cancelTurnTarget{chatID: cid, turnID: tid})
					}
				}
				tRows.Close()
			}
		}
		return nil
	})
	if err != nil {
		return TaskSwarmMember{}, nil, err
	}
	if (status == "paused" || status == "done") && (s.runTurnCanceller != nil || s.runCanceller != nil) {
		if s.runTurnCanceller != nil {
			turnCanceller := s.runTurnCanceller
			for _, target := range cancelTargets {
				t := target
				go func() {
					cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					turnCanceller(cancelCtx, orgID, t.chatID, t.turnID)
				}()
			}
		} else {
			canceller := s.runCanceller
			seen := make(map[string]struct{}, len(cancelTargets))
			for _, target := range cancelTargets {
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
	}
	return updated, wakeups, nil
}

// Work may arrive while an idle member is paused. The claim consumes both
// the answer and steering revisions in one Turn. Recovery covers missed dispatch.
const queuedSwarmWork = `EXISTS (SELECT 1 FROM swarm_steer_recipients r
 WHERE r.member_id=m.id AND r.task_id=m.task_id AND r.claimed_turn IS NULL)
 OR EXISTS (SELECT 1 FROM swarm_delegations d WHERE d.task_id=m.task_id AND
 ((d.worker_id=m.id AND d.outcome IS NULL AND (d.answer_pending OR d.resume_pending OR d.started_at IS NULL))
 OR (d.supervisor_id=m.id AND d.settled_at IS NOT NULL AND d.acknowledged_at IS NULL)))`

// SwarmResumeWakeup describes work interrupted or queued during a pause.
type SwarmResumeWakeup struct {
	MemberID string
	Role     string
	Note     string
}

// SetTaskSwarmPaused pauses or resumes the entire swarm on taskID after verifying write access.
func (s *Store) SetTaskSwarmPaused(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, paused bool) (TaskSwarmState, error) {
	state, _, err := s.SetTaskSwarmPausedWithWakeups(ctx, orgID, userID, isAdmin, taskID, paused)
	return state, err
}

// SetTaskSwarmPausedWithWakeups pauses or resumes the entire swarm on taskID and,
// on resume, returns any interrupted members whose wakeups should be dispatched.
func (s *Store) SetTaskSwarmPausedWithWakeups(ctx context.Context, orgID, userID string, isAdmin bool, taskID string, paused bool) (TaskSwarmState, []SwarmResumeWakeup, error) {
	task, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID)
	if err != nil {
		return TaskSwarmState{}, nil, err
	}
	if err := s.CheckTaskWritePermission(ctx, orgID, userID, isAdmin, task); err != nil {
		return TaskSwarmState{}, nil, err
	}

	action := "resumed the swarm"
	if paused {
		action = "paused the swarm"
	}

	type swarmCancelTarget struct {
		chatID string
		turnID string
	}
	var cancelTargets []swarmCancelTarget
	var wakeups []SwarmResumeWakeup
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE channel_tasks
			 SET swarm_paused = $3, updated_at = now()
			 WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL`,
			taskID, orgID, paused,
		); err != nil {
			return err
		}
		if paused {
			if _, err := tx.Exec(ctx,
				`UPDATE task_swarm_members
				 SET status = 'paused',
				     turn_started_at = NULL,
				     status_reason = 'Swarm paused',
				     pending_wakeup = CASE WHEN status = 'working' OR pending_wakeup THEN TRUE ELSE FALSE END,
				     pending_wakeup_note = CASE
				       WHEN pending_wakeup AND pending_wakeup_note <> '' THEN pending_wakeup_note
				       WHEN status = 'working' THEN 'Swarm resumed after your previous turn was paused. Continue your work on the task.'
				       ELSE ''
				     END,
				     updated_at = now()
				 WHERE task_id = $1 AND org_id = $2 AND status IN ('idle', 'working')`,
				taskID, orgID,
			); err != nil {
				return err
			}
			tRows, tErr := tx.Query(ctx,
				`SELECT tc.chat_id::text, tc.id::text
				 FROM turn_commands tc
				 WHERE tc.org_id = $2::uuid
				   AND tc.status IN ('pending', 'submitted', 'running') AND tc.finished_at IS NULL
				   AND tc.chat_id IN (
				     SELECT chat_id FROM task_swarm_members
				     WHERE task_id = $1::uuid AND org_id = $2::uuid AND chat_id IS NOT NULL
				   )
				   AND (
				     tc.request->'metadata'->>'task_id' = $1::text
				     OR (
				       COALESCE(tc.request->'metadata'->>'task_id', '') = ''
				       AND NOT EXISTS (
				         SELECT 1 FROM task_swarm_members other
				         WHERE other.org_id = $2::uuid AND other.chat_id = tc.chat_id AND other.task_id <> $1::uuid
				       )
				     )
				   )`,
				taskID, orgID,
			)
			if tErr != nil {
				return tErr
			}
			for tRows.Next() {
				var cid, tid string
				if sErr := tRows.Scan(&cid, &tid); sErr == nil && crypto.IsUUID(cid) && crypto.IsUUID(tid) {
					cancelTargets = append(cancelTargets, swarmCancelTarget{chatID: cid, turnID: tid})
				}
			}
			tRows.Close()
		} else {
			rows, err := tx.Query(ctx,
				`WITH prev AS (
				   SELECT id, role, (pending_wakeup OR `+queuedSwarmWork+`) AS pending_wakeup, COALESCE(pending_wakeup_note, '') AS note
				   FROM task_swarm_members m
				   WHERE task_id = $1 AND org_id = $2 AND status = 'paused'
				   FOR UPDATE
				 ),
				 upd AS (
				   UPDATE task_swarm_members m
				   SET status = 'idle',
				       turn_started_at = NULL,
				       status_reason = '',
				       pending_wakeup = FALSE,
				       pending_wakeup_note = '',
				       updated_at = now()
				   FROM prev
				   WHERE m.id = prev.id
				   RETURNING prev.id::text, prev.role, prev.pending_wakeup, prev.note
				 )
				 SELECT id, role, pending_wakeup, note FROM upd`,
				taskID, orgID,
			)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id, role, note string
				var hadWakeup bool
				if err := rows.Scan(&id, &role, &hadWakeup, &note); err != nil {
					return err
				}
				if hadWakeup {
					wakeups = append(wakeups, SwarmResumeWakeup{
						MemberID: id,
						Role:     role,
						Note:     note,
					})
				}
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		if err := s.recordTaskEventTx(ctx, tx, orgID, taskID, &userID, nil, "", action, nil); err != nil {
			return err
		}
		return notifyTasksChanged(ctx, tx, orgID, task.ChannelID, task.ProjectID, taskID)
	})
	if err != nil {
		return TaskSwarmState{}, nil, err
	}
	if paused {
		if s.runTurnCanceller != nil {
			turnCanceller := s.runTurnCanceller
			for _, target := range cancelTargets {
				t := target
				go func() {
					cancelCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					turnCanceller(cancelCtx, orgID, t.chatID, t.turnID)
				}()
			}
		} else {
			s.cancelSwarmMemberRuns(orgID, taskID)
		}
	}

	state, err := s.GetTaskSwarm(ctx, orgID, userID, isAdmin, taskID)
	return state, wakeups, err
}

// SetSwarmMemberStatus updates a single swarm member's status after verifying write access.
func (s *Store) SetSwarmMemberStatus(ctx context.Context, orgID, userID string, isAdmin bool, taskID, memberID, status string) (TaskSwarmMember, error) {
	updated, _, err := s.SetSwarmMemberStatusWithWakeups(ctx, orgID, userID, isAdmin, taskID, memberID, status)
	return updated, err
}

// SetSwarmMemberStatusWithWakeups updates a single swarm member's status after
// verifying write access and returns any interrupted members that should be
// redispatched when resuming from paused to idle.
func (s *Store) SetSwarmMemberStatusWithWakeups(ctx context.Context, orgID, userID string, isAdmin bool, taskID, memberID, status string) (TaskSwarmMember, []SwarmResumeWakeup, error) {
	task, err := s.GetTaskByID(ctx, orgID, userID, isAdmin, taskID)
	if err != nil {
		return TaskSwarmMember{}, nil, err
	}
	if err := s.CheckTaskWritePermission(ctx, orgID, userID, isAdmin, task); err != nil {
		return TaskSwarmMember{}, nil, err
	}
	return s.UpdateSwarmMemberStateWithWakeups(ctx, orgID, taskID, memberID, status, "", false)
}

// MarkSwarmMemberFailedIfWorking atomically transitions a member from 'working'
// to 'failed' if it is still on expectedTurnCount, and notifies live subscribers.
// Returns true if the row was updated.
func (s *Store) MarkSwarmMemberFailedIfWorking(ctx context.Context, orgID, taskID, memberID string, expectedTurnCount int) (bool, error) {
	var updated bool
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channelID, projectID *string
		if err := tx.QueryRow(ctx,
			`SELECT channel_id::text, project_id::text
			 FROM channel_tasks
			 WHERE id = $1 AND org_id = $2 AND deleted_at IS NULL
			 FOR UPDATE`,
			taskID, orgID,
		).Scan(&channelID, &projectID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}

		tag, err := tx.Exec(ctx,
			`UPDATE task_swarm_members
			 SET status = 'failed',
			     turn_started_at = NULL,
			     status_reason = 'Turn failed',
			     pending_wakeup = FALSE,
			     pending_wakeup_note = '',
			     updated_at = now()
			 WHERE id = $1 AND task_id = $2 AND org_id = $3 AND status = 'working' AND turn_count = $4`,
			memberID, taskID, orgID, expectedTurnCount,
		)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET updated_at = now() WHERE id = $1 AND org_id = $2`, taskID, orgID); err != nil {
			return err
		}
		updated = true
		return notifyTasksChanged(ctx, tx, orgID, channelID, projectID, taskID)
	})
	return updated, err
}

// cancelSwarmMemberRuns best-effort cancels all active Restate turns bound to
// swarm members of taskID so paused/retired/deleted tasks never leak runs.
func (s *Store) cancelSwarmMemberRuns(orgID, taskID string) {
	if s == nil || (s.runTurnCanceller == nil && s.runCanceller == nil) || s.pool == nil || !crypto.IsUUID(taskID) {
		return
	}
	turnCanceller := s.runTurnCanceller
	canceller := s.runCanceller
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		rows, err := s.pool.Query(ctx,
			`SELECT tc.chat_id::text, tc.id::text
			 FROM turn_commands tc
			 WHERE tc.org_id = $2::uuid
			   AND tc.status IN ('pending', 'submitted', 'running') AND tc.finished_at IS NULL
			   AND tc.chat_id IN (
			     SELECT chat_id FROM task_swarm_members
			     WHERE task_id = $1::uuid AND org_id = $2::uuid AND chat_id IS NOT NULL
			   )
			   AND (
			     tc.request->'metadata'->>'task_id' = $1::text
			     OR (
			       COALESCE(tc.request->'metadata'->>'task_id', '') = ''
			       AND NOT EXISTS (
			         SELECT 1 FROM task_swarm_members other
			         WHERE other.org_id = $2::uuid AND other.chat_id = tc.chat_id AND other.task_id <> $1::uuid
			       )
			     )
			   )`,
			taskID, orgID,
		)
		if err != nil {
			return
		}
		type target struct {
			chatID string
			turnID string
		}
		var targets []target
		for rows.Next() {
			var cid, tid string
			if scanErr := rows.Scan(&cid, &tid); scanErr == nil && crypto.IsUUID(cid) && crypto.IsUUID(tid) {
				targets = append(targets, target{chatID: cid, turnID: tid})
			}
		}
		rows.Close()
		if turnCanceller != nil {
			for _, t := range targets {
				turnCanceller(ctx, orgID, t.chatID, t.turnID)
			}
			return
		}
		seen := make(map[string]struct{}, len(targets))
		for _, t := range targets {
			if _, dup := seen[t.chatID]; dup {
				continue
			}
			seen[t.chatID] = struct{}{}
			canceller(ctx, orgID, t.chatID)
		}
	}()
}
