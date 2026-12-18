package routines_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/routines"
)

func TestRoutinesProfileSelectionAndAuthorization(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	bobID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role, oidc_roles)
		 VALUES ($1, $3, 'bob@example.com', '', 'member', '{}'),
		        ($2, $3, 'admin@example.com', '', 'admin', '{}')`,
		bobID, adminID, orgID,
	); err != nil {
		t.Fatalf("insert extra users: %v", err)
	}
	engTeamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'eng')`, engTeamID, orgID); err != nil {
		t.Fatalf("insert eng team: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, engTeamID, userID); err != nil {
		t.Fatalf("add alice to eng team: %v", err)
	}

	harnessID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		 VALUES ($1, NULL, 'general', 'General', 'registry.example.com/guild/harness@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef')`,
		harnessID,
	); err != nil {
		t.Fatalf("insert harness: %v", err)
	}

	otherOrgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Other Org')`, otherOrgID); err != nil {
		t.Fatalf("insert other org: %v", err)
	}

	defaultProfID := crypto.UUIDv7()
	engProfID := crypto.UUIDv7()
	otherOrgProfID := crypto.UUIDv7()
	for _, p := range []struct {
		id           string
		orgID        string
		slug         string
		allowedTeams []string
	}{
		{defaultProfID, orgID, "default-routine", []string{}},
		{engProfID, orgID, "eng-runner", []string{"eng"}},
		{otherOrgProfID, otherOrgID, "other-org", []string{}},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO profiles (id, org_id, slug, label, harness_id, allowed_teams, available_in_work)
			 VALUES ($1, $2, $3, $3, $4, $5, true)`,
			p.id, p.orgID, p.slug, harnessID, p.allowedTeams,
		); err != nil {
			t.Fatalf("insert profile %s: %v", p.slug, err)
		}
	}

	store := routines.NewStore(pool)
	mux := http.NewServeMux()
	h := routines.NewHandler(
		store,
		nil,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (routines.Caller, bool) {
			c, ok := ctx.Value(callerKey{}).(routines.Caller)
			return c, ok
		},
	)
	h.RegisterRoutes(mux)

	doReq := func(caller routines.Caller, authUser *auth.User, method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		reqCtx := context.WithValue(req.Context(), callerKey{}, caller)
		if authUser != nil {
			reqCtx = auth.WithUser(reqCtx, authUser)
		}
		req = req.WithContext(reqCtx)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	aliceCaller := routines.Caller{OrgID: orgID, UserID: userID}
	bobCaller := routines.Caller{OrgID: orgID, UserID: bobID}
	adminCaller := routines.Caller{OrgID: orgID, UserID: adminID, IsAdmin: true}

	// 1. Create with profile_id (using DB oidc_roles fallback when authUser is nil) -> 200.
	rec := doReq(aliceCaller, nil, http.MethodPost, "/api/v1/routines", map[string]any{
		"name":       "Eng nightly",
		"schedule":   "0 9 * * 1-5",
		"prompt":     "Summarize PRs",
		"profile_id": engProfID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 creating routine with profile_id, got %d: %s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Routine routines.Routine `json:"routine"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if createResp.Routine.ProfileID == nil || *createResp.Routine.ProfileID != engProfID {
		t.Fatalf("expected routine.profile_id=%s, got %v", engProfID, createResp.Routine.ProfileID)
	}
	if createResp.Routine.DeliveryChatID == nil {
		t.Fatalf("expected auto-created delivery chat")
	}
	var chatProfID *string
	if err := pool.QueryRow(ctx, `SELECT profile_id::text FROM chats WHERE id = $1::uuid`, *createResp.Routine.DeliveryChatID).Scan(&chatProfID); err != nil {
		t.Fatalf("query delivery chat profile_id: %v", err)
	}
	if chatProfID == nil || *chatProfID != engProfID {
		t.Fatalf("expected delivery chat profile_id=%s, got %v", engProfID, chatProfID)
	}

	// 2. Unauthorized user (Bob without eng role, via auth.WithUser) -> 403.
	bobAuth := &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"}
	rec = doReq(bobCaller, bobAuth, http.MethodPost, "/api/v1/routines", map[string]any{
		"name":     "Unauthorized routine",
		"schedule": "0 9 * * *",
		"prompt":   "Should fail",
		"profile":  "eng-runner",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized role, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Create with profile slug as admin -> 200.
	rec = doReq(adminCaller, nil, http.MethodPost, "/api/v1/routines", map[string]any{
		"name":     "Admin slug routine",
		"schedule": "0 9 * * *",
		"prompt":   "Check infra",
		"profile":  "eng-runner",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin slug routine, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. PATCH and PUT /api/v1/routines/{id} update profile_id / profile.
	rec = doReq(aliceCaller, nil, http.MethodPatch, "/api/v1/routines/"+createResp.Routine.ID, map[string]any{
		"profile_id": defaultProfID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on PATCH profile_id, got %d: %s", rec.Code, rec.Body.String())
	}
	var patchResp struct {
		Routine routines.Routine `json:"routine"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &patchResp)
	if patchResp.Routine.ProfileID == nil || *patchResp.Routine.ProfileID != defaultProfID {
		t.Fatalf("expected updated profile_id=%s, got %v", defaultProfID, patchResp.Routine.ProfileID)
	}

	rec = doReq(aliceCaller, nil, http.MethodPut, "/api/v1/routines/"+createResp.Routine.ID, map[string]any{
		"profile": "eng-runner",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on PUT profile slug, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &patchResp)
	if patchResp.Routine.ProfileID == nil || *patchResp.Routine.ProfileID != engProfID {
		t.Fatalf("expected PUT updated profile_id=%s, got %v", engProfID, patchResp.Routine.ProfileID)
	}

	// 5. Cross-org / missing -> 404, invalid UUID / mismatched -> 400.
	rec = doReq(aliceCaller, nil, http.MethodPost, "/api/v1/routines", map[string]any{
		"name":       "Cross org",
		"schedule":   "0 9 * * *",
		"prompt":     "Nope",
		"profile_id": otherOrgProfID,
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-org profile, got %d: %s", rec.Code, rec.Body.String())
	}

	rec = doReq(aliceCaller, nil, http.MethodPatch, "/api/v1/routines/"+createResp.Routine.ID, map[string]any{
		"profile_id": "bad-uuid",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid profile_id, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestCreateRoutineEnforcesDefaultProfileAllowedRoles(t *testing.T) {
	pool, _, orgID, aliceID := setupRoutineEnv(t)
	ctx := context.Background()

	bobID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role, oidc_roles)
		 VALUES ($1, $3, 'bob-def@example.com', '', 'member', '{}'),
		        ($2, $3, 'admin-def@example.com', '', 'admin', '{}')`,
		bobID, adminID, orgID,
	); err != nil {
		t.Fatalf("insert extra users: %v", err)
	}
	runnerTeamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'routine-runner')`, runnerTeamID, orgID); err != nil {
		t.Fatalf("insert routine-runner team: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, runnerTeamID, aliceID); err != nil {
		t.Fatalf("add alice to routine-runner team: %v", err)
	}

	harnessID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		 VALUES ($1, NULL, 'general', 'General', 'registry.example.com/guild/harness@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef')`,
		harnessID,
	); err != nil {
		t.Fatalf("insert harness: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO profiles (id, org_id, slug, label, harness_id, allowed_teams, available_in_work, is_default_routine)
		 VALUES ($1, $2, 'restricted-default', 'Restricted Default', $3, ARRAY['routine-runner'], false, true)`,
		crypto.UUIDv7(), orgID, harnessID,
	); err != nil {
		t.Fatalf("insert restricted default routine profile: %v", err)
	}

	store := routines.NewStore(pool)
	// Bob lacks 'routine-runner' team -> creating a routine omitting profile MUST fail with 403.
	if _, err := store.Create(ctx, orgID, bobID, routines.CreateInput{
		Name:            "Unauthorized default",
		Schedule:        "0 9 * * *",
		Prompt:          "run daily",
		CallerAuthKnown: true,
		CallerIsAdmin:   false,
		CallerTeams:     []string{},
	}); err == nil {
		t.Fatal("expected routine creation without profile to fail when caller lacks default routine profile's allowed_teams")
	}

	// Alice is in 'routine-runner' team -> creating a routine omitting profile succeeds.
	if _, err := store.Create(ctx, orgID, aliceID, routines.CreateInput{
		Name:            "Authorized default",
		Schedule:        "0 9 * * *",
		Prompt:          "run daily",
		CallerAuthKnown: true,
		CallerIsAdmin:   false,
		CallerTeams:     []string{"routine-runner"},
	}); err != nil {
		t.Fatalf("expected authorized routine creation without profile to succeed, got %v", err)
	}

	// Admin succeeds without OIDC role.
	if _, err := store.Create(ctx, orgID, adminID, routines.CreateInput{
		Name:            "Admin default",
		Schedule:        "0 9 * * *",
		Prompt:          "run daily",
		CallerAuthKnown: true,
		CallerIsAdmin:   true,
	}); err != nil {
		t.Fatalf("expected admin routine creation without profile to succeed, got %v", err)
	}
}
