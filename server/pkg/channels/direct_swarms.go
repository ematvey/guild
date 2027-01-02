package channels

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

// SwarmInstance is a team conversation. A task link conveys no additional access.
type SwarmInstance struct {
	Workspace json.RawMessage `json:"workspace,omitempty"`
	ID        string          `json:"id"`
	Slug      string          `json:"slug"`
	TaskID    string          `json:"task_id,omitempty"`
	Peers     []DirectPeer    `json:"peers"`
	Posts     []DirectPost    `json:"posts"`
}

type DirectPeer struct {
	Handle         string     `json:"handle"`
	Working        bool       `json:"working"`
	Status         string     `json:"status,omitempty"`
	ProfileLabel   string     `json:"profile_label,omitempty"`
	ChatID         *string    `json:"chat_id,omitempty"`
	TurnCount      int        `json:"turn_count,omitempty"`
	TurnStartedAt  *time.Time `json:"turn_started_at,omitempty"`
	LastActivityAt *time.Time `json:"last_activity_at,omitempty"`
	StatusReason   string     `json:"status_reason,omitempty"`
}

type DirectPost struct {
	Author           string    `json:"author"`
	Body             string    `json:"body"`
	CreatedAt        time.Time `json:"created_at"`
	AddressedHandles []string  `json:"addressed_handles,omitempty"`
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

func (s *Store) VisibleSwarms(ctx context.Context, org, user string) ([]AgentSwarm, error) {
	if !crypto.IsUUID(user) {
		return []AgentSwarm{}, nil
	}
	all, err := s.ListAgentSwarms(ctx, org)
	if err != nil {
		return nil, err
	}
	var admin bool
	var teams []string
	if err = s.pool.QueryRow(ctx, `SELECT role='admin',ARRAY(SELECT team_id::text FROM team_members WHERE user_id=$2) FROM users WHERE org_id=$1 AND id=$2 AND active`, org, user).Scan(&admin, &teams); err != nil {
		return nil, err
	}
	result := []AgentSwarm{}
	idx := map[string]int{}
	for _, sw := range all {
		for _, id := range teams {
			if id == sw.TeamID {
				sw.CanStart = true
				break
			}
		}
		if !admin && !sw.CanStart {
			continue
		}
		idx[sw.ID] = len(result)
		result = append(result, sw)
	}
	rows, err := s.pool.Query(ctx, `SELECT i.swarm_id::text,i.id::text,i.slug,(SELECT workspace FROM swarm_workspace WHERE id=i.id),coalesce(i.task_id::text,''),
 (SELECT json_agg(json_build_object(
  'handle',p.handle,
  'working',p.running OR p.pending_by IS NOT NULL,
  'status',CASE WHEN p.running OR p.pending_by IS NOT NULL THEN 'working' WHEN p.last_failed THEN 'failed' ELSE 'idle' END,
  'profile_label',COALESCE(NULLIF(pr.label,''),pr.slug,''),
  'chat_id',p.chat_id::text,
  'turn_count',p.turn_count,
  'turn_started_at',p.turn_started_at,
  'last_activity_at',p.last_activity_at,
  'status_reason',p.status_reason
 ) ORDER BY p.handle) FROM swarm_peers p LEFT JOIN profiles pr ON pr.id=p.profile_id WHERE p.instance_id=i.id),
 (SELECT json_agg(json_build_object('author',m.author,'body',m.body,'created_at',m.created_at,'addressed_handles',m.addressed_handles) ORDER BY m.id) FROM swarm_posts m WHERE m.instance_id=i.id AND m.topic='')
 FROM swarm_instances i JOIN teams t ON t.id=i.team_id JOIN team_members tm ON tm.team_id=t.id
 WHERE NOT i.assigned AND tm.user_id=$2 AND t.org_id=$1 AND i.ended_at IS NULL ORDER BY i.created_at DESC`, org, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var instance SwarmInstance
		if err = rows.Scan(&id, &instance.ID, &instance.Slug, &instance.Workspace, &instance.TaskID, &instance.Peers, &instance.Posts); err != nil {
			return nil, err
		}
		if j, ok := idx[id]; ok && result[j].CanStart {
			members := make([]TaskSwarmMember, len(instance.Peers))
			for k, peer := range instance.Peers {
				members[k] = TaskSwarmMember{ID: peer.Handle, Handle: peer.Handle}
			}
			for k := range instance.Posts {
				post := &instance.Posts[k]
				if k > 0 && post.AddressedHandles == nil { // The opening brief always goes to the whole team.
					post.AddressedHandles = addressedHandles(post.Body, strings.TrimPrefix(post.Author, "@"), members)
				}
			}
			result[j].Instances = append(result[j].Instances, instance)
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	for j := range result {
		for k, i := range result[j].Instances {
			if i.TaskID != "" {
				if _, e := s.GetTaskByID(ctx, org, user, admin, i.TaskID); e != nil {
					result[j].Instances[k].TaskID = ""
				}
			}
		}
	}
	return result, nil
}

func (h *Handler) startDirect(w http.ResponseWriter, r *http.Request) { h.postDirect(w, r, true) }

func (h *Handler) messageDirect(w http.ResponseWriter, r *http.Request) { h.postDirect(w, r, false) }

func (h *Handler) postDirect(w http.ResponseWriter, r *http.Request, start bool) {
	c, ok := h.caller(r.Context())
	if !ok {
		return
	}
	d, ok := h.swarmDispatcher.(*AgentDispatcher)
	if !ok || d.runner == nil {
		writeError(w, errBadRequest("Swarm execution unavailable."))
		return
	}
	ctx := r.Context()
	var in struct {
		Body      string `json:"body"`
		TaskID    string `json:"task_id"`
		ProfileID string `json:"add_profile_id"`
	}
	if decodeJSON(r, &in) != nil || strings.TrimSpace(in.Body) == "" {
		writeError(w, errBadRequest("Enter a message."))
		return
	}
	if in.ProfileID != "" {
		if start || !crypto.IsUUID(in.ProfileID) {
			writeError(w, errBadRequest("Choose a participant for an active swarm."))
			return
		}
		if err := h.store.CanUserAccessProfile(ctx, c.OrgID, c.UserID, false, in.ProfileID, ""); err != nil {
			writeError(w, err)
			return
		}
	}
	if in.TaskID != "" {
		if _, err := h.store.GetTaskByID(ctx, c.OrgID, c.UserID, c.IsAdmin, in.TaskID); err != nil {
			writeError(w, err)
			return
		}
	}
	id := r.PathValue("instanceID")
	var sw *AgentSwarm
	if start {
		var err error
		sw, err = h.store.GetAgentSwarm(ctx, c.OrgID, r.PathValue("swarmID"))
		if err != nil {
			writeError(w, err)
			return
		}
		if !h.store.inTeam(ctx, c.OrgID, c.UserID, sw.TeamID) {
			writeError(w, errForbidden("Join the owning team to start this swarm."))
			return
		}
		if len(sw.Participants) < 2 || len(sw.Participants) != len(sw.ParticipantProfileIDs) {
			writeError(w, errBadRequest("Check participant profiles."))
			return
		}
		for _, p := range sw.Participants {
			if err = h.store.CanUserAccessProfile(ctx, c.OrgID, c.UserID, c.IsAdmin, p.ID, ""); err != nil {
				writeError(w, err)
				return
			}
		}
		id = crypto.UUIDv7()
	}
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("Invalid swarm instance."))
		return
	}
	err := db.WithTx(ctx, h.store.pool, func(tx pgx.Tx) error {
		if start {
			var slug string
			if err := tx.QueryRow(ctx, `UPDATE agent_swarms SET next_instance_seq=next_instance_seq+1 WHERE id=$1 AND org_id=$2 AND team_id=$3 RETURNING slug||'-'||next_instance_seq`, sw.ID, c.OrgID, sw.TeamID).Scan(&slug); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO swarm_instances(id,swarm_id,team_id,slug,instructions,machine_pool) VALUES($1,$2,$3,$4,$5,$6)`, id, sw.ID, sw.TeamID, slug, sw.Instructions, sw.MachinePool); err != nil {
				return err
			}
			counts := map[string]int{}
			for _, p := range sw.Participants {
				base := normalizeSwarmHandle(p.Slug)
				counts[base]++
				if _, err := tx.Exec(ctx, `INSERT INTO swarm_peers(instance_id,handle,profile_id) VALUES($1,$2,$3)`, id, fmt.Sprintf("%s-%d", base, counts[base]), p.ID); err != nil {
					return err
				}
			}
		}
		var author string
		if err := tx.QueryRow(ctx, `SELECT COALESCE(NULLIF(u.display_name,''),u.email) FROM swarm_instances i JOIN team_members tm ON tm.team_id=i.team_id JOIN users u ON u.id=tm.user_id WHERE NOT i.assigned AND i.id=$1 AND u.id=$2 AND u.org_id=$3 AND u.active AND i.ended_at IS NULL FOR UPDATE OF i`, id, c.UserID, c.OrgID).Scan(&author); err != nil {
			return errNotFound("Swarm unavailable.")
		}
		if in.TaskID != "" {
			if _, err := tx.Exec(ctx, "UPDATE swarm_instances SET task_id=$2 WHERE id=$1", id, in.TaskID); err != nil {
				return err
			}
		}
		if in.ProfileID != "" {
			// The instance lock serializes handle allocation with other additions and ending the run.
			var slug string
			if err := tx.QueryRow(ctx, "SELECT p.slug FROM profiles p JOIN agent_swarms s ON p.swarm_id=s.id JOIN swarm_instances i ON i.swarm_id=s.id WHERE p.id=$1 AND p.org_id=$2 AND i.id=$3 AND p.id=ANY(s.participant_profile_ids)", in.ProfileID, c.OrgID, id).Scan(&slug); err != nil {
				if err == pgx.ErrNoRows {
					return errBadRequest("Choose a member of this swarm template.")
				}
				return err
			}
			base := normalizeSwarmHandle(slug)
			for n := 1; ; n++ {
				handle := fmt.Sprintf("%s-%d", base, n)
				tag, err := tx.Exec(ctx, "INSERT INTO swarm_peers(instance_id,handle,profile_id,pending_by) VALUES($1,$2,$3,$4) ON CONFLICT (instance_id,handle) DO NOTHING", id, handle, in.ProfileID, c.UserID)
				if err != nil {
					return err
				}
				if tag.RowsAffected() == 0 {
					continue
				}
				_, err = tx.Exec(ctx, "INSERT INTO swarm_posts(instance_id,author,body,addressed_handles) VALUES($1,$2,$3,ARRAY[$4::text])", id, author, "@"+handle+" "+strings.TrimSpace(in.Body), handle)
				return err
			}
		}
		return postToPeers(ctx, tx, id, author, in.Body, c.UserID, "", start)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	notifyWorkspaceSync(ctx, h.store.pool, c.OrgID, "swarms", "")
	go d.runPendingPeers(c.OrgID, id)
	writeJSON(w, http.StatusAccepted, map[string]string{"id": id})
}

func postToPeers(ctx context.Context, tx pgx.Tx, id, author, body, user, sender string, start bool) error {
	rows, err := tx.Query(ctx, "SELECT handle FROM swarm_peers WHERE instance_id=$1 AND handle<>$2", id, sender)
	if err != nil {
		return err
	}
	peers, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	members := make([]TaskSwarmMember, len(peers))
	for i, h := range peers {
		members[i] = TaskSwarmMember{ID: h, Handle: h}
	}
	targets := addressedHandles(body, sender, members)
	if start || targets == nil {
		targets = []string{}
	}
	if _, err := tx.Exec(ctx, "INSERT INTO swarm_posts(instance_id,author,body,addressed_handles) VALUES($1,$2,$3,$4)", id, author, body, targets); err != nil {
		return err
	}
	if sender == "" && len(targets) == 0 {
		targets = peers
	}
	if len(targets) == 0 {
		return nil
	}
	_, err = tx.Exec(ctx, "UPDATE swarm_peers SET pending_by=$2 WHERE instance_id=$1 AND handle=ANY($3)", id, user, targets)
	return err
}

func (h *Handler) endDirect(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		return
	}
	tag, err := h.store.pool.Exec(r.Context(), `UPDATE swarm_instances i SET ended_at=now() FROM teams t JOIN team_members m ON t.id=m.team_id WHERE NOT i.assigned AND i.team_id=t.id AND i.id=$1 AND t.org_id=$2 AND m.user_id=$3 AND i.ended_at IS NULL AND NOT EXISTS(SELECT FROM swarm_peers p WHERE p.instance_id=i.id AND (p.running OR p.pending_by IS NOT NULL))`, r.PathValue("instanceID"), c.OrgID, c.UserID)
	if err != nil {
		writeError(w, err)
		return
	}
	if tag.RowsAffected() != 1 {
		writeError(w, errConflict("not_idle", "Only an idle team conversation can be ended."))
		return
	}
	notifyWorkspaceSync(r.Context(), h.store.pool, c.OrgID, "swarms", "")
	writeJSON(w, http.StatusOK, map[string]bool{"ended": true})
}

// One pending sender per peer coalesces notifications while the transcript preserves every post.
func (d *AgentDispatcher) runPendingPeers(org, id string) {
	ctx := context.Background()
	rows, err := d.store.pool.Query(ctx, `SELECT handle FROM swarm_peers WHERE instance_id=$1 AND pending_by IS NOT NULL AND NOT running`, id)
	if err != nil {
		d.logger.Error("pending peers", "err", err)
		return
	}
	handles, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return
	}
	for _, handle := range handles {
		go d.runDirectPeer(org, id, handle)
	}
}

func (d *AgentDispatcher) runDirectPeer(org, id, handle string) {
	ctx := context.Background()
	var caller, profileID, slug, instructions, pool, chat, team string
	var roster []string
	var updates []DirectPost
	var initial bool
	var seq int64
	err := db.WithTx(ctx, d.store.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT p.pending_by::text,p.profile_id::text,f.slug,i.instructions,i.machine_pool,COALESCE(p.chat_id::text,''),i.team_id::text,
 (SELECT array_agg(handle ORDER BY handle) FROM swarm_peers WHERE instance_id=i.id),
 (SELECT json_agg(json_build_object('author',author,'body',body,'addressed_handles',addressed_handles) ORDER BY id) FROM swarm_posts WHERE instance_id=i.id AND topic='' AND id>p.consumed AND (COALESCE(cardinality(addressed_handles),0)=0 OR p.handle=ANY(addressed_handles))),
 (SELECT max(id) FROM swarm_posts WHERE instance_id=i.id),p.consumed=0
 FROM swarm_peers p JOIN swarm_instances i ON i.id=p.instance_id JOIN profiles f ON f.id=p.profile_id
 WHERE p.instance_id=$1 AND p.handle=$2 AND NOT p.running AND p.pending_by IS NOT NULL AND i.ended_at IS NULL AND f.org_id=$3 FOR UPDATE OF p`, id, handle, org).Scan(&caller, &profileID, &slug, &instructions, &pool, &chat, &team, &roster, &updates, &seq, &initial)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE swarm_peers SET running=true,pending_by=NULL,turn_count=turn_count+1,turn_started_at=now(),last_activity_at=now(),last_failed=false,status_reason='' WHERE instance_id=$1 AND handle=$2", id, handle)
		return err
	})
	if err != nil {
		if err != pgx.ErrNoRows {
			d.logger.Warn("claim direct peer", "err", err)
		}
		return
	}
	notifyWorkspaceSync(ctx, d.store.pool, org, "swarms", "")
	meta := map[string]string{"swarm_instance_id": id, "machine_pool": pool}
	prompt := directSwarmPrompt(handle, roster, instructions, updates, initial)
	body := "The sender no longer has access to this participant."
	failed := true
	statusReason := "Access unavailable"
	if d.store.inTeam(ctx, org, caller, team) && d.store.CanUserAccessProfile(ctx, org, caller, false, profileID, "") == nil {
		res, runErr := d.runSwarmTurn(ctx, org, caller, profileID, slug, handle, chat, prompt, meta)
		if crypto.IsUUID(res.ChatID) {
			chat = res.ChatID
		}
		body = swarmReply(res.FinalText)
		if runErr != nil || res.Status == "failed" || res.Status == "cancelled" {
			body = "The turn did not complete."
			failed = true
			statusReason = "Turn did not complete"
		} else {
			failed = false
			statusReason = ""
		}
	}
	err = db.WithTx(ctx, d.store.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT id FROM swarm_instances WHERE id=$1 FOR UPDATE", id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE swarm_peers SET running=false,chat_id=NULLIF($3,'')::uuid,consumed=$4,turn_started_at=NULL,last_activity_at=now(),last_failed=$5,status_reason=$6 WHERE instance_id=$1 AND handle=$2`, id, handle, chat, seq, failed, statusReason); err != nil {
			return err
		}
		if body == "" {
			return nil
		}
		return postToPeers(ctx, tx, id, "@"+handle, body, caller, handle, false)
	})
	if err != nil {
		d.logger.Error("complete direct peer", "err", err)
		return
	}
	notifyWorkspaceSync(ctx, d.store.pool, org, "swarms", "")
	d.runPendingPeers(org, id)
}

func directSwarmPrompt(handle string, roster []string, instructions string, updates []DirectPost, initial bool) string {
	var b strings.Builder
	participants := swarmAudience(roster)
	fmt.Fprintf(&b, "You are @%s in a team conversation. Participants: %s. Your final reply is shared with the team. Address a peer by @handle to wake them.\n%s\n%s\n%s\nNew messages:\n", handle, participants, swarmMessageGuidance, sharedConversationGuidance, instructions)
	for index, post := range updates {
		agent := false
		targets := post.AddressedHandles
		plain := stripMarkdownCode(post.Body)
		for _, peer := range roster {
			if post.Author == "@"+peer {
				agent = true
			}
			if post.AddressedHandles == nil && !(initial && index == 0) && bodyMentionsToken(plain, peer) {
				targets = append(targets, peer)
			}
		}
		if agent {
			fmt.Fprintf(&b, "%s (agent): %s\n", post.Author, post.Body)
		} else {
			fmt.Fprintf(&b, "Sender: %s (human)\nAudience: %s\nMessage:\n%s\n", post.Author, swarmAudience(targets), post.Body)
		}
	}
	return b.String()
}
