package channels

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const workSnapshotSQL = `COALESCE((SELECT jsonb_agg(to_jsonb(w) - 'task_id' ORDER BY w.created_at,w.id)
 FROM swarm_work_snapshot w WHERE w.task_id=$1),'[]'::jsonb)`

// The caller holds the Task lock through the status change.
func checkWork(ctx context.Context, tx pgx.Tx, task string) error {
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM swarm_work WHERE task_id=$1 AND result IS NULL)`, task).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return errConflict("work_pending", "Complete shared work before requesting review or closing the Task")
	}
	return nil
}

// CollaborateWork serializes discovery, claims and handoffs against Task review.
// A work owner does not receive supervisory rights over another worker.
func (s *Store) CollaborateWork(ctx context.Context, org, task, member string, in CollaborationInput) (any, error) {
	var result json.RawMessage
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channel, project *string
		var status, handle string
		var paused bool
		err := tx.QueryRow(ctx, `SELECT channel_id::text,project_id::text,status,swarm_paused
 FROM channel_tasks WHERE id=$1 AND org_id=$2 AND deleted_at IS NULL FOR UPDATE`, task, org).Scan(&channel, &project, &status, &paused)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("no such task")
		}
		if err != nil {
			return err
		}
		if paused || isClosedTaskStatus(status) {
			return errBadRequest("Task is not active")
		}
		err = tx.QueryRow(ctx, `SELECT handle FROM task_swarm_members
 WHERE task_id=$1 AND org_id=$2 AND id=$3 AND status='working' FOR UPDATE`, task, org, member).Scan(&handle)
		if errors.Is(err, pgx.ErrNoRows) {
			return errForbidden("Only a working member of this Task can manage shared work")
		}
		if err != nil {
			return err
		}
		if in.Action == "work_list" {
			return tx.QueryRow(ctx, "SELECT "+workSnapshotSQL, task).Scan(&result)
		}
		if status == "needs_review" {
			return errConflict("in_review", "Return the Task to active work before changing shared work")
		}
		var id string
		if in.Action == "work_create" {
			id, err = discoverWork(ctx, tx, task, handle, in)
		} else {
			id, err = changeWork(ctx, tx, task, member, handle, in)
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT to_jsonb(w) - 'task_id' FROM swarm_work_snapshot w WHERE task_id=$1 AND id=$2`, task, id).Scan(&result); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE channel_tasks SET updated_at=now() WHERE id=$1`, task); err != nil {
			return err
		}
		return notifyTasksChanged(ctx, tx, org, channel, project, task)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func discoverWork(ctx context.Context, tx pgx.Tx, task, creator string, in CollaborationInput) (string, error) {
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return "", errBadRequest("Work requires a title")
	}
	for _, dep := range in.DependsOn {
		if !crypto.IsUUID(dep) {
			return "", errBadRequest("Invalid work dependency")
		}
	}
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO swarm_work(task_id,title,body,creator,depends_on)
 SELECT $1,$2,$3,$4,COALESCE($5::uuid[],'{}')
 WHERE (SELECT count(*) FROM swarm_work WHERE task_id=$1 AND id=ANY($5::uuid[]))=$6
 RETURNING id::text`, task, title, strings.TrimSpace(in.Body), creator, in.DependsOn, len(in.DependsOn)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errBadRequest("Each dependency must be a distinct existing item on this Task")
	}
	return id, err
}

func changeWork(ctx context.Context, tx pgx.Tx, task, member, handle string, in CollaborationInput) (string, error) {
	if !crypto.IsUUID(in.ID) || in.Revision < 0 {
		return "", errBadRequest("Invalid work item ID or revision")
	}
	var state string
	var owner *string
	var revision int64
	err := tx.QueryRow(ctx, `SELECT w.state,x.owner_id::text,w.revision FROM swarm_work_snapshot w
 JOIN swarm_work x ON x.id=w.id WHERE w.task_id=$1 AND w.id=$2 FOR UPDATE OF x`, task, in.ID).Scan(&state, &owner, &revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNotFound("No such work on this Task")
	}
	if err != nil {
		return "", err
	}
	if in.Revision != 0 && in.Revision != revision {
		return "", errConflict("work_changed", "Read the current work item before changing it")
	}
	var result *string
	switch in.Action {
	case "work_claim":
		if state != "open" {
			return "", errConflict("work_unavailable", "Only open work with completed dependencies can be claimed")
		}
	case "work_transfer", "work_complete":
		if state != "claimed" || owner == nil || *owner != member {
			return "", errForbidden("Only the current owner can transfer or complete claimed work")
		}
		if in.Action == "work_transfer" {
			target := strings.TrimPrefix(strings.TrimSpace(in.Target), "@")
			err := tx.QueryRow(ctx, `SELECT id::text,handle FROM task_swarm_members
 WHERE task_id=$1 AND id<>$2 AND status IN ('idle','working') AND (id::text=$3 OR handle=$3)
 ORDER BY (id::text=$3) DESC LIMIT 1 FOR UPDATE`, task, member, target).Scan(&member, &handle)
			if errors.Is(err, pgx.ErrNoRows) {
				return "", errBadRequest("Choose another active member of this Task")
			}
			if err != nil {
				return "", err
			}
		} else {
			body := strings.TrimSpace(in.Body)
			if body == "" {
				return "", errBadRequest("Work completion requires a result")
			}
			result = &body
		}
	default:
		return "", errBadRequest("Unknown work action")
	}
	_, err = tx.Exec(ctx, `UPDATE swarm_work SET owner_id=$3,owner_handle=$4,result=$5,updated_at=now(),revision=revision+1
 WHERE task_id=$1 AND id=$2`, task, in.ID, member, handle, result)
	return in.ID, err
}
