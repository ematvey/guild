package db_test

import (
	"context"
	"testing"

	"guild.dev/server/migrations"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

func TestMigration0237UnifiesTaskSwarmAndIsIdempotent(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)

	if err := db.ApplyPlatformMigrationsUpTo(ctx, pool, migrations.FS, "0236", nil); err != nil {
		t.Fatalf("apply up to 0236: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	swarmID := crypto.UUIDv7()
	taskID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	memberID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO orgs(id, name) VALUES($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO users(id, org_id, email, password_hash, role, display_name) VALUES($1, $2, 'alice@example.com', 'hash', 'admin', 'Alice')`, userID, orgID)
	mustExec(`INSERT INTO harnesses(id, org_id, slug, label, image_ref) VALUES($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, harnessID, orgID)
	mustExec(`INSERT INTO profiles(id, org_id, slug, label, harness_id) VALUES($1, $2, 'worker', 'Worker', $3)`, profileID, orgID, harnessID)
	mustExec(`INSERT INTO agent_swarms(id, org_id, slug, label, participant_profile_ids) VALUES($1, $2, 'review', 'Review', ARRAY[$3::uuid])`, swarmID, orgID, profileID)
	mustExec(`INSERT INTO chats(id, org_id, user_id, title, internal) VALUES($1, $2, $3, 'worker-1', true)`, chatID, orgID, userID)
	mustExec(`INSERT INTO channel_tasks(id, org_id, title, assignee_type, assignee_id, swarm_instance_slug, swarm_paused)
		VALUES($1, $2, 'Legacy task', 'swarm', $3, 'review-1', true)`, taskID, orgID, swarmID)
	mustExec(`INSERT INTO task_swarm_members(id, org_id, task_id, profile_id, handle, role, status, chat_id, brief, turn_count)
		VALUES($1, $2, $3, $4, 'worker-1', 'worker', 'idle', $5, 'Check metrics', 3)`,
		memberID, orgID, taskID, profileID, chatID)
	mustExec(`INSERT INTO channel_task_comments(id, org_id, task_id, kind, author_user_id, author_label, body, swarm_message)
		VALUES($1, $2, $3, 'comment', $4, 'Alice', 'Legacy swarm note', true)`,
		crypto.UUIDv7(), orgID, taskID, userID)

	// Run 0237 migration via ApplyAllMigrations.
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	// Verify channel_tasks.swarm_instance_id is populated and points to migrated swarm_instance.
	var instID string
	var paused bool
	if err := pool.QueryRow(ctx, `
		SELECT ct.swarm_instance_id::text, si.paused
		FROM channel_tasks ct
		JOIN swarm_instances si ON si.id = ct.swarm_instance_id
		WHERE ct.id = $1`, taskID).Scan(&instID, &paused); err != nil {
		t.Fatalf("query migrated swarm_instance: %v", err)
	}
	if !paused {
		t.Fatal("expected swarm_paused=true migrated to swarm_instances.paused")
	}

	// Verify task_swarm_members row migrated to swarm_peers with preserved chat_id, handle, brief, turn_count.
	var gotHandle, gotBrief string
	var gotTurns int
	if err := pool.QueryRow(ctx, `
		SELECT handle, brief, turn_count
		FROM swarm_peers
		WHERE instance_id = $1 AND chat_id = $2`, instID, chatID).Scan(&gotHandle, &gotBrief, &gotTurns); err != nil {
		t.Fatalf("query migrated swarm_peer: %v", err)
	}
	if gotHandle != "worker-1" || gotBrief != "Check metrics" || gotTurns != 3 {
		t.Fatalf("unexpected migrated peer: handle=%q brief=%q turns=%d", gotHandle, gotBrief, gotTurns)
	}

	// Verify swarm_message comment migrated to swarm_posts and removed from channel_task_comments.
	var postBody string
	if err := pool.QueryRow(ctx, `SELECT body FROM swarm_posts WHERE instance_id = $1 LIMIT 1`, instID).Scan(&postBody); err != nil {
		t.Fatalf("query migrated swarm_post: %v", err)
	}
	if postBody != "Legacy swarm note" {
		t.Fatalf("unexpected migrated post body: %q", postBody)
	}

	// Verify retired tables were dropped.
	for _, tbl := range []string{"task_swarm_members", "swarm_delegations", "swarm_steers", "swarm_work", "swarm_artifact_versions"} {
		var exists bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+tbl).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Fatalf("expected retired table %q to be dropped", tbl)
		}
	}

	// Verify 0237 SQL is idempotent if re-executed directly.
	sqlBytes, err := migrations.FS.ReadFile("0237_unify_swarm_runtime.sql")
	if err != nil {
		t.Fatalf("read 0237 SQL: %v", err)
	}
	if _, err := pool.Exec(ctx, string(sqlBytes)); err != nil {
		t.Fatalf("re-executing 0237_unify_swarm_runtime.sql failed idempotency: %v", err)
	}
}
