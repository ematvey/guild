package threads_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/threads"
)

func TestCreateThreadProfileSelectionAndAuthorization(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	harnessID := crypto.UUIDv7()
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		 VALUES ($1, NULL, 'general', 'General', 'registry.example.com/guild/harness@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef')`,
		harnessID,
	); err != nil {
		t.Fatalf("insert harness: %v", err)
	}

	otherOrgID := crypto.UUIDv7()
	if _, err := f.store.Pool().Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Other Org')`, otherOrgID); err != nil {
		t.Fatalf("insert other org: %v", err)
	}

	workProfID := crypto.UUIDv7()
	engProfID := crypto.UUIDv7()
	hiddenProfID := crypto.UUIDv7()
	otherOrgProfID := crypto.UUIDv7()

	for _, p := range []struct {
		id              string
		orgID           string
		slug            string
		allowedTeams    []string
		availableInWork bool
	}{
		{workProfID, f.orgID, "default-work", []string{}, true},
		{engProfID, f.orgID, "eng-coder", []string{"eng"}, true},
		{hiddenProfID, f.orgID, "hidden-bg", []string{}, false},
		{otherOrgProfID, otherOrgID, "other-org", []string{}, true},
	} {
		if _, err := f.store.Pool().Exec(ctx,
			`INSERT INTO profiles (id, org_id, slug, label, harness_id, allowed_teams, available_in_work)
			 VALUES ($1, $2, $3, $3, $4, $5, $6)`,
			p.id, p.orgID, p.slug, harnessID, p.allowedTeams, p.availableInWork,
		); err != nil {
			t.Fatalf("insert profile %s: %v", p.slug, err)
		}
	}

	engTeamID := crypto.UUIDv7()
	if _, err := f.store.Pool().Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'eng')`, engTeamID, f.orgID); err != nil {
		t.Fatalf("insert eng team: %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, engTeamID, f.alice.ID); err != nil {
		t.Fatalf("add alice to eng team: %v", err)
	}

	var currentUser *auth.User
	handler := threads.NewHandler(f.store, f.objs, f.cfg, nil, nil)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), currentUser)))
		})
	})

	doCreate := func(u *auth.User, body any) *httptest.ResponseRecorder {
		currentUser = u
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/threads", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	assertChatProfile := func(chatID string, want *string) {
		t.Helper()
		var got *string
		if err := f.store.Pool().QueryRow(ctx, `SELECT profile_id::text FROM chats WHERE id = $1::uuid`, chatID).Scan(&got); err != nil {
			t.Fatalf("query chats.profile_id: %v", err)
		}
		if want == nil && got != nil {
			t.Fatalf("expected NULL chats.profile_id, got %q", *got)
		}
		if want != nil && (got == nil || *got != *want) {
			t.Fatalf("expected chats.profile_id=%q, got %v", *want, got)
		}
	}

	// 1. No profile specified -> succeeds and leaves profile_id NULL.
	rec := doCreate(f.alice, map[string]any{"title": "Default thread"})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 without profile, got %d: %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID        string  `json:"id"`
		ProfileID *string `json:"profile_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	assertChatProfile(created.ID, nil)

	// 2. Explicit profile_id UUID -> 200 and persisted.
	rec = doCreate(f.alice, map[string]any{"title": "Work profile", "profile_id": workProfID})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with profile_id, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.ProfileID == nil || *created.ProfileID != workProfID {
		t.Fatalf("expected response profile_id=%s, got %v", workProfID, created.ProfileID)
	}
	assertChatProfile(created.ID, &workProfID)

	// 3. Explicit profile slug with matching Guild Team membership -> 200 and persisted.
	aliceEng := *f.alice
	rec = doCreate(&aliceEng, map[string]any{"title": "Eng slug", "profile": "eng-coder"})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for authorized slug, got %d: %s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.ProfileID == nil || *created.ProfileID != engProfID {
		t.Fatalf("expected response profile_id=%s, got %v", engProfID, created.ProfileID)
	}
	assertChatProfile(created.ID, &engProfID)

	// 4. Unauthorized role -> 403.
	rec = doCreate(f.bob, map[string]any{"title": "Forbidden", "profile_id": engProfID})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized role, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Admin bypasses allowed_teams -> 200.
	adminUser := &auth.User{ID: f.alice.ID, OrgID: f.orgID, Email: f.alice.Email, Role: "admin"}
	rec = doCreate(adminUser, map[string]any{"title": "Admin", "profile": "eng-coder"})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for admin, got %d: %s", rec.Code, rec.Body.String())
	}

	// 6. Hidden from Work (available_in_work = false) -> 403.
	rec = doCreate(f.alice, map[string]any{"title": "Hidden", "profile_id": hiddenProfID})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for available_in_work=false, got %d: %s", rec.Code, rec.Body.String())
	}

	// 7. Cross-org or missing profile -> 404.
	for _, body := range []map[string]any{
		{"profile_id": otherOrgProfID},
		{"profile": "other-org"},
		{"profile": "does-not-exist"},
	} {
		rec = doCreate(f.alice, body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %v, got %d: %s", body, rec.Code, rec.Body.String())
		}
	}

	// 8. Invalid UUID or mismatched profile_id + profile -> 400.
	for _, body := range []map[string]any{
		{"profile_id": "not-a-uuid"},
		{"profile_id": workProfID, "profile": "eng-coder"},
	} {
		rec = doCreate(&aliceEng, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %v, got %d: %s", body, rec.Code, rec.Body.String())
		}
	}

	// 9. Personal user chats are agentless by default: even when the org's default thread profile
	// restricts allowed_teams, omitting profile/profile_id creates an agentless thread (profile_id NULL)
	// for any member, while explicitly selecting that restricted profile still returns 403 for unauthorized members.
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE profiles SET is_default_thread = true WHERE id = $1::uuid`,
		engProfID,
	); err != nil {
		t.Fatalf("mark eng-coder default: %v", err)
	}
	for _, tc := range []struct {
		name  string
		user  *auth.User
		title string
	}{
		{"member without eng team", f.bob, "Agentless default (bob)"},
		{"member with eng team", &aliceEng, "Agentless default (alice)"},
		{"admin", adminUser, "Agentless default (admin)"},
	} {
		rec = doCreate(tc.user, map[string]any{"title": tc.title})
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 creating agentless default thread as %s, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
		created = struct {
			ID        string  `json:"id"`
			ProfileID *string `json:"profile_id"`
		}{}
		_ = json.Unmarshal(rec.Body.Bytes(), &created)
		assertChatProfile(created.ID, nil)
	}
	rec = doCreate(f.bob, map[string]any{"title": "Explicit restricted default", "profile": "eng-coder"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 explicitly selecting restricted default profile without eng role, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestSubmitTurnRejectsInvalidProjectID(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	h := threads.NewHandler(f.store, nil, nil, nil, nil)
	apiMux := http.NewServeMux()
	h.RegisterRoutes(apiMux, func(next http.Handler) http.Handler { return next })

	raw, _ := json.Marshal(map[string]any{
		"content":    "hello with bad project id",
		"project_id": "not-a-uuid",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+chat.ID+"/turns", bytes.NewReader(raw))
	req = req.WithContext(auth.WithUser(req.Context(), f.alice))
	rec := httptest.NewRecorder()
	apiMux.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for non-UUID project_id, got %d: %s", rec.Code, rec.Body.String())
	}

	var queuedCount int
	if err := f.store.Pool().QueryRow(ctx, `SELECT COUNT(*) FROM turn_commands WHERE chat_id = $1::uuid`, chat.ID).Scan(&queuedCount); err != nil {
		t.Fatalf("count turn_commands: %v", err)
	}
	if queuedCount != 0 {
		t.Fatalf("expected 0 queued turn_commands after invalid project_id, got %d", queuedCount)
	}
}
