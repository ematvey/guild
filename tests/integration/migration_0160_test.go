package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/pkg/analytics"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
	"guild.dev/tests/harness"
)

// TestMigration0160DecouplesHostedRunsAndCleansRetiredAgents verifies that
// migration 0160 safely backfills agent_runs.{org_id,chat_id,kagent_agent},
// removes retired personal (is_personal=true) and synthesized shadow
// (model='' AND visibility='org') rows from agents and agent_threads, preserves
// genuine historical non-personal agents, preserves all chats/runs/routines/notices,
// and keeps guild_agent_runs NOTIFY working when agent_id IS NULL.
func TestMigration0160DecouplesHostedRunsAndCleansRetiredAgents(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	migrationPath := filepath.Join(harness.RepoRoot(), "server", "migrations", "0160_decouple_hosted_runs_from_legacy_agents.sql")
	migrationSQL, err := os.ReadFile(migrationPath)
	if err != nil {
		t.Fatalf("read migration 0160: %v", err)
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Migration Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, 'alice@example.com', 'hash', 'Alice Example', 'admin')`, userID, orgID)

	// Seed 3 agent rows: personal Assistant, v0.8 shadow guild-managed, and historical Legacy Analyst.
	personalAgentID := crypto.UUIDv7()
	shadowAgentID := crypto.UUIDv7()
	legacyAgentID := crypto.UUIDv7()
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility, is_personal, status)
		VALUES ($1, $2, $3, 'Assistant', 'claude-sonnet-4', 'private', true, 'active')`, personalAgentID, orgID, userID)
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility, is_personal, status)
		VALUES ($1, $2, $3, 'guild-managed', '', 'org', false, 'active')`, shadowAgentID, orgID, userID)
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility, is_personal, status)
		VALUES ($1, $2, $3, 'Legacy Analyst', 'claude-sonnet-4', 'org', false, 'active')`, legacyAgentID, orgID, userID)

	// Seed 3 chats, 3 agent_threads, 3 agent_runs (simulating pre-0160 rows with org_id/chat_id/kagent_agent NULL),
	// 1 routine and 1 notice pointing at the personal agent.
	personalChatID := crypto.UUIDv7()
	shadowChatID := crypto.UUIDv7()
	legacyChatID := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, kagent_agent, kagent_session_id)
		VALUES ($1, $2, $3, 'Personal Thread', 'kagent/guild-managed', 'sess-personal')`, personalChatID, orgID, userID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, kagent_agent, kagent_session_id)
		VALUES ($1, $2, $3, 'Hosted Thread', 'kagent/guild-managed', 'sess-hosted')`, shadowChatID, orgID, userID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title)
		VALUES ($1, $2, $3, 'Historical Thread')`, legacyChatID, orgID, userID)

	personalThreadID := crypto.UUIDv7()
	shadowThreadID := crypto.UUIDv7()
	legacyThreadID := crypto.UUIDv7()
	mustExec(`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type)
		VALUES ($1, $2, $3, $4, 'Personal Thread', 'user')`, personalThreadID, personalAgentID, personalChatID, userID)
	mustExec(`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type)
		VALUES ($1, $2, $3, $4, 'Hosted Thread', 'user')`, shadowThreadID, shadowAgentID, shadowChatID, userID)
	mustExec(`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type)
		VALUES ($1, $2, $3, $4, 'Historical Thread', 'user')`, legacyThreadID, legacyAgentID, legacyChatID, userID)

	personalRunID := crypto.UUIDv7()
	shadowRunID := crypto.UUIDv7()
	legacyRunID := crypto.UUIDv7()
	mustExec(`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, trigger, status, tokens)
		VALUES ($1, $2, $3, $4, 'message', 'succeeded', 100)`, personalRunID, personalAgentID, userID, personalThreadID)
	mustExec(`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, trigger, status, tokens)
		VALUES ($1, $2, $3, $4, 'message', 'succeeded', 200)`, shadowRunID, shadowAgentID, userID, shadowThreadID)
	mustExec(`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, trigger, status, tokens)
		VALUES ($1, $2, $3, $4, 'message', 'succeeded', 300)`, legacyRunID, legacyAgentID, userID, legacyThreadID)

	routineID := crypto.UUIDv7()
	mustExec(`INSERT INTO agent_routines (id, org_id, owner_user_id, created_by_user_id, agent_id, delivery_chat_id, name, kind, schedule, timezone, prompt, enabled)
		VALUES ($1, $2, $3, $3, $4, $5, 'Morning Check', 'cron', '0 9 * * *', 'UTC', 'Check status', true)`,
		routineID, orgID, userID, personalAgentID, personalChatID)

	noticeID := crypto.UUIDv7()
	mustExec(`INSERT INTO agent_notices (id, org_id, agent_id, user_id, kind, payload)
		VALUES ($1, $2, $3, $4, 'routine_failed', '{}'::jsonb)`, noticeID, orgID, personalAgentID, userID)

	// Re-execute migration 0160 against the populated legacy rows (verifying idempotency too).
	if _, err := pool.Exec(ctx, string(migrationSQL)); err != nil {
		t.Fatalf("execute migration 0160: %v", err)
	}
	if _, err := pool.Exec(ctx, string(migrationSQL)); err != nil {
		t.Fatalf("re-execute migration 0160 (idempotency): %v", err)
	}

	// Verify personal & shadow agents were removed, while genuine historical Legacy Analyst remains.
	var remainingAgents []string
	rows, err := pool.Query(ctx, `SELECT name FROM agents WHERE org_id = $1::uuid ORDER BY name`, orgID)
	if err != nil {
		t.Fatalf("query agents: %v", err)
	}
	for rows.Next() {
		var name string
		_ = rows.Scan(&name)
		remainingAgents = append(remainingAgents, name)
	}
	rows.Close()
	if len(remainingAgents) != 1 || remainingAgents[0] != "Legacy Analyst" {
		t.Fatalf("expected only ['Legacy Analyst'] remaining in agents, got %v", remainingAgents)
	}

	// Verify all 3 chats, 3 agent_runs, 1 routine, and 1 notice survived untouched.
	var chatCount, runCount, threadCount int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM chats WHERE org_id = $1::uuid`, orgID).Scan(&chatCount)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_runs WHERE org_id = $1::uuid`, orgID).Scan(&runCount)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM agent_threads`).Scan(&threadCount)
	if chatCount != 3 || runCount != 3 || threadCount != 1 {
		t.Fatalf("expected chats=3 runs=3 agent_threads=1, got chats=%d runs=%d agent_threads=%d", chatCount, runCount, threadCount)
	}

	var routineAgentID, noticeAgentID *string
	if err := pool.QueryRow(ctx, `SELECT agent_id::text FROM agent_routines WHERE id = $1::uuid`, routineID).Scan(&routineAgentID); err != nil {
		t.Fatalf("query routine: %v", err)
	}
	if routineAgentID != nil {
		t.Fatalf("expected routine.agent_id detached to NULL, got %q", *routineAgentID)
	}
	if err := pool.QueryRow(ctx, `SELECT agent_id::text FROM agent_notices WHERE id = $1::uuid`, noticeID).Scan(&noticeAgentID); err != nil {
		t.Fatalf("query notice: %v", err)
	}
	if noticeAgentID != nil {
		t.Fatalf("expected notice.agent_id detached to NULL, got %q", *noticeAgentID)
	}

	// Verify analytics.Store reads all 3 conversations & all 3 runs cleanly, with kagent agent label.
	anStore := analytics.NewStore(pool)
	convs, total, _, err := anStore.ListConversations(ctx, analytics.ConversationFilters{OrgID: orgID, Limit: 20})
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if total != 3 || len(convs) != 3 {
		t.Fatalf("expected 3 conversations in Activity, got total=%d len=%d", total, len(convs))
	}
	for _, c := range convs {
		if c.Runs != 1 {
			t.Errorf("conversation %q (%s) expected runs=1, got %d", *c.Title, c.ID, c.Runs)
		}
		if c.Agent == nil || c.Agent.Name == "" {
			t.Errorf("conversation %q (%s) expected non-nil agent label, got %+v", *c.Title, c.ID, c.Agent)
		}
	}

	gotShadowRun, gotThread, err := anStore.GetRun(ctx, orgID, userID, true, shadowRunID)
	if err != nil {
		t.Fatalf("GetRun(shadowRunID): %v", err)
	}
	if gotShadowRun.AgentID != nil || gotShadowRun.ThreadID != nil {
		t.Fatalf("expected shadow run detached (agent_id=nil, thread_id=nil), got agent_id=%v thread_id=%v", gotShadowRun.AgentID, gotShadowRun.ThreadID)
	}
	if gotShadowRun.ChatID == nil || *gotShadowRun.ChatID != shadowChatID {
		t.Fatalf("expected shadow run chat_id=%s, got %v", shadowChatID, gotShadowRun.ChatID)
	}
	if gotShadowRun.KagentAgent == nil || *gotShadowRun.KagentAgent != "kagent/guild-managed" {
		t.Fatalf("expected shadow run kagent_agent=kagent/guild-managed, got %v", gotShadowRun.KagentAgent)
	}
	if gotShadowRun.AgentName == nil || *gotShadowRun.AgentName != "guild-managed" {
		t.Fatalf("expected shadow run agent_name=guild-managed, got %v", gotShadowRun.AgentName)
	}
	if gotThread == nil || gotThread.ChatID != shadowChatID {
		t.Fatalf("expected GetRun to resolve ConversationThread from chat_id=%s, got %+v", shadowChatID, gotThread)
	}

	// Verify migration 0160's guild_notify_agent_run() PG trigger fires cleanly for an inserted run with agent_id = NULL.
	listenConn, err := pgx.Connect(ctx, connStr)
	if err != nil {
		t.Fatalf("pgx connect for LISTEN: %v", err)
	}
	defer func() { _ = listenConn.Close(context.Background()) }()
	if _, err := listenConn.Exec(ctx, `LISTEN guild_agent_runs`); err != nil {
		t.Fatalf("LISTEN guild_agent_runs: %v", err)
	}

	newRunID := crypto.UUIDv7()
	mustExec(`INSERT INTO agent_runs (id, org_id, chat_id, kagent_agent, user_id, trigger, status)
		VALUES ($1, $2, $3, 'kagent/guild-managed', $4, 'message', 'running')`,
		newRunID, orgID, shadowChatID, userID)

	waitCtx, waitCancel := context.WithTimeout(ctx, 3*time.Second)
	defer waitCancel()
	notif, err := listenConn.WaitForNotification(waitCtx)
	if err != nil {
		t.Fatalf("timed out waiting for guild_agent_runs NOTIFY on decoupled run (agent_id IS NULL): %v", err)
	}
	if notif.Payload == "" {
		t.Fatalf("expected non-empty guild_agent_runs payload")
	}
}
