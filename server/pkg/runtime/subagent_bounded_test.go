package runtime_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/testutil"
)

func TestListSubagentRunsByParentChatBounded(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	parentChatID := crypto.UUIDv7()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO orgs(id, name) VALUES($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO users(id, org_id, email, password_hash, role, display_name) VALUES($1, $2, 'alice@example.com', 'hash', 'admin', 'Alice')`, userID, orgID)
	mustExec(`INSERT INTO chats(id, org_id, user_id, title) VALUES($1, $2, $3, 'Parent')`, parentChatID, orgID, userID)

	store := runtime.NewStore(pool)
	base := time.Now().UTC().Add(-time.Hour)

	// Insert 3 active subagent runs (spawning, running, waiting_approval).
	for i, st := range []string{"spawning", "running", "waiting_approval"} {
		cid := crypto.UUIDv7()
		mustExec(`INSERT INTO chats(id, org_id, user_id, title, parent_chat_id, internal, type) VALUES($1, $2, $3, $4, $5, true, 'subagent')`,
			cid, orgID, userID, fmt.Sprintf("active-%d", i+1), parentChatID)
		mustExec(`INSERT INTO subagent_runs(id, org_id, parent_chat_id, child_chat_id, role, prompt, mode, status, created_at)
			VALUES($1, $2, $3, $4, $5, 'work', 'async', $6, $7)`,
			crypto.UUIDv7(), orgID, parentChatID, cid, fmt.Sprintf("active-%d", i+1), st, base.Add(time.Duration(i)*time.Minute))
	}

	// Insert 14 completed subagent runs with staggered completed_at timestamps.
	for i := 1; i <= 14; i++ {
		cid := crypto.UUIDv7()
		ts := base.Add(time.Duration(i) * time.Minute)
		mustExec(`INSERT INTO chats(id, org_id, user_id, title, parent_chat_id, internal, type) VALUES($1, $2, $3, $4, $5, true, 'subagent')`,
			cid, orgID, userID, fmt.Sprintf("done-%02d", i), parentChatID)
		mustExec(`INSERT INTO subagent_runs(id, org_id, parent_chat_id, child_chat_id, role, prompt, mode, status, created_at, completed_at)
			VALUES($1, $2, $3, $4, $5, 'work', 'async', 'completed', $6, $6)`,
			crypto.UUIDv7(), orgID, parentChatID, cid, fmt.Sprintf("done-%02d", i), ts)
	}

	// Default window (10): 3 active + 10 latest completed = 13 returned, 4 hidden completed.
	page, err := store.ListSubagentRunsByParentChatBounded(ctx, parentChatID, 0, 0, false)
	if err != nil {
		t.Fatalf("ListSubagentRunsByParentChatBounded default: %v", err)
	}
	if page.ActiveCount != 3 || page.CompletedCount != 14 || page.TotalCount != 17 {
		t.Fatalf("unexpected counts: %+v", page)
	}
	if len(page.Subagents) != 13 || page.HiddenCompletedCount != 4 || !page.HasMoreCompleted {
		t.Fatalf("unexpected default page: len=%d hidden=%d hasMore=%v", len(page.Subagents), page.HiddenCompletedCount, page.HasMoreCompleted)
	}
	// Verify latest completed (done-14..done-05) are kept and done-01..done-04 are hidden.
	roles := map[string]bool{}
	for _, r := range page.Subagents {
		roles[r.Role] = true
	}
	for _, want := range []string{"active-1", "active-2", "active-3", "done-14", "done-05"} {
		if !roles[want] {
			t.Fatalf("expected %q in default page", want)
		}
	}
	for _, hidden := range []string{"done-01", "done-04"} {
		if roles[hidden] {
			t.Fatalf("expected %q hidden in default page", hidden)
		}
	}

	// Offset pagination (limit=5, offset=10) fetches the remaining 4 older completed runs.
	page2, err := store.ListSubagentRunsByParentChatBounded(ctx, parentChatID, 5, 10, false)
	if err != nil {
		t.Fatalf("ListSubagentRunsByParentChatBounded offset=10: %v", err)
	}
	if len(page2.Subagents) != 3+4 || page2.HasMoreCompleted {
		t.Fatalf("unexpected offset page: len=%d hasMore=%v", len(page2.Subagents), page2.HasMoreCompleted)
	}

	// includeAll=true returns all 17 runs with 0 hidden.
	allPage, err := store.ListSubagentRunsByParentChatBounded(ctx, parentChatID, 0, 0, true)
	if err != nil {
		t.Fatalf("ListSubagentRunsByParentChatBounded includeAll: %v", err)
	}
	if len(allPage.Subagents) != 17 || allPage.HiddenCompletedCount != 0 || allPage.HasMoreCompleted {
		t.Fatalf("unexpected includeAll page: len=%d hidden=%d hasMore=%v", len(allPage.Subagents), allPage.HiddenCompletedCount, allPage.HasMoreCompleted)
	}
}
