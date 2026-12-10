package db

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type durableMigration struct {
	version    int
	statements []string
}

// durableMigrations maintains the historical imported Pi tables (durable_schema v1-v7)
// alongside platform schema_history. Scheduled for consolidation into platform SQL
// migrations in the next release once historical Pi tables are archived.
var durableMigrations = []durableMigration{
	{
		version: 1,
		statements: []string{
			`CREATE TABLE durable_metadata (
				singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
				next_id BIGINT NOT NULL,
				next_seq BIGINT NOT NULL
			)`,
			`INSERT INTO durable_metadata (singleton, next_id, next_seq) VALUES (1, 2, 1)
				ON CONFLICT (singleton) DO NOTHING`,
			`CREATE TABLE record_ids (
				id BIGINT PRIMARY KEY,
				record_type TEXT NOT NULL CHECK (record_type IN ('conversation', 'entry', 'task', 'submission', 'document'))
			)`,
			`CREATE TABLE conversations (
				id BIGINT PRIMARY KEY,
				owner_conversation_id BIGINT,
				owner_task_id BIGINT,
				record TEXT NOT NULL
			)`,
			`CREATE INDEX conversations_by_owner_conversation ON conversations (owner_conversation_id, id)`,
			`CREATE INDEX conversations_by_owner_task ON conversations (owner_task_id, id)`,
			`CREATE TABLE entries (
				id BIGINT PRIMARY KEY,
				conversation_id BIGINT NOT NULL,
				head BIGINT,
				commit_seq BIGINT NOT NULL,
				record TEXT NOT NULL
			)`,
			`CREATE INDEX entries_by_conversation ON entries (conversation_id, id DESC)`,
			`CREATE INDEX entry_heads_by_conversation ON entries (conversation_id, id DESC) WHERE head IS NOT NULL`,
			`CREATE TABLE tasks (
				id BIGINT PRIMARY KEY,
				conversation_id BIGINT NOT NULL,
				kind TEXT NOT NULL,
				status TEXT NOT NULL CHECK (status IN ('pending', 'running', 'waiting', 'completing', 'terminal')),
				abort_requested BOOLEAN NOT NULL,
				background BOOLEAN NOT NULL,
				record TEXT NOT NULL
			)`,
			`CREATE INDEX tasks_by_status ON tasks (status, id)`,
			`CREATE INDEX tasks_by_conversation ON tasks (conversation_id, id)`,
			`CREATE INDEX tasks_by_kind ON tasks (kind, id)`,
			`CREATE INDEX tasks_by_abort_requested ON tasks (abort_requested, id)`,
			`CREATE INDEX tasks_by_background ON tasks (background, id)`,
			`CREATE TABLE submissions (
				id BIGINT PRIMARY KEY,
				conversation_id BIGINT NOT NULL,
				request_id TEXT,
				status TEXT NOT NULL CHECK (status IN ('queued', 'placed', 'done', 'unanswered')),
				record TEXT NOT NULL
			)`,
			`CREATE INDEX submissions_by_request ON submissions (conversation_id, request_id)`,
			`CREATE INDEX submissions_by_conversation ON submissions (conversation_id, id)`,
			`CREATE INDEX submissions_by_status ON submissions (status, id)`,
			`CREATE TABLE documents (
				id BIGINT PRIMARY KEY,
				kind TEXT NOT NULL,
				family BOOLEAN NOT NULL,
				key_value TEXT NOT NULL,
				scope_kind TEXT NOT NULL CHECK (scope_kind IN ('session', 'conversation', 'task')),
				owner_id BIGINT NOT NULL,
				created_at BIGINT NOT NULL,
				retired_at BIGINT,
				record TEXT NOT NULL
			)`,
			`CREATE INDEX documents_by_address
				ON documents (kind, scope_kind, owner_id, family, key_value, created_at DESC, retired_at)`,
			`CREATE INDEX documents_by_scope ON documents (scope_kind, owner_id, id)`,
			`CREATE INDEX documents_by_scope_kind ON documents (scope_kind, owner_id, kind, id)`,
			`CREATE TABLE document_revisions (
				document_id BIGINT NOT NULL,
				seq BIGINT NOT NULL,
				kind TEXT NOT NULL CHECK (kind IN ('base', 'delta')),
				version INTEGER NOT NULL,
				content TEXT NOT NULL,
				PRIMARY KEY (document_id, seq)
			)`,
			`CREATE INDEX document_revisions_by_kind ON document_revisions (document_id, kind, seq DESC)`,
		},
	},
	{
		version: 2,
		statements: []string{
			`CREATE TABLE durable_commits (
				first_id BIGINT PRIMARY KEY,
				seq BIGINT NOT NULL
			)`,
		},
	},
	{
		version: 3,
		statements: []string{
			`DROP TABLE durable_commits`,
			`CREATE TABLE durable_commits (
				key TEXT PRIMARY KEY,
				seq BIGINT NOT NULL
			)`,
		},
	},
	{
		version: 4,
		statements: []string{
			`CREATE TABLE live_projection_repairs (
				document_id BIGINT NOT NULL,
				repaired_at_seq BIGINT NOT NULL,
				conversation_id BIGINT NOT NULL,
				reason TEXT NOT NULL,
				revisions TEXT NOT NULL,
				PRIMARY KEY(document_id, repaired_at_seq)
			)`,
		},
	},
	{
		version: 5,
		statements: []string{
			`CREATE INDEX tasks_generation_failures ON tasks(conversation_id,id)
				WHERE kind='"pi.generation"' AND status='terminal'
				  AND record::jsonb->'state'->'outcome'->>'status' IN ('failed','faulted','orphaned')`,
		},
	},
	{
		version: 6,
		statements: []string{
			`ALTER TABLE entries ADD COLUMN kind TEXT`,
			`ALTER TABLE tasks ADD COLUMN outcome_status TEXT`,
			`DO $$
			DECLARE r RECORD;
			BEGIN
				FOR r IN SELECT id, record FROM entries WHERE kind IS NULL LOOP
					BEGIN
						UPDATE entries SET kind = COALESCE((r.record::jsonb)->>'kind', 'pi.unknown') WHERE id = r.id;
					EXCEPTION WHEN others THEN
						UPDATE entries SET kind = 'pi.unknown' WHERE id = r.id;
					END;
				END LOOP;
				FOR r IN SELECT id, record FROM tasks WHERE outcome_status IS NULL LOOP
					BEGIN
						UPDATE tasks SET outcome_status = (r.record::jsonb)->'state'->'outcome'->>'status' WHERE id = r.id;
					EXCEPTION WHEN others THEN
						NULL;
					END;
				END LOOP;
			END $$`,
			`ALTER TABLE entries ALTER COLUMN kind SET NOT NULL`,
			`CREATE INDEX entries_assistant ON entries (conversation_id, id DESC) WHERE kind = 'pi.assistant'`,
			`DROP INDEX IF EXISTS tasks_generation_failures`,
			`CREATE INDEX tasks_generation_failures ON tasks(conversation_id,id)
				WHERE kind='"pi.generation"' AND status='terminal'
				  AND outcome_status IN ('failed','faulted','orphaned')`,
		},
	},
	{
		version: 7,
		statements: []string{
			`DO $$
			DECLARE c RECORD;
			BEGIN
				FOR c IN SELECT conname FROM pg_constraint
					WHERE conrelid = 'tasks'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%status%'
				LOOP
					EXECUTE format('ALTER TABLE tasks DROP CONSTRAINT %I', c.conname);
				END LOOP;
			END $$`,
			`ALTER TABLE tasks ADD CONSTRAINT tasks_status_check
				CHECK (status IN ('pending', 'running', 'waiting', 'sleeping', 'completing', 'terminal'))`,
			`ALTER TABLE durable_commits ADD COLUMN stored INTEGER NOT NULL DEFAULT 1`,
		},
	},
}

// ApplyDurableMigrations preserves the schema used by historical Pi reads on fresh
// and upgraded databases (durable_schema v1-v7).
//
// Retained for compatibility with historical durable tables and scheduled for
// consolidation into platform SQL migrations in the next release.
func ApplyDurableMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	return WithTx(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('guild_imported_pi_schema'))"); err != nil {
			return fmt.Errorf("acquire durable schema lock: %w", err)
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS durable_schema (
			singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
			version INTEGER NOT NULL CHECK (version >= 0)
		)`); err != nil {
			return fmt.Errorf("create durable_schema: %w", err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO durable_schema (singleton, version) VALUES (1, 0) ON CONFLICT (singleton) DO NOTHING"); err != nil {
			return fmt.Errorf("init durable_schema: %w", err)
		}
		var appliedVersion int
		if err := tx.QueryRow(ctx, "SELECT version FROM durable_schema WHERE singleton = 1").Scan(&appliedVersion); err != nil {
			return fmt.Errorf("read durable_schema version: %w", err)
		}
		currentVersion := durableMigrations[len(durableMigrations)-1].version
		if appliedVersion > currentVersion {
			return fmt.Errorf("durable postgres schema version %d is newer than supported version %d", appliedVersion, currentVersion)
		}
		for _, m := range durableMigrations {
			if m.version <= appliedVersion {
				continue
			}
			for _, stmt := range m.statements {
				if _, err := tx.Exec(ctx, stmt); err != nil {
					return fmt.Errorf("durable migration v%d failed: %w", m.version, err)
				}
			}
			if _, err := tx.Exec(ctx, "UPDATE durable_schema SET version = $1 WHERE singleton = 1", m.version); err != nil {
				return fmt.Errorf("record durable_schema v%d: %w", m.version, err)
			}
		}
		return nil
	})
}
