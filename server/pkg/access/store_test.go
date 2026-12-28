package access_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

func TestSpaceAccessKind(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	kind, err := access.ParseKind("space")
	if err != nil || kind != access.KindSpace {
		t.Fatalf("ParseKind(space) = (%q, %v), want %q", kind, err, access.KindSpace)
	}
	if _, err := access.ParseKind("library"); err == nil {
		t.Fatalf("ParseKind(library) unexpectedly succeeded")
	}

	orgID := crypto.UUIDv7()
	ownerID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	spaceID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Space Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $4, 'owner@example.com', 'hash', 'admin', 'Owner User'),
		       ($2, $4, 'alice@example.com', 'hash', 'member', 'Alice'),
		       ($3, $4, 'bob@example.com', 'hash', 'member', 'Bob')`,
		ownerID, aliceID, bobID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Research')`, teamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, bobID)
	mustExec(`INSERT INTO spaces (id, org_id, owner_user_id, name, visibility)
		VALUES ($1, $2, $3, 'Engineering Docs', 'private')`, spaceID, orgID, ownerID)

	store := access.NewStore(pool)

	if err := store.Replace(ctx, orgID, access.KindSpace, spaceID, []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &aliceID, Level: access.LevelEdit},
		{SubjectKind: access.SubjectTeam, SubjectID: &teamID, Level: access.LevelRead},
	}); err != nil {
		t.Fatalf("Replace space access: %v", err)
	}

	if lv, err := store.Level(ctx, orgID, access.KindSpace, spaceID, ownerID, false); err != nil || lv != access.LevelEdit {
		t.Fatalf("owner level = (%q, %v), want edit", lv, err)
	}
	if lv, err := store.Level(ctx, orgID, access.KindSpace, spaceID, aliceID, false); err != nil || lv != access.LevelEdit {
		t.Fatalf("alice level = (%q, %v), want edit", lv, err)
	}
	if lv, err := store.Level(ctx, orgID, access.KindSpace, spaceID, bobID, false); err != nil || lv != access.LevelRead {
		t.Fatalf("bob level = (%q, %v), want read", lv, err)
	}

	entries, err := store.Entries(ctx, orgID, access.KindSpace, spaceID)
	if err != nil {
		t.Fatalf("Entries space: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 space access entries, got %d: %+v", len(entries), entries)
	}
}

func TestSpaceCanManageAndHTTPAuthority(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	ownerID := crypto.UUIDv7()
	editorID := crypto.UUIDv7()
	readerID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	spaceID := crypto.UUIDv7()
	agentID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Authority Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $5, 'owner@example.com', 'hash', 'member', 'Owner'),
		       ($2, $5, 'editor@example.com', 'hash', 'member', 'Editor'),
		       ($3, $5, 'reader@example.com', 'hash', 'member', 'Reader'),
		       ($4, $5, 'admin@example.com', 'hash', 'admin', 'Admin')`,
		ownerID, editorID, readerID, adminID, orgID)
	mustExec(`INSERT INTO spaces (id, org_id, owner_user_id, name, visibility)
		VALUES ($1, $2, $3, 'Controlled Space', 'private')`, spaceID, orgID, ownerID)
	mustExec(`INSERT INTO space_access (space_id, user_id, level) VALUES ($1, $2, 'edit'), ($1, $3, 'read')`, spaceID, editorID, readerID)
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility)
		VALUES ($1, $2, $3, 'Shared Agent', 'gpt-5', 'private')`, agentID, orgID, ownerID)
	mustExec(`INSERT INTO agent_access (agent_id, user_id, level) VALUES ($1, $2, 'edit')`, agentID, editorID)

	store := access.NewStore(pool)

	// KindSpace: edit collaborator gets CanManage == false; owner & org admin get true.
	if ok, err := store.CanManage(ctx, orgID, access.KindSpace, spaceID, editorID, false); err != nil || ok {
		t.Fatalf("editor CanManage(space) = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := store.CanManage(ctx, orgID, access.KindSpace, spaceID, readerID, false); err != nil || ok {
		t.Fatalf("reader CanManage(space) = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := store.CanManage(ctx, orgID, access.KindSpace, spaceID, ownerID, false); err != nil || !ok {
		t.Fatalf("owner CanManage(space) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := store.CanManage(ctx, orgID, access.KindSpace, spaceID, adminID, true); err != nil || !ok {
		t.Fatalf("admin CanManage(space) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := store.CanManage(ctx, orgID, access.KindSpace, crypto.UUIDv7(), adminID, true); err != nil || ok {
		t.Fatalf("missing space CanManage = (%v, %v), want (false, nil)", ok, err)
	}

	// KindAgent preserves existing behavior: edit collaborator gets CanManage == true.
	if ok, err := store.CanManage(ctx, orgID, access.KindAgent, agentID, editorID, false); err != nil || !ok {
		t.Fatalf("editor CanManage(agent) = (%v, %v), want (true, nil)", ok, err)
	}

	// Verify HTTP GET / PUT sharing authority on KindSpace.
	var caller access.Caller
	h := access.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (access.Caller, bool) { return caller, true },
	)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// Non-owner editor gets can_edit=false on GET and 403 on PUT.
	caller = access.Caller{OrgID: orgID, UserID: editorID, IsAdmin: false}
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/v1/access/space/"+spaceID, nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET space access status = %d body = %s", getRec.Code, getRec.Body.String())
	}
	var getBody struct {
		CanEdit bool `json:"can_edit"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &getBody); err != nil {
		t.Fatalf("decode GET access: %v", err)
	}
	if getBody.CanEdit {
		t.Fatalf("expected can_edit=false for non-owner space editor")
	}

	putPayload := bytes.NewBufferString(`{"entries":[]}`)
	putRec := httptest.NewRecorder()
	mux.ServeHTTP(putRec, httptest.NewRequest(http.MethodPut, "/api/v1/access/space/"+spaceID, putPayload))
	if putRec.Code != http.StatusForbidden {
		t.Fatalf("PUT space access by non-owner editor status = %d, want 403; body = %s", putRec.Code, putRec.Body.String())
	}
	if !strings.Contains(putRec.Body.String(), "only the owner or an organization admin can change space sharing") {
		t.Fatalf("unexpected 403 body: %s", putRec.Body.String())
	}

	// Owner gets can_edit=true and can PUT.
	caller = access.Caller{OrgID: orgID, UserID: ownerID, IsAdmin: false}
	getOwner := httptest.NewRecorder()
	mux.ServeHTTP(getOwner, httptest.NewRequest(http.MethodGet, "/api/v1/access/space/"+spaceID, nil))
	_ = json.Unmarshal(getOwner.Body.Bytes(), &getBody)
	if !getBody.CanEdit {
		t.Fatalf("expected can_edit=true for space owner")
	}
	putOwner := httptest.NewRecorder()
	mux.ServeHTTP(putOwner, httptest.NewRequest(http.MethodPut, "/api/v1/access/space/"+spaceID, bytes.NewBufferString(`{"entries":[{"subject_kind":"org","level":"read"}]}`)))
	if putOwner.Code != http.StatusOK {
		t.Fatalf("PUT space access by owner status = %d body = %s", putOwner.Code, putOwner.Body.String())
	}

	// Org admin also succeeds.
	caller = access.Caller{OrgID: orgID, UserID: adminID, IsAdmin: true}
	putAdmin := httptest.NewRecorder()
	mux.ServeHTTP(putAdmin, httptest.NewRequest(http.MethodPut, "/api/v1/access/space/"+spaceID, bytes.NewBufferString(`{"entries":[]}`)))
	if putAdmin.Code != http.StatusOK {
		t.Fatalf("PUT space access by admin status = %d body = %s", putAdmin.Code, putAdmin.Body.String())
	}
}

func TestProjectSpaceAccessRejected(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	ownerID := crypto.UUIDv7()
	coworkerID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	projSpaceID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Project Space Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $4, 'owner@example.com', 'hash', 'member', 'Owner'),
		       ($2, $4, 'coworker@example.com', 'hash', 'member', 'Coworker'),
		       ($3, $4, 'admin@example.com', 'hash', 'admin', 'Admin')`,
		ownerID, coworkerID, adminID, orgID)
	mustExec(`INSERT INTO spaces (id, org_id, owner_user_id, name, visibility, auto_search, agent_writable, kind)
		VALUES ($1, $2, $3, 'Owner Project Space', 'private', false, true, 'project')`,
		projSpaceID, orgID, ownerID)

	store := access.NewStore(pool)

	// Level: owner has edit; admin and coworker see nothing (project spaces stay strictly owner-scoped).
	if lv, err := store.Level(ctx, orgID, access.KindSpace, projSpaceID, ownerID, false); err != nil || lv != access.LevelEdit {
		t.Fatalf("owner Level(project space) = (%q, %v), want edit", lv, err)
	}
	if lv, err := store.Level(ctx, orgID, access.KindSpace, projSpaceID, adminID, true); err != nil || lv != "" {
		t.Fatalf("admin Level(project space) = (%q, %v), want empty", lv, err)
	}
	if lv, err := store.Level(ctx, orgID, access.KindSpace, projSpaceID, coworkerID, false); err != nil || lv != "" {
		t.Fatalf("coworker Level(project space) = (%q, %v), want empty", lv, err)
	}

	// CanManage, Entries, and Replace all reject kind='project' Spaces.
	if ok, err := store.CanManage(ctx, orgID, access.KindSpace, projSpaceID, ownerID, false); err == nil || ok {
		t.Fatalf("owner CanManage(project space) = (%v, %v), want (false, forbidden err)", ok, err)
	}
	if _, err := store.Entries(ctx, orgID, access.KindSpace, projSpaceID); err == nil {
		t.Fatalf("Entries(project space) unexpectedly succeeded")
	}
	if err := store.Replace(ctx, orgID, access.KindSpace, projSpaceID, []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	}); err == nil {
		t.Fatalf("Replace(project space -> org) unexpectedly succeeded")
	}
	if err := store.Replace(ctx, orgID, access.KindSpace, projSpaceID, []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &coworkerID, Level: access.LevelRead},
	}); err == nil {
		t.Fatalf("Replace(project space -> user) unexpectedly succeeded")
	}

	// HTTP /api/v1/access/space/{id} rejects GET and PUT on Project Spaces.
	var caller access.Caller
	h := access.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (access.Caller, bool) { return caller, true },
	)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	caller = access.Caller{OrgID: orgID, UserID: ownerID, IsAdmin: false}
	getRec := httptest.NewRecorder()
	mux.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/v1/access/space/"+projSpaceID, nil))
	if getRec.Code != http.StatusForbidden {
		t.Fatalf("owner GET /api/v1/access/space/{projectSpaceID} status = %d, want 403; body=%s", getRec.Code, getRec.Body.String())
	}

	putRec := httptest.NewRecorder()
	mux.ServeHTTP(putRec, httptest.NewRequest(http.MethodPut, "/api/v1/access/space/"+projSpaceID,
		bytes.NewBufferString(`{"entries":[{"subject_kind":"org","level":"read"}]}`)))
	if putRec.Code != http.StatusForbidden {
		t.Fatalf("owner PUT /api/v1/access/space/{projectSpaceID} status = %d, want 403; body=%s", putRec.Code, putRec.Body.String())
	}

	caller = access.Caller{OrgID: orgID, UserID: adminID, IsAdmin: true}
	adminPutRec := httptest.NewRecorder()
	mux.ServeHTTP(adminPutRec, httptest.NewRequest(http.MethodPut, "/api/v1/access/space/"+projSpaceID,
		bytes.NewBufferString(`{"entries":[{"subject_kind":"org","level":"read"}]}`)))
	if adminPutRec.Code != http.StatusNotFound {
		t.Fatalf("admin PUT /api/v1/access/space/{projectSpaceID} status = %d, want 404; body=%s", adminPutRec.Code, adminPutRec.Body.String())
	}

	// Confirm DB stayed private with zero grants.
	var vis string
	var grantCount int
	if err := pool.QueryRow(ctx, `SELECT visibility FROM spaces WHERE id = $1`, projSpaceID).Scan(&vis); err != nil {
		t.Fatalf("query visibility: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM space_access WHERE space_id = $1`, projSpaceID).Scan(&grantCount); err != nil {
		t.Fatalf("query grants: %v", err)
	}
	if vis != "private" || grantCount != 0 {
		t.Fatalf("project space access mutated: visibility=%q grants=%d", vis, grantCount)
	}
}

func TestUnsharedPrivateSpaceAccessHiddenFromAdmin(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	ownerID := crypto.UUIDv7()
	coworkerID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	privSpaceID := crypto.UUIDv7()
	grantSpaceID := crypto.UUIDv7()
	orgSpaceID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Private Space Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $4, 'owner@example.com', 'hash', 'member', 'Owner'),
		       ($2, $4, 'coworker@example.com', 'hash', 'member', 'Coworker'),
		       ($3, $4, 'admin@example.com', 'hash', 'admin', 'Admin')`,
		ownerID, coworkerID, adminID, orgID)
	mustExec(`INSERT INTO spaces (id, org_id, owner_user_id, name, visibility, kind)
		VALUES ($1, $4, $5, 'Unshared Private', 'private', 'standalone'),
		       ($2, $4, $5, 'Granted Space', 'private', 'standalone'),
		       ($3, $4, $5, 'Org Space', 'org', 'standalone')`,
		privSpaceID, grantSpaceID, orgSpaceID, orgID, ownerID)
	mustExec(`INSERT INTO space_access (space_id, user_id, level) VALUES ($1, $2, 'read')`, grantSpaceID, coworkerID)

	store := access.NewStore(pool)

	// Unshared private Space: owner has edit + CanManage; Org admin gets "" + CanManage=false.
	if lv, err := store.Level(ctx, orgID, access.KindSpace, privSpaceID, ownerID, false); err != nil || lv != access.LevelEdit {
		t.Fatalf("owner Level(privSpace) = (%q, %v), want edit", lv, err)
	}
	if lv, err := store.Level(ctx, orgID, access.KindSpace, privSpaceID, adminID, true); err != nil || lv != "" {
		t.Fatalf("admin Level(privSpace) = (%q, %v), want empty", lv, err)
	}
	if ok, err := store.CanManage(ctx, orgID, access.KindSpace, privSpaceID, adminID, true); err != nil || ok {
		t.Fatalf("admin CanManage(privSpace) = (%v, %v), want (false, nil)", ok, err)
	}

	// Shared Spaces (either via space_access to another user or visibility='org'): Org admin gets edit + CanManage=true.
	for name, sid := range map[string]string{"grantSpace": grantSpaceID, "orgSpace": orgSpaceID} {
		if lv, err := store.Level(ctx, orgID, access.KindSpace, sid, adminID, true); err != nil || lv != access.LevelEdit {
			t.Fatalf("admin Level(%s) = (%q, %v), want edit", name, lv, err)
		}
		if ok, err := store.CanManage(ctx, orgID, access.KindSpace, sid, adminID, true); err != nil || !ok {
			t.Fatalf("admin CanManage(%s) = (%v, %v), want (true, nil)", name, ok, err)
		}
	}

	// HTTP /api/v1/access/space/{id}: admin gets 404 on unshared private Space, 200 on shared Spaces.
	var caller access.Caller
	h := access.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (access.Caller, bool) { return caller, true },
	)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	caller = access.Caller{OrgID: orgID, UserID: adminID, IsAdmin: true}
	getPriv := httptest.NewRecorder()
	mux.ServeHTTP(getPriv, httptest.NewRequest(http.MethodGet, "/api/v1/access/space/"+privSpaceID, nil))
	if getPriv.Code != http.StatusNotFound {
		t.Fatalf("admin GET /api/v1/access/space/{privSpaceID} = %d, want 404; body=%s", getPriv.Code, getPriv.Body.String())
	}
	putPriv := httptest.NewRecorder()
	mux.ServeHTTP(putPriv, httptest.NewRequest(http.MethodPut, "/api/v1/access/space/"+privSpaceID,
		bytes.NewBufferString(`{"entries":[{"subject_kind":"org","level":"read"}]}`)))
	if putPriv.Code != http.StatusNotFound {
		t.Fatalf("admin PUT /api/v1/access/space/{privSpaceID} = %d, want 404; body=%s", putPriv.Code, putPriv.Body.String())
	}

	for name, sid := range map[string]string{"grantSpace": grantSpaceID, "orgSpace": orgSpaceID} {
		getShared := httptest.NewRecorder()
		mux.ServeHTTP(getShared, httptest.NewRequest(http.MethodGet, "/api/v1/access/space/"+sid, nil))
		if getShared.Code != http.StatusOK {
			t.Fatalf("admin GET /api/v1/access/space/{%s} = %d, want 200; body=%s", name, getShared.Code, getShared.Body.String())
		}
		putShared := httptest.NewRecorder()
		mux.ServeHTTP(putShared, httptest.NewRequest(http.MethodPut, "/api/v1/access/space/"+sid,
			bytes.NewBufferString(`{"entries":[{"subject_kind":"org","level":"read"}]}`)))
		if putShared.Code != http.StatusOK {
			t.Fatalf("admin PUT /api/v1/access/space/{%s} = %d, want 200; body=%s", name, putShared.Code, putShared.Body.String())
		}
	}
}

func TestProjectAccessRevokePrunesLocalFolderLinks(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	ownerID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	carolID := crypto.UUIDv7()
	projID := crypto.UUIDv7()
	ownerRootID := crypto.UUIDv7()
	bobRootID := crypto.UUIDv7()
	carolRootID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $4, 'alice@example.com', 'hash', 'member', 'Alice'),
		       ($2, $4, 'bob@example.com', 'hash', 'member', 'Bob'),
		       ($3, $4, 'carol@example.com', 'hash', 'member', 'Carol')`,
		ownerID, bobID, carolID, orgID)
	mustExec(`INSERT INTO projects (id, org_id, user_id, name) VALUES ($1, $2, $3, 'Shared Project')`, projID, orgID, ownerID)
	mustExec(`INSERT INTO machines (machine_id, org_id, user_id, label)
		VALUES ('m-alice', $1, $2, 'WORKSTATION-A'),
		       ('m-bob', $1, $3, 'WORKSTATION-B'),
		       ('m-carol', $1, $4, 'WORKSTATION-C')`,
		orgID, ownerID, bobID, carolID)
	mustExec(`INSERT INTO machine_roots (id, org_id, user_id, machine_id, label, folder)
		VALUES ($1, $4, $5, 'm-alice', 'Alice Folder', '/home/alice/work'),
		       ($2, $4, $6, 'm-bob', 'Bob Folder', '/home/bob/work'),
		       ($3, $4, $7, 'm-carol', 'Carol Folder', '/home/carol/work')`,
		ownerRootID, bobRootID, carolRootID, orgID, ownerID, bobID, carolID)
	mustExec(`INSERT INTO project_access (project_id, user_id, level) VALUES ($1, $2, 'read'), ($1, $3, 'read')`, projID, bobID, carolID)
	mustExec(`INSERT INTO project_machine_roots (project_id, root_id) VALUES ($1, $2), ($1, $3), ($1, $4)`,
		projID, ownerRootID, bobRootID, carolRootID)

	store := access.NewStore(pool)
	// Keep Carol, revoke Bob.
	if err := store.Replace(ctx, orgID, access.KindProject, projID, []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &carolID, Level: access.LevelRead},
	}); err != nil {
		t.Fatalf("Replace(project): %v", err)
	}

	var remaining []string
	rows, err := pool.Query(ctx, `SELECT root_id::text FROM project_machine_roots WHERE project_id = $1`, projID)
	if err != nil {
		t.Fatalf("query remaining roots: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var rid string
		if err := rows.Scan(&rid); err != nil {
			t.Fatalf("scan root_id: %v", err)
		}
		remaining = append(remaining, rid)
	}
	if len(remaining) != 2 {
		t.Fatalf("expected 2 remaining links (owner + Carol), got %v", remaining)
	}
	for _, rid := range remaining {
		if rid == bobRootID {
			t.Fatalf("expected revoked collaborator Bob's folder link to be pruned, got %v", remaining)
		}
	}
}

func TestChannelAccessKindAndAuthority(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	kind, err := access.ParseKind("channel")
	if err != nil || kind != access.KindChannel {
		t.Fatalf("ParseKind(channel) = (%q, %v), want %q", kind, err, access.KindChannel)
	}

	orgID := crypto.UUIDv7()
	ownerID := crypto.UUIDv7()
	editorID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	privChannelID := crypto.UUIDv7()
	sharedChannelID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Channel Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $4, 'owner@example.com', 'hash', 'member', 'Owner'),
		       ($2, $4, 'editor@example.com', 'hash', 'member', 'Editor'),
		       ($3, $4, 'admin@example.com', 'hash', 'admin', 'Admin')`,
		ownerID, editorID, adminID, orgID)
	mustExec(`INSERT INTO channels (id, org_id, owner_user_id, name, visibility)
		VALUES ($1, $3, $4, 'private-room', 'private'),
		       ($2, $3, $4, 'shared-room', 'private')`,
		privChannelID, sharedChannelID, orgID, ownerID)
	mustExec(`INSERT INTO channel_access (channel_id, user_id, level) VALUES ($1, $2, 'edit')`, sharedChannelID, editorID)

	store := access.NewStore(pool)

	// Private unshared channel is hidden from admin.
	if lv, err := store.Level(ctx, orgID, access.KindChannel, privChannelID, adminID, true); err != nil || lv != "" {
		t.Fatalf("admin Level(privChannel) = (%q, %v), want empty", lv, err)
	}
	if ok, err := store.CanManage(ctx, orgID, access.KindChannel, privChannelID, adminID, true); err != nil || ok {
		t.Fatalf("admin CanManage(privChannel) = (%v, %v), want (false, nil)", ok, err)
	}

	// Shared channel: editor has edit level but CanManage=false; owner & admin have CanManage=true.
	if lv, err := store.Level(ctx, orgID, access.KindChannel, sharedChannelID, editorID, false); err != nil || lv != access.LevelEdit {
		t.Fatalf("editor Level(sharedChannel) = (%q, %v), want edit", lv, err)
	}
	if ok, err := store.CanManage(ctx, orgID, access.KindChannel, sharedChannelID, editorID, false); err != nil || ok {
		t.Fatalf("editor CanManage(sharedChannel) = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := store.CanManage(ctx, orgID, access.KindChannel, sharedChannelID, ownerID, false); err != nil || !ok {
		t.Fatalf("owner CanManage(sharedChannel) = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := store.CanManage(ctx, orgID, access.KindChannel, sharedChannelID, adminID, true); err != nil || !ok {
		t.Fatalf("admin CanManage(sharedChannel) = (%v, %v), want (true, nil)", ok, err)
	}

	// Replace works on channel.
	if err := store.Replace(ctx, orgID, access.KindChannel, sharedChannelID, []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	}); err != nil {
		t.Fatalf("Replace(channel): %v", err)
	}
	entries, err := store.Entries(ctx, orgID, access.KindChannel, sharedChannelID)
	if err != nil || len(entries) != 1 || entries[0].SubjectKind != access.SubjectOrg {
		t.Fatalf("Entries(channel) = (%+v, %v)", entries, err)
	}
}
