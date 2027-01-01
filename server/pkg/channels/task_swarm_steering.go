package channels

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

// Human review data never enters the peer roster tool. Only members with
// write access see assignment results in the Task detail snapshot.
func (s *Store) loadSwarmReview(ctx context.Context, org, task, user string, state *TaskSwarmState) error {
	return s.pool.QueryRow(ctx, `SELECT jsonb_build_object(
 'revision', t.review_revision,
 'can_review', t.reviewer_user_id IS NULL OR t.reviewer_user_id=$3,
 'assignments', coalesce((SELECT jsonb_agg(jsonb_build_object('id',d.id,'brief',d.brief,
 'worker',m.handle,'supervisor',p.handle,'source_assignment',d.source_assignment,'result',d.result,
 'acknowledged',d.acknowledged_at IS NOT NULL,'stale_since',d.stale_since,
 'state',coalesce(d.outcome,case when d.question_id IS NOT NULL AND d.answer_id IS NULL then 'waiting for answer'
 when d.answer_pending then 'answer queued' when d.started_at IS NULL then 'queued' else m.status end))
 ORDER BY d.created_at DESC,d.id) FROM swarm_delegations d JOIN task_swarm_members m ON m.id=d.worker_id
 JOIN task_swarm_members p ON p.id=d.supervisor_id WHERE d.task_id=t.id),'[]'),
 'revisions', coalesce((SELECT jsonb_agg(jsonb_build_object('revision',r.revision,'scope',r.scope,
 'author',r.author_label,'message',r.message,'created_at',r.created_at,'assignment_id',r.assignment_id,
 'recipients',coalesce((SELECT jsonb_agg(jsonb_build_object('handle',m.handle,'turn',x.claimed_turn,'status',m.status) ORDER BY m.handle)
 FROM swarm_steer_recipients x JOIN task_swarm_members m ON m.id=x.member_id
 WHERE x.task_id=t.id AND x.revision=r.revision),'[]')) ORDER BY r.revision DESC)
 FROM swarm_steers r WHERE r.task_id=t.id),'[]'))
 FROM channel_tasks t WHERE t.org_id=$1 AND t.id=$2 AND t.deleted_at IS NULL`, org, task, user).Scan(&state.Review)
}

type steerRequest struct {
	Scope    string `json:"scope"`
	MemberID string `json:"member_id"`
	Message  string `json:"message"`
	Revision *int64 `json:"revision"`
}

func (h *Handler) handleSteerTaskSwarm(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errInternal("missing caller"))
		return
	}
	id := r.PathValue("task_id")
	var in steerRequest
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, err)
		return
	}
	in.Message = strings.TrimSpace(in.Message)
	if !crypto.IsUUID(id) || in.Revision == nil || in.Message == "" || !((in.Scope == "worker" && crypto.IsUUID(in.MemberID)) || ((in.Scope == "task") && in.MemberID == "")) {
		writeError(w, errBadRequest("choose a scope and provide an instruction and current revision"))
		return
	}
	ctx := r.Context()
	task, err := h.store.GetTaskByID(ctx, c.OrgID, c.UserID, c.IsAdmin, id)
	if err != nil {
		writeError(w, err)
		return
	}
	if err = h.store.CheckTaskWritePermission(ctx, c.OrgID, c.UserID, c.IsAdmin, task); err != nil {
		writeError(w, err)
		return
	}
	var recipients []string
	err = db.WithTx(ctx, h.store.pool, func(tx pgx.Tx) error {
		var current int64
		var ch, project *string
		if err := tx.QueryRow(ctx, `SELECT review_revision,channel_id::text,project_id::text FROM channel_tasks WHERE id=$1 AND org_id=$2 AND deleted_at IS NULL FOR UPDATE`, id, c.OrgID).Scan(&current, &ch, &project); err != nil {
			return err
		}
		if current != *in.Revision {
			return reviewChanged()
		}
		var err error
		recipients, err = recordSteer(ctx, tx, id, c.UserID, in.Scope, in.MemberID, in.Message, "")
		if err != nil {
			return err
		}
		if len(recipients) == 0 {
			return errConflict("no_recipient", "No active recipient. Check the roster.")
		}
		return notifyTasksChanged(ctx, tx, c.OrgID, ch, project, id)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	if h.swarmDispatcher != nil {
		for _, recipient := range recipients {
			go h.swarmDispatcher.DispatchSwarmMember(context.Background(), SwarmDispatchEvent{OrgID: c.OrgID, TaskID: id, MemberID: recipient, CallerUserID: c.UserID, CallerIsAdmin: c.IsAdmin, TriggerSummary: "Review the new steering instruction.", PostFinalText: true})
		}
	}
	writeJSON(w, http.StatusOK, map[string]int{"queued": len(recipients)})
}

func reviewChanged() error {
	return errConflict("review_changed", "The task or its evidence changed. Review the latest version before continuing.")
}

// recordSteer runs under the Task row lock. Completed evidence stays readable
// and is marked stale only when its scope is affected.
func recordSteer(ctx context.Context, tx pgx.Tx, task, user, scope, member, message, assignment string) ([]string, error) {
	var rev int64
	if err := tx.QueryRow(ctx, `UPDATE channel_tasks SET review_revision=review_revision+1,updated_at=now() WHERE id=$1 RETURNING review_revision`, task).Scan(&rev); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO swarm_steers(task_id,revision,scope,author_id,author_label,message,assignment_id)
 SELECT t.id,$2,$3,u.id,coalesce(nullif(u.display_name,''),u.email),$5,nullif($6,'')::uuid
 FROM channel_tasks t JOIN users u ON u.org_id=t.org_id WHERE t.id=$1 AND u.id=$4`, task, rev, scope, user, message, assignment); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE swarm_delegations SET stale_since=$2 WHERE task_id=$1 AND outcome='completed' AND stale_since IS NULL
 AND ($3='task' OR ($3='worker' AND worker_id=nullif($4,'')::uuid) OR ($3='changes' AND id=nullif($5,'')::uuid))`, task, rev, scope, member, assignment); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `INSERT INTO swarm_steer_recipients(task_id,revision,member_id)
 SELECT task_id,$2,id FROM task_swarm_members m WHERE task_id=$1 AND status IN ('idle','working','paused')
 AND ($3='task' OR ($3='changes' AND supervisor_id IS NULL) OR ($3='worker' AND role='worker' AND id=nullif($4,'')::uuid))
 AND (NOT EXISTS(SELECT 1 FROM swarm_delegations WHERE worker_id=m.id) OR EXISTS(SELECT 1 FROM swarm_delegations WHERE worker_id=m.id AND outcome IS NULL))
 RETURNING member_id::text`, task, rev, scope, member)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func claimSteers(ctx context.Context, tx pgx.Tx, m *TaskSwarmMember) error {
	// New workers inherit Task-wide revisions, including ones recorded before spawn.
	var body string
	err := tx.QueryRow(ctx, `WITH claimed AS (
 UPDATE swarm_steer_recipients SET claimed_turn=$3 WHERE task_id=$1 AND member_id=$2 AND claimed_turn IS NULL RETURNING revision)
 SELECT coalesce(string_agg(format('Revision %s (%s, %s): %s',revision,scope,author_label,message),E'\n' ORDER BY revision),'')
 FROM swarm_steers WHERE task_id=$1 AND (revision IN (SELECT revision FROM claimed) OR (scope='task' AND $3=1))`, m.TaskID, m.ID, m.TurnCount).Scan(&body)
	m.Steering = body
	return err
}

func checkSteeringReview(ctx context.Context, tx pgx.Tx, org, task, user string, p UpdateTaskPatch) error {
	var rev int64
	var status string
	var pending, stale bool
	if err := tx.QueryRow(ctx, `SELECT review_revision,status FROM channel_tasks WHERE id=$1 AND org_id=$2 FOR UPDATE`, task, org).Scan(&rev, &status); err != nil {
		return err
	}
	if p.ReviewRevision != nil && (*p.ReviewRevision != rev || status != "needs_review") {
		return reviewChanged()
	}
	if p.ReviewAction != "" && p.ReviewRevision == nil && rev != 0 {
		return reviewChanged()
	}
	if p.ReviewAction == "request_changes" {
		if p.ReviewAssignmentID != "" {
			var handle string
			if err := tx.QueryRow(ctx, `SELECT m.handle FROM swarm_delegations d JOIN task_swarm_members m ON m.id=d.worker_id WHERE d.task_id=$1 AND d.id=$2 AND d.outcome='completed'`, task, p.ReviewAssignmentID).Scan(&handle); err != nil {
				return reviewChanged()
			}
			p.ReviewFeedback = fmt.Sprintf("Revisit @%s result %s. %s", handle, p.ReviewAssignmentID, p.ReviewFeedback)
		}
		if _, err := tx.Exec(ctx, `UPDATE task_swarm_members SET status='idle' WHERE task_id=$1 AND supervisor_id IS NULL AND status='done'`, task); err != nil {
			return err
		}
		var hasParticipants bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM task_swarm_members WHERE task_id=$1 AND supervisor_id IS NULL)`, task).Scan(&hasParticipants); err != nil {
			return err
		}
		if hasParticipants && (p.ReviewRevision != nil || rev != 0) {
			if _, err := recordSteer(ctx, tx, task, user, "changes", "", p.ReviewFeedback, p.ReviewAssignmentID); err != nil {
				return err
			}
		}
	} else {
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM swarm_steer_recipients r JOIN task_swarm_members m ON m.id=r.member_id WHERE r.task_id=$1 AND r.claimed_turn IS NULL AND m.status NOT IN ('failed','done')),
 EXISTS(SELECT 1 FROM swarm_delegations d WHERE d.task_id=$1 AND d.stale_since IS NOT NULL AND NOT EXISTS(SELECT 1 FROM swarm_delegations n WHERE n.worker_id=d.worker_id AND n.outcome='completed' AND n.stale_since IS NULL))`, task).Scan(&pending, &stale); err != nil {
			return err
		}
		if pending {
			return errConflict("steering_pending", "Wait for queued instructions to reach their recipients.")
		}
		if stale && (p.ReviewAction != "approve" || strings.TrimSpace(p.ReviewFeedback) == "") {
			return errConflict("review_stale", "Request fresh evidence or explain why the earlier result still applies.")
		}
	}
	if p.ReviewAction != "" {
		label := "Approved"
		if p.ReviewAction == "request_changes" {
			label = "Changes requested"
		}
		_, err := tx.Exec(ctx, `INSERT INTO channel_task_comments(id,org_id,task_id,kind,author_user_id,author_label,body)
 SELECT gen_random_uuid(),org_id,$1,'comment',id,coalesce(nullif(display_name,''),email),$4 FROM users WHERE org_id=$2 AND id=$3`, task, org, user, strings.TrimSpace("**"+label+"**\n"+p.ReviewFeedback))
		return err
	}
	return nil
}

// Re-attempt pending work after pause, process restart or a missed dispatch.
// The member claim consumes queued revisions under the same task lock.
func (m *SwarmMonitor) recoverSteering(ctx context.Context) error {
	rows, err := m.store.pool.Query(ctx, `SELECT DISTINCT ON (w.id) t.org_id::text,t.id::text,w.id::text,u.id::text,u.role='admin'
 FROM swarm_steer_recipients r JOIN swarm_steers s USING(task_id,revision)
 JOIN channel_tasks t ON t.id=r.task_id JOIN task_swarm_members w ON w.id=r.member_id
 JOIN users u ON u.id=s.author_id AND u.org_id=t.org_id
 WHERE w.status='idle' AND r.claimed_turn IS NULL AND NOT t.swarm_paused
 AND t.deleted_at IS NULL AND s.created_at<$1 ORDER BY w.id,s.revision DESC`, m.now().Add(-m.graceWindow))
	if err != nil {
		return err
	}
	events, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SwarmDispatchEvent, error) {
		e := SwarmDispatchEvent{TriggerSummary: "Review pending human instructions.", PostFinalText: true}
		err := r.Scan(&e.OrgID, &e.TaskID, &e.MemberID, &e.CallerUserID, &e.CallerIsAdmin)
		return e, err
	})
	if err != nil {
		return err
	}
	return m.dispatchHumanRequests(ctx, events)
}
func (m *SwarmMonitor) dispatchHumanRequests(ctx context.Context, events []SwarmDispatchEvent) error {
	for _, ev := range events {
		t, err := m.store.GetTaskByID(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, ev.TaskID)
		if err == nil && m.store.CheckTaskWritePermission(ctx, ev.OrgID, ev.CallerUserID, ev.CallerIsAdmin, t) == nil {
			go m.dispatcher.DispatchSwarmMember(ctx, ev)
		}
	}
	return nil
}

// A public comment and its task timestamp are written together. Recover only
// plain, unanswered requests that are still the latest change on a task.
// Explicit mentions and decision replies have their own recipients.
func (m *SwarmMonitor) recoverTaskComments(ctx context.Context) error {
	rows, err := m.store.pool.Query(ctx, `SELECT t.org_id::text,t.id::text,w.id::text,u.id::text,u.role='admin',
 c.id::text,c.author_label,c.body,c.created_at,c.swarm_message,c.metadata
 FROM channel_tasks t JOIN task_swarm_members w ON w.task_id=t.id AND w.supervisor_id IS NULL
 JOIN channel_task_comments c ON c.task_id=t.id AND c.created_at=t.updated_at
 JOIN users u ON u.id=c.author_user_id AND u.org_id=t.org_id
 WHERE u.active AND NOT t.swarm_paused AND t.deleted_at IS NULL
 AND w.status IN ('idle','done') AND c.kind='comment' AND c.author_profile_id IS NULL
 AND c.parent_comment_id IS NULL AND c.recipient_member_id IS NULL AND position('@' in c.body)=0
 AND (c.metadata->'swarm_targets' IS NULL OR c.metadata->'swarm_targets' ? w.id::text)
 AND c.created_at > coalesce(w.last_consumed_message_at,w.created_at) AND c.created_at<$1`, m.now().Add(-m.graceWindow))
	if err != nil {
		return err
	}
	events, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (SwarmDispatchEvent, error) {
		c := TaskComment{Kind: "comment"}
		e := SwarmDispatchEvent{TriggerMessage: &c, PostFinalText: true}
		err := r.Scan(&e.OrgID, &e.TaskID, &e.MemberID, &e.CallerUserID, &e.CallerIsAdmin, &c.ID, &c.AuthorLabel, &c.Body, &c.CreatedAt, &c.SwarmMessage, &c.Metadata)
		e.PostFinalText = !c.SwarmMessage || c.Metadata["swarm_targets"] != nil
		c.TaskID = e.TaskID
		c.AuthorUserID = &e.CallerUserID
		return e, err
	})
	if err != nil {
		return err
	}
	return m.dispatchHumanRequests(ctx, events)
}
