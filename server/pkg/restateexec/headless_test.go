package restateexec

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/testutil"
)

func TestCreateRunEnforcesProfileAllowedTeamsBeforeSingletonChat(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, []any{orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'Alice')`, []any{aliceID, orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'bob@example.com', 'hash', 'member', 'Bob')`, []any{bobID, orgID}},
		{`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Engineering')`, []any{teamID, orgID}},
		{`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, []any{teamID, aliceID}},
		{`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, []any{harnessID, orgID}},
		{`INSERT INTO profiles (id, org_id, slug, label, harness_id, session_mode, allowed_teams) VALUES ($1, $2, 'eng-singleton', 'Eng Singleton', $3, 'singleton', ARRAY['Engineering'])`, []any{profileID, orgID, harnessID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("exec %q: %v", q.sql, err)
		}
	}

	adapter := &TurnRuntimeAdapter{
		Store: NewPGStore(pool),
	}

	// 1. Non-admin Bob (no principal passed; resolved from DB) is denied 403 BEFORE creating any chat or binding singleton_chat_id.
	_, _, err := adapter.CreateRun(ctx, orgID, bobID, "", "eng-singleton", "hello", nil, true, nil, nil)
	var apiErr *runtime.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for Bob without principal, got %v", err)
	}

	// 2. Non-admin Bob with explicit principal (still missing Engineering team) is also denied 403.
	bobPrincipal := &runtime.PrincipalInfo{
		OrgID:  orgID,
		UserID: bobID,
		Email:  "bob@example.com",
		Role:   "member",
		Teams:  []string{"Sales"},
	}
	_, _, err = adapter.CreateRun(ctx, orgID, bobID, "", "eng-singleton", "hello", nil, true, nil, bobPrincipal)
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for Bob with principal, got %v", err)
	}

	// 3. Verify profiles.singleton_chat_id stays NULL and zero chats were created!
	var singletonChatID *string
	if err := pool.QueryRow(ctx, `SELECT singleton_chat_id::text FROM profiles WHERE id = $1`, profileID).Scan(&singletonChatID); err != nil {
		t.Fatalf("query singleton_chat_id: %v", err)
	}
	if singletonChatID != nil {
		t.Fatalf("expected singleton_chat_id to stay NULL after 403, got %q", *singletonChatID)
	}
	var chatCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM chats WHERE org_id = $1`, orgID).Scan(&chatCount); err != nil {
		t.Fatalf("query chats count: %v", err)
	}
	if chatCount != 0 {
		t.Fatalf("expected 0 chats created after 403, got %d", chatCount)
	}
}
