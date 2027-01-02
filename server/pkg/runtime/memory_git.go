package runtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/gitmemory"
)

const (
	profileMemoryRepoSlug      = "memory"
	maxProfileMemoryCASRetries = 6
)

var errProfileMemoryRepoConflict = errors.New("profile memory repository updated concurrently")

// commitProfileMemoryGit reconciles the unified memory_repos archive
// (scope='profile', slug='memory') with the current committed SQL state of
// agent_memory_files using lock-free optimistic CAS (no Postgres locks held
// across S3 I/O). Reconciling from current SQL truth on every attempt ensures
// out-of-order concurrent writes never overwrite newer SQL mutations in Git.
// When s.objects is nil (e.g. DB-only unit tests), it is a no-op.
func (s *Store) commitProfileMemoryGit(ctx context.Context, orgID, profileID, author, message string, _ map[string]string, _ []string) (string, error) {
	if s == nil || s.pool == nil || s.objects == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(profileID) {
		return "", nil
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO memory_repos (org_id, scope, owner_id, slug)
		VALUES ($1::uuid, 'profile', $2::uuid, $3)
		ON CONFLICT (org_id, scope, owner_id, slug) DO NOTHING`,
		orgID, profileID, profileMemoryRepoSlug,
	); err != nil {
		return "", err
	}

	for attempt := 0; attempt < maxProfileMemoryCASRetries; attempt++ {
		var repoID, head, oldKey string
		var version int64
		if err := s.pool.QueryRow(ctx, `
			SELECT id::text, head_sha, bundle_s3_key, version
			FROM memory_repos
			WHERE org_id = $1::uuid AND scope = 'profile' AND owner_id = $2::uuid AND slug = $3`,
			orgID, profileID, profileMemoryRepoSlug,
		).Scan(&repoID, &head, &oldKey, &version); err != nil {
			return "", err
		}

		// Snapshot the latest committed SQL truth so a delayed commit can
		// never publish stale content over a newer SQL mutation.
		currentFiles, err := s.ListAgentMemoryFiles(ctx, profileID)
		if err != nil {
			return "", err
		}
		desired := make(map[string]string, len(currentFiles))
		for _, f := range currentFiles {
			desired[f.Path] = f.Content
		}

		// Load existing Git bundle outside any DB transaction/lock.
		var data []byte
		if oldKey != "" {
			data, err = s.objects.Get(ctx, oldKey)
			if err != nil {
				// Retry if concurrent GC retired a superseded key while reading.
				var latestKey string
				if qErr := s.pool.QueryRow(ctx, `
					SELECT bundle_s3_key FROM memory_repos WHERE id = $1::uuid`, repoID,
				).Scan(&latestKey); qErr == nil && latestKey != oldKey {
					continue
				}
				return "", fmt.Errorf("load profile memory repository: %w", err)
			}
		}

		res, archive, err := gitmemory.SyncTree(data, head, author, message, desired)
		if err != nil {
			return "", err
		}
		if archive == nil {
			// Git already matches current SQL truth; stamp revision only on
			// rows whose content still matches.
			if res.Revision != "" {
				s.stampProfileMemoryRevisions(ctx, profileID, res.Revision, desired)
			}
			return res.Revision, nil
		}

		newKey := fmt.Sprintf("memory/%s/%s/%s.tar.gz", orgID, repoID, crypto.UUIDv7())
		if err := s.objects.Put(ctx, newKey, archive, "application/gzip"); err != nil {
			return "", err
		}

		tag, err := s.pool.Exec(ctx, `
			UPDATE memory_repos
			SET head_sha = $2, bundle_s3_key = $3, bundle_bytes = $4, version = version + 1, updated_at = now()
			WHERE id = $1::uuid AND version = $5`,
			repoID, res.Revision, newKey, len(archive), version,
		)
		if err != nil {
			_ = s.objects.Delete(ctx, newKey)
			return "", err
		}
		if tag.RowsAffected() == 0 {
			_ = s.objects.Delete(ctx, newKey)
			continue
		}

		if res.Revision != "" {
			s.stampProfileMemoryRevisions(ctx, profileID, res.Revision, desired)
		}
		return res.Revision, nil
	}
	return "", errProfileMemoryRepoConflict
}

func (s *Store) stampProfileMemoryRevisions(ctx context.Context, profileID, revision string, committed map[string]string) {
	for p, content := range committed {
		_, _ = s.pool.Exec(ctx, `
			UPDATE agent_memory_files
			SET revision = $2
			WHERE profile_id = $1::uuid AND path = $3 AND content = $4`,
			profileID, revision, p, content,
		)
	}
}

// ReadProfileMemoryGit reads a profile memory file (and optional commit
// history) directly from the unified memory_repos Git archive, retrying if a
// concurrent publication rotated the bundle pointer mid-read.
func (s *Store) ReadProfileMemoryGit(ctx context.Context, orgID, profileID, rawPath, revision string, includeHistory bool) (gitmemory.Result, error) {
	var result gitmemory.Result
	if s == nil || s.pool == nil || s.objects == nil {
		return result, ErrNotFound("profile git memory unavailable")
	}
	if !crypto.IsUUID(orgID) || !crypto.IsUUID(profileID) {
		return result, ErrBadRequest("invalid org or profile id")
	}
	action := "list"
	normPath := ""
	if strings.TrimSpace(rawPath) != "" {
		p, err := NormalizeMemoryPath(rawPath)
		if err != nil {
			return result, err
		}
		action = "read"
		normPath = p
	}

	for attempt := 0; attempt < 3; attempt++ {
		var head, key string
		err := s.pool.QueryRow(ctx, `
			SELECT head_sha, bundle_s3_key
			FROM memory_repos
			WHERE org_id = $1::uuid AND scope = 'profile' AND owner_id = $2::uuid AND slug = $3`,
			orgID, profileID, profileMemoryRepoSlug,
		).Scan(&head, &key)
		if errors.Is(err, pgx.ErrNoRows) || key == "" {
			return result, ErrNotFound("profile memory repository not initialized")
		}
		if err != nil {
			return result, err
		}
		data, err := s.objects.Get(ctx, key)
		if err != nil {
			var latestKey string
			if qErr := s.pool.QueryRow(ctx, `
				SELECT bundle_s3_key FROM memory_repos
				WHERE org_id = $1::uuid AND scope = 'profile' AND owner_id = $2::uuid AND slug = $3`,
				orgID, profileID, profileMemoryRepoSlug,
			).Scan(&latestKey); qErr == nil && latestKey != key {
				continue
			}
			return result, err
		}
		result, _, err = gitmemory.Apply(data, head, "", gitmemory.Request{
			Action:         action,
			Path:           normPath,
			Revision:       strings.TrimSpace(revision),
			IncludeHistory: includeHistory,
		})
		return result, err
	}
	return result, ErrNotFound("profile memory repository changed concurrently")
}

var logSanitizer = strings.NewReplacer("\r", "", "\n", " ")

func (s *Store) bestEffortCommitProfileMemoryGit(ctx context.Context, orgID, profileID, author, message string, upserts map[string]string, deletes []string) string {
	rev, err := s.commitProfileMemoryGit(ctx, orgID, profileID, author, message, upserts, deletes)
	if err != nil {
		slog.Warn("commit profile git memory failed",
			"profile_id", logSanitizer.Replace(profileID),
			"err", logSanitizer.Replace(err.Error()),
		)
		return ""
	}
	return rev
}
