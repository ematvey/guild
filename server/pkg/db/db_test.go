package db_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/migrations"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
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
	pool, _ := testutil.NewTestDB(t)
	b, _ := bustest.Start(t)
	unbind := db.BindBus(pool, b)
	defer unbind()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hub := db.NewNotifyHub(ctx, b, nil)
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

func TestNotifyHubDynamicSubscribeRaceFree(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	b, _ := bustest.Start(t)
	unbind := db.BindBus(pool, b)
	defer unbind()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	hub := db.NewNotifyHub(ctx, b, nil)
	defer hub.Close()

	if err := hub.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	var mu sync.Mutex
	received := make(map[string]int)

	// Concurrently register several non-default dynamic channels while notifications arrive.
	var wg sync.WaitGroup
	channels := []string{"guild_dyn_a", "guild_dyn_b", "guild_dyn_c", "guild_dyn_d"}
	for _, ch := range channels {
		ch := ch
		wg.Add(1)
		go func() {
			defer wg.Done()
			hub.Subscribe(ch, func(channel, _ string) {
				mu.Lock()
				received[channel]++
				mu.Unlock()
			})
		}()
	}
	wg.Wait()

	if err := hub.Barrier(ctx); err != nil {
		t.Fatalf("post-subscribe Barrier: %v", err)
	}

	for _, ch := range channels {
		if err := db.Notify(ctx, pool, ch, "ping"); err != nil {
			t.Fatalf("Notify(%s): %v", ch, err)
		}
	}
	if err := hub.Barrier(ctx); err != nil {
		t.Fatalf("post-notify Barrier: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	for _, ch := range channels {
		if received[ch] != 1 {
			t.Fatalf("expected 1 notification on %s, got %d (all=%v)", ch, received[ch], received)
		}
	}
}

func TestWithTxBuffersNotifyUntilCommit(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	b, _ := bustest.Start(t)
	unbind := db.BindBus(pool, b)
	defer unbind()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hub := db.NewNotifyHub(ctx, b, nil)
	defer hub.Close()

	if err := hub.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	var mu sync.Mutex
	var got []string
	unsub := hub.Subscribe("guild_tx_test", func(_, payload string) {
		mu.Lock()
		got = append(got, payload)
		mu.Unlock()
	})
	defer unsub()

	// 1. Rolled-back transaction must produce zero notifications.
	rollbackErr := errors.New("intentional rollback")
	err := db.WithTx(ctx, pool, func(tx pgx.Tx) error {
		if err := db.Notify(ctx, tx, "guild_tx_test", "rolled-back"); err != nil {
			return err
		}
		return rollbackErr
	})
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("expected rollbackErr, got %v", err)
	}
	if err := hub.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after rollback: %v", err)
	}
	mu.Lock()
	if len(got) != 0 {
		t.Fatalf("expected 0 notifications after rollback, got %v", got)
	}
	mu.Unlock()

	// 2. Committed transaction must buffer until commit and then flush in exact FIFO order.
	err = db.WithTx(ctx, pool, func(tx pgx.Tx) error {
		for _, payload := range []string{"first", "second", "third"} {
			if err := db.Notify(ctx, tx, "guild_tx_test", payload); err != nil {
				return err
			}
		}
		// Before commit, a barrier must not observe any buffered notifications.
		if err := hub.Barrier(ctx); err != nil {
			return err
		}
		mu.Lock()
		beforeCommit := len(got)
		mu.Unlock()
		if beforeCommit != 0 {
			t.Fatalf("expected 0 notifications before commit, got %d", beforeCommit)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithTx commit: %v", err)
	}
	if err := hub.Barrier(ctx); err != nil {
		t.Fatalf("Barrier after commit: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	want := []string{"first", "second", "third"}
	if len(got) != len(want) {
		t.Fatalf("expected %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("FIFO mismatch at %d: want %q, got %q (all=%v)", i, want[i], got[i], got)
		}
	}
}

func TestNotifyHubOnReconnect(t *testing.T) {
	srv, b, _ := bustest.StartWithServer(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hub := db.NewNotifyHub(ctx, b, nil)
	defer hub.Close()

	if err := hub.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}

	reconnected := make(chan struct{}, 2)
	unsub := hub.OnReconnect(func() {
		reconnected <- struct{}{}
	})
	defer unsub()

	bustest.Restart(t, srv)

	select {
	case <-reconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for NotifyHub OnReconnect after NATS restart")
	}
}

func TestDefaultProfileSystemPromptMigrationMatchesGoConstant(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	org1 := crypto.UUIDv7()
	org2 := crypto.UUIDv7()
	for _, id := range []string{org1, org2} {
		if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, id); err != nil {
			t.Fatalf("insert org: %v", err)
		}
	}

	var harnessID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM harnesses LIMIT 1`).Scan(&harnessID); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("query harness: %v", err)
		}
		harnessID = crypto.UUIDv7()
		if _, err := pool.Exec(ctx, `INSERT INTO harnesses (id, slug, label, image_ref) VALUES ($1, 'guild-default', 'Guild Default', 'example.test/sandbox:latest')`, harnessID); err != nil {
			t.Fatalf("insert harness: %v", err)
		}
	}

	blankDefaultID := crypto.UUIDv7()
	customDefaultID := crypto.UUIDv7()
	nonDefaultID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO profiles (id, org_id, slug, label, harness_id, system_prompt, is_default_thread)
		 VALUES ($1, $2, 'default', 'Guild Assistant', $3, '', true),
		        ($4, $5, 'default', 'Custom Assistant', $3, 'Custom org prompt.', true),
		        ($6, $2, 'specialist', 'Specialist', $3, '', false)`,
		blankDefaultID, org1, harnessID, customDefaultID, org2, nonDefaultID,
	); err != nil {
		t.Fatalf("insert profiles: %v", err)
	}

	rawSQL, err := migrations.FS.ReadFile("0182_default_profile_system_prompt.sql")
	if err != nil {
		t.Fatalf("read migration 0182: %v", err)
	}
	if _, err := pool.Exec(ctx, string(rawSQL)); err != nil {
		t.Fatalf("exec migration 0182: %v", err)
	}

	var gotBlank, gotCustom, gotNonDefault string
	if err := pool.QueryRow(ctx, `SELECT system_prompt FROM profiles WHERE id = $1`, blankDefaultID).Scan(&gotBlank); err != nil {
		t.Fatalf("read blank default profile: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT system_prompt FROM profiles WHERE id = $1`, customDefaultID).Scan(&gotCustom); err != nil {
		t.Fatalf("read custom default profile: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT system_prompt FROM profiles WHERE id = $1`, nonDefaultID).Scan(&gotNonDefault); err != nil {
		t.Fatalf("read non-default profile: %v", err)
	}
	if gotBlank != agentloop.DefaultSystemPrompt {
		t.Fatalf("migration 0182 system_prompt diverged from agentloop.DefaultSystemPrompt:\ngot:  %q\nwant: %q", gotBlank, agentloop.DefaultSystemPrompt)
	}
	if gotCustom != "Custom org prompt." {
		t.Fatalf("migration 0182 overwrote custom system_prompt: %q", gotCustom)
	}
	if gotNonDefault != "" {
		t.Fatalf("migration 0182 unexpectedly mutated non-default profile: %q", gotNonDefault)
	}
}

func TestTaskNotificationIndependentOfSlowThread(t *testing.T) {
	b, _ := bustest.Start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hub := db.NewNotifyHub(ctx, b, nil)
	defer hub.Close()
	held, release, received := make(chan struct{}), make(chan struct{}), make(chan struct{}, 2)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	hub.Subscribe("guild_thread_events", func(_, _ string) { close(held); <-release })
	hub.Subscribe("guild_channel_tasks", func(_, _ string) { received <- struct{}{} })
	if err := hub.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	if err := b.PublishString("guild.notify.guild_thread_events", "thread"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := b.PublishString("guild.notify.guild_channel_tasks", "task"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-received:
	case <-ctx.Done():
		t.Fatal("task blocked by thread")
	}
	close(release)
	if err := hub.Barrier(ctx); err != nil {
		t.Fatal(err)
	}
	if len(received) != 0 {
		t.Fatal("duplicate task event")
	}
}
