package runtime_test

import (
	"context"
	"sync"
	"testing"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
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

func TestProfileMemoryUnifiedGitRepoAndCAS(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}

	objects := s3.NewMemoryStore()
	store := runtime.NewStore(pool).WithObjects(objects)
	harness, err := store.UpsertHarness(ctx, runtime.HarnessRow{
		OrgID:    &orgID,
		Slug:     "test-harness-git",
		Label:    "Test Harness",
		ImageRef: "ghcr.io/example/harness@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("upsert harness: %v", err)
	}
	profile, err := store.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:     orgID,
		Slug:      "git-memory-agent",
		Label:     "Git Memory Agent",
		HarnessID: harness.ID,
	})
	if err != nil {
		t.Fatalf("upsert profile: %v", err)
	}

	// Upsert creates a Git commit in memory_repos(scope='profile', slug='memory').
	f1, err := store.UpsertAgentMemoryFile(ctx, orgID, profile.ID, "environment.md", "Environment", "CUDA 12.4", "agent")
	if err != nil {
		t.Fatalf("UpsertAgentMemoryFile: %v", err)
	}
	if f1.Revision == "" {
		t.Fatalf("expected Git revision SHA on upserted profile memory file")
	}

	// Second update advances history.
	f2, err := store.UpsertAgentMemoryFile(ctx, orgID, profile.ID, "environment.md", "Environment", "CUDA 12.6", "user")
	if err != nil {
		t.Fatalf("second UpsertAgentMemoryFile: %v", err)
	}
	if f2.Revision == "" || f2.Revision == f1.Revision {
		t.Fatalf("expected new revision SHA, got %q (prev %q)", f2.Revision, f1.Revision)
	}

	gitRes, err := store.ReadProfileMemoryGit(ctx, orgID, profile.ID, "environment.md", "", true)
	if err != nil {
		t.Fatalf("ReadProfileMemoryGit: %v", err)
	}
	if gitRes.Content == nil || *gitRes.Content != "CUDA 12.6" {
		t.Fatalf("unexpected git content: %+v", gitRes)
	}
	if len(gitRes.History) < 2 {
		t.Fatalf("expected at least 2 commits in history for environment.md, got %d", len(gitRes.History))
	}

	// Concurrent writes to distinct files compose via lock-free optimistic CAS.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, tc := range []struct{ path, content string }{
		{"notes-a.md", "alpha note"},
		{"notes-b.md", "beta note"},
	} {
		tc := tc
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, uErr := store.UpsertAgentMemoryFile(ctx, orgID, profile.ID, tc.path, tc.path, tc.content, "agent")
			errs <- uErr
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatalf("concurrent profile memory upsert failed: %v", e)
		}
	}
	for _, tc := range []struct{ path, want string }{
		{"notes-a.md", "alpha note"},
		{"notes-b.md", "beta note"},
	} {
		res, rErr := store.ReadProfileMemoryGit(ctx, orgID, profile.ID, tc.path, "", false)
		if rErr != nil || res.Content == nil || *res.Content != tc.want {
			t.Fatalf("expected %s=%q in git repo after concurrent CAS, got %+v err=%v", tc.path, tc.want, res, rErr)
		}
	}

	// Dream patch deletes one file and updates MEMORY.md in one commit.
	if _, err := store.ApplyDreamMemoryPatch(ctx, orgID, profile.ID, nil, []string{"notes-a.md"}, []runtime.DreamMemoryUpsert{
		{Path: "MEMORY.md", Title: "Memory Index", Content: "# Memory\n\nConsolidated index."},
	}); err != nil {
		t.Fatalf("ApplyDreamMemoryPatch: %v", err)
	}
	if _, err := store.ReadProfileMemoryGit(ctx, orgID, profile.ID, "notes-a.md", "", false); err == nil {
		t.Fatalf("expected deleted file notes-a.md to be absent from latest Git commit")
	}
	memIdx, err := store.ReadProfileMemoryGit(ctx, orgID, profile.ID, "MEMORY.md", "", false)
	if err != nil || memIdx.Content == nil || *memIdx.Content != "# Memory\n\nConsolidated index." {
		t.Fatalf("expected updated MEMORY.md in git repo, got %+v err=%v", memIdx, err)
	}

	// Updating an existing profile's metadata must NOT overwrite its customized MEMORY.md in Git.
	profile.Label = "Git Memory Agent Renamed"
	if _, err := store.UpsertProfile(ctx, *profile); err != nil {
		t.Fatalf("UpsertProfile rename: %v", err)
	}
	memAfterRename, err := store.ReadProfileMemoryGit(ctx, orgID, profile.ID, "MEMORY.md", "", false)
	if err != nil || memAfterRename.Content == nil || *memAfterRename.Content != "# Memory\n\nConsolidated index." {
		t.Fatalf("expected MEMORY.md preserved in git repo after profile update, got %+v err=%v", memAfterRename, err)
	}
}
