package channels

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gitmemory"
	"guild.dev/server/pkg/s3"
)

type SwarmWorkspace struct {
	Pool    *pgxpool.Pool
	Objects s3.Store
}

// Resolve from a live execution binding on every operation. A linked task
// never grants a direct peer access to the assigned swarm's files.
func (s *SwarmWorkspace) Apply(ctx context.Context, org, user, chat, profile string, req gitmemory.Request) (gitmemory.Result, error) {
	var result gitmemory.Result
	denied := errors.New("an active swarm member thread is required")
	if !crypto.IsUUID(chat) || !crypto.IsUUID(profile) || !crypto.IsUUID(user) || !crypto.IsUUID(org) {
		return result, denied
	}
	var oldKey, newKey string
	err := db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
		instance, handle, err := activePeer(ctx, tx, org, user, chat, profile)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO memory_repos(org_id,scope,owner_id,slug) VALUES ($1,'swarm',$2,'files') ON CONFLICT DO NOTHING`, org, instance); err != nil {
			return err
		}
		var id, head string
		if err = tx.QueryRow(ctx, `SELECT id::text,head_sha,bundle_s3_key FROM memory_repos
    WHERE org_id=$1 AND scope='swarm' AND owner_id=$2 AND slug='files' FOR UPDATE`, org, instance).Scan(&id, &head, &oldKey); err != nil {
			return err
		}
		var data []byte
		if oldKey != "" {
			data, err = s.Objects.Get(ctx, oldKey)
			if err != nil {
				return fmt.Errorf("load shared repository: %w", err)
			}
		}
		var archive []byte
		result, archive, err = gitmemory.Apply(data, head, handle, req)
		if err != nil || archive == nil {
			return err
		}
		newKey = fmt.Sprintf("memory/%s/%s/%s.tar.gz", org, id, crypto.UUIDv7())
		if err = s.Objects.Put(ctx, newKey, archive, "application/gzip"); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE memory_repos SET head_sha=$2,bundle_s3_key=$3,bundle_bytes=$4,version=version+1,updated_at=now() WHERE id=$1`, id, result.Revision, newKey, len(archive))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO swarm_files(instance_id,path,revision,author) VALUES($1,$2,$3,$4) ON CONFLICT(instance_id,path) DO UPDATE SET revision=excluded.revision,author=excluded.author,updated_at=now()`, instance, req.Path, result.Revision, handle)
		if err != nil {
			return err
		}
		return notifySwarmWorkspace(ctx, tx, org, instance)
	})
	return result, err
}

func activePeer(ctx context.Context, tx pgx.Tx, org, user, chat, profile string) (string, string, error) {
	denied := errors.New("an active swarm member thread is required")
	var instance, handle string
	err := tx.QueryRow(ctx, `SELECT i.id::text,p.handle FROM swarm_peers p
    JOIN swarm_instances i ON i.id=p.instance_id
    JOIN teams t ON t.id=i.team_id
    JOIN team_members tm ON tm.team_id=t.id
    JOIN users u ON u.id=tm.user_id AND u.active AND u.org_id=t.org_id
    WHERE t.org_id=$1 AND u.id=$2 AND p.chat_id=$3 AND p.profile_id=$4
    AND NOT i.assigned AND p.running AND i.ended_at IS NULL FOR SHARE OF i,p,tm,u`, org, user, chat, profile).Scan(&instance, &handle)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `SELECT t.swarm_instance_id::text,m.handle FROM task_swarm_members m
    JOIN channel_tasks t ON t.id=m.task_id AND t.org_id=m.org_id
    JOIN swarm_instances i ON i.id=t.swarm_instance_id AND i.assigned AND i.task_id=t.id
    JOIN users u ON u.id=$2 AND u.org_id=t.org_id AND u.active
    WHERE m.org_id=$1 AND m.chat_id=$3 AND m.profile_id=$4 AND m.status='working'
    AND t.swarm_instance_id IS NOT NULL AND t.deleted_at IS NULL AND NOT t.swarm_paused
    FOR SHARE OF m,t,u,i`, org, user, chat, profile).Scan(&instance, &handle)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", denied
	}
	if err != nil {
		return "", "", err
	}
	return instance, handle, nil
}

func (s *SwarmWorkspace) Collect(ctx context.Context) error {
	rows, err := s.Pool.Query(ctx, "SELECT object_key FROM swarm_archive_gc")
	if err != nil {
		return err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, key := range keys {
		if err := s.Objects.Delete(ctx, key); err != nil {
			slog.Warn("retire swarm archive", "err", err)
			continue
		}
		if _, err := s.Pool.Exec(ctx, "DELETE FROM swarm_archive_gc WHERE object_key=$1", key); err != nil {
			return err
		}
	}
	return nil
}

func notifySwarmWorkspace(ctx context.Context, tx pgx.Tx, org, id string) error {
	var task, channel, project *string
	if err := tx.QueryRow(ctx, `SELECT t.id::text,t.channel_id::text,t.project_id::text FROM swarm_instances i LEFT JOIN channel_tasks t ON t.id=i.task_id AND i.assigned WHERE i.id=$1`, id).Scan(&task, &channel, &project); err != nil {
		return err
	}
	if task != nil {
		return notifyTasksChanged(ctx, tx, org, channel, project, *task)
	}
	notifyWorkspaceSync(ctx, tx, org, "swarms", "")
	return nil
}

func (h *Handler) authorizeInstance(w http.ResponseWriter, r *http.Request) (Caller, bool) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errForbidden("Access denied"))
		return Caller{}, false
	}
	ctx := r.Context()
	id := r.PathValue("instanceID")
	var task, team string
	var assigned bool
	if !crypto.IsUUID(id) || h.store.pool.QueryRow(ctx, `SELECT i.assigned,coalesce(i.task_id::text,''),coalesce(i.team_id::text,'') FROM swarm_instances i JOIN agent_swarms a ON a.id=i.swarm_id WHERE i.id=$1 AND a.org_id=$2 AND i.ended_at IS NULL`, id, c.OrgID).Scan(&assigned, &task, &team) != nil {
		writeError(w, errNotFound("Unavailable swarm"))
		return Caller{}, false
	}
	if assigned {
		if _, err := h.store.GetTaskByID(ctx, c.OrgID, c.UserID, c.IsAdmin, task); err != nil {
			writeError(w, err)
			return Caller{}, false
		}
	} else if !h.store.inTeam(ctx, c.OrgID, c.UserID, team) {
		writeError(w, errForbidden("Team membership required"))
		return Caller{}, false
	}
	return c, true
}

func (h *Handler) readSwarmFile(w http.ResponseWriter, r *http.Request) {
	c, ok := h.authorizeInstance(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	id := r.PathValue("instanceID")
	var result gitmemory.Result
	err := db.WithTx(ctx, h.store.pool, func(tx pgx.Tx) error {
		var head, key string
		if err := tx.QueryRow(ctx, `SELECT head_sha,bundle_s3_key FROM memory_repos WHERE org_id=$1 AND owner_id=$2 AND scope='swarm' AND slug='files' FOR SHARE`, c.OrgID, id).Scan(&head, &key); err != nil {
			return err
		}
		data, err := h.objects.Get(ctx, key)
		if err != nil {
			return err
		}
		result, _, err = gitmemory.Apply(data, head, "", gitmemory.Request{Action: "read", IncludeHistory: true, Path: r.URL.Query().Get("path"), Revision: r.URL.Query().Get("revision")})
		return err
	})
	if err != nil {
		writeError(w, errNotFound("File unavailable"))
		return
	}
	writeJSON(w, http.StatusOK, result)
}
