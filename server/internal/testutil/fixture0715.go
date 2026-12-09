package testutil

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/s3"
	"guild.dev/server/migrations"
)

// Fixture0715 holds all identifiers seeded into a realistic 0.7.15 PostgreSQL database
// before running 0146..0158 upgrades.
type Fixture0715 struct {
	OrgID               string
	AliceUserID         string
	AdminUserID         string
	BobUserID           string
	LegacyTeamID        string
	LegacyAgentID       string
	ChatID              string
	AgentThreadID       string
	ThreadEventCount    int
	AttachmentID        string
	AttachmentKey       string
	ToolArtifactID      string
	ToolArtifactKey     string
	QueuedCommandID     string
	AppID               string
	PausedRoutineID     string
	ActiveRoutineID     string
	CoordinatorInputID  string
	RemoteImagesPolicy  string
}

// Seed0715Fixture applies migrations 0001..0145 plus durable_schema (v1..v7) and seeds
// a realistic sanitized 0.7.15 installation into pool and objStore.
func Seed0715Fixture(t *testing.T, pool *pgxpool.Pool, objStore s3.Store) *Fixture0715 {
	t.Helper()
	ctx := context.Background()

	if err := db.ApplyPlatformMigrationsUpTo(ctx, pool, migrations.FS, "0145", nil); err != nil {
		t.Fatalf("apply 0001..0145 migrations: %v", err)
	}
	if err := db.ApplyDurableMigrations(ctx, pool); err != nil {
		t.Fatalf("apply durable_schema migrations: %v", err)
	}

	fx := &Fixture0715{
		OrgID:              crypto.UUIDv7(),
		AliceUserID:        crypto.UUIDv7(),
		AdminUserID:        crypto.UUIDv7(),
		BobUserID:          crypto.UUIDv7(),
		LegacyTeamID:       crypto.UUIDv7(),
		LegacyAgentID:      crypto.UUIDv7(),
		ChatID:             crypto.UUIDv7(),
		AgentThreadID:      crypto.UUIDv7(),
		ThreadEventCount:   24,
		AttachmentID:       crypto.UUIDv7(),
		ToolArtifactID:     crypto.UUIDv7(),
		QueuedCommandID:    crypto.UUIDv7(),
		AppID:              crypto.UUIDv7(),
		PausedRoutineID:    crypto.UUIDv7(),
		ActiveRoutineID:    crypto.UUIDv7(),
		CoordinatorInputID: crypto.UUIDv7(),
		RemoteImagesPolicy: "click",
	}
	fx.AttachmentKey = fmt.Sprintf("orgs/%s/chats/%s/attachments/%s/report.pdf", fx.OrgID, fx.ChatID, fx.AttachmentID)
	fx.ToolArtifactKey = fmt.Sprintf("orgs/%s/chats/%s/artifacts/%s/output.json", fx.OrgID, fx.ChatID, fx.ToolArtifactID)

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("seed 0.7.15 SQL failed (%s): %v", sql, err)
		}
	}

	// Org + saved remote_images='click'
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, $2)`, fx.OrgID, "Acme Workspace")
	mustExec(`INSERT INTO org_kv (org_id, key, value) VALUES ($1, 'remote_images', $2)`, fx.OrgID, fx.RemoteImagesPolicy)

	// Users: existing OIDC member (alice), legacy password admin (admin), viewer member (bob)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, display_name)
		VALUES ($1, $2, 'alice@example.com', 'legacy-placeholder-hash', 'member', 'oidc', 'Alice Example')`,
		fx.AliceUserID, fx.OrgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, display_name)
		VALUES ($1, $2, 'admin@example.com', '$argon2id$v=19$m=19456,t=2,p=1$placeholder', 'admin', 'managed', 'Admin Example')`,
		fx.AdminUserID, fx.OrgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, display_name)
		VALUES ($1, $2, 'bob@example.com', 'legacy-placeholder-hash', 'member', 'oidc', 'Bob Example')`,
		fx.BobUserID, fx.OrgID)

	// Legacy team + membership
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Legacy Team')`, fx.LegacyTeamID, fx.OrgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, fx.LegacyTeamID, fx.AliceUserID)

	// Legacy Guild Agent
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, description, model, visibility, status)
		VALUES ($1, $2, $3, 'Legacy Analyst', 'Historical 0.7.15 agent', 'gpt-4o', 'private', 'active')`,
		fx.LegacyAgentID, fx.OrgID, fx.AliceUserID)

	// Long Thread (chats + agent_threads + 24 thread_events)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'Q4 Revenue Analysis')`,
		fx.ChatID, fx.OrgID, fx.AliceUserID)
	mustExec(`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type)
		VALUES ($1, $2, $3, $4, 'Q4 Revenue Analysis', 'user')`,
		fx.AgentThreadID, fx.LegacyAgentID, fx.ChatID, fx.AliceUserID)

	for i := 0; i < fx.ThreadEventCount; i++ {
		evID := crypto.UUIDv7()
		turn := i/2 + 1
		if i%2 == 0 {
			mustExec(`INSERT INTO thread_events (id, chat_id, type, payload)
				VALUES ($1, $2, 'user_message', $3::jsonb)`,
				evID, fx.ChatID, fmt.Sprintf(`{"type":"user_message","content":"Question turn %d","attachments":[]}`, turn))
		} else {
			mustExec(`INSERT INTO thread_events (id, chat_id, type, payload)
				VALUES ($1, $2, 'assistant_message', $3::jsonb)`,
				evID, fx.ChatID, fmt.Sprintf(`{"type":"assistant_message","turn":%d,"step":0,"blocks":[{"type":"text","text":"Answer turn %d"}],"usage":{"tokens_in":0,"tokens_out":0,"cost_usd":0},"model":"gpt-4o"}`, turn, turn))
		}
	}

	// Attachment + S3 object
	attBytes := []byte("%PDF-1.4 sanitized quarterly report bytes")
	if err := objStore.Put(ctx, fx.AttachmentKey, attBytes, "application/pdf"); err != nil {
		t.Fatalf("seed attachment object: %v", err)
	}
	mustExec(`INSERT INTO attachments (id, org_id, chat_id, filename, content_type, size_bytes, object_key, author_kind, author_id)
		VALUES ($1, $2, $3, 'report.pdf', 'application/pdf', $4, $5, 'user', $6)`,
		fx.AttachmentID, fx.OrgID, fx.ChatID, int64(len(attBytes)), fx.AttachmentKey, fx.AliceUserID)

	// Tool artifact + S3 object
	artBytes := []byte(`{"rows":42,"status":"ok"}`)
	if err := objStore.Put(ctx, fx.ToolArtifactKey, artBytes, "application/json"); err != nil {
		t.Fatalf("seed tool artifact object: %v", err)
	}
	mustExec(`INSERT INTO tool_artifacts (id, org_id, chat_id, filename, content_type, size_bytes, object_key, tool_name, call_id)
		VALUES ($1, $2, $3, 'output.json', 'application/json', $4, $5, 'query_warehouse', 'call-001')`,
		fx.ToolArtifactID, fx.OrgID, fx.ChatID, int64(len(artBytes)), fx.ToolArtifactKey)

	// Queued turn command
	mustExec(`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status)
		VALUES ($1, $2, $3, $4, '{"text":"Follow-up question"}'::jsonb, '{"text":"Follow-up question"}'::jsonb, 'pending')`,
		fx.QueuedCommandID, fx.OrgID, fx.AliceUserID, fx.ChatID)

	// Data-backed App + version + viewer grant + remembered grant
	html := `<!doctype html><html><body><h1>Sales Dashboard</h1></body></html>`
	fnsJSON := `[{"name":"getMetrics","tool":"warehouse.query","class":"read"}]`
	mustExec(`INSERT INTO apps (id, org_id, owner_user_id, agent_id, chat_id, name, description, visibility, version)
		VALUES ($1, $2, $3, $4, $5, 'Sales Dashboard', 'Quarterly sales app', 'private', 1)`,
		fx.AppID, fx.OrgID, fx.AliceUserID, fx.LegacyAgentID, fx.ChatID)
	mustExec(`INSERT INTO app_versions (app_id, version, html, functions, sha256, created_by)
		VALUES ($1, 1, $2, $3::jsonb, $4, $5)`,
		fx.AppID, html, fnsJSON, crypto.SHA256HexString(html), fx.AliceUserID)
	mustExec(`INSERT INTO app_access (app_id, user_id, level) VALUES ($1, $2, 'read')`, fx.AppID, fx.BobUserID)
	mustExec(`INSERT INTO app_grants (app_id, user_id, version, function) VALUES ($1, $2, 1, 'getMetrics')`, fx.AppID, fx.BobUserID)

	// Routines: one paused, one active
	nextRun := time.Now().UTC().Add(time.Hour)
	mustExec(`INSERT INTO agent_routines (id, agent_id, created_by_user_id, name, kind, schedule, timezone, prompt, enabled, next_run_at)
		VALUES ($1, $2, $3, 'Weekly Digest', 'cron', '0 9 * * 1', 'UTC', 'Summarize weekly metrics', false, $4)`,
		fx.PausedRoutineID, fx.LegacyAgentID, fx.AliceUserID, nextRun)
	mustExec(`INSERT INTO agent_routines (id, agent_id, created_by_user_id, name, kind, schedule, timezone, prompt, enabled, next_run_at)
		VALUES ($1, $2, $3, 'Daily Briefing', 'cron', '0 8 * * *', 'UTC', 'Prepare daily briefing', true, $4)`,
		fx.ActiveRoutineID, fx.LegacyAgentID, fx.AliceUserID, nextRun)

	// Historical coordinator rows
	mustExec(`INSERT INTO agent_coordination_inputs (id, agent_id, user_id, source_thread_id, kind, content, wake)
		VALUES ($1, $2, $3, $4, 'observation', 'Historical coordinator note', false)`,
		fx.CoordinatorInputID, fx.LegacyAgentID, fx.AliceUserID, fx.AgentThreadID)
	mustExec(`INSERT INTO agent_coordination_state (agent_id) VALUES ($1)`, fx.LegacyAgentID)

	return fx
}
