package runtime_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/threads"
)

type stubExecutionController struct {
	lastMetadata map[string]string
	called       bool
}

func (s *stubExecutionController) SteerThread(context.Context, string, string) error { return nil }
func (s *stubExecutionController) ListSubagents(context.Context, string) ([]runtime.SubagentRunRow, error) {
	return nil, nil
}
func (s *stubExecutionController) SteerSubagent(context.Context, string, string) error  { return nil }
func (s *stubExecutionController) CancelSubagent(context.Context, string, string) error { return nil }
func (s *stubExecutionController) CreateRun(
	_ context.Context,
	_, _, _, slug, _ string,
	_ []string,
	_ bool,
	metadata map[string]string,
	_ *runtime.PrincipalInfo,
) (*threads.TurnCommand, *runtime.ProfileRow, error) {
	s.called = true
	s.lastMetadata = metadata
	return &threads.TurnCommand{
		ID:     crypto.UUIDv7(),
		ChatID: crypto.UUIDv7(),
		Status: "queued",
	}, &runtime.ProfileRow{Slug: slug}, nil
}
func (s *stubExecutionController) GetRun(context.Context, string, string) (*runtime.HeadlessRunView, string, error) {
	return nil, "", nil
}
func (s *stubExecutionController) StreamRunEvents(context.Context, string, string, string, uint64, bool) runtime.RunEventSubscription {
	return runtime.RunEventSubscription{Close: func() {}}
}
func (s *stubExecutionController) SteerRun(context.Context, string, string, string, string, string) error {
	return nil
}
func (s *stubExecutionController) CancelRun(context.Context, string, string, string, string) error {
	return nil
}

func TestHandleCreateRunSanitizesReservedMetadata(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		 VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'Alice')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	rtStore := runtime.NewStore(pool)
	harness, err := rtStore.UpsertHarness(ctx, runtime.HarnessRow{
		OrgID:    &orgID,
		Slug:     "general",
		Label:    "General",
		ImageRef: "ghcr.io/example/harness@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		Enabled:  true,
	})
	if err != nil {
		t.Fatalf("upsert harness: %v", err)
	}
	if _, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:     orgID,
		Slug:      "helper",
		Label:     "Helper",
		HarnessID: harness.ID,
	}); err != nil {
		t.Fatalf("upsert profile: %v", err)
	}

	ctrl := &stubExecutionController{}
	thStore := threads.NewStore(pool, nil)
	h := runtime.NewHandler(ctrl, rtStore, thStore)

	alice := &auth.User{
		ID:    aliceID,
		OrgID: orgID,
		Email: "alice@example.com",
		Role:  "member",
	}
	injectUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), alice)))
		})
	}
	mux := http.NewServeMux()
	h.RegisterRoutes(mux, injectUser, injectUser, injectUser)

	payload := map[string]any{
		"profile": "helper",
		"text":    "run a quick check",
		"metadata": map[string]string{
			"internal":             "true",
			" SOURCE ":             "task_swarm_lead",
			"Swarm_Member_ID":      crypto.UUIDv7(),
			"swarm_handle":         "lead-1",
			"swarm_id":             crypto.UUIDv7(),
			"SWARM_INSTANCE_SLUG":  "ops-1",
			"task_id":              crypto.UUIDv7(),
			" target_chat_id ":     crypto.UUIDv7(),
			"Force_New_Session":    "true",
			"session_mode":         "per_task",
			"Machine_Pool":         "gpu-prod",
			"WORKING_DIR":          "/etc",
			"request_id":           "req-123",
			"  custom_tag  ":       "safe-value",
		},
	}
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/runs", bytes.NewReader(raw))
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)

	if rr.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/runs status = %d, want 201: %s", rr.Code, rr.Body.String())
	}
	if !ctrl.called {
		t.Fatalf("expected CreateRun to be called")
	}

	for _, forbidden := range []string{
		"internal", "source", " SOURCE ", "swarm_member_id", "Swarm_Member_ID",
		"swarm_handle", "swarm_id", "swarm_instance_slug", "SWARM_INSTANCE_SLUG",
		"task_id", "target_chat_id", " target_chat_id ", "force_new_session",
		"Force_New_Session", "session_mode", "machine_pool", "Machine_Pool",
		"working_dir", "WORKING_DIR",
	} {
		if _, exists := ctrl.lastMetadata[forbidden]; exists {
			t.Errorf("reserved metadata key %q leaked into CreateRun: %+v", forbidden, ctrl.lastMetadata)
		}
	}
	if got := ctrl.lastMetadata["request_id"]; got != "req-123" {
		t.Errorf("metadata[request_id] = %q, want %q", got, "req-123")
	}
	if got := ctrl.lastMetadata["custom_tag"]; got != "safe-value" {
		t.Errorf("metadata[custom_tag] = %q, want %q", got, "safe-value")
	}
	if len(ctrl.lastMetadata) != 2 {
		t.Errorf("expected exactly 2 safe metadata keys, got %d: %+v", len(ctrl.lastMetadata), ctrl.lastMetadata)
	}
}
