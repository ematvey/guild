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

	"github.com/jackc/pgx/v5/pgxpool"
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

func setupProjectFixture(t *testing.T) (*pgxpool.Pool, *projects.Store, *http.ServeMux, *db.NotifyHub, string, string, string, string) {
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
	return pool, store, mux, notifyHub, orgID, aliceID, bobID, machineID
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
	_, store, mux, notifyHub, orgID, aliceID, bobID, machineID := setupProjectFixture(t)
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

func TestProjectsCloudWorkspacesEnsureSpaceRenameAndDelete(t *testing.T) {
	pool, store, mux, notifyHub, orgID, aliceID, bobID, machineID := setupProjectFixture(t)
	ctx := context.Background()

	alice := projects.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	bobAdmin := projects.Caller{OrgID: orgID, UserID: bobID, IsAdmin: true}

	// Half-specified machine/folder is rejected with 400.
	rec := doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":   "Bad Half Project",
		"folder": "/home/user/only-folder",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for folder without machine_id, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":       "Bad Half Project 2",
		"machine_id": machineID,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for machine_id without folder, got %d: %s", rec.Code, rec.Body.String())
	}

	// Cloud project without name is rejected with 400.
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for nameless cloud project, got %d: %s", rec.Code, rec.Body.String())
	}

	// Alice creates two cloud projects (empty machine_id & folder); both succeed without unique conflict.
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name": "Q3 Strategy",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create cloud project 1: %d %s", rec.Code, rec.Body.String())
	}
	var cloud1 projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &cloud1); err != nil {
		t.Fatalf("decode cloud1: %v", err)
	}
	if cloud1.Folder != "" || cloud1.MachineID != "" || cloud1.MachineLabel != nil {
		t.Fatalf("expected empty machine/folder on cloud project, got %+v", cloud1)
	}
	if cloud1.SpaceID == nil || !crypto.IsUUID(*cloud1.SpaceID) {
		t.Fatalf("expected auto-created space_id on cloud project, got %+v", cloud1)
	}

	// Verify the auto-created Space row has kind='project', visibility='private', auto_search=false, agent_writable=true.
	var spKind, spVis, spName, spOwner string
	var spAutoSearch, spAgentWritable bool
	if err := pool.QueryRow(ctx,
		`SELECT kind, visibility, name, owner_user_id::text, auto_search, agent_writable FROM spaces WHERE id = $1::uuid`,
		*cloud1.SpaceID,
	).Scan(&spKind, &spVis, &spName, &spOwner, &spAutoSearch, &spAgentWritable); err != nil {
		t.Fatalf("query project space: %v", err)
	}
	if spKind != "project" || spVis != "private" || spName != "Q3 Strategy" || spOwner != aliceID || spAutoSearch || !spAgentWritable {
		t.Fatalf("unexpected auto-created space attributes: kind=%q vis=%q name=%q owner=%q auto=%v writable=%v",
			spKind, spVis, spName, spOwner, spAutoSearch, spAgentWritable)
	}

	// Second cloud project also succeeds.
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name": "Board Deck",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create cloud project 2: %d %s", rec.Code, rec.Body.String())
	}

	// ReadProjectAgentsMD returns "" for cloud project without calling reader.
	if md := store.ReadProjectAgentsMD(ctx, cloud1.ID, &stubFileReader{data: map[string][]byte{"||AGENTS.md": []byte("nope")}}); md != "" {
		t.Fatalf("expected empty AGENTS.md for cloud project, got %q", md)
	}

	// Renaming cloud1 syncs the project-owned Space name.
	rec = doReq(mux, alice, http.MethodPatch, "/api/v1/projects/"+cloud1.ID, map[string]any{
		"name": "Q4 Strategy",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("rename cloud1: %d %s", rec.Code, rec.Body.String())
	}
	if err := pool.QueryRow(ctx, `SELECT name FROM spaces WHERE id = $1::uuid`, *cloud1.SpaceID).Scan(&spName); err != nil {
		t.Fatalf("query renamed space: %v", err)
	}
	if spName != "Q4 Strategy" {
		t.Fatalf("expected synced space name 'Q4 Strategy', got %q", spName)
	}

	// Attaching only folder to a cloud project fails with 400; attaching both machine_id and folder succeeds.
	rec = doReq(mux, alice, http.MethodPatch, "/api/v1/projects/"+cloud1.ID, map[string]any{
		"folder": "/home/user/strategy",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 attaching only folder to cloud project, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doReq(mux, alice, http.MethodPatch, "/api/v1/projects/"+cloud1.ID, map[string]any{
		"folder":     "/home/user/strategy",
		"machine_id": machineID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("attach machine+folder to cloud project: %d %s", rec.Code, rec.Body.String())
	}
	var attached projects.ProjectRow
	_ = json.Unmarshal(rec.Body.Bytes(), &attached)
	if attached.MachineID != machineID || attached.Folder != "/home/user/strategy" || attached.MachineLabel == nil || *attached.MachineLabel != "WORKSTATION-A" {
		t.Fatalf("unexpected attached project: %+v", attached)
	}

	// GET /api/v1/projects/{id}/space and POST /api/v1/projects/{id}/space are both registered and idempotent.
	rec = doReq(mux, alice, http.MethodGet, "/api/v1/projects/"+cloud1.ID+"/space", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET ensure existing space: %d %s", rec.Code, rec.Body.String())
	}
	var getSpaceResp struct {
		SpaceID string `json:"space_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &getSpaceResp)
	if getSpaceResp.SpaceID != *cloud1.SpaceID {
		t.Fatalf("GET /space returned %q want %q", getSpaceResp.SpaceID, *cloud1.SpaceID)
	}

	// POST /api/v1/projects/{id}/space is idempotent when space_id already exists.
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects/"+cloud1.ID+"/space", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("ensure existing space: %d %s", rec.Code, rec.Body.String())
	}
	var ensureResp struct {
		SpaceID string `json:"space_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &ensureResp)
	if ensureResp.SpaceID != *cloud1.SpaceID {
		t.Fatalf("EnsureSpace changed existing space_id: got %q want %q", ensureResp.SpaceID, *cloud1.SpaceID)
	}

	// Simulate a legacy project with NULL space_id and verify EnsureSpace lazily creates and attaches one.
	legacyProjID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id, space_id)
		 VALUES ($1, $2, $3, 'Legacy Project', '/home/user/legacy', $4, NULL)`,
		legacyProjID, orgID, aliceID, machineID,
	); err != nil {
		t.Fatalf("insert legacy project: %v", err)
	}

	// Non-owner admin cannot call EnsureSpace on Alice's project.
	rec = doReq(mux, bobAdmin, http.MethodPost, "/api/v1/projects/"+legacyProjID+"/space", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-owner EnsureSpace, got %d", rec.Code)
	}

	notifCh := make(chan string, 16)
	unsubProj := notifyHub.Subscribe(projects.NotifyChannelProjects, func(ch, _ string) { notifCh <- ch })
	defer unsubProj()
	unsubWS := notifyHub.Subscribe(projects.NotifyChannelWorkspace, func(ch, _ string) { notifCh <- ch })
	defer unsubWS()

	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects/"+legacyProjID+"/space", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("ensure legacy space: %d %s", rec.Code, rec.Body.String())
	}
	ensureResp.SpaceID = ""
	_ = json.Unmarshal(rec.Body.Bytes(), &ensureResp)
	if !crypto.IsUUID(ensureResp.SpaceID) {
		t.Fatalf("expected valid space_id from EnsureSpace, got %q", ensureResp.SpaceID)
	}
	legacyProj, err := store.Get(ctx, orgID, legacyProjID, aliceID)
	if err != nil || legacyProj.SpaceID == nil || *legacyProj.SpaceID != ensureResp.SpaceID {
		t.Fatalf("legacy project not updated with space_id: proj=%+v err=%v", legacyProj, err)
	}

	// Wait for both notifications from EnsureSpace.
	gotProj, gotWS := false, false
	deadline := time.After(3 * time.Second)
	for !gotProj || !gotWS {
		select {
		case ch := <-notifCh:
			if ch == projects.NotifyChannelProjects {
				gotProj = true
			}
			if ch == projects.NotifyChannelWorkspace {
				gotWS = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for EnsureSpace notifications (proj=%v ws=%v)", gotProj, gotWS)
		}
	}

	// Seed a folder inside cloud1's Space, delete cloud1, and verify the Space and its folder are deleted in the same tx.
	folderID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_folders (id, org_id, space_id, name, created_by) VALUES ($1, $2, $3, 'Notes', $4)`,
		folderID, orgID, *cloud1.SpaceID, aliceID,
	); err != nil {
		t.Fatalf("seed project space folder: %v", err)
	}
	rec = doReq(mux, alice, http.MethodDelete, "/api/v1/projects/"+cloud1.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete cloud1: %d %s", rec.Code, rec.Body.String())
	}
	var remainingSpaces int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM spaces WHERE id = $1::uuid`, *cloud1.SpaceID).Scan(&remainingSpaces); err != nil {
		t.Fatalf("count remaining spaces: %v", err)
	}
	if remainingSpaces != 0 {
		t.Fatalf("expected project space to be deleted with project, found %d", remainingSpaces)
	}
	var remainingFolders int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM space_folders WHERE id = $1::uuid`, folderID).Scan(&remainingFolders); err != nil {
		t.Fatalf("count remaining folders: %v", err)
	}
	if remainingFolders != 0 {
		t.Fatalf("expected project space folders to cascade delete, found %d", remainingFolders)
	}
}

func TestProjectDeletePurgesSpaceS3Objects(t *testing.T) {
	pool, store, _, _, orgID, aliceID, _, _ := setupProjectFixture(t)
	ctx := context.Background()

	var purged []string
	store.WithObjectPurger(func(_ context.Context, keys []string) {
		purged = append(purged, keys...)
	})

	proj, err := store.Create(ctx, orgID, aliceID, "Purge Me", "", "")
	if err != nil {
		t.Fatalf("Create project: %v", err)
	}
	if proj.SpaceID == nil || *proj.SpaceID == "" {
		t.Fatalf("expected auto-created space_id")
	}
	spaceID := *proj.SpaceID

	docID := crypto.UUIDv7()
	verID := crypto.UUIDv7()
	assetID := crypto.UUIDv7()
	origKey := "spaces/" + orgID + "/" + spaceID + "/" + docID + "/" + verID + "/spec.pdf"
	mdKey := "spaces/" + orgID + "/" + spaceID + "/" + docID + "/" + verID + "/converted.md"
	spansKey := "spaces/" + orgID + "/" + spaceID + "/" + docID + "/" + verID + "/spans.json"
	assetKey := "spaces/" + orgID + "/" + spaceID + "/assets/" + assetID + "/diagram.png"

	if _, err := pool.Exec(ctx,
		`INSERT INTO space_documents (id, org_id, space_id, title, filename, content_type, file_ext, current_version_num, status)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Spec', 'spec.pdf', 'application/pdf', 'pdf', 1, 'ready')`,
		docID, orgID, spaceID,
	); err != nil {
		t.Fatalf("insert space_document: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_document_versions (id, org_id, space_id, document_id, version_num, filename, content_type, size_bytes, sha256, original_s3_key, markdown_s3_key)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 1, 'spec.pdf', 'application/pdf', 128, 'abc', $5, $6)`,
		verID, orgID, spaceID, docID, origKey, mdKey,
	); err != nil {
		t.Fatalf("insert space_document_version: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE space_documents SET current_version_id = $1::uuid WHERE id = $2::uuid`,
		verID, docID,
	); err != nil {
		t.Fatalf("set current_version_id: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_assets (id, org_id, space_id, document_id, filename, content_type, size_bytes, sha256, s3_key)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'diagram.png', 'image/png', 64, 'def', $5)`,
		assetID, orgID, spaceID, docID, assetKey,
	); err != nil {
		t.Fatalf("insert space_asset: %v", err)
	}

	if err := store.Delete(ctx, orgID, proj.ID, aliceID); err != nil {
		t.Fatalf("Delete project: %v", err)
	}

	got := make(map[string]bool, len(purged))
	for _, k := range purged {
		got[k] = true
	}
	for _, want := range []string{origKey, mdKey, spansKey, assetKey} {
		if !got[want] {
			t.Fatalf("expected purger to receive key %q, got %v", want, purged)
		}
	}
	if len(purged) != 4 {
		t.Fatalf("expected exactly 4 purged keys, got %d: %v", len(purged), purged)
	}
}

func TestSharedProjectsAccessInstructionsAndMachineIsolation(t *testing.T) {
	pool, store, mux, _, orgID, aliceID, bobID, machineID := setupProjectFixture(t)
	ctx := context.Background()

	carolID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, display_name, password_hash, role) VALUES ($1, $2, 'carol@example.com', 'Carol', '', 'member')`, carolID, orgID); err != nil {
		t.Fatalf("insert carol: %v", err)
	}

	alice := projects.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	bob := projects.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}
	carol := projects.Caller{OrgID: orgID, UserID: carolID, IsAdmin: false}

	// Alice creates a project with description, instructions, and a local Machine folder.
	rec := doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":         "Q3 Launch",
		"description":  "Pricing and regional rollout",
		"instructions": "Always cite baseline figures.",
		"folder":       "/home/alice/q3-launch",
		"machine_id":   machineID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create project: %d %s", rec.Code, rec.Body.String())
	}
	var created projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.Description != "Pricing and regional rollout" || created.Instructions != "Always cite baseline figures." {
		t.Fatalf("unexpected description/instructions: %+v", created)
	}
	if created.AccessLevel != "owner" || created.Shared {
		t.Fatalf("expected private owner project, got %+v", created)
	}

	// Grant Bob edit access and Carol read access via project_access.
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_access (project_id, user_id, level) VALUES ($1, $2, 'edit'), ($1, $3, 'read')`,
		created.ID, bobID, carolID,
	); err != nil {
		t.Fatalf("insert project_access: %v", err)
	}

	// Bob sees the shared project in List with edit access, sharing metadata, and NO owner Machine/folder leak.
	bobList, err := store.List(ctx, orgID, bobID, false)
	if err != nil {
		t.Fatalf("bob list: %v", err)
	}
	if len(bobList) != 1 || bobList[0].ID != created.ID {
		t.Fatalf("expected Bob to see shared project, got %+v", bobList)
	}
	if bobList[0].AccessLevel != "edit" || !bobList[0].Shared || bobList[0].MemberCount != 3 {
		t.Fatalf("unexpected Bob access metadata: %+v", bobList[0])
	}
	if bobList[0].Folder != "" || bobList[0].MachineID != "" || bobList[0].MachineLabel != nil {
		t.Fatalf("owner Machine/folder leaked to collaborator: %+v", bobList[0])
	}

	// Bob (edit) can update instructions and description, but cannot archive or delete.
	rec = doReq(mux, bob, http.MethodPatch, "/api/v1/projects/"+created.ID, map[string]any{
		"instructions": "Always cite Q2 and Q3 baseline figures.",
		"description":  "Updated GTM scope",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("bob edit instructions failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(mux, bob, http.MethodPatch, "/api/v1/projects/"+created.ID, map[string]any{
		"archived": true,
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner archive, got %d %s", rec.Code, rec.Body.String())
	}

	// Carol (read) can read the project and its updated instructions, but cannot edit.
	rec = doReq(mux, carol, http.MethodGet, "/api/v1/projects/"+created.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("carol get failed: %d %s", rec.Code, rec.Body.String())
	}
	var carolProj projects.ProjectRow
	_ = json.Unmarshal(rec.Body.Bytes(), &carolProj)
	if carolProj.AccessLevel != "read" || carolProj.Instructions != "Always cite Q2 and Q3 baseline figures." {
		t.Fatalf("unexpected carol project view: %+v", carolProj)
	}
	rec = doReq(mux, carol, http.MethodPatch, "/api/v1/projects/"+created.ID, map[string]any{
		"name": "Hijacked",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for read-only collaborator patch, got %d %s", rec.Code, rec.Body.String())
	}

	// Linked Spaces with strict ACL + 1-click Share with project members:
	// Alice creates a private standalone Space and links it to the shared Project.
	privSpaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Patent Filings', 'Private patent notes', 'private', false, true, 'standalone')`,
		privSpaceID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert standalone space: %v", err)
	}
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects/"+created.ID+"/spaces", map[string]any{
		"space_id": privSpaceID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("alice link space failed: %d %s", rec.Code, rec.Body.String())
	}
	var linked projects.LinkedSpace
	_ = json.Unmarshal(rec.Body.Bytes(), &linked)
	if linked.SpaceID != privSpaceID || linked.MissingMembersCount != 2 || !linked.CanShareSpace {
		t.Fatalf("expected MissingMembersCount=2 & CanShareSpace=true for Alice, got %+v", linked)
	}

	// Strict ACL: Bob and Carol cannot see Alice's private linked Space yet.
	rec = doReq(mux, bob, http.MethodGet, "/api/v1/projects/"+created.ID+"/spaces", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob list linked spaces failed: %d %s", rec.Code, rec.Body.String())
	}
	var bobLinked struct {
		Spaces []projects.LinkedSpace `json:"spaces"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &bobLinked)
	if len(bobLinked.Spaces) != 0 {
		t.Fatalf("expected strict ACL to hide private linked space from Bob, got %+v", bobLinked.Spaces)
	}

	// Bob (not space owner) cannot run 1-click share-with-project on Alice's space.
	rec = doReq(mux, bob, http.MethodPost, "/api/v1/projects/"+created.ID+"/spaces/"+privSpaceID+"/share-with-project", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when non-owner tries share-with-project, got %d %s", rec.Code, rec.Body.String())
	}

	// Alice clicks 1-click Share with project -> Bob & Carol now see the linked Space and MissingMembersCount drops to 0.
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects/"+created.ID+"/spaces/"+privSpaceID+"/share-with-project", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("alice share-with-project failed: %d %s", rec.Code, rec.Body.String())
	}
	var sharedLinked projects.LinkedSpace
	_ = json.Unmarshal(rec.Body.Bytes(), &sharedLinked)
	if sharedLinked.MissingMembersCount != 0 {
		t.Fatalf("expected MissingMembersCount=0 after share-with-project, got %+v", sharedLinked)
	}
	rec = doReq(mux, bob, http.MethodGet, "/api/v1/projects/"+created.ID+"/spaces", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &bobLinked)
	if len(bobLinked.Spaces) != 1 || !bobLinked.Spaces[0].CanEdit {
		t.Fatalf("expected Bob (project editor) to see editable linked space, got %+v", bobLinked.Spaces)
	}

	// Carol (read-only on project) cannot unlink, Bob (editor) can unlink without deleting the space.
	rec = doReq(mux, carol, http.MethodDelete, "/api/v1/projects/"+created.ID+"/spaces/"+privSpaceID, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when read-only member unlinks space, got %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(mux, bob, http.MethodDelete, "/api/v1/projects/"+created.ID+"/spaces/"+privSpaceID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 when editor unlinks space, got %d %s", rec.Code, rec.Body.String())
	}
	var spaceStillExists bool
	_ = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM spaces WHERE id = $1::uuid)`, privSpaceID).Scan(&spaceStillExists)
	if !spaceStillExists {
		t.Fatalf("unlinking space must not delete the standalone space")
	}
}
