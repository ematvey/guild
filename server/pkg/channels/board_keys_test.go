package channels_test

import (
	"context"
	"strings"
	"testing"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

func TestBoardKeysAndSerialTaskKeys(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgA := crypto.UUIDv7()
	orgB := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Org A'), ($2, 'Org B')`, orgA, orgB)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $3, 'alice@example.com', 'hash', 'admin', 'Alice'),
		       ($2, $4, 'bob@example.com', 'hash', 'admin', 'Bob')`,
		aliceID, bobID, orgA, orgB)

	store := channels.NewStore(pool)

	// 1. Unique org-wide board key derivation across channels.
	chResearch, err := store.Create(ctx, orgA, aliceID, "research", "", nil)
	if err != nil {
		t.Fatalf("create research: %v", err)
	}
	if chResearch.BoardKey != "RES" {
		t.Fatalf("expected board_key=RES, got %q", chResearch.BoardKey)
	}

	chResearch2, err := store.Create(ctx, orgA, aliceID, "research-ops", "", nil)
	if err != nil {
		t.Fatalf("create research-ops: %v", err)
	}
	if chResearch2.BoardKey != "RES2" {
		t.Fatalf("expected deduplicated board_key=RES2, got %q", chResearch2.BoardKey)
	}

	chFactory, err := store.Create(ctx, orgA, aliceID, "factory-demo", "", nil)
	if err != nil {
		t.Fatalf("create factory-demo: %v", err)
	}
	if chFactory.BoardKey != "FAC" {
		t.Fatalf("expected board_key=FAC, got %q", chFactory.BoardKey)
	}

	chSymbols, err := store.Create(ctx, orgA, aliceID, "---", "", nil)
	if err != nil {
		t.Fatalf("create ---: %v", err)
	}
	if chSymbols.BoardKey != "TSK" {
		t.Fatalf("expected fallback board_key=TSK, got %q", chSymbols.BoardKey)
	}

	// Separate org can reuse RES without collision.
	chOrgBResearch, err := store.Create(ctx, orgB, bobID, "research", "", nil)
	if err != nil {
		t.Fatalf("create orgB research: %v", err)
	}
	if chOrgBResearch.BoardKey != "RES" {
		t.Fatalf("expected orgB board_key=RES, got %q", chOrgBResearch.BoardKey)
	}

	// 2. Serial task keys on channel boards.
	t1, err := store.CreateTask(ctx, orgA, aliceID, true, chResearch.ID, channels.CreateTaskInput{
		Title: "Run micro-benchmark",
	})
	if err != nil {
		t.Fatalf("CreateTask t1: %v", err)
	}
	if t1.TaskNumber != 1 || t1.TaskKey != "RES-1" {
		t.Fatalf("expected RES-1 (#1), got %q (#%d)", t1.TaskKey, t1.TaskNumber)
	}

	t2, err := store.CreateTask(ctx, orgA, aliceID, true, chResearch.ID, channels.CreateTaskInput{
		Title: "Analyze latency",
	})
	if err != nil {
		t.Fatalf("CreateTask t2: %v", err)
	}
	if t2.TaskNumber != 2 || t2.TaskKey != "RES-2" {
		t.Fatalf("expected RES-2 (#2), got %q (#%d)", t2.TaskKey, t2.TaskNumber)
	}

	tFac, err := store.CreateTask(ctx, orgA, aliceID, true, chFactory.ID, channels.CreateTaskInput{
		Title: "Ship prototype",
	})
	if err != nil {
		t.Fatalf("CreateTask tFac: %v", err)
	}
	if tFac.TaskNumber != 1 || tFac.TaskKey != "FAC-1" {
		t.Fatalf("expected FAC-1 (#1), got %q (#%d)", tFac.TaskKey, tFac.TaskNumber)
	}

	// 3. Project board key deduplicates against channels in the same org (RES, RES2 -> RES3).
	projID := crypto.UUIDv7()
	mustExec(`INSERT INTO projects (id, org_id, user_id, name, visibility) VALUES ($1, $2, $3, 'research-lab', 'private')`,
		projID, orgA, aliceID)

	pt1, err := store.CreateTask(ctx, orgA, aliceID, true, "", channels.CreateTaskInput{
		ProjectID: &projID,
		Title:     "Lab setup",
	})
	if err != nil {
		t.Fatalf("CreateTask pt1: %v", err)
	}
	if pt1.TaskNumber != 1 || pt1.TaskKey != "RES3-1" {
		t.Fatalf("expected RES3-1 (#1), got %q (#%d)", pt1.TaskKey, pt1.TaskNumber)
	}

	pt2, err := store.CreateTask(ctx, orgA, aliceID, true, "", channels.CreateTaskInput{
		ProjectID: &projID,
		Title:     "Lab teardown",
	})
	if err != nil {
		t.Fatalf("CreateTask pt2: %v", err)
	}
	if pt2.TaskNumber != 2 || pt2.TaskKey != "RES3-2" {
		t.Fatalf("expected RES3-2 (#2), got %q (#%d)", pt2.TaskKey, pt2.TaskNumber)
	}

	// 4. Standalone tasks (neither channel nor project) allocate TASK-1, TASK-2.
	st1, err := store.CreateTask(ctx, orgA, aliceID, true, "", channels.CreateTaskInput{
		Title: "Standalone one",
	})
	if err != nil {
		t.Fatalf("CreateTask st1: %v", err)
	}
	if st1.TaskNumber != 1 || st1.TaskKey != "TASK-1" {
		t.Fatalf("expected TASK-1 (#1), got %q (#%d)", st1.TaskKey, st1.TaskNumber)
	}
	st2, err := store.CreateTask(ctx, orgA, aliceID, true, "", channels.CreateTaskInput{
		Title: "Standalone two",
	})
	if err != nil {
		t.Fatalf("CreateTask st2: %v", err)
	}
	if st2.TaskNumber != 2 || st2.TaskKey != "TASK-2" {
		t.Fatalf("expected TASK-2 (#2), got %q (#%d)", st2.TaskKey, st2.TaskNumber)
	}

	// 5. ResolveTaskID accepts both UUID and case-insensitive task_key.
	resolvedByUUID, err := store.ResolveTaskID(ctx, orgA, t1.ID)
	if err != nil || resolvedByUUID != t1.ID {
		t.Fatalf("ResolveTaskID(UUID) = %q, %v; want %q", resolvedByUUID, err, t1.ID)
	}
	resolvedByKey, err := store.ResolveTaskID(ctx, orgA, "res-1")
	if err != nil || resolvedByKey != t1.ID {
		t.Fatalf("ResolveTaskID(res-1) = %q, %v; want %q", resolvedByKey, err, t1.ID)
	}
	if _, err := store.ResolveTaskID(ctx, orgB, "RES-1"); err == nil {
		t.Fatalf("expected ResolveTaskID in orgB to fail for orgA task key")
	}

	// 6. Prompt formatting includes task key and inline link formatting rule.
	prompt := channels.FormatTaskRunPrompt("research", "Benchmarks", chResearch.ID, "", "Research Agent", *t1, nil, nil)
	if !strings.Contains(prompt, "RES-1") {
		t.Fatalf("expected prompt to contain task key RES-1, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Task Key: RES-1") {
		t.Fatalf("expected prompt to contain 'Task Key: RES-1', got:\n%s", prompt)
	}
	if !strings.Contains(prompt, channels.TaskReferenceFormattingRule) {
		t.Fatalf("expected prompt to contain TaskReferenceFormattingRule, got:\n%s", prompt)
	}
}
