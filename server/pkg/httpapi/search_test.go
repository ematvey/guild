package httpapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	guildcrypto "guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/projects"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/spaces"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/threads"
)

func TestGlobalSearchFederatesAllDomainsAndEnforcesACLs(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	masterKeyHex, _ := guildcrypto.RandomToken()
	masterKey, _ := guildcrypto.MasterKeyBytes(masterKeyHex)
	objects := s3.NewMemoryStore()

	orgID := guildcrypto.UUIDv7()
	aliceID := guildcrypto.UUIDv7()
	bobID := guildcrypto.UUIDv7()

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1::uuid, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES
		($1::uuid, $3::uuid, 'alice@example.com', '', 'member', 'Alice'),
		($2::uuid, $3::uuid, 'bob@example.com', '', 'member', 'Bob')
	`, aliceID, bobID, orgID); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO org_space_settings (org_id, creation_policy)
		VALUES ($1::uuid, 'members')
	`, orgID); err != nil {
		t.Fatalf("insert org_space_settings: %v", err)
	}

	threadsStore := threads.NewStore(pool, nil)
	projectsStore := projects.NewStore(pool)
	accessStore := access.NewStore(pool)
	spacesStore := spaces.NewStore(pool)
	spacesSvc := spaces.NewService(spacesStore, objects, nil)
	appsStore := apps.NewStore(pool)
	appsSvc := apps.NewService(appsStore, accessStore, nil, "test-secret")
	routinesStore := routines.NewStore(pool)
	skillsStore := skills.NewStore(pool)
	skillsSvc := skills.NewService(skillsStore, objects)
	mcpStore := mcp.NewStore(pool, masterKey)

	// 1. Seed Thread (Alice only) with message content mentioning "nebula".
	chatTitle := "Nebula Architecture Chat"
	chatRow, err := threadsStore.CreateChat(ctx, orgID, aliceID, &chatTitle, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	chatID := chatRow.ID
	if _, _, err := threadsStore.AppendEvent(ctx, chatID, orgID, "user_message", map[string]any{
		"content": "Let us review the nebula deployment checklist.",
	}); err != nil {
		t.Fatalf("AppendEvent: %v", err)
	}

	// 2. Seed Project (Alice only) with a linked standalone Space + markdown document.
	proj, err := projectsStore.Create(ctx, orgID, aliceID, "Nebula Workspace", "", "")
	if err != nil {
		t.Fatalf("projects.Create: %v", err)
	}
	projSpaceID := guildcrypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, kind)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'Nebula Workspace', '', 'private', 'standalone')
	`, projSpaceID, orgID, aliceID); err != nil {
		t.Fatalf("insert project space: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO project_spaces (project_id, space_id, added_by_user_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`, proj.ID, projSpaceID, aliceID); err != nil {
		t.Fatalf("link project space: %v", err)
	}
	projDocID := guildcrypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO space_documents (id, org_id, space_id, title, filename, content_type, is_markdown, status)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'Nebula Runbook', 'nebula-runbook.md', 'text/markdown', true, 'ready')
	`, projDocID, orgID, projSpaceID); err != nil {
		t.Fatalf("insert project doc: %v", err)
	}

	// 3. Seed Standalone Spaces: one private to Alice, one org-visible.
	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "member"}
	privSpace, err := spacesSvc.CreateSpace(ctx, aliceViewer, "Nebula Private Notes", "Personal notes", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace private: %v", err)
	}
	orgSpace, err := spacesSvc.CreateSpace(ctx, aliceViewer, "Nebula Shared Knowledge", "Shared org docs", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace org: %v", err)
	}
	orgDocID := guildcrypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO space_documents (id, org_id, space_id, title, filename, content_type, is_markdown, status)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'Nebula Shared Guide', 'nebula-guide.md', 'text/markdown', true, 'ready')
	`, orgDocID, orgID, orgSpace.ID); err != nil {
		t.Fatalf("insert org space doc: %v", err)
	}

	// 4. Seed Apps: one private to Alice, one org-visible.
	appViewer := apps.Viewer{OrgID: orgID, UserID: aliceID, Role: "member"}
	privApp, err := appsSvc.Publish(ctx, appViewer, apps.PublishInput{
		OrgID:       orgID,
		OwnerUserID: aliceID,
		Role:        "member",
		Name:        "Nebula Private App",
		Description: "Private dashboard",
		HTML:        "<html><body>ok</body></html>",
	})
	if err != nil {
		t.Fatalf("Publish private app: %v", err)
	}
	orgApp, err := appsSvc.Publish(ctx, appViewer, apps.PublishInput{
		OrgID:       orgID,
		OwnerUserID: aliceID,
		Role:        "member",
		Name:        "Nebula Shared App",
		Description: "Shared org dashboard",
		HTML:        "<html><body>ok</body></html>",
	})
	if err != nil {
		t.Fatalf("Publish org app: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE apps SET visibility = 'org' WHERE id = $1::uuid`, orgApp.ID); err != nil {
		t.Fatalf("set org app visibility: %v", err)
	}

	// 5. Seed Routine (Alice only).
	rt, err := routinesStore.Create(ctx, orgID, aliceID, routines.CreateInput{
		Name:     "Nebula Daily Digest",
		Schedule: "0 9 * * *",
		Timezone: "UTC",
		Prompt:   "Summarize nebula metrics",
		Delivery: "thread",
	})
	if err != nil {
		t.Fatalf("routines.Create: %v", err)
	}

	// 6. Seed Org Skill.
	if _, err := skillsSvc.PublishSkill(
		ctx,
		skills.Actor{OrgID: orgID, UserID: aliceID, Role: "member"},
		"nebula-deploy",
		"Deploy nebula services safely",
		"# Nebula Deploy\nSteps for deploying.",
		nil,
		nil,
	); err != nil {
		t.Fatalf("PublishSkill: %v", err)
	}

	// 7. Seed Custom MCP Server (Alice only).
	customSrv, err := mcpStore.Create(ctx, orgID, aliceID, "Nebula MCP", "https://mcp.example.com/nebula", nil, true, nil)
	if err != nil {
		t.Fatalf("mcpStore.Create: %v", err)
	}

	// 8. Stub Gateway member connections (Alice sees personal + shared; Bob sees only shared).
	fakeConnections := func(_ context.Context, caller gateway.CallerIdentity) (*gateway.MemberConnectionsSummary, error) {
		conns := []gateway.MemberConnectionView{
			{
				Integration: "nebula-shared",
				Label:       "Nebula Shared Connector",
				Mode:        "shared",
				Status:      "org_managed",
				Description: "Shared telemetry connector",
			},
		}
		if caller.UserID == aliceID {
			conns = append(conns, gateway.MemberConnectionView{
				Integration:  "nebula-personal",
				Label:        "Nebula Personal Connector",
				Mode:         "per_user_oauth",
				Status:       "connected",
				AccountLabel: "alice@example.com",
				Description:  "Personal account connector",
			})
		}
		return &gateway.MemberConnectionsSummary{Connections: conns}, nil
	}

	handler := httpapi.NewSearchHandler(httpapi.SearchDeps{
		Pool:        pool,
		Threads:     threadsStore,
		Projects:    projectsStore,
		Spaces:      spacesSvc,
		Apps:        appsSvc,
		Routines:    routinesStore,
		Skills:      skillsStore,
		MCP:         mcpStore,
		Connections: fakeConnections,
	})

	doSearch := func(user *auth.User, rawQuery string) (int, httpapi.GlobalSearchResponse) {
		t.Helper()
		mux := http.NewServeMux()
		handler.RegisterRoutes(mux, func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), user)))
			})
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/search"+rawQuery, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		var out httpapi.GlobalSearchResponse
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode response: %v (body=%s)", err, rec.Body.String())
			}
		}
		return rec.Code, out
	}

	alice := &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
	bob := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}

	// Alice sees all 8 item kinds.
	status, aliceRes := doSearch(alice, "?q=nebula")
	if status != http.StatusOK {
		t.Fatalf("alice search status=%d, want 200", status)
	}
	foundByKind := map[httpapi.GlobalSearchKind]map[string]httpapi.GlobalSearchHit{}
	for _, h := range aliceRes.Hits {
		if foundByKind[h.Kind] == nil {
			foundByKind[h.Kind] = map[string]httpapi.GlobalSearchHit{}
		}
		foundByKind[h.Kind][h.ID] = h
	}
	if _, ok := foundByKind[httpapi.SearchKindChat][chatID]; !ok {
		t.Errorf("expected Alice's chat hit %s, got %+v", chatID, foundByKind[httpapi.SearchKindChat])
	}
	if _, ok := foundByKind[httpapi.SearchKindProject][proj.ID]; !ok {
		t.Errorf("expected Alice's project hit %s", proj.ID)
	}
	if _, ok := foundByKind[httpapi.SearchKindSpace][privSpace.ID]; !ok {
		t.Errorf("expected Alice's private space %s", privSpace.ID)
	}
	if _, ok := foundByKind[httpapi.SearchKindSpace][orgSpace.ID]; !ok {
		t.Errorf("expected org space %s", orgSpace.ID)
	}
	if docHit, ok := foundByKind[httpapi.SearchKindSpaceDoc][projDocID]; !ok {
		t.Errorf("expected linked space doc %s", projDocID)
	} else if gotSpace, _ := docHit.Meta["space_id"].(string); gotSpace != projSpaceID {
		t.Errorf("linked space doc space_id=%q, want %q", gotSpace, projSpaceID)
	}
	if _, ok := foundByKind[httpapi.SearchKindSpaceDoc][orgDocID]; !ok {
		t.Errorf("expected org space doc %s", orgDocID)
	}
	if _, ok := foundByKind[httpapi.SearchKindApp][privApp.ID]; !ok {
		t.Errorf("expected private app %s", privApp.ID)
	}
	if _, ok := foundByKind[httpapi.SearchKindApp][orgApp.ID]; !ok {
		t.Errorf("expected org app %s", orgApp.ID)
	}
	if _, ok := foundByKind[httpapi.SearchKindRoutine][rt.ID]; !ok {
		t.Errorf("expected Alice's routine %s", rt.ID)
	}
	if _, ok := foundByKind[httpapi.SearchKindSkill]["nebula-deploy"]; !ok {
		t.Errorf("expected skill nebula-deploy")
	}
	if _, ok := foundByKind[httpapi.SearchKindConnection][customSrv.ID]; !ok {
		t.Errorf("expected Alice's custom MCP server %s", customSrv.ID)
	}
	if _, ok := foundByKind[httpapi.SearchKindConnection]["nebula-personal"]; !ok {
		t.Errorf("expected Alice's personal integration")
	}

	// Bob MUST NOT see any of Alice's private items, but MUST see org-visible items.
	status, bobRes := doSearch(bob, "?q=nebula")
	if status != http.StatusOK {
		t.Fatalf("bob search status=%d, want 200", status)
	}
	bobByKind := map[httpapi.GlobalSearchKind]map[string]httpapi.GlobalSearchHit{}
	for _, h := range bobRes.Hits {
		if bobByKind[h.Kind] == nil {
			bobByKind[h.Kind] = map[string]httpapi.GlobalSearchHit{}
		}
		bobByKind[h.Kind][h.ID] = h
	}
	if len(bobByKind[httpapi.SearchKindChat]) != 0 {
		t.Errorf("Bob must not see Alice's chats: %+v", bobByKind[httpapi.SearchKindChat])
	}
	if len(bobByKind[httpapi.SearchKindProject]) != 0 {
		t.Errorf("Bob must not see Alice's projects: %+v", bobByKind[httpapi.SearchKindProject])
	}
	if _, ok := bobByKind[httpapi.SearchKindSpace][privSpace.ID]; ok {
		t.Errorf("Bob must not see Alice's private space")
	}
	if _, ok := bobByKind[httpapi.SearchKindSpace][orgSpace.ID]; !ok {
		t.Errorf("Bob should see org space %s", orgSpace.ID)
	}
	if _, ok := bobByKind[httpapi.SearchKindSpaceDoc][projDocID]; ok {
		t.Errorf("Bob must not see Alice's project workspace doc")
	}
	if _, ok := bobByKind[httpapi.SearchKindSpaceDoc][orgDocID]; !ok {
		t.Errorf("Bob should see org space doc %s", orgDocID)
	}
	if _, ok := bobByKind[httpapi.SearchKindApp][privApp.ID]; ok {
		t.Errorf("Bob must not see Alice's private app")
	}
	if _, ok := bobByKind[httpapi.SearchKindApp][orgApp.ID]; !ok {
		t.Errorf("Bob should see org app %s", orgApp.ID)
	}
	if len(bobByKind[httpapi.SearchKindRoutine]) != 0 {
		t.Errorf("Bob must not see Alice's routines")
	}
	if _, ok := bobByKind[httpapi.SearchKindSkill]["nebula-deploy"]; !ok {
		t.Errorf("Bob should see org skill nebula-deploy")
	}
	if _, ok := bobByKind[httpapi.SearchKindConnection][customSrv.ID]; ok {
		t.Errorf("Bob must not see Alice's custom MCP server")
	}
	if _, ok := bobByKind[httpapi.SearchKindConnection]["nebula-shared:shared"]; !ok {
		t.Errorf("Bob should see shared integration, got %+v", bobByKind[httpapi.SearchKindConnection])
	}

	// Type filter narrows cleanly and rejects unknown types with 400.
	status, filtered := doSearch(alice, "?q=nebula&types=app,skill")
	if status != http.StatusOK {
		t.Fatalf("filtered search status=%d, want 200", status)
	}
	for _, h := range filtered.Hits {
		if h.Kind != httpapi.SearchKindApp && h.Kind != httpapi.SearchKindSkill {
			t.Errorf("unexpected kind %q in filtered search", h.Kind)
		}
	}
	if badStatus, _ := doSearch(alice, "?q=nebula&types=unknown"); badStatus != http.StatusBadRequest {
		t.Errorf("unknown types status=%d, want 400", badStatus)
	}

	// Empty query returns 200 with empty hits; 1-char prefix matches metadata without erroring.
	if emptyStatus, emptyRes := doSearch(alice, "?q="); emptyStatus != http.StatusOK || len(emptyRes.Hits) != 0 {
		t.Errorf("empty search status=%d hits=%d, want 200/0", emptyStatus, len(emptyRes.Hits))
	}
	if oneCharStatus, oneCharRes := doSearch(alice, "?q=n"); oneCharStatus != http.StatusOK || len(oneCharRes.Hits) == 0 {
		t.Errorf("1-char search status=%d hits=%d, want 200/>0", oneCharStatus, len(oneCharRes.Hits))
	}

	// Gateway connection error degrades gracefully without failing other domains.
	degraded := httpapi.NewSearchHandler(httpapi.SearchDeps{
		Pool:     pool,
		Projects: projectsStore,
		Skills:   skillsStore,
		Connections: func(_ context.Context, _ gateway.CallerIdentity) (*gateway.MemberConnectionsSummary, error) {
			return nil, errors.New("gateway temporarily unavailable")
		},
	})
	mux := http.NewServeMux()
	degraded.RegisterRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), alice)))
		})
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/search?q=nebula", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("degraded search status=%d, want 200", rec.Code)
	}
	var degradedOut httpapi.GlobalSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &degradedOut); err != nil {
		t.Fatalf("decode degraded response: %v", err)
	}
	if len(degradedOut.Hits) == 0 {
		t.Fatalf("expected non-empty hits from healthy domains when gateway fails")
	}
}
