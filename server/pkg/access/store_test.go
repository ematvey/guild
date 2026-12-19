package access_test

import (
	"context"
	"encoding/json"
	"testing"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

func TestPeopleAndEntriesEnriched(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	ownerID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	agentID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Access Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name, avatar_url)
		VALUES ($1, $3, 'owner@example.com', 'hash', 'admin', 'Owner User', NULL),
		       ($2, $3, 'alice@example.com', 'hash', 'member', 'Alice Rivera', 'https://cdn.example.com/alice.png')`,
		ownerID, aliceID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Engineering')`, teamID, orgID)
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility)
		VALUES ($1, $2, $3, 'Shared Agent', 'gpt-5', 'org')`, agentID, orgID, ownerID)
	mustExec(`INSERT INTO agent_access (agent_id, user_id, level) VALUES ($1, $2, 'edit')`, agentID, aliceID)
	mustExec(`INSERT INTO agent_access (agent_id, team_id, level) VALUES ($1, $2, 'read')`, agentID, teamID)

	store := access.NewStore(pool)

	people, err := store.People(ctx, orgID)
	if err != nil {
		t.Fatalf("People: %v", err)
	}
	if len(people) != 2 {
		t.Fatalf("expected 2 people, got %d", len(people))
	}
	if people[0].Label != "Alice Rivera" || people[0].Email != "alice@example.com" ||
		people[0].AvatarURL == nil || *people[0].AvatarURL != "https://cdn.example.com/alice.png" {
		t.Fatalf("unexpected alice person: %+v", people[0])
	}
	if people[1].Label != "Owner User" || people[1].Email != "owner@example.com" || people[1].AvatarURL != nil {
		t.Fatalf("unexpected owner person: %+v", people[1])
	}

	entries, err := store.Entries(ctx, orgID, access.KindAgent, agentID)
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 entries (org, team, user), got %d: %+v", len(entries), entries)
	}

	var sawOrg, sawTeam, sawUser bool
	for _, e := range entries {
		raw, _ := json.Marshal(e)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		switch e.SubjectKind {
		case access.SubjectOrg:
			sawOrg = true
			if _, ok := m["subject_email"]; ok {
				t.Fatalf("org entry should omit subject_email: %s", raw)
			}
			if _, ok := m["subject_avatar_url"]; ok {
				t.Fatalf("org entry should omit subject_avatar_url: %s", raw)
			}
		case access.SubjectTeam:
			sawTeam = true
			if _, ok := m["subject_email"]; ok {
				t.Fatalf("team entry should omit subject_email: %s", raw)
			}
			if _, ok := m["subject_avatar_url"]; ok {
				t.Fatalf("team entry should omit subject_avatar_url: %s", raw)
			}
		case access.SubjectUser:
			sawUser = true
			if e.SubjectLabel != "Alice Rivera" ||
				e.SubjectEmail == nil || *e.SubjectEmail != "alice@example.com" ||
				e.SubjectAvatarURL == nil || *e.SubjectAvatarURL != "https://cdn.example.com/alice.png" {
				t.Fatalf("unexpected user entry: %+v", e)
			}
		}
	}
	if !sawOrg || !sawTeam || !sawUser {
		t.Fatalf("missing expected entry kinds: org=%v team=%v user=%v", sawOrg, sawTeam, sawUser)
	}
}

func TestLibraryAccessKind(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	kind, err := access.ParseKind("library")
	if err != nil || kind != access.KindLibrary {
		t.Fatalf("ParseKind(library) = (%q, %v), want %q", kind, err, access.KindLibrary)
	}

	orgID := crypto.UUIDv7()
	ownerID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	libID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Library Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $4, 'owner@example.com', 'hash', 'admin', 'Owner User'),
		       ($2, $4, 'alice@example.com', 'hash', 'member', 'Alice'),
		       ($3, $4, 'bob@example.com', 'hash', 'member', 'Bob')`,
		ownerID, aliceID, bobID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Research')`, teamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, bobID)
	mustExec(`INSERT INTO libraries (id, org_id, owner_user_id, name, visibility)
		VALUES ($1, $2, $3, 'Engineering Docs', 'private')`, libID, orgID, ownerID)

	store := access.NewStore(pool)

	if err := store.Replace(ctx, orgID, access.KindLibrary, libID, []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &aliceID, Level: access.LevelEdit},
		{SubjectKind: access.SubjectTeam, SubjectID: &teamID, Level: access.LevelRead},
	}); err != nil {
		t.Fatalf("Replace library access: %v", err)
	}

	if lv, err := store.Level(ctx, orgID, access.KindLibrary, libID, ownerID, false); err != nil || lv != access.LevelEdit {
		t.Fatalf("owner level = (%q, %v), want edit", lv, err)
	}
	if lv, err := store.Level(ctx, orgID, access.KindLibrary, libID, aliceID, false); err != nil || lv != access.LevelEdit {
		t.Fatalf("alice level = (%q, %v), want edit", lv, err)
	}
	if lv, err := store.Level(ctx, orgID, access.KindLibrary, libID, bobID, false); err != nil || lv != access.LevelRead {
		t.Fatalf("bob level = (%q, %v), want read", lv, err)
	}

	entries, err := store.Entries(ctx, orgID, access.KindLibrary, libID)
	if err != nil {
		t.Fatalf("Entries library: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 library access entries, got %d: %+v", len(entries), entries)
	}
}
