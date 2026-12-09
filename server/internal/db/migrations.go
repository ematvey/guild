package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/migrations"
)

const platformMigrationLockKey = "guild:platform-migrations"

// MigrationAmendment records a deliberate replacement of an earlier applied migration hash.
type MigrationAmendment struct {
	Replaces []string `json:"replaces"`
	Reason   string   `json:"reason"`
}

// ApplyAllMigrations applies all embedded platform SQL migrations followed by the
// durable schema migrations.
func ApplyAllMigrations(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
	if err := ApplyPlatformMigrations(ctx, pool, migrations.FS, logger); err != nil {
		return err
	}
	return ApplyDurableMigrations(ctx, pool)
}

// ApplyPlatformMigrations applies all pending *.sql migrations from fsys in filename
// order under a PostgreSQL session advisory lock, tracking applied stems and SHA-256
// content hashes in schema_history.
func ApplyPlatformMigrations(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, logger *slog.Logger) error {
	return ApplyPlatformMigrationsUpTo(ctx, pool, fsys, "", logger)
}

// ApplyPlatformMigrationsUpTo applies pending *.sql migrations whose filename prefix
// is <= maxPrefix (when non-empty). Used by upgrade fixture tests to seed an earlier
// schema version before running the remaining migrations.
func ApplyPlatformMigrationsUpTo(ctx context.Context, pool *pgxpool.Pool, fsys fs.FS, maxPrefix string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return fmt.Errorf("read migrations directory: %w", err)
	}
	var files []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		if maxPrefix != "" {
			prefix := strings.SplitN(entry.Name(), "_", 2)[0]
			if prefix > maxPrefix {
				continue
			}
		}
		files = append(files, entry.Name())
	}
	sort.Strings(files)

	amendments, err := readAmendments(fsys)
	if err != nil {
		return fmt.Errorf("read amended.json: %w", err)
	}

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext($1))", platformMigrationLockKey); err != nil {
		return fmt.Errorf("acquire platform migration lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock(hashtext($1))", platformMigrationLockKey)
	}()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_history (
		name text PRIMARY KEY,
		applied_at timestamptz NOT NULL DEFAULT now(),
		content_hash text
	)`); err != nil {
		return fmt.Errorf("ensure schema_history table: %w", err)
	}

	applied := make(map[string]*string)
	rows, err := conn.Query(ctx, "SELECT name, content_hash FROM schema_history")
	if err != nil {
		return fmt.Errorf("read schema_history: %w", err)
	}
	for rows.Next() {
		var name string
		var hash *string
		if err := rows.Scan(&name, &hash); err != nil {
			rows.Close()
			return fmt.Errorf("scan schema_history: %w", err)
		}
		applied[name] = hash
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate schema_history: %w", err)
	}
	rows.Close()

	for _, file := range files {
		raw, err := fs.ReadFile(fsys, file)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", file, err)
		}
		sum := sha256.Sum256(raw)
		hash := hex.EncodeToString(sum[:])
		stem := strings.TrimSuffix(file, ".sql")

		if knownPtr, ok := applied[stem]; ok {
			if knownPtr != nil && *knownPtr != "" && *knownPtr != hash {
				if amend, hasAmend := amendments[stem]; hasAmend && slices.Contains(amend.Replaces, *knownPtr) {
					if _, err := conn.Exec(ctx, "UPDATE schema_history SET content_hash = $2 WHERE name = $1", stem, hash); err != nil {
						return fmt.Errorf("update amended migration hash %s: %w", stem, err)
					}
					logger.Info("recorded amended platform migration", "migration", stem, "replaced_hash", *knownPtr)
				} else {
					logger.Warn("applied platform migration content drifted from schema_history",
						"migration", stem, "recorded_hash", *knownPtr, "current_hash", hash)
				}
			}
			continue
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin tx for migration %s: %w", stem, err)
		}
		if _, err := tx.Exec(ctx, string(raw)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("platform migration %s failed: %w", stem, err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO schema_history (name, content_hash) VALUES ($1, $2)", stem, hash); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record schema_history %s: %w", stem, err)
		}
		if err := tx.Commit(ctx); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("commit migration %s: %w", stem, err)
		}
	}
	return nil
}

func readAmendments(fsys fs.FS) (map[string]MigrationAmendment, error) {
	raw, err := fs.ReadFile(fsys, "amended.json")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]MigrationAmendment{}, nil
		}
		return nil, err
	}
	out := make(map[string]MigrationAmendment)
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
