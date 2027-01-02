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
	profileMemoryRepoSlug       = "memory"
	maxProfileMemoryCASRetries  = 6
)

var errProfileMemoryRepoConflict = errors.New("profile memory repository updated concurrently")

// commitProfileMemoryGit persists profile memory mutations to the unified
// memory_repos table (scope='profile', slug='memory') via pkg/gitmemory using
// lock-free optimistic CAS (no Postgres locks held across S3 I/O).
// When s.objects is nil (e.g. DB-only unit tests), it is a no-op.
func (s *Store) commitProfileMemoryGit(ctx context.Context, orgID, profileID, author, message string, upserts map[string]string, deletes []string) (string, error) {
	if s == nil || s.pool == nil || s.objects == nil || !crypto.IsUUID(orgID) || !crypto.IsUUID(profileID) {
		return "", nil
	}
	if len(upserts) == 0 && len(deletes) == 0 {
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

		// Load existing Git bundle outside any DB transaction/lock.
		var data []byte
		if oldKey != "" {
			var err error
			data, err = s.objects.Get(ctx, oldKey)
			if err != nil {
				return "", fmt.Errorf("load profile memory repository: %w", err)
			}
		}

		// On the first Git commit for an existing profile, seed the full
		// current agent_memory_files state so no pre-existing notes are lost.
		batchUpserts := make(map[string]string, len(upserts))
		if head == "" {
			if existing, err := s.ListAgentMemoryFiles(ctx, profileID); err == nil {
				for _, f := range existing {
					batchUpserts[f.Path] = f.Content
				}
			}
		}
		for _, delPath := range deletes {
			delete(batchUpserts, delPath)
		}
		for p, content := range upserts {
			batchUpserts[p] = content
		}

		res, archive, err := gitmemory.CommitBatch(data, head, author, message, batchUpserts, deletes)
		if err != nil {
			return "", err
		}
		if archive == nil {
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

		if len(upserts) > 0 && res.Revision != "" {
			paths := make([]string, 0, len(upserts))
			for p := range upserts {
				paths = append(paths, p)
			}
			_, _ = s.pool.Exec(ctx, `
				UPDATE agent_memory_files
				SET revision = $2
				WHERE profile_id = $1::uuid AND path = ANY($3)`,
				profileID, res.Revision, paths,
			)
		}
		return res.Revision, nil
	}
	return "", errProfileMemoryRepoConflict
}

// ReadProfileMemoryGit reads a profile memory file (and optional commit
// history) directly from the unified memory_repos Git archive.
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
