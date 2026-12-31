package channels

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/db"
)

const verificationContract = `{"type":"object","required":["verdict","evidence"],"properties":{"verdict":{"enum":["pass","revise"]},"evidence":{"type":"string","pattern":"\\S"}}}`

func validPlan(mode string) bool {
	return mode == "solo" || mode == "parallel" || mode == "verified"
}

func CoordinationInstructions(mode string) string {
	switch mode {
	case "solo":
		return "Handle this Task yourself. Work through dependent steps in order. If you lack required access, describe the blocker."
	case "parallel":
		return "Delegate separate evidence or work streams to workers using task_swarm_spawn_worker. Collect and acknowledge their results and reconcile conflicting evidence before review."
	case "verified":
		return "Delegate production to a worker. For each completed output, use task_swarm_spawn_worker with source_assignment set to its assignment ID and omit output_schema to start a fresh verifier. Require an independent check against the brief and original sources. Read, address dissent and acknowledge both results before review."
	default:
		return "Choose how to work using task_swarm_assignment(action=plan, task_id, mode, brief). Explain your choice in brief for the Task owner. Use solo for dependent steps or a bounded question, parallel for independent work streams, verified for consequential claims needing an independent check. Record the plan before spawning workers or completing the Task."
	}
}

// PlanCoordination records a Lead's decision once, before starting the work.
func (s *Store) PlanCoordination(ctx context.Context, org, task, lead, mode, reason string) error {
	reason = strings.TrimSpace(reason)
	if !validPlan(mode) || reason == "" {
		return errBadRequest("choose solo, parallel or verified and explain why in brief")
	}
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ch, proj *string
		err := tx.QueryRow(ctx, `UPDATE channel_tasks t SET coordination_plan=$4,coordination_reason=$5,updated_at=now()
 WHERE t.org_id=$1 AND t.id=$2 AND t.deleted_at IS NULL AND t.coordination_policy='adaptive'
 AND (t.coordination_plan='' OR (t.coordination_plan=$4 AND t.coordination_reason=$5))
 AND NOT t.swarm_paused AND t.status NOT IN ('blocked','done','cancelled')
 AND ($4<>'solo' OR t.collaboration='adaptive') AND ($4<>'solo' OR NOT EXISTS (SELECT 1 FROM task_swarm_members w WHERE w.task_id=t.id AND w.role='worker' AND w.status NOT IN ('failed','done')))
 AND EXISTS (SELECT 1 FROM task_swarm_members m WHERE m.org_id=t.org_id AND m.task_id=t.id AND m.id=$3 AND m.role='lead' AND m.status='working')
 RETURNING channel_id::text,project_id::text`, org, task, lead, mode, reason).Scan(&ch, &proj)
		if err == pgx.ErrNoRows {
			return errBadRequest("only the working Lead may choose an undecided adaptive plan")
		}
		if err != nil {
			return err
		}
		return notifyTasksChanged(ctx, tx, org, ch, proj, task)
	})
}

func checkCoordination(ctx context.Context, tx pgx.Tx, org, task string) error {
	var policy, plan string
	if err := tx.QueryRow(ctx, `SELECT coordination_policy,coordination_plan FROM channel_tasks WHERE org_id=$1 AND id=$2 FOR UPDATE`, org, task).Scan(&policy, &plan); err != nil {
		return err
	}
	if policy == "" || plan == "solo" {
		return nil
	}
	if plan == "" {
		return errBadRequest("the Lead must record a coordination plan before review")
	}
	var complete bool
	err := tx.QueryRow(ctx, `WITH outputs AS (
 SELECT d.* FROM swarm_delegations d JOIN task_swarm_members m ON m.id=d.supervisor_id
 WHERE d.org_id=$1 AND d.task_id=$2 AND m.role='lead' AND d.outcome='completed' AND d.stale_since IS NULL
 AND d.source_assignment IS NULL AND NOT EXISTS (
 SELECT 1 FROM swarm_delegations newer WHERE newer.worker_id=d.worker_id AND newer.created_at>d.created_at AND newer.outcome='completed'))
 SELECT EXISTS(SELECT 1 FROM outputs) AND NOT EXISTS(SELECT 1 FROM swarm_delegations WHERE task_id=$2 AND outcome IS NULL) AND NOT EXISTS(
 SELECT 1 FROM outputs o WHERE o.acknowledged_at IS NULL OR ($3='verified' AND NOT EXISTS(
 SELECT 1 FROM swarm_delegations v WHERE v.source_assignment=o.id AND v.task_id=o.task_id
 AND v.supervisor_id=o.supervisor_id AND v.worker_id<>o.worker_id AND v.outcome='completed'
 AND v.stale_since IS NULL AND v.acknowledged_at IS NOT NULL AND v.result->>'verdict'='pass'
 AND NOT EXISTS (SELECT 1 FROM swarm_delegations n WHERE n.source_assignment=o.id AND n.outcome='completed' AND n.created_at>v.created_at))))`, org, task, plan).Scan(&complete)
	if err != nil {
		return err
	}
	if !complete {
		return errBadRequest("complete and acknowledge fresh worker outputs and any required independent checks before review")
	}
	return nil
}
