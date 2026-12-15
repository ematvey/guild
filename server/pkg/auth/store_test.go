package auth_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

func TestListUsersAndListTeamMembersEnriched(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	engTeamID := crypto.UUIDv7()
	platTeamID := crypto.UUIDv7()
	agentID := crypto.UUIDv7()
	runID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	tOnboard := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	tSess := time.Date(2026, 7, 5, 12, 0, 0, 0, time.UTC)
	tRun := time.Date(2026, 7, 10, 15, 30, 0, 0, time.UTC)

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Enriched Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, display_name, avatar_url, oidc_issuer, oidc_subject, oidc_roles, onboarded_at, created_at)
		VALUES ($1, $2, 'alice@example.com', 'hash', 'admin', 'oidc', 'Alice Rivera', 'https://cdn.example.com/alice.png', 'https://idp.example.com', 'sub-alice', ARRAY['mcp:github', 'guild-admin'], $3, $4)`,
		aliceID, orgID, tOnboard, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, oidc_issuer, oidc_subject, created_at)
		VALUES ($1, $2, 'bob@example.com', 'hash', 'member', 'oidc', 'https://idp.example.com', 'sub-bob', $3)`,
		bobID, orgID, time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC))

	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $3, 'Platform'), ($2, $3, 'Engineering')`, platTeamID, engTeamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $3), ($2, $3)`, platTeamID, engTeamID, aliceID)

	mustExec(`INSERT INTO integrations (org_id, name, kind, label, mode, url, enabled)
		VALUES ($1, 'github', 'github', 'GitHub', 'per_user_oauth', 'https://mcp.github.example', true),
		       ($1, 'linear', 'linear', 'Linear', 'per_user_oauth', 'https://mcp.linear.example', true)`, orgID)
	mustExec(`INSERT INTO member_integration_connections (org_id, user_id, integration_name, status)
		VALUES ($1, $2, 'github', 'connected'),
		       ($1, $2, 'linear', 'disconnected')`, orgID, aliceID)

	mustExec(`INSERT INTO sessions (token_hash, user_id, created_at, expires_at)
		VALUES ('sess-hash-1', $1, $2, $3)`, aliceID, tSess, tSess.Add(24*time.Hour))
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility)
		VALUES ($1, $2, $3, 'Helper', 'gpt-5', 'org')`, agentID, orgID, aliceID)
	mustExec(`INSERT INTO agent_runs (id, agent_id, user_id, trigger, status, created_at)
		VALUES ($1, $2, $3, 'message', 'succeeded', $4)`, runID, agentID, aliceID, tRun)

	store := auth.NewStore(pool)

	users, err := store.ListUsers(ctx, orgID)
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	if len(users) != 2 {
		t.Fatalf("expected 2 users, got %d", len(users))
	}

	alice := users[0]
	if alice.Email != "alice@example.com" ||
		alice.DisplayName == nil || *alice.DisplayName != "Alice Rivera" ||
		alice.AvatarURL == nil || *alice.AvatarURL != "https://cdn.example.com/alice.png" ||
		!slices.Equal(alice.Teams, []string{"Engineering", "Platform"}) ||
		!slices.Equal(alice.OIDCRoles, []string{"mcp:github", "guild-admin"}) ||
		alice.ConnectedIntegrations != 1 ||
		alice.LastActiveAt == nil || *alice.LastActiveAt != tRun.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("unexpected enriched alice row: %+v", alice)
	}

	bob := users[1]
	if bob.Email != "bob@example.com" ||
		bob.DisplayName != nil || bob.AvatarURL != nil || bob.LastActiveAt != nil ||
		bob.Teams == nil || len(bob.Teams) != 0 ||
		bob.OIDCRoles == nil || len(bob.OIDCRoles) != 0 ||
		bob.ConnectedIntegrations != 0 {
		t.Fatalf("unexpected minimal bob row: %+v", bob)
	}

	rawBob, err := json.Marshal(bob)
	if err != nil {
		t.Fatalf("marshal bob: %v", err)
	}
	var bobMap map[string]any
	if err := json.Unmarshal(rawBob, &bobMap); err != nil {
		t.Fatalf("unmarshal bob: %v", err)
	}
	if _, ok := bobMap["display_name"]; ok {
		t.Fatalf("expected display_name omitted for bob: %s", rawBob)
	}
	if _, ok := bobMap["avatar_url"]; ok {
		t.Fatalf("expected avatar_url omitted for bob: %s", rawBob)
	}
	if _, ok := bobMap["last_active_at"]; ok {
		t.Fatalf("expected last_active_at omitted for bob: %s", rawBob)
	}
	if teamsArr, ok := bobMap["teams"].([]any); !ok || len(teamsArr) != 0 {
		t.Fatalf("expected teams=[] for bob, got %#v (%s)", bobMap["teams"], rawBob)
	}
	if rolesArr, ok := bobMap["oidc_roles"].([]any); !ok || len(rolesArr) != 0 {
		t.Fatalf("expected oidc_roles=[] for bob, got %#v (%s)", bobMap["oidc_roles"], rawBob)
	}

	members, err := store.ListTeamMembers(ctx, orgID, engTeamID)
	if err != nil {
		t.Fatalf("ListTeamMembers: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("expected 1 team member, got %d", len(members))
	}
	m := members[0]
	if m.ID != aliceID ||
		m.DisplayName == nil || *m.DisplayName != "Alice Rivera" ||
		m.AvatarURL == nil || *m.AvatarURL != "https://cdn.example.com/alice.png" ||
		!slices.Equal(m.Teams, []string{"Engineering", "Platform"}) ||
		!slices.Equal(m.OIDCRoles, []string{"mcp:github", "guild-admin"}) ||
		m.ConnectedIntegrations != 1 ||
		m.LastActiveAt == nil || *m.LastActiveAt != tRun.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("unexpected team member row: %+v", m)
	}
}

func TestValidateAPIKeyPersonalOrgRevokedAndGeneration(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'API Key Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, oidc_issuer, oidc_subject, oidc_roles)
		VALUES ($1, $3, 'alice@example.com', 'hash', 'member', 'oidc', 'https://idp.example.com', 'sub-alice', ARRAY['mcp:github']),
		       ($2, $3, 'admin@example.com', 'hash', 'admin', 'oidc', 'https://idp.example.com', 'sub-admin', ARRAY['guild-admin'])`,
		aliceID, adminID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'engineering')`, teamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, aliceID)

	store := auth.NewStore(pool)

	aliceGen := int64(0)
	personalRow, personalPlain, err := store.CreateAPIKey(ctx, orgID, aliceID, "cli", &aliceID, &aliceGen)
	if err != nil {
		t.Fatalf("CreateAPIKey (personal): %v", err)
	}
	if !strings.HasPrefix(personalPlain, "gk_") {
		t.Fatalf("expected gk_ prefix, got %q", personalPlain)
	}

	orgRow, orgPlain, err := store.CreateAPIKey(ctx, orgID, adminID, "ci", nil, nil)
	if err != nil {
		t.Fatalf("CreateAPIKey (org): %v", err)
	}
	if orgRow.UserID != nil {
		t.Fatalf("expected org key user_id nil, got %v", *orgRow.UserID)
	}

	// API key must never validate as a browser session token.
	if _, err := store.ValidateSession(ctx, personalPlain); err == nil {
		t.Fatal("expected API key to be rejected by ValidateSession")
	}

	// Personal key resolves user identity, roles, and teams.
	gotPersonal, err := store.ValidateAPIKey(ctx, personalPlain)
	if err != nil {
		t.Fatalf("ValidateAPIKey(personal): %v", err)
	}
	if gotPersonal.KeyID != personalRow.ID ||
		gotPersonal.OrgID != orgID ||
		gotPersonal.UserID != aliceID ||
		gotPersonal.Email != "alice@example.com" ||
		gotPersonal.Role != "member" ||
		gotPersonal.IsBot ||
		!slices.Equal(gotPersonal.Teams, []string{"engineering"}) ||
		!slices.Equal(gotPersonal.Roles, []string{"mcp:github"}) {
		t.Fatalf("unexpected personal APIKeyIdentity: %+v", gotPersonal)
	}

	// Org key resolves org-scoped bot identity.
	gotOrg, err := store.ValidateAPIKey(ctx, orgPlain)
	if err != nil {
		t.Fatalf("ValidateAPIKey(org): %v", err)
	}
	if gotOrg.KeyID != orgRow.ID || gotOrg.OrgID != orgID || gotOrg.UserID != "" || gotOrg.Role != "bot" || !gotOrg.IsBot {
		t.Fatalf("unexpected org APIKeyIdentity: %+v", gotOrg)
	}

	// Revocation rejects immediately.
	if err := store.RevokeUserAPIKey(ctx, aliceID, personalRow.ID); err != nil {
		t.Fatalf("RevokeUserAPIKey: %v", err)
	}
	if _, err := store.ValidateAPIKey(ctx, personalPlain); err == nil {
		t.Fatal("expected revoked personal API key to fail validation")
	}

	// Auth generation bump invalidates existing keys even if revoked_at wasn't updated yet.
	_, secondPlain, err := store.CreateAPIKey(ctx, orgID, aliceID, "cli-2", &aliceID, nil)
	if err != nil {
		t.Fatalf("CreateAPIKey (second): %v", err)
	}
	mustExec(`UPDATE users SET auth_generation = auth_generation + 1 WHERE id = $1`, aliceID)
	if _, err := store.ValidateAPIKey(ctx, secondPlain); err == nil {
		t.Fatal("expected stale auth_generation API key to fail validation")
	}

	// Non-Guild prefix rejects immediately.
	if _, err := store.ValidateAPIKey(ctx, "sk-not-a-guild-key"); err == nil {
		t.Fatal("expected non-Guild prefix to fail validation")
	}
}
