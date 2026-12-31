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

// a is the latest revision. A dispute stays visible after a replacement,
// with the original evidence available in versions.
const artifactObjectSQL = `(to_jsonb(a)-'task_id') || jsonb_build_object(
 'versions',COALESCE((SELECT jsonb_agg(to_jsonb(v)-'task_id'-'kind'-'id' ORDER BY v.revision DESC)
 FROM swarm_artifact_versions v WHERE v.task_id=a.task_id AND v.id=a.id AND v.revision<a.revision),'[]'),
 'disputes',COALESCE((SELECT jsonb_agg(to_jsonb(d)-'task_id'-'artifact_id' ORDER BY d.created_at DESC,d.id)
 FROM swarm_artifact_disputes d WHERE d.task_id=a.task_id AND d.artifact_id=a.id),'[]'))`

const artifactSnapshotSQL = `(SELECT COALESCE(jsonb_agg(` + artifactObjectSQL + ` ORDER BY a.updated_at DESC,a.id),'[]')
 FROM (SELECT DISTINCT ON (id) * FROM swarm_artifact_versions WHERE task_id=$1 ORDER BY id,revision DESC) a)`

func (s *Store) CollaborateArtifacts(ctx context.Context, org, task, member string, in CollaborationInput) (any, error) {
	in.Body = strings.TrimSpace(in.Body)
	in.Title = strings.TrimSpace(in.Title)
	in.Evidence = strings.TrimSpace(in.Evidence)
	if in.Body == "" && in.Action != "list_artifacts" {
		return nil, errBadRequest("Provide the artifact, dispute or resolution text.")
	}
	var result json.RawMessage
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var channel, project *string
		var handle, role, status string
		// Match review's lock order so a decision cannot race an amendment.
		err := tx.QueryRow(ctx, `SELECT channel_id::text,project_id::text,status FROM channel_tasks
  WHERE id=$1 AND org_id=$2 AND deleted_at IS NULL AND NOT swarm_paused
  AND status NOT IN ('blocked','done','cancelled') FOR UPDATE`, task, org).Scan(&channel, &project, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return errBadRequest("An active Task is required.")
		}
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT handle,role FROM task_swarm_members WHERE task_id=$1 AND org_id=$2 AND id=$3
  AND status='working' FOR UPDATE`, task, org, member).Scan(&handle, &role)
		if errors.Is(err, pgx.ErrNoRows) {
			return errForbidden("A working member of this Task is required.")
		}
		if err != nil {
			return err
		}

		if in.Action == "list_artifacts" {
			return tx.QueryRow(ctx, "SELECT "+artifactSnapshotSQL, task).Scan(&result)
		}
		if status == "needs_review" {
			return errConflict("in_review", "Return the Task to active work before changing artifacts.")
		}
		id := in.ArtifactID
		if in.Action == "resolve_dispute" {
			if role != SwarmRoleLead || !crypto.IsUUID(in.ID) {
				return errBadRequest("Only the Lead can resolve a dispute by ID.")
			}
			err = tx.QueryRow(ctx, `SELECT artifact_id::text FROM swarm_artifact_disputes
    WHERE task_id=$1 AND id=$2 AND resolved_at IS NULL`, task, in.ID).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return errConflict("dispute_unavailable", "Choose an open dispute on this Task.")
			}
			if err != nil {
				return err
			}
			if in.ArtifactID != "" && in.ArtifactID != id {
				return errBadRequest("The dispute concerns a different artifact.")
			}
		}
		if in.Action == "publish_artifact" && id == "" && in.Revision == 0 {
			id = crypto.UUIDv7()
			if in.Kind == "" {
				in.Kind = "artifact"
			}
		} else {
			if !crypto.IsUUID(id) || in.Revision < 1 {
				return errBadRequest("Provide an artifact ID and its current revision.")
			}
			var kind string
			var rev int64
			err = tx.QueryRow(ctx, `SELECT kind,revision FROM swarm_artifact_versions WHERE task_id=$1 AND id=$2 ORDER BY revision DESC LIMIT 1`, task, id).Scan(&kind, &rev)
			if errors.Is(err, pgx.ErrNoRows) {
				return errBadRequest("Unknown artifact on this Task.")
			}
			if err != nil {
				return err
			}
			if rev != in.Revision {
				return errConflict("artifact_changed", "Read the latest artifact before continuing.")
			}
			if in.Kind != "" && in.Kind != kind {
				return errBadRequest("Artifact kind cannot change.")
			}
			in.Kind = kind
		}
		switch in.Action {
		case "publish_artifact":
			if in.Title == "" || (in.Kind != "artifact" && in.Kind != "decision" && in.Kind != "fact") {
				return errBadRequest("Provide a title and choose artifact, fact or decision.")
			}
			_, err = tx.Exec(ctx, `INSERT INTO swarm_artifact_versions(task_id,id,revision,kind,title,body,evidence,author)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, task, id, in.Revision+1, in.Kind, in.Title, in.Body, in.Evidence, handle)
		case "dispute_artifact":
			_, err = tx.Exec(ctx, `INSERT INTO swarm_artifact_disputes(task_id,artifact_id,revision,body,evidence,author)
    VALUES ($1,$2,$3,$4,$5,$6)`, task, id, in.Revision, in.Body, in.Evidence, handle)
		case "resolve_dispute":
			_, err = tx.Exec(ctx, `UPDATE swarm_artifact_disputes SET resolution=$3,resolution_evidence=$4,resolved_by=$5,
    resolved_revision=$6,resolved_at=clock_timestamp() WHERE task_id=$1 AND id=$2`, task, in.ID, in.Body, in.Evidence, handle, in.Revision)
		default:
			return errBadRequest("Unknown artifact action.")
		}
		if err != nil {
			return err
		}
		if err = tx.QueryRow(ctx, `SELECT `+artifactObjectSQL+` FROM swarm_artifact_versions a WHERE task_id=$1 AND id=$2 ORDER BY revision DESC LIMIT 1`, task, id).Scan(&result); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE channel_tasks SET updated_at=now() WHERE id=$1`, task); err != nil {
			return err
		}
		return notifyTasksChanged(ctx, tx, org, channel, project, task)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func checkArtifacts(ctx context.Context, tx pgx.Tx, task string) error {
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM swarm_artifact_disputes WHERE task_id=$1 AND resolved_at IS NULL)`, task).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return errConflict("artifact_disputed", "Ask the Lead to resolve open disputes before approving this Task.")
	}
	return nil
}
