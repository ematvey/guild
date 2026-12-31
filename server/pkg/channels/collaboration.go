package channels

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/db"
)

type CollaborationInput struct {
	Action, ID, Title, Body, Target, ArtifactID, Kind, Evidence string
	Revision                                                    int64
	DependsOn                                                   []string
}

func configureCollaboration(ctx context.Context, tx pgx.Tx, task string, spawn bool, policy, style string) error {
	if !spawn {
		if policy != "" || style != "" {
			return errBadRequest("choose coordination and collaboration when assigning a swarm")
		}
		return nil
	}
	if policy == "" {
		if err := tx.QueryRow(ctx, "SELECT coordination_policy FROM channel_tasks WHERE id=$1", task).Scan(&policy); err != nil {
			return err
		}
	}
	if !validPlan(policy) && policy != "adaptive" {
		return errBadRequest("unknown coordination strategy")
	}
	if style == "" {
		style = "adaptive"
	}
	switch style {
	case "adaptive", "independent", "collaborative", "adversarial", "pipeline", "shared_workspace":
	case "independent_check":
		if policy == "adaptive" {
			policy = "verified"
		}
		if policy != "verified" {
			return errBadRequest("independent check requires verified coordination")
		}
	default:
		return errBadRequest("unknown collaboration strategy")
	}
	if policy == "solo" && style != "adaptive" {
		return errBadRequest("solo work cannot use a peer strategy")
	}
	_, err := tx.Exec(ctx, `UPDATE channel_tasks SET coordination_policy=$2,coordination_plan=CASE WHEN $2='adaptive' THEN '' ELSE $2 END, collaboration=$3,collaboration_reason='' WHERE id=$1`, task, policy, style)
	return err
}

func collaborationInstructions(state TaskSwarmState) string {
	var guide string
	switch state.Collaboration {
	case "independent":
		guide = "Work independently. Keep findings separate until the Lead synthesizes them."
	case "collaborative":
		guide = "Coordinate directly with peers. Exchange dependencies and evidence, confirm receipt and adapt your work to their findings."
	case "adversarial":
		guide = "Develop competing hypotheses. Challenge a specific published claim with counterevidence using dispute_artifact. The Lead reconciles disagreements using resolve_dispute before review."
	case "pipeline":
		guide = "Set up dependent work items with depends_on. Finish each stage and publish its output before the next worker claims the dependent item. Notify the next worker."
	case "shared_workspace":
		guide = "Maintain shared working documents, facts and decisions. Read the latest revisions before editing. Reconcile concurrent edits and cite the artifact in your submission."
	case "independent_check":
		guide = "Use a fresh verifier for every output. The verifier independently tests the claim against original evidence before reading any peer interpretation."
	default:
		guide = "For delegated work you may set the peer strategy before spawning via task_swarm_collaborate(action=choose_collaboration,target,body reason). Adapt collaboration to the problem. Use independent contributions for separate questions, peer discussion for dependencies, and explicit disputes for conflicting evidence."
	}
	if state.CoordinationPlan == "solo" {
		return "Work alone. You may publish a working document with task_swarm_collaborate."
	}
	if state.Collaboration != "adaptive" && state.CoordinationPlan == "" {
		guide = "A peer strategy was selected. Choose parallel or verified, never solo. " + guide
	}
	return guide + " Use task_swarm_roster for handles, task_swarm_post with to_handle to message another member directly without a new task, or @mention on the board. Use task_swarm_collaborate to discover, create, claim, transfer or complete shared work, publish versioned artifacts, facts or decisions and track disputes. Finish claimed work before submitting your assignment. Messages do not settle assignments. Resolve open work and disputes before review."
}

// ChooseCollaboration lets a Lead specialize an adaptive interaction policy
// before delegation, without rewriting the human's fixed selection.
func (s *Store) ChooseCollaboration(ctx context.Context, org, task, member string, in CollaborationInput) (any, error) {
	switch in.Target {
	case "independent", "collaborative", "adversarial", "pipeline", "shared_workspace", "independent_check":
	default:
		return nil, errBadRequest("choose a collaboration strategy in target")
	}
	if strings.TrimSpace(in.Body) == "" {
		return nil, errBadRequest("explain the strategy in body")
	}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var ch, pr *string
		err := tx.QueryRow(ctx, `UPDATE channel_tasks t SET collaboration=$4,collaboration_reason=$5,updated_at=now()
 WHERE id=$1 AND org_id=$2 AND deleted_at IS NULL AND NOT swarm_paused AND status NOT IN ('done','needs_review','cancelled','blocked')
 AND collaboration='adaptive' AND coordination_plan IN ('parallel','verified')
 AND ($4<>'independent_check' OR coordination_plan='verified')
 AND EXISTS(SELECT 1 FROM task_swarm_members m WHERE m.task_id=t.id AND m.role='lead' AND m.id=$3 AND m.status='working')
 AND NOT EXISTS(SELECT 1 FROM task_swarm_members m WHERE m.task_id=t.id AND m.role='worker')
 RETURNING channel_id::text,project_id::text`, task, org, member, in.Target, in.Body).Scan(&ch, &pr)
		if err == pgx.ErrNoRows {
			return errBadRequest("only the working Lead can choose adaptive collaboration before delegation after selecting parallel or verified coordination")
		}
		if err != nil {
			return err
		}
		return notifyTasksChanged(ctx, tx, org, ch, pr, task)
	})
	return map[string]string{"collaboration": in.Target, "guide": collaborationInstructions(TaskSwarmState{Collaboration: in.Target})}, err
}
