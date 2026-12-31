package runtime_test

import (
	"context"
	"testing"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/testutil"
)

func TestUpsertProfileSeedsMemoryIndex(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}

	store := runtime.NewStore(pool)
	harness, err := store.UpsertHarness(ctx, runtime.HarnessRow{
		OrgID:    &orgID,
		Slug:     "test-harness",
		Label:    "Test Harness",
		ImageRef: "ghcr.io/example/harness@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("upsert harness: %v", err)
	}

	profile, err := store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:     orgID,
		Slug:      "helper-agent",
		Label:     "Helper Agent",
		HarnessID: harness.ID,
	})
	if err != nil {
		t.Fatalf("upsert profile: %v", err)
	}

	files, err := store.ListAgentMemoryFiles(ctx, profile.ID)
	if err != nil {
		t.Fatalf("list agent memory files: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("expected 1 seeded memory file, got %d", len(files))
	}

	mem := files[0]
	if mem.Path != runtime.MemoryIndexPath {
		t.Errorf("path = %q, want %q", mem.Path, runtime.MemoryIndexPath)
	}
	if mem.Title != "Memory" {
		t.Errorf("title = %q, want %q", mem.Title, "Memory")
	}
	const wantContent = "# Memory\n\nDurable notes, conventions, and lessons learned across tasks.\n"
	if mem.Content != wantContent {
		t.Errorf("content = %q, want %q", mem.Content, wantContent)
	}
	if mem.UpdatedBy != "system" {
		t.Errorf("updated_by = %q, want %q", mem.UpdatedBy, "system")
	}

	// Updating the profile later should preserve edited memory content and not overwrite it.
	if _, err := store.UpsertAgentMemoryFile(ctx, orgID, profile.ID, runtime.MemoryIndexPath, "Memory", "# Memory\n\nCustom note.\n", "user"); err != nil {
		t.Fatalf("update memory file: %v", err)
	}
	profile.Label = "Helper Agent Renamed"
	if _, err := store.UpsertProfile(ctx, *profile); err != nil {
		t.Fatalf("update profile: %v", err)
	}
	updated, err := store.GetAgentMemoryFile(ctx, profile.ID, runtime.MemoryIndexPath)
	if err != nil {
		t.Fatalf("get memory file after profile update: %v", err)
	}
	if updated.Content != "# Memory\n\nCustom note." {
		t.Errorf("updated content = %q, want %q", updated.Content, "# Memory\n\nCustom note.")
	}
}
