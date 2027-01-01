package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"guild.dev/server/pkg/db"
)

type localSchemaLoader struct{}

func (localSchemaLoader) Load(string) (any, error) {
	return nil, errors.New("external schema references are disabled")
}
func compileOutput(raw json.RawMessage) (*jsonschema.Schema, error) {
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(localSchemaLoader{})
	const uri = "https://example.test/result.json"
	if err := c.AddResource(uri, doc); err != nil {
		return nil, err
	}
	return c.Compile(uri)
}

// Delegations are visible to their two endpoints. Reading is repeatable until
// the supervisor explicitly acknowledges a particular result.
func (s *Store) Delegations(ctx context.Context, org, task, member string) (json.RawMessage, error) {
	var out json.RawMessage
	err := s.pool.QueryRow(ctx, `SELECT coalesce(jsonb_agg(to_jsonb(d) || jsonb_build_object('source_result',src.result,'question',q.body,'answer',a.body,'state',
 coalesce(d.outcome,case when d.question_id IS NOT NULL AND d.answer_id IS NULL then 'waiting_for_human'
 when exists(select 1 from active_swarm_children n where n.member_id=d.worker_id) or exists(select 1 from swarm_delegations c where c.supervisor_id=d.worker_id and c.outcome is null) then 'waiting_for_children'
 when exists(select 1 from swarm_delegations c where c.supervisor_id=d.worker_id and c.acknowledged_at is null) then 'result_available'
 else m.status end)) order by d.created_at,d.id),'[]')
 FROM swarm_delegations d JOIN task_swarm_members m ON m.id=d.worker_id
 LEFT JOIN swarm_delegations src ON src.id=d.source_assignment AND src.task_id=d.task_id
 LEFT JOIN channel_task_comments q ON q.id=d.question_id LEFT JOIN channel_task_comments a ON a.id=d.answer_id
 WHERE d.org_id=$1 AND d.task_id=$2 AND (d.supervisor_id=$3 OR d.worker_id=$3) AND d.acknowledged_at IS NULL`, org, task, member).Scan(&out)
	return out, err
}

func (s *Store) AcknowledgeDelegation(ctx context.Context, org, task, member, id string) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ch, project *string
		if err := tx.QueryRow(ctx, `SELECT channel_id::text,project_id::text FROM channel_tasks WHERE id=$1 AND org_id=$2 FOR UPDATE`, task, org).Scan(&ch, &project); err != nil {
			return err
		}
		var found bool
		if err := tx.QueryRow(ctx, `SELECT acknowledged_at IS NOT NULL FROM swarm_delegations WHERE org_id=$1 AND task_id=$2 AND supervisor_id=$3 AND id=$4 AND outcome IS NOT NULL FOR UPDATE`, org, task, member, id).Scan(&found); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errors.New("no settled assignment for this supervisor")
			}
			return err
		}
		if found {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE swarm_delegations SET acknowledged_at=now() WHERE id=$1`, id); err != nil {
			return err
		}
		return notifyTasksChanged(ctx, tx, org, ch, project, task)
	})
}

func (s *Store) ContinueDelegation(ctx context.Context, org, task, parent, worker, brief string, schema json.RawMessage, callerUserID string, callerIsAdmin bool) (string, error) {
	if strings.TrimSpace(brief) == "" {
		return "", errors.New("brief required")
	}
	if schema != nil {
		if _, err := compileOutput(schema); err != nil {
			return "", err
		}
	}
	caller := strings.TrimSpace(callerUserID)
	var id string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channel, project *string
		if err := tx.QueryRow(ctx, `SELECT channel_id::text,project_id::text FROM channel_tasks WHERE id=$1 AND org_id=$2 AND deleted_at IS NULL AND NOT swarm_paused FOR UPDATE`, task, org).Scan(&channel, &project); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE task_swarm_members m SET status='idle',brief=$5,updated_at=now()
 WHERE m.org_id=$1 AND m.task_id=$2 AND m.supervisor_id=$3 AND m.id=$4 AND m.status IN ('done','failed','idle')
 AND EXISTS(SELECT 1 FROM channel_tasks t WHERE t.id=m.task_id AND (t.assignee_type IS DISTINCT FROM 'swarm' OR EXISTS(SELECT 1 FROM agent_swarms a WHERE a.id=t.assignee_id AND a.org_id=t.org_id AND m.profile_id=ANY(a.participant_profile_ids))))
 AND EXISTS(SELECT 1 FROM task_swarm_members p WHERE p.id=$3 AND p.status IN ('idle','working'))
 AND NOT EXISTS(SELECT 1 FROM swarm_delegations d WHERE d.worker_id=m.id AND d.acknowledged_at IS NULL)`, org, task, parent, worker, brief)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("worker unavailable or previous assignment unacknowledged")
		}
		if err := tx.QueryRow(ctx, `INSERT INTO swarm_delegations(org_id,task_id,supervisor_id,worker_id,brief,output_schema,destination_machine,caller_user_id,caller_is_admin)
 SELECT $1,$2,$3,$4,$5,$6,
        coalesce((SELECT destination_machine FROM swarm_delegations WHERE worker_id=$4 ORDER BY created_at DESC LIMIT 1),''),
        coalesce(NULLIF($7,'')::uuid,(SELECT caller_user_id FROM swarm_delegations WHERE worker_id=$4 ORDER BY created_at DESC LIMIT 1)),
        CASE WHEN NULLIF($7,'') IS NOT NULL THEN $8 ELSE coalesce((SELECT caller_is_admin FROM swarm_delegations WHERE worker_id=$4 ORDER BY created_at DESC LIMIT 1),false) END
 RETURNING id::text`, org, task, parent, worker, brief, schema, caller, callerIsAdmin).Scan(&id); err != nil {
			return err
		}
		return notifyTasksChanged(ctx, tx, org, channel, project, task)
	})
	return id, err
}

// SubmitDelegation serializes settlement with child creation on the task row.
func (s *Store) SubmitDelegation(ctx context.Context, org, task, worker, id string, result any) (string, error) {
	return s.submitDelegation(ctx, org, task, worker, id, result, nil)
}

// Final replies belong to a claimed turn. Check it under the same task lock used by turn claims.
func (s *Store) submitDelegation(ctx context.Context, org, task, worker, id string, result any, expectedTurn *int) (string, error) {
	var parent string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channel, project *string
		if err := tx.QueryRow(ctx, `SELECT channel_id::text,project_id::text FROM channel_tasks WHERE id=$1 AND org_id=$2 AND deleted_at IS NULL FOR UPDATE`, task, org).Scan(&channel, &project); err != nil {
			return err
		}
		var pending bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM swarm_steer_recipients WHERE member_id=$1 AND claimed_turn IS NULL)`, worker).Scan(&pending); err != nil {
			return err
		}
		if pending {
			return errors.New("a new human instruction is queued for the next turn; revise before submitting")
		}
		var schema json.RawMessage
		if err := tx.QueryRow(ctx, `SELECT d.supervisor_id::text, d.output_schema
			FROM swarm_delegations d JOIN task_swarm_members m ON m.id = d.worker_id
			WHERE d.org_id = $1 AND d.task_id = $2 AND d.worker_id = $3 AND d.id = $4
			  AND d.outcome IS NULL AND (d.question_id IS NULL OR d.answer_id IS NOT NULL)
			  AND m.status IN ('idle', 'working')
			  AND ($5::integer IS NULL OR (m.status = 'working' AND m.turn_count = $5))
			FOR UPDATE`, org, task, worker, id, expectedTurn).Scan(&parent, &schema); err != nil {
			return err
		}
		if schema != nil {
			compiled, err := compileOutput(schema)
			if err != nil {
				return err
			}
			if err := compiled.Validate(result); err != nil {
				return fmt.Errorf("invalid assignment result: %w", err)
			}
		}
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE swarm_delegations SET outcome='completed',settled_at=now(),result=$2 WHERE id=$1
 AND NOT EXISTS(SELECT 1 FROM active_swarm_children WHERE member_id=$3)
 AND NOT EXISTS(SELECT 1 FROM swarm_delegations WHERE supervisor_id=$3 AND acknowledged_at IS NULL)`, id, raw, worker)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("wait for and acknowledge child results first")
		}
		if _, err := tx.Exec(ctx, `UPDATE task_swarm_members SET status='done',updated_at=now() WHERE id=$1`, worker); err != nil {
			return err
		}
		return notifyTasksChanged(ctx, tx, org, channel, project, task)
	})
	return parent, err
}

// Recover missed notifications under the invoking member recorded on the
// delegation (falling back to the supervisor chat creator for legacy rows).
// Multiple servers compete for a single delivery lease.
func (m *SwarmMonitor) recoverResults(ctx context.Context) error {
	if m.dispatcher == nil {
		return nil
	}
	if err := m.recoverTaskComments(ctx); err != nil {
		return err
	}
	if err := m.recoverSteering(ctx); err != nil {
		return err
	}
	rows, err := m.store.pool.Query(ctx, `WITH ready AS (
 SELECT d.id,
        COALESCE(d.caller_user_id, c.user_id) AS user_id,
        CASE WHEN d.caller_user_id IS NOT NULL THEN d.caller_is_admin ELSE false END AS is_admin,
        CASE WHEN d.outcome IS NULL THEN d.worker_id ELSE d.supervisor_id END AS target
 FROM swarm_delegations d JOIN task_swarm_members w ON w.id=d.worker_id
 JOIN task_swarm_members p ON p.id=d.supervisor_id
 JOIN chats c ON c.id=p.chat_id AND c.org_id=d.org_id
 JOIN channel_tasks t ON t.id=d.task_id
 WHERE d.acknowledged_at IS NULL AND (
 (d.settled_at IS NOT NULL AND p.status='idle') OR
 (d.outcome IS NULL AND (d.started_at IS NULL OR d.answer_pending OR d.resume_pending) AND w.status='idle' AND p.status IN ('working','idle')))
 AND coalesce(d.last_notified_at,d.settled_at,d.created_at)<$1
 AND NOT t.swarm_paused AND t.deleted_at IS NULL AND c.deleted_at IS NULL
 FOR UPDATE OF d SKIP LOCKED
 ), leased AS (
 UPDATE swarm_delegations d SET last_notified_at=now() FROM ready r WHERE d.id=r.id
 RETURNING d.org_id,d.task_id,r.target,r.user_id,r.is_admin)
 SELECT DISTINCT org_id::text,task_id::text,target::text,user_id::text,is_admin FROM leased`, m.now().Add(-m.graceWindow))
	if err != nil {
		return err
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (SwarmDispatchEvent, error) {
		ev := SwarmDispatchEvent{TriggerSummary: "Read pending assignments and acknowledge child results with task_swarm_assignment."}
		err := row.Scan(&ev.OrgID, &ev.TaskID, &ev.MemberID, &ev.CallerUserID, &ev.CallerIsAdmin)
		return ev, err
	})
	if err != nil {
		return err
	}
	for _, ev := range events {
		go m.dispatcher.DispatchSwarmMember(ctx, ev)
	}
	return nil
}

// AskDecision publishes a human question on the task. Only a threaded reply
// from a human with task write access resolves it. It grants no permissions.
const decisionPrefix = "Decision requested: "

func (s *Store) AskDecision(ctx context.Context, org, task, worker, id, body string) (string, error) {
	if strings.TrimSpace(body) == "" {
		return "", errors.New("question required")
	}
	var comment string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channel, project *string
		if err := tx.QueryRow(ctx, `SELECT channel_id::text,project_id::text FROM channel_tasks WHERE id=$1 AND org_id=$2 AND deleted_at IS NULL FOR UPDATE`, task, org).Scan(&channel, &project); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO channel_task_comments(id,org_id,task_id,kind,author_profile_id,author_label,sender_member_id,sender_handle,body)
 SELECT gen_random_uuid(),org_id,task_id,'comment',profile_id,handle,id,handle,$4 FROM task_swarm_members WHERE org_id=$1 AND task_id=$2 AND id=$3 AND status IN ('working','idle') RETURNING id::text`, org, task, worker, decisionPrefix+body).Scan(&comment); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE swarm_delegations SET question_id=$5,answer_id=NULL,answer_pending=false WHERE org_id=$1 AND task_id=$2 AND worker_id=$3 AND id=$4 AND outcome IS NULL AND (question_id IS NULL OR answer_id IS NOT NULL)`, org, task, worker, id, comment)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errors.New("no active assignment or already waiting for a decision")
		}
		return notifyTasksChanged(ctx, tx, org, channel, project, task)
	})
	return comment, err
}
