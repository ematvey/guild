package projects_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/projects"
	"guild.dev/server/pkg/testutil"
)

type stubFileReader struct {
	data map[string][]byte
	err  error
}

func (s *stubFileReader) ReadProjectFile(_ context.Context, machineID, _ string, workdir, relPath string) ([]byte, error) {
	if s.err != nil {
		return nil, s.err
	}
	key := machineID + "|" + workdir + "|" + relPath
	b, ok := s.data[key]
	if !ok {
		return nil, errors.New("not found")
	}
	return b, nil
}

func setupProjectFixture(t *testing.T) (*projects.Store, *http.ServeMux, *db.NotifyHub, string, string, string, string) {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := notifyHub.WaitReady(waitCtx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}
	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	machineID := "machine-alice-1"
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $3, 'alice@example.com', '', 'member'), ($2, $3, 'bob@example.com', '', 'admin')`,
		aliceID, bobID, orgID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2, $3, 'WORKSTATION-A')`,
		machineID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert machine: %v", err)
	}

	store := projects.NewStore(pool)
	mux := http.NewServeMux()
	h := projects.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (projects.Caller, bool) {
			c, ok := ctx.Value(callerKey{}).(projects.Caller)
			return c, ok
		},
	)
	h.RegisterRoutes(mux)
	return store, mux, notifyHub, orgID, aliceID, bobID, machineID
}

type callerKey struct{}

func doReq(mux *http.ServeMux, caller projects.Caller, method, path string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req = req.WithContext(context.WithValue(req.Context(), callerKey{}, caller))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestProjectsCRUDAndNotify(t *testing.T) {
	store, mux, notifyHub, orgID, aliceID, bobID, machineID := setupProjectFixture(t)
	ctx := context.Background()

	type notif struct {
		channel string
		payload string
	}
	notifCh := make(chan notif, 32)
	unsubProj := notifyHub.Subscribe(projects.NotifyChannelProjects, func(ch, payload string) {
		notifCh <- notif{channel: ch, payload: payload}
	})
	defer unsubProj()
	unsubWS := notifyHub.Subscribe(projects.NotifyChannelWorkspace, func(ch, payload string) {
		notifCh <- notif{channel: ch, payload: payload}
	})
	defer unsubWS()

	alice := projects.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	bobAdmin := projects.Caller{OrgID: orgID, UserID: bobID, IsAdmin: true}

	// Bob (even as admin) cannot bind a project to Alice's machine.
	rec := doReq(mux, bobAdmin, http.MethodPost, "/api/v1/projects", map[string]any{
		"folder":     "/home/user/repo",
		"machine_id": machineID,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when binding coworker machine, got %d: %s", rec.Code, rec.Body.String())
	}

	// Alice creates a project; name defaults to folder basename.
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"folder":     "/home/user/workspace/my-app/",
		"machine_id": machineID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create project: %d %s", rec.Code, rec.Body.String())
	}
	var created projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.Name != "my-app" {
		t.Fatalf("expected default basename my-app, got %q", created.Name)
	}
	if created.MachineLabel == nil || *created.MachineLabel != "WORKSTATION-A" {
		t.Fatalf("expected machine_label WORKSTATION-A, got %v", created.MachineLabel)
	}

	// Duplicate folder on same machine conflicts (409).
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"folder":     "/home/user/workspace/MY-APP",
		"machine_id": machineID,
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate live folder, got %d: %s", rec.Code, rec.Body.String())
	}

	// Bob (admin) cannot read Alice's project.
	rec = doReq(mux, bobAdmin, http.MethodGet, "/api/v1/projects/"+created.ID, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-owner get, got %d", rec.Code)
	}

	// Alice reads & updates via PATCH.
	rec = doReq(mux, alice, http.MethodPatch, "/api/v1/projects/"+created.ID, map[string]any{
		"name":   "My App Renamed",
		"pinned": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch project: %d %s", rec.Code, rec.Body.String())
	}
	var updated projects.ProjectRow
	_ = json.Unmarshal(rec.Body.Bytes(), &updated)
	if updated.Name != "My App Renamed" || updated.PinnedAt == nil {
		t.Fatalf("unexpected updated project: %+v", updated)
	}

	// ReadProjectAgentsMD returns file contents when present, "" when absent or offline.
	reader := &stubFileReader{
		data: map[string][]byte{
			machineID + "|/home/user/workspace/my-app/|AGENTS.md": []byte("# Project Rules\nBe concise.\n"),
		},
	}
	gotMD := store.ReadProjectAgentsMD(ctx, created.ID, reader)
	if gotMD != "# Project Rules\nBe concise." {
		t.Fatalf("unexpected AGENTS.md: %q", gotMD)
	}
	offlineReader := &stubFileReader{err: errors.New("machine_offline")}
	if got := store.ReadProjectAgentsMD(ctx, created.ID, offlineReader); got != "" {
		t.Fatalf("expected empty AGENTS.md when offline, got %q", got)
	}
	missingReader := &stubFileReader{data: map[string][]byte{}}
	if got := store.ReadProjectAgentsMD(ctx, created.ID, missingReader); got != "" {
		t.Fatalf("expected empty AGENTS.md when absent, got %q", got)
	}

	// Delete project emits notify and removes row.
	rec = doReq(mux, alice, http.MethodDelete, "/api/v1/projects/"+created.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete project: %d %s", rec.Code, rec.Body.String())
	}

	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var projectEvents []string
	var workspaceEvents []string
	for len(projectEvents) < 3 || len(workspaceEvents) < 3 {
		select {
		case n := <-notifCh:
			switch n.channel {
			case projects.NotifyChannelProjects:
				projectEvents = append(projectEvents, n.payload)
			case projects.NotifyChannelWorkspace:
				workspaceEvents = append(workspaceEvents, n.payload)
			}
		case <-waitCtx.Done():
			t.Fatalf("waiting for notifications (projects=%d workspace=%d): %v", len(projectEvents), len(workspaceEvents), waitCtx.Err())
		}
	}
	if len(projectEvents) != 3 {
		t.Fatalf("expected 3 guild_projects notifications (create, update, delete), got %d: %v", len(projectEvents), projectEvents)
	}
	for i, raw := range workspaceEvents {
		var ws struct {
			OrgID  string   `json:"org_id"`
			UserID string   `json:"user_id"`
			Parts  []string `json:"parts"`
		}
		if err := json.Unmarshal([]byte(raw), &ws); err != nil {
			t.Fatalf("workspace notify #%d invalid json: %v (%s)", i+1, err, raw)
		}
		if ws.OrgID != orgID || ws.UserID != aliceID || len(ws.Parts) != 1 || ws.Parts[0] != "projects" {
			t.Fatalf("workspace notify #%d unexpected payload: %s", i+1, raw)
		}
	}
}

func TestProjectUpdateBlocksMachineAndFolderDuringActiveTurn(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	machineA := "machine-alice-1"
	machineB := "machine-alice-2"
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label)
		 VALUES ($1, $3, $4, 'WORKSTATION-A'), ($2, $3, $4, 'WORKSTATION-B')`,
		machineA, machineB, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert machines: %v", err)
	}

	store := projects.NewStore(pool)
	mux := http.NewServeMux()
	h := projects.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (projects.Caller, bool) {
			c, ok := ctx.Value(callerKey{}).(projects.Caller)
			return c, ok
		},
	)
	h.RegisterRoutes(mux)

	alice := projects.Caller{OrgID: orgID, UserID: aliceID}
	proj, err := store.Create(ctx, orgID, aliceID, "demo", "/home/user/demo-a", machineA)
	if err != nil {
		t.Fatalf("Create project: %v", err)
	}

	// Bind a chat to the project and insert an active running turn_command.
	chatID := crypto.UUIDv7()
	cmdID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, project_id, machine_id)
		 VALUES ($1, $2, $3, 'Active Thread', $4, $5)`,
		chatID, orgID, aliceID, proj.ID, machineA,
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id)
		 VALUES ($1, $2, $3, $4, '{}'::jsonb, '{}'::jsonb, 'running', 'kagent:1')`,
		cmdID, orgID, aliceID, chatID,
	); err != nil {
		t.Fatalf("insert turn_command: %v", err)
	}

	// Changing folder while turn is running -> 409 Conflict (turn_in_progress).
	rec := doReq(mux, alice, http.MethodPatch, "/api/v1/projects/"+proj.ID, map[string]any{
		"folder": "/home/user/demo-b",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 changing folder during running turn, got %d: %s", rec.Code, rec.Body.String())
	}
	var errResp struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("decode error response: %v (%s)", err, rec.Body.String())
	}
	if errResp.Error.Code != "turn_in_progress" {
		t.Fatalf("expected error.code=turn_in_progress, got %+v", errResp.Error)
	}

	// Changing machine_id while turn is running -> 409 Conflict (turn_in_progress).
	rec = doReq(mux, alice, http.MethodPatch, "/api/v1/projects/"+proj.ID, map[string]any{
		"machine_id": machineB,
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 changing machine_id during running turn, got %d: %s", rec.Code, rec.Body.String())
	}

	// Non-target metadata update (name/pinned) still succeeds during an active turn.
	rec = doReq(mux, alice, http.MethodPatch, "/api/v1/projects/"+proj.ID, map[string]any{
		"name": "demo-renamed",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 renaming project during active turn, got %d: %s", rec.Code, rec.Body.String())
	}

	// Also blocked while turn is in 'submitted' status.
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET status = 'submitted' WHERE id = $1`, cmdID); err != nil {
		t.Fatalf("set status=submitted: %v", err)
	}
	rec = doReq(mux, alice, http.MethodPatch, "/api/v1/projects/"+proj.ID, map[string]any{
		"folder": "/home/user/demo-b",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 changing folder during submitted turn, got %d: %s", rec.Code, rec.Body.String())
	}

	// Once turn completes, changing both machine_id and folder succeeds!
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET status = 'completed', finished_at = now() WHERE id = $1`, cmdID); err != nil {
		t.Fatalf("set status=completed: %v", err)
	}
	rec = doReq(mux, alice, http.MethodPatch, "/api/v1/projects/"+proj.ID, map[string]any{
		"machine_id": machineB,
		"folder":     "/home/user/demo-b",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 updating machine/folder after turn completion, got %d: %s", rec.Code, rec.Body.String())
	}
	var updated projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.MachineID != machineB || updated.Folder != "/home/user/demo-b" {
		t.Fatalf("unexpected updated project target: %+v", updated)
	}
}
