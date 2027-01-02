package channels

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gitmemory"
	"guild.dev/server/pkg/s3"
)

type SwarmWorkspace struct {
	Pool         *pgxpool.Pool
	Objects      s3.Store
	Store        *Store
	Dispatcher   SwarmDispatcher
	CollectGrace time.Duration
}

const maxMemoryRepoCASRetries = 6

var errMemoryRepoCASConflict = errors.New("memory repository updated concurrently")

// Resolve from a live execution binding on every operation. A linked task
// never grants a direct peer access to an assigned swarm's memory.
// S3 object downloads, Git operations, and tarball uploads all run outside
// PostgreSQL transactions; commits use optimistic CAS on memory_repos.version.
func (s *SwarmWorkspace) Apply(ctx context.Context, org, user, chat, profile string, req gitmemory.Request) (gitmemory.Result, error) {
	var result gitmemory.Result
	denied := errors.New("an active swarm member thread is required")
	if !crypto.IsUUID(chat) || !crypto.IsUUID(profile) || !crypto.IsUUID(user) || !crypto.IsUUID(org) {
		return result, denied
	}
	instance, handle, err := activePeerQuerier(ctx, s.Pool, org, user, chat, profile)
	if err != nil {
		return result, err
	}
	if _, err = s.Pool.Exec(ctx, `INSERT INTO memory_repos(org_id,scope,owner_id,slug) VALUES ($1,'swarm',$2,'files') ON CONFLICT DO NOTHING`, org, instance); err != nil {
		return result, err
	}

	for attempt := 0; attempt < maxMemoryRepoCASRetries; attempt++ {
		var id, head, oldKey string
		var version int64
		if err = s.Pool.QueryRow(ctx, `SELECT id::text, head_sha, bundle_s3_key, version FROM memory_repos
    WHERE org_id=$1 AND scope='swarm' AND owner_id=$2 AND slug='files'`, org, instance).Scan(&id, &head, &oldKey, &version); err != nil {
			return result, err
		}

		// Perform S3 download and in-memory Git work outside any DB transaction/lock.
		var data []byte
		if oldKey != "" {
			data, err = s.Objects.Get(ctx, oldKey)
			if err != nil {
				// Retry if a concurrent write rotated and GC retired oldKey.
				var latestKey string
				if qErr := s.Pool.QueryRow(ctx, `SELECT bundle_s3_key FROM memory_repos WHERE id=$1`, id).Scan(&latestKey); qErr == nil && latestKey != oldKey {
					continue
				}
				return result, fmt.Errorf("load shared repository: %w", err)
			}
		}
		var archive []byte
		result, archive, err = gitmemory.Apply(data, head, handle, req)
		if err != nil || archive == nil {
			return result, err
		}

		// Upload the new compressed bundle before opening the short CAS commit tx.
		newKey := fmt.Sprintf("memory/%s/%s/%s.tar.gz", org, id, crypto.UUIDv7())
		if err = s.Objects.Put(ctx, newKey, archive, "application/gzip"); err != nil {
			return result, err
		}

		err = db.WithTx(ctx, s.Pool, func(tx pgx.Tx) error {
			// Re-verify active peer authorization atomically at commit time.
			if _, _, aErr := activePeer(ctx, tx, org, user, chat, profile); aErr != nil {
				return aErr
			}
			tag, uErr := tx.Exec(ctx, `UPDATE memory_repos
				SET head_sha=$2, bundle_s3_key=$3, bundle_bytes=$4, version=version+1, updated_at=now()
				WHERE id=$1 AND version=$5`,
				id, result.Revision, newKey, len(archive), version)
			if uErr != nil {
				return uErr
			}
			if tag.RowsAffected() == 0 {
				return errMemoryRepoCASConflict
			}
			if _, uErr = tx.Exec(ctx, `INSERT INTO swarm_files(instance_id,path,revision,author) VALUES($1,$2,$3,$4) ON CONFLICT(instance_id,path) DO UPDATE SET revision=excluded.revision,author=excluded.author,updated_at=now()`, instance, req.Path, result.Revision, handle); uErr != nil {
				return uErr
			}
			return notifySwarmInstanceChanged(ctx, tx, org, instance)
		})
		if err == nil {
			return result, nil
		}
		// Clean up orphaned S3 object whenever the CAS commit did not land.
		_ = s.Objects.Delete(ctx, newKey)
		if errors.Is(err, errMemoryRepoCASConflict) {
			continue
		}
		return result, err
	}
	return result, errors.New("shared memory changed concurrently; retry your update")
}

func activePeerQuerier(ctx context.Context, q db.Querier, org, user, chat, profile string) (string, string, error) {
	denied := errors.New("an active swarm member thread is required")
	if !crypto.IsUUID(chat) || !crypto.IsUUID(profile) || !crypto.IsUUID(user) || !crypto.IsUUID(org) {
		return "", "", denied
	}
	var instance, handle string
	err := q.QueryRow(ctx, `SELECT i.id::text, p.handle
    FROM swarm_peers p
    JOIN swarm_instances i ON i.id = p.instance_id
    JOIN users u ON u.id = $2 AND u.org_id = i.org_id AND u.active
    WHERE i.org_id = $1 AND p.chat_id = $3 AND p.profile_id = $4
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
      )`, org, user, chat, profile).Scan(&instance, &handle)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", denied
	}
	if err != nil {
		return "", "", err
	}
	return instance, handle, nil
}

func activePeer(ctx context.Context, tx pgx.Tx, org, user, chat, profile string) (string, string, error) {
	denied := errors.New("an active swarm member thread is required")
	if !crypto.IsUUID(chat) || !crypto.IsUUID(profile) || !crypto.IsUUID(user) || !crypto.IsUUID(org) {
		return "", "", denied
	}
	var instance, handle string
	err := tx.QueryRow(ctx, `SELECT i.id::text, p.handle
    FROM swarm_peers p
    JOIN swarm_instances i ON i.id = p.instance_id
    JOIN users u ON u.id = $2 AND u.org_id = i.org_id AND u.active
    WHERE i.org_id = $1 AND p.chat_id = $3 AND p.profile_id = $4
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
    FOR SHARE OF i, p, u`, org, user, chat, profile).Scan(&instance, &handle)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", denied
	}
	if err != nil {
		return "", "", err
	}
	return instance, handle, nil
}

func (s *SwarmWorkspace) Collect(ctx context.Context) error {
	var (
		rows pgx.Rows
		err  error
	)
	if s.CollectGrace > 0 {
		cutoff := time.Now().UTC().Add(-s.CollectGrace)
		rows, err = s.Pool.Query(ctx, "SELECT object_key FROM swarm_archive_gc WHERE retired_at <= $1", cutoff)
	} else {
		rows, err = s.Pool.Query(ctx, "SELECT object_key FROM swarm_archive_gc")
	}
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

func notifySwarmInstanceChanged(ctx context.Context, tx db.Querier, org, id string) error {
	var task, channel, project *string
	var assigned bool
	if err := tx.QueryRow(ctx, `SELECT i.assigned, t.id::text, t.channel_id::text, t.project_id::text
 FROM swarm_instances i
 LEFT JOIN channel_tasks t ON t.id = i.task_id AND i.assigned
 WHERE i.id = $1`, id).Scan(&assigned, &task, &channel, &project); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			notifyWorkspaceSync(ctx, tx, org, "swarms", id)
			return nil
		}
		return err
	}
	if assigned && task != nil && *task != "" {
		if err := notifyTasksChanged(ctx, tx, org, channel, project, *task); err != nil {
			return err
		}
	}
	notifyWorkspaceSync(ctx, tx, org, "swarms", id)
	return nil
}

func (h *Handler) readSwarmFile(w http.ResponseWriter, r *http.Request) {
	c, ok := h.caller(r.Context())
	if !ok {
		writeError(w, errForbidden("Access denied"))
		return
	}
	ctx := r.Context()
	id := r.PathValue("instanceID")
	if _, err := h.store.CheckSwarmInstanceAccess(ctx, c.OrgID, c.UserID, c.IsAdmin, id, false); err != nil {
		writeError(w, err)
		return
	}
	for attempt := 0; attempt < 3; attempt++ {
		var head, key string
		if err := h.store.pool.QueryRow(ctx, `SELECT head_sha, bundle_s3_key FROM memory_repos WHERE org_id=$1 AND owner_id=$2 AND scope='swarm' AND slug='files'`, c.OrgID, id).Scan(&head, &key); err != nil || key == "" {
			writeError(w, errNotFound("File unavailable"))
			return
		}
		data, err := h.objects.Get(ctx, key)
		if err != nil {
			var latestKey string
			if qErr := h.store.pool.QueryRow(ctx, `SELECT bundle_s3_key FROM memory_repos WHERE org_id=$1 AND owner_id=$2 AND scope='swarm' AND slug='files'`, c.OrgID, id).Scan(&latestKey); qErr == nil && latestKey != key {
				continue
			}
			writeError(w, errNotFound("File unavailable"))
			return
		}
		result, _, err := gitmemory.Apply(data, head, "", gitmemory.Request{Action: "read", IncludeHistory: true, Path: r.URL.Query().Get("path"), Revision: r.URL.Query().Get("revision")})
		if err != nil {
			writeError(w, errNotFound("File unavailable"))
			return
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
	writeError(w, errNotFound("File unavailable"))
}
