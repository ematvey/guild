package db_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"guild.dev/server/internal/db"
	"guild.dev/server/internal/testutil"
	"guild.dev/server/migrations"
)

func TestApplyAllMigrationsFreshAndIdempotent(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations (first run): %v", err)
	}
	// Second run must be a clean no-op.
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations (second run): %v", err)
	}

	var count int
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM schema_history WHERE name = '0158_guild_080_core'").Scan(&count); err != nil {
		t.Fatalf("query schema_history: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 0158_guild_080_core in schema_history, got count=%d", count)
	}

	var durableVersion int
	if err := pool.QueryRow(ctx, "SELECT version FROM durable_schema WHERE singleton = 1").Scan(&durableVersion); err != nil {
		t.Fatalf("query durable_schema: %v", err)
	}
	if durableVersion != 7 {
		t.Fatalf("expected durable_schema version 7, got %d", durableVersion)
	}

	// Verify amended.json hash upgrade behavior: replace 0022_drop_messages with an older known hash.
	if _, err := pool.Exec(ctx,
		"UPDATE schema_history SET content_hash = '0ff6b2ce701ec1eb458d0ce0894830d0aecebde41da6e0e199fa198ac242bf33' WHERE name = '0022_drop_messages'",
	); err != nil {
		t.Fatalf("set legacy hash: %v", err)
	}
	if err := db.ApplyPlatformMigrations(ctx, pool, migrations.FS, nil); err != nil {
		t.Fatalf("re-apply with amended hash: %v", err)
	}
	var updatedHash string
	if err := pool.QueryRow(ctx, "SELECT content_hash FROM schema_history WHERE name = '0022_drop_messages'").Scan(&updatedHash); err != nil {
		t.Fatalf("read updated hash: %v", err)
	}
	if updatedHash == "0ff6b2ce701ec1eb458d0ce0894830d0aecebde41da6e0e199fa198ac242bf33" {
		t.Fatal("expected amended.json hash to be updated to current file hash")
	}
}

func TestNotifyHubAndBarrier(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hub := db.NewNotifyHub(ctx, connStr, nil)
	defer hub.Close()

	if err := hub.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	var mu sync.Mutex
	var got []string
	unsub := hub.Subscribe("guild_workspace_identity", func(_, payload string) {
		mu.Lock()
		got = append(got, payload)
		mu.Unlock()
	})
	defer unsub()

	if err := db.Notify(ctx, pool, "guild_workspace_identity", `{"org_id":"test-org"}`); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if err := hub.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != `{"org_id":"test-org"}` {
		t.Fatalf("unexpected notifications: %v", got)
	}
}
