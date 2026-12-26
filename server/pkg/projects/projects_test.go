package projects_test

import (
	"bytes"
	"context"
	"encoding/json"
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
	_, _, mux, notifyHub, orgID, aliceID, bobID, _ := setupProjectFixture(t)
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

	rec := doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name": "My App",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create project: %d %s", rec.Code, rec.Body.String())
	}
	var created projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.Name != "My App" || created.Folder != "" || created.MachineID != "" || created.MachineLabel != nil {
		t.Fatalf("unexpected created project: %+v", created)
	}

	// Bob (admin) cannot read Alice's private project.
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

func TestCreateProjectTranslatesLegacyFolderBinding(t *testing.T) {
	pool, _, mux, _, orgID, aliceID, _, machineID := setupProjectFixture(t)
	ctx := context.Background()
	alice := projects.Caller{OrgID: orgID, UserID: aliceID}

	rec := doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"folder":     "/home/alice/legacy-work",
		"machine_id": machineID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create legacy project: %d %s", rec.Code, rec.Body.String())
	}
	var created projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.Name != "legacy-work" || created.LocalFolderCount != 1 || len(created.LocalFolders) != 1 {
		t.Fatalf("unexpected legacy-created project: %+v", created)
	}
	folder := created.LocalFolders[0]
	if folder.Folder != "/home/alice/legacy-work" || folder.MachineID != machineID || !folder.Mine {
		t.Fatalf("unexpected translated local folder: %+v", folder)
	}
	var rootCount int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM machine_roots WHERE org_id = $1 AND user_id = $2 AND machine_id = $3 AND folder = '/home/alice/legacy-work'`,
		orgID, aliceID, machineID,
	).Scan(&rootCount); err != nil || rootCount != 1 {
		t.Fatalf("expected one approved root (count=%d err=%v)", rootCount, err)
	}

	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"folder":     "/home/alice/orphan",
		"machine_id": "missing-machine",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 unknown machine, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestUpdateProjectTranslatesLegacyFolderUpdate(t *testing.T) {
	pool, _, mux, _, orgID, aliceID, bobID, machineID := setupProjectFixture(t)
	ctx := context.Background()
	alice := projects.Caller{OrgID: orgID, UserID: aliceID}

	rec := doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":       "Legacy Moves",
		"folder":     "/home/alice/first",
		"machine_id": machineID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create legacy project: %d %s", rec.Code, rec.Body.String())
	}
	var created projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	bobRootID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO machine_roots (id, org_id, user_id, machine_id, label, folder)
		 VALUES ($1, $2, $3, $4, 'Bob Folder', '/home/bob/work')`,
		bobRootID, orgID, bobID, machineID,
	); err != nil {
		t.Fatalf("insert bob root: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_machine_roots (project_id, root_id) VALUES ($1, $2)`,
		created.ID, bobRootID,
	); err != nil {
		t.Fatalf("link bob root: %v", err)
	}
	rec = doReq(mux, alice, http.MethodPut, "/api/v1/projects/"+created.ID, map[string]any{
		"folder": "/home/alice/second",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update legacy folder: %d %s", rec.Code, rec.Body.String())
	}
	var updated projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.LocalFolderCount != 2 || len(updated.LocalFolders) != 2 {
		t.Fatalf("expected owner replacement plus collaborator link: %+v", updated)
	}
	var linkedNew, linkedBob int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM project_machine_roots pmr
		 JOIN machine_roots r ON r.id = pmr.root_id
		 WHERE pmr.project_id = $1 AND r.folder = '/home/alice/second' AND r.machine_id = $2`,
		created.ID, machineID,
	).Scan(&linkedNew); err != nil || linkedNew != 1 {
		t.Fatalf("expected new owner folder link (count=%d err=%v)", linkedNew, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM project_machine_roots WHERE project_id = $1 AND root_id = $2`,
		created.ID, bobRootID,
	).Scan(&linkedBob); err != nil || linkedBob != 1 {
		t.Fatalf("expected collaborator link preserved (count=%d err=%v)", linkedBob, err)
	}
	var linkedOld int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM project_machine_roots pmr
		 JOIN machine_roots r ON r.id = pmr.root_id
		 WHERE pmr.project_id = $1 AND r.folder = '/home/alice/first'`,
		created.ID,
	).Scan(&linkedOld); err != nil || linkedOld != 0 {
		t.Fatalf("expected old owner folder link removed (count=%d err=%v)", linkedOld, err)
	}
}

func TestLegacyFolderUpdatePreservesUnrelatedOwnerLinks(t *testing.T) {
	pool, _, mux, _, orgID, aliceID, _, machineID := setupProjectFixture(t)
	ctx := context.Background()

	otherMachineID := "machine-alice-2"
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2, $3, 'WORKSTATION-B')`,
		otherMachineID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert second machine: %v", err)
	}
	extraRootID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO machine_roots (id, org_id, user_id, machine_id, label, folder)
		 VALUES ($1, $2, $3, $4, 'Second Machine', '/home/alice/other')`,
		extraRootID, orgID, aliceID, otherMachineID,
	); err != nil {
		t.Fatalf("insert extra owner root: %v", err)
	}

	alice := projects.Caller{OrgID: orgID, UserID: aliceID}
	rec := doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":                  "Multi Folder",
		"local_folder_root_ids": []string{extraRootID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create project: %d %s", rec.Code, rec.Body.String())
	}
	var created projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}

	// Link a second owner root later so it is the most recent binding.
	latestRootID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO machine_roots (id, org_id, user_id, machine_id, label, folder)
		 VALUES ($1, $2, $3, $4, 'Primary', '/home/alice/primary')`,
		latestRootID, orgID, aliceID, machineID,
	); err != nil {
		t.Fatalf("insert latest root: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_machine_roots (project_id, root_id, created_at)
		 VALUES ($1, $2, now() + interval '1 second')`,
		created.ID, latestRootID,
	); err != nil {
		t.Fatalf("link latest root: %v", err)
	}

	// Resubmitting the current folder unchanged must preserve both owner links.
	rec = doReq(mux, alice, http.MethodPut, "/api/v1/projects/"+created.ID, map[string]any{
		"folder":     "/home/alice/primary",
		"machine_id": machineID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("resubmit unchanged legacy folder: %d %s", rec.Code, rec.Body.String())
	}
	var same projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &same); err != nil {
		t.Fatalf("decode same: %v", err)
	}
	if same.LocalFolderCount != 2 || len(same.LocalFolders) != 2 {
		t.Fatalf("expected both owner links preserved on unchanged resubmit, got %+v", same.LocalFolders)
	}

	// Updating the legacy folder replaces only the selected current binding and preserves the unrelated owner link.
	rec = doReq(mux, alice, http.MethodPut, "/api/v1/projects/"+created.ID, map[string]any{
		"folder": "/home/alice/replaced",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("update legacy folder: %d %s", rec.Code, rec.Body.String())
	}
	var updated projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.LocalFolderCount != 2 || len(updated.LocalFolders) != 2 {
		t.Fatalf("expected unrelated owner link plus replaced link, got %+v", updated.LocalFolders)
	}
	var keptExtra, keptReplaced, keptOld int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM project_machine_roots WHERE project_id = $1 AND root_id = $2`, created.ID, extraRootID).Scan(&keptExtra)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM project_machine_roots pmr JOIN machine_roots r ON r.id = pmr.root_id WHERE pmr.project_id = $1 AND r.folder = '/home/alice/replaced'`, created.ID).Scan(&keptReplaced)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM project_machine_roots WHERE project_id = $1 AND root_id = $2`, created.ID, latestRootID).Scan(&keptOld)
	if keptExtra != 1 || keptReplaced != 1 || keptOld != 0 {
		t.Fatalf("unexpected links after replacement: extra=%d replaced=%d old=%d", keptExtra, keptReplaced, keptOld)
	}
}

func TestProjectLocalFolderLinks(t *testing.T) {
	pool, store, mux, _, orgID, aliceID, bobID, machineID := setupProjectFixture(t)
	ctx := context.Background()

	carolID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, display_name, password_hash, role) VALUES ($1, $2, 'carol@example.com', 'Carol', '', 'member')`, carolID, orgID); err != nil {
		t.Fatalf("insert carol: %v", err)
	}

	rootID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO machine_roots (id, org_id, user_id, machine_id, label, folder)
		 VALUES ($1, $2, $3, $4, 'Alice Workspace', '/home/alice/work')`,
		rootID, orgID, aliceID, machineID,
	); err != nil {
		t.Fatalf("insert root: %v", err)
	}

	alice := projects.Caller{OrgID: orgID, UserID: aliceID}
	bob := projects.Caller{OrgID: orgID, UserID: bobID}
	carol := projects.Caller{OrgID: orgID, UserID: carolID}

	proj, err := store.Create(ctx, orgID, aliceID, "Shared Project")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_access (project_id, user_id, level) VALUES ($1, $2, 'read'), ($1, $3, 'edit')`,
		proj.ID, bobID, carolID,
	); err != nil {
		t.Fatalf("grant project access: %v", err)
	}

	// Non-owners cannot link another Member's root.
	rec := doReq(mux, bob, http.MethodPost, "/api/v1/projects/"+proj.ID+"/local-folders", map[string]any{"root_id": rootID})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 linking another Member's root, got %d: %s", rec.Code, rec.Body.String())
	}

	// Alice links her own root.
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects/"+proj.ID+"/local-folders", map[string]any{"root_id": rootID})
	if rec.Code != http.StatusOK {
		t.Fatalf("alice link folder: %d %s", rec.Code, rec.Body.String())
	}
	var linked projects.LocalFolderLink
	if err := json.Unmarshal(rec.Body.Bytes(), &linked); err != nil {
		t.Fatalf("decode linked: %v", err)
	}
	if linked.RootID != rootID || linked.Label != "Alice Workspace" || !linked.Mine || linked.Folder != "/home/alice/work" || linked.MachineName != "WORKSTATION-A" {
		t.Fatalf("unexpected owner link: %+v", linked)
	}

	// Bob (admin) sees the link as a stub: no path, no Machine, not mine.
	rec = doReq(mux, bob, http.MethodGet, "/api/v1/projects/"+proj.ID+"/local-folders", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob list folders: %d %s", rec.Code, rec.Body.String())
	}
	var bobFolders struct {
		LocalFolders []projects.LocalFolderLink `json:"local_folders"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &bobFolders)
	if len(bobFolders.LocalFolders) != 1 {
		t.Fatalf("expected 1 visible folder link for Bob, got %+v", bobFolders.LocalFolders)
	}
	stub := bobFolders.LocalFolders[0]
	if stub.Mine || stub.Folder != "" || stub.MachineID != "" || stub.MachineName != "" || stub.Label != "Alice Workspace" {
		t.Fatalf("expected stub folder link for non-owner, got %+v", stub)
	}

	// Project detail hydrates the link and count.
	got, err := store.GetForCaller(ctx, orgID, proj.ID, aliceID, false)
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	if got.LocalFolderCount != 1 || len(got.LocalFolders) != 1 || !got.LocalFolders[0].Mine {
		t.Fatalf("expected hydrated local folder on project, got %+v", got)
	}

	// A Project reader can link their own root: read access suffices.
	rec = doReq(mux, bob, http.MethodPost, "/api/v1/projects/"+proj.ID+"/local-folders", map[string]any{"root_id": rootID})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for Bob linking Alice's root, got %d", rec.Code)
	}

	// Bob cannot unlink Alice's folder.
	rec = doReq(mux, bob, http.MethodDelete, "/api/v1/projects/"+proj.ID+"/local-folders/"+rootID, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when non-owner unlinks folder, got %d: %s", rec.Code, rec.Body.String())
	}

	// Bob (read access) links his own root: linking is private and needs only project read.
	bobMachineID := "machine-bob-1"
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label, device_name) VALUES ($1, $2, $3, NULL, 'WORKSTATION-B')`,
		bobMachineID, orgID, bobID,
	); err != nil {
		t.Fatalf("insert bob machine: %v", err)
	}
	bobRootID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO machine_roots (id, org_id, user_id, machine_id, label, folder)
		 VALUES ($1, $2, $3, $4, 'Bob Notes', '/home/bob/notes')`,
		bobRootID, orgID, bobID, bobMachineID,
	); err != nil {
		t.Fatalf("insert bob root: %v", err)
	}
	rec = doReq(mux, bob, http.MethodPost, "/api/v1/projects/"+proj.ID+"/local-folders", map[string]any{"root_id": bobRootID})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected reader Bob to link his own root, got %d: %s", rec.Code, rec.Body.String())
	}
	var bobLinked projects.LocalFolderLink
	if err := json.Unmarshal(rec.Body.Bytes(), &bobLinked); err != nil {
		t.Fatalf("decode bob linked: %v", err)
	}
	if bobLinked.MachineName != "WORKSTATION-B" {
		t.Fatalf("expected machine_name fallback to device_name WORKSTATION-B, got %+v", bobLinked)
	}

	// Carol (edit collaborator, not owner/admin) cannot unlink Bob's folder.
	rec = doReq(mux, carol, http.MethodDelete, "/api/v1/projects/"+proj.ID+"/local-folders/"+bobRootID, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when edit collaborator unlinks another Member's folder, got %d: %s", rec.Code, rec.Body.String())
	}

	// Alice (Project owner) can unlink Bob's folder without deleting Bob's root.
	rec = doReq(mux, alice, http.MethodDelete, "/api/v1/projects/"+proj.ID+"/local-folders/"+bobRootID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected project owner Alice to unlink collaborator folder, got %d: %s", rec.Code, rec.Body.String())
	}
	// Re-link Bob's root so we also verify root deletion cascades links.
	rec = doReq(mux, bob, http.MethodPost, "/api/v1/projects/"+proj.ID+"/local-folders", map[string]any{"root_id": bobRootID})
	if rec.Code != http.StatusOK {
		t.Fatalf("re-link bob root: %d %s", rec.Code, rec.Body.String())
	}

	// Alice unlinks her own folder; the root survives.
	rec = doReq(mux, alice, http.MethodDelete, "/api/v1/projects/"+proj.ID+"/local-folders/"+rootID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("alice unlink folder: %d %s", rec.Code, rec.Body.String())
	}
	var rootExists bool
	_ = pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM machine_roots WHERE id = $1)`, rootID).Scan(&rootExists)
	if !rootExists {
		t.Fatalf("unlinking folder must not delete the machine root")
	}

	// Deleting a root cascades its Project links.
	if _, err := pool.Exec(ctx, `DELETE FROM machine_roots WHERE id = $1`, bobRootID); err != nil {
		t.Fatalf("delete root: %v", err)
	}
	got, err = store.GetForCaller(ctx, orgID, proj.ID, aliceID, false)
	if err != nil {
		t.Fatalf("get project after root delete: %v", err)
	}
	if got.LocalFolderCount != 0 || len(got.LocalFolders) != 0 {
		t.Fatalf("expected cascaded folder links removed, got %+v", got.LocalFolders)
	}
}

func TestCreateProjectWithSpaceAndLocalFolder(t *testing.T) {
	pool, _, mux, _, orgID, aliceID, bobID, machineID := setupProjectFixture(t)
	ctx := context.Background()

	rootID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO machine_roots (id, org_id, user_id, machine_id, label, folder)
		 VALUES ($1, $2, $3, $4, 'Alice Workspace', '/home/alice/work')`,
		rootID, orgID, aliceID, machineID,
	); err != nil {
		t.Fatalf("insert root: %v", err)
	}
	spaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Strategy Space', '', 'private', false, true, 'standalone')`,
		spaceID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert standalone space: %v", err)
	}

	alice := projects.Caller{OrgID: orgID, UserID: aliceID}
	rec := doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":                  "Research With Both",
		"space_ids":             []string{spaceID},
		"local_folder_root_ids": []string{rootID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create project with space and local folder: %d %s", rec.Code, rec.Body.String())
	}
	var created projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.LinkedSpaceCount != 1 || created.LocalFolderCount != 1 || len(created.LocalFolders) != 1 {
		t.Fatalf("expected one linked Space and one local folder, got %+v", created)
	}
	if !created.LocalFolders[0].Mine || created.LocalFolders[0].RootID != rootID {
		t.Fatalf("unexpected local folder link: %+v", created.LocalFolders[0])
	}

	bobRootID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO machine_roots (id, org_id, user_id, machine_id, label, folder)
		 VALUES ($1, $2, $3, $4, 'Bob Workspace', '/home/bob/work')`,
		bobRootID, orgID, bobID, machineID,
	); err != nil {
		t.Fatalf("insert bob root: %v", err)
	}
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":                  "Other Member Root",
		"local_folder_root_ids": []string{bobRootID},
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 linking another Member's root on create, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestProjectsCloudWorkspacesEnsureSpaceRenameAndDelete(t *testing.T) {
	pool, _, mux, notifyHub, orgID, aliceID, bobID, _ := setupProjectFixture(t)
	ctx := context.Background()

	alice := projects.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	bobAdmin := projects.Caller{OrgID: orgID, UserID: bobID, IsAdmin: true}

	// Project without name is rejected with 400.
	rec := doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for nameless project, got %d: %s", rec.Code, rec.Body.String())
	}

	// Alice creates a project with no linked Space.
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
		t.Fatalf("expected empty machine/folder on project, got %+v", cloud1)
	}
	if cloud1.LinkedSpaceCount != 0 {
		t.Fatalf("expected no hidden linked space, got %+v", cloud1)
	}

	// Create a standalone Space and create a cloud project linked to it in one POST /api/v1/projects request.
	linkedSpaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Strategy Space', '', 'private', false, true, 'standalone')`,
		linkedSpaceID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert standalone space: %v", err)
	}
	rec = doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":      "Board Deck",
		"space_ids": []string{linkedSpaceID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create cloud project 2 with space_ids: %d %s", rec.Code, rec.Body.String())
	}
	var cloud2 projects.ProjectRow
	if err := json.Unmarshal(rec.Body.Bytes(), &cloud2); err != nil {
		t.Fatalf("decode cloud2: %v", err)
	}
	if cloud2.LinkedSpaceCount != 1 {
		t.Fatalf("expected LinkedSpaceCount=1 on cloud2, got %d", cloud2.LinkedSpaceCount)
	}

	// Renaming cloud2 does not alter the linked standalone Space name.
	rec = doReq(mux, alice, http.MethodPatch, "/api/v1/projects/"+cloud2.ID, map[string]any{
		"name": "Board Deck Q4",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("rename cloud2: %d %s", rec.Code, rec.Body.String())
	}
	var spName string
	if err := pool.QueryRow(ctx, `SELECT name FROM spaces WHERE id = $1::uuid`, linkedSpaceID).Scan(&spName); err != nil {
		t.Fatalf("query linked space: %v", err)
	}
	if spName != "Strategy Space" {
		t.Fatalf("expected standalone space name unchanged 'Strategy Space', got %q", spName)
	}

	// Deleting cloud2 preserves the standalone Space (only the project_spaces link cascades).
	rec = doReq(mux, alice, http.MethodDelete, "/api/v1/projects/"+cloud2.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete cloud2: %d %s", rec.Code, rec.Body.String())
	}
	var remainingSpaces int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM spaces WHERE id = $1::uuid`, linkedSpaceID).Scan(&remainingSpaces); err != nil {
		t.Fatalf("count remaining spaces: %v", err)
	}
	if remainingSpaces != 1 {
		t.Fatalf("expected linked standalone space to survive project delete, found %d", remainingSpaces)
	}
	_ = notifyHub
	_ = bobAdmin
}

func TestSharedProjectsAccessInstructionsAndMachineIsolation(t *testing.T) {
	pool, store, mux, _, orgID, aliceID, bobID, _ := setupProjectFixture(t)
	ctx := context.Background()

	carolID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, display_name, password_hash, role) VALUES ($1, $2, 'carol@example.com', 'Carol', '', 'member')`, carolID, orgID); err != nil {
		t.Fatalf("insert carol: %v", err)
	}

	alice := projects.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	bob := projects.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}
	carol := projects.Caller{OrgID: orgID, UserID: carolID, IsAdmin: false}

	// Alice creates a project with description and standing instructions.
	rec := doReq(mux, alice, http.MethodPost, "/api/v1/projects", map[string]any{
		"name":         "Q3 Launch",
		"description":  "Pricing and regional rollout",
		"instructions": "Always cite baseline figures.",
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

	// Bob (not space owner) cannot run 1-click share-with-project on Alice's unshared private space (strictly invisible -> 404).
	rec = doReq(mux, bob, http.MethodPost, "/api/v1/projects/"+created.ID+"/spaces/"+privSpaceID+"/share-with-project", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when non-owner tries share-with-project on unshared private space, got %d %s", rec.Code, rec.Body.String())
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

func TestProjectTeamGrantScanNonMember(t *testing.T) {
	pool, store, _, _, orgID, aliceID, bobID, _ := setupProjectFixture(t)
	ctx := context.Background()

	carolID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'carol@example.com', '', 'member')`,
		carolID, orgID,
	); err != nil {
		t.Fatalf("insert carol: %v", err)
	}

	proj, err := store.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{Name: "Team Shared"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Create a team containing only Bob (Alice and Carol are NOT members).
	teamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1::uuid, $2::uuid, 'Design')`, teamID, orgID); err != nil {
		t.Fatalf("insert team: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid)`, teamID, bobID); err != nil {
		t.Fatalf("insert team_member: %v", err)
	}
	// Grant the team edit access and Carol direct read access.
	if _, err := pool.Exec(ctx, `INSERT INTO project_access (project_id, team_id, level) VALUES ($1::uuid, $2::uuid, 'edit')`, proj.ID, teamID); err != nil {
		t.Fatalf("insert team grant: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO project_access (project_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'read')`, proj.ID, carolID); err != nil {
		t.Fatalf("insert carol grant: %v", err)
	}

	// Owner (not in team) must not fail scanning matches_caller.
	gotAlice, err := store.GetForCaller(ctx, orgID, proj.ID, aliceID, false)
	if err != nil {
		t.Fatalf("alice GetForCaller failed: %v", err)
	}
	if gotAlice.AccessLevel != "owner" || !gotAlice.Shared {
		t.Fatalf("unexpected alice project: %+v", gotAlice)
	}
	aliceList, err := store.ListForCaller(ctx, orgID, aliceID, false, false)
	if err != nil || len(aliceList) != 1 {
		t.Fatalf("alice ListForCaller failed: len=%d err=%v", len(aliceList), err)
	}

	// Carol (direct read grant, not in team) must not fail scanning matches_caller and keeps read level.
	gotCarol, err := store.GetForCaller(ctx, orgID, proj.ID, carolID, false)
	if err != nil {
		t.Fatalf("carol GetForCaller failed: %v", err)
	}
	if gotCarol.AccessLevel != "read" {
		t.Fatalf("expected carol access_level=read, got %q", gotCarol.AccessLevel)
	}

	// Bob (team member) gets edit access.
	gotBob, err := store.GetForCaller(ctx, orgID, proj.ID, bobID, false)
	if err != nil {
		t.Fatalf("bob GetForCaller failed: %v", err)
	}
	if gotBob.AccessLevel != "edit" {
		t.Fatalf("expected bob access_level=edit, got %q", gotBob.AccessLevel)
	}
}

func TestLinkedSpaceChangesNotifyCollaborators(t *testing.T) {
	pool, store, _, notifyHub, orgID, aliceID, bobID, _ := setupProjectFixture(t)
	ctx := context.Background()

	privProj, err := store.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{Name: "Private Proj"})
	if err != nil {
		t.Fatalf("create private project: %v", err)
	}
	sharedProj, err := store.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{Name: "Shared Proj"})
	if err != nil {
		t.Fatalf("create shared project: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO project_access (project_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'edit')`, sharedProj.ID, bobID); err != nil {
		t.Fatalf("share project: %v", err)
	}

	spaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Specs', 'Specs', 'private', false, true, 'standalone')`,
		spaceID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert space: %v", err)
	}

	notifCh := make(chan string, 32)
	unsub := notifyHub.Subscribe(projects.NotifyChannelProjects, func(_, payload string) {
		notifCh <- payload
	})
	defer unsub()

	waitNotify := func(wantProjectID string) string {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case raw := <-notifCh:
				var payload struct {
					ProjectID string `json:"project_id"`
					UserID    string `json:"user_id"`
				}
				if json.Unmarshal([]byte(raw), &payload) == nil && payload.ProjectID == wantProjectID {
					return payload.UserID
				}
			case <-deadline:
				t.Fatalf("timed out waiting for guild_projects notify for %s", wantProjectID)
				return ""
			}
		}
	}

	// Private project: notifications stay scoped to owner.
	if _, err := store.LinkSpace(ctx, orgID, privProj.ID, spaceID, aliceID, false); err != nil {
		t.Fatalf("link private: %v", err)
	}
	if uid := waitNotify(privProj.ID); uid != aliceID {
		t.Fatalf("expected private LinkSpace notify user_id=%s, got %q", aliceID, uid)
	}
	if err := store.UnlinkSpace(ctx, orgID, privProj.ID, spaceID, aliceID, false); err != nil {
		t.Fatalf("unlink private: %v", err)
	}
	if uid := waitNotify(privProj.ID); uid != aliceID {
		t.Fatalf("expected private UnlinkSpace notify user_id=%s, got %q", aliceID, uid)
	}

	// Shared project: LinkSpace, ShareSpaceWithProject, and UnlinkSpace all broadcast (user_id == "").
	if _, err := store.LinkSpace(ctx, orgID, sharedProj.ID, spaceID, aliceID, false); err != nil {
		t.Fatalf("link shared: %v", err)
	}
	if uid := waitNotify(sharedProj.ID); uid != "" {
		t.Fatalf("expected shared LinkSpace notify user_id=\"\", got %q", uid)
	}
	if _, err := store.ShareSpaceWithProject(ctx, orgID, sharedProj.ID, spaceID, aliceID, false); err != nil {
		t.Fatalf("share space with project: %v", err)
	}
	if uid := waitNotify(sharedProj.ID); uid != "" {
		t.Fatalf("expected shared ShareSpaceWithProject notify user_id=\"\", got %q", uid)
	}
	if err := store.UnlinkSpace(ctx, orgID, sharedProj.ID, spaceID, bobID, false); err != nil {
		t.Fatalf("unlink shared: %v", err)
	}
	if uid := waitNotify(sharedProj.ID); uid != "" {
		t.Fatalf("expected shared UnlinkSpace notify user_id=\"\", got %q", uid)
	}
}

func TestLinkedSpacesHydratedAndExcludesTrashed(t *testing.T) {
	pool, store, _, _, orgID, aliceID, _, _ := setupProjectFixture(t)
	ctx := context.Background()

	proj, err := store.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{Name: "Hydrated Proj"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	spaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Initial Name', 'Notes', 'private', false, true, 'standalone')`,
		spaceID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert space: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_documents (id, space_id, org_id, title, filename, content_type, file_ext, created_by, updated_by)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Doc 1', 'doc-1.md', 'text/markdown', '.md', $4::uuid, $4::uuid)`,
		crypto.UUIDv7(), spaceID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert space doc: %v", err)
	}

	if _, err := store.LinkSpace(ctx, orgID, proj.ID, spaceID, aliceID, false); err != nil {
		t.Fatalf("link space: %v", err)
	}

	got, err := store.GetForCaller(ctx, orgID, proj.ID, aliceID, false)
	if err != nil {
		t.Fatalf("GetForCaller: %v", err)
	}
	if got.LinkedSpaceCount != 1 || len(got.LinkedSpaces) != 1 {
		t.Fatalf("expected 1 hydrated linked space, got count=%d items=%+v", got.LinkedSpaceCount, got.LinkedSpaces)
	}
	if got.LinkedSpaces[0].Name != "Initial Name" || got.LinkedSpaces[0].DocumentCount != 1 {
		t.Fatalf("unexpected linked space display state: %+v", got.LinkedSpaces[0])
	}

	// Soft-delete the Space: both ListLinkedSpaces and hydrateProjectsAccess must exclude it.
	if _, err := pool.Exec(ctx, `UPDATE spaces SET deleted_at = now() WHERE id = $1::uuid`, spaceID); err != nil {
		t.Fatalf("soft-delete space: %v", err)
	}
	listed, err := store.ListLinkedSpaces(ctx, orgID, proj.ID, aliceID, false)
	if err != nil {
		t.Fatalf("ListLinkedSpaces after trash: %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("expected trashed space to be excluded from ListLinkedSpaces, got %+v", listed)
	}
	gotAfterTrash, err := store.GetForCaller(ctx, orgID, proj.ID, aliceID, false)
	if err != nil {
		t.Fatalf("GetForCaller after trash: %v", err)
	}
	if gotAfterTrash.LinkedSpaceCount != 0 || len(gotAfterTrash.LinkedSpaces) != 0 {
		t.Fatalf("expected trashed space to be excluded from GetForCaller, got count=%d items=%+v",
			gotAfterTrash.LinkedSpaceCount, gotAfterTrash.LinkedSpaces)
	}
	if _, err := store.LinkSpace(ctx, orgID, proj.ID, spaceID, aliceID, false); err == nil {
		t.Fatal("expected LinkSpace to reject soft-deleted space")
	}
}

func TestAdminCannotLinkOrViewUnsharedPrivateSpaceInProject(t *testing.T) {
	pool, store, _, _, orgID, aliceID, bobID, _ := setupProjectFixture(t)
	ctx := context.Background()

	carolID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'carol@example.com', '', 'member')`,
		carolID, orgID,
	); err != nil {
		t.Fatalf("insert carol: %v", err)
	}

	// Alice owns an unshared private standalone Space with no space_access grants.
	privSpaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Alice Private Notes', '', 'private', false, false, 'standalone')`,
		privSpaceID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert private space: %v", err)
	}

	// Bob (org admin) cannot link Alice's unshared private space into his project (neither at create nor via LinkSpace).
	if _, err := store.CreateWithOptions(ctx, orgID, bobID, projects.CreateOptions{
		Name:     "Admin Project With Private Space",
		SpaceIDs: []string{privSpaceID},
		IsAdmin:  true,
	}); err == nil {
		t.Fatal("expected admin CreateWithOptions with Alice's unshared private space to fail")
	}
	adminProj, err := store.CreateWithOptions(ctx, orgID, bobID, projects.CreateOptions{Name: "Admin Project", IsAdmin: true})
	if err != nil {
		t.Fatalf("create admin project: %v", err)
	}
	if _, err := store.LinkSpace(ctx, orgID, adminProj.ID, privSpaceID, bobID, true); err == nil {
		t.Fatal("expected admin LinkSpace on Alice's unshared private space to fail")
	}

	// Alice links her unshared private space to a shared Project that Bob (admin) can access.
	sharedProj, err := store.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{Name: "Shared Project"})
	if err != nil {
		t.Fatalf("create shared project: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_access (project_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'edit')`,
		sharedProj.ID, bobID,
	); err != nil {
		t.Fatalf("share project with bob: %v", err)
	}
	if _, err := store.LinkSpace(ctx, orgID, sharedProj.ID, privSpaceID, aliceID, false); err != nil {
		t.Fatalf("alice LinkSpace failed: %v", err)
	}

	// Admin (Bob) must NOT see Alice's unshared private space in ListLinkedSpaces, GetForCaller, or ShareSpaceWithProject.
	items, err := store.ListLinkedSpaces(ctx, orgID, sharedProj.ID, bobID, true)
	if err != nil || len(items) != 0 {
		t.Fatalf("expected admin ListLinkedSpaces to hide unshared private space, got len=%d err=%v", len(items), err)
	}
	got, err := store.GetForCaller(ctx, orgID, sharedProj.ID, bobID, true)
	if err != nil || got.LinkedSpaceCount != 0 || len(got.LinkedSpaces) != 0 {
		t.Fatalf("expected admin GetForCaller to hide unshared private linked space, got count=%d items=%+v err=%v",
			got.LinkedSpaceCount, got.LinkedSpaces, err)
	}
	if _, err := store.ShareSpaceWithProject(ctx, orgID, sharedProj.ID, privSpaceID, bobID, true); err == nil {
		t.Fatal("expected admin ShareSpaceWithProject on Alice's unshared private space to fail")
	}

	// Once Alice shares the space with Carol (via space_access), it is shared:
	// Org admin (Bob) can now view it, link it, and manage it.
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_access (space_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'read')`,
		privSpaceID, carolID,
	); err != nil {
		t.Fatalf("share space with carol: %v", err)
	}
	linked, err := store.LinkSpace(ctx, orgID, adminProj.ID, privSpaceID, bobID, true)
	if err != nil {
		t.Fatalf("admin LinkSpace on shared space failed: %v", err)
	}
	if linked.SpaceID != privSpaceID || linked.Name != "Alice Private Notes" {
		t.Fatalf("unexpected linked space: %+v", linked)
	}
	items, err = store.ListLinkedSpaces(ctx, orgID, adminProj.ID, bobID, true)
	if err != nil || len(items) != 1 || items[0].SpaceID != privSpaceID {
		t.Fatalf("expected admin ListLinkedSpaces to include shared space, got len=%d err=%v", len(items), err)
	}
	got, err = store.GetForCaller(ctx, orgID, adminProj.ID, bobID, true)
	if err != nil || got.LinkedSpaceCount != 1 || len(got.LinkedSpaces) != 1 || got.LinkedSpaces[0].SpaceID != privSpaceID {
		t.Fatalf("expected admin GetForCaller to hydrate shared linked space, got count=%d items=%+v err=%v",
			got.LinkedSpaceCount, got.LinkedSpaces, err)
	}
}

func TestListLinkedSpacesSingleConnPoolNoDeadlock(t *testing.T) {
	pool, store, _, _, orgID, aliceID, bobID, _ := setupProjectFixture(t)
	ctx := context.Background()

	proj, err := store.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{Name: "Single Conn Proj"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_access (project_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'read')`,
		proj.ID, bobID,
	); err != nil {
		t.Fatalf("share project: %v", err)
	}
	spaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Private Space', '', 'private', false, false, 'standalone')`,
		spaceID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert space: %v", err)
	}
	if _, err := store.LinkSpace(ctx, orgID, proj.ID, spaceID, aliceID, false); err != nil {
		t.Fatalf("link space: %v", err)
	}

	// Open a 1-connection pool against the same database to prove ListLinkedSpaces
	// releases the outer rows before running countMembersMissingSpaceAccess.
	cfg := pool.Config().Copy()
	cfg.MaxConns = 1
	singlePool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("new single-conn pool: %v", err)
	}
	defer singlePool.Close()

	singleStore := projects.NewStore(singlePool)
	tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	items, err := singleStore.ListLinkedSpaces(tctx, orgID, proj.ID, aliceID, false)
	if err != nil {
		t.Fatalf("ListLinkedSpaces on 1-conn pool failed: %v", err)
	}
	if len(items) != 1 || items[0].MissingMembersCount != 1 {
		t.Fatalf("expected 1 linked space with MissingMembersCount=1, got %+v", items)
	}
}

func TestProjectMemberCountDistinctAcrossTeamsAndDirectGrants(t *testing.T) {
	pool, store, _, _, orgID, aliceID, bobID, _ := setupProjectFixture(t)
	ctx := context.Background()

	carolID := crypto.UUIDv7()
	daveID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role)
		 VALUES ($1, $3, 'carol@example.com', '', 'member'), ($2, $3, 'dave@example.com', '', 'member')`,
		carolID, daveID, orgID,
	); err != nil {
		t.Fatalf("insert extra users: %v", err)
	}

	// Team A has 3 members: Bob, Carol, Dave.
	teamAID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1::uuid, $2::uuid, 'Engineering')`, teamAID, orgID); err != nil {
		t.Fatalf("insert team A: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid), ($1::uuid, $3::uuid), ($1::uuid, $4::uuid)`,
		teamAID, bobID, carolID, daveID,
	); err != nil {
		t.Fatalf("insert team A members: %v", err)
	}

	// Team B has 2 members: Alice (owner) and Bob.
	teamBID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1::uuid, $2::uuid, 'Leads')`, teamBID, orgID); err != nil {
		t.Fatalf("insert team B: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO team_members (team_id, user_id) VALUES ($1::uuid, $2::uuid), ($1::uuid, $3::uuid)`,
		teamBID, aliceID, bobID,
	); err != nil {
		t.Fatalf("insert team B members: %v", err)
	}

	// Project 1: owned by Alice, granted to Team A (Bob, Carol, Dave) AND direct grant to Bob.
	// Grants count = 2 (1+2 = 3 if counted naively), but distinct users = 4 (Alice, Bob, Carol, Dave).
	proj1, err := store.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{Name: "Multi Member Team"})
	if err != nil {
		t.Fatalf("create proj1: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_access (project_id, team_id, level) VALUES ($1::uuid, $2::uuid, 'read')`,
		proj1.ID, teamAID,
	); err != nil {
		t.Fatalf("grant team A: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_access (project_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'edit')`,
		proj1.ID, bobID,
	); err != nil {
		t.Fatalf("grant bob direct on proj1: %v", err)
	}

	// Project 2: owned by Alice, granted to Team B (Alice, Bob) AND direct grant to Bob.
	// Grants count = 2 (1+2 = 3 if counted naively), but distinct users = 2 (Alice, Bob).
	proj2, err := store.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{Name: "Overlapping Owner And Direct"})
	if err != nil {
		t.Fatalf("create proj2: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_access (project_id, team_id, level) VALUES ($1::uuid, $2::uuid, 'read')`,
		proj2.ID, teamBID,
	); err != nil {
		t.Fatalf("grant team B: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_access (project_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'edit')`,
		proj2.ID, bobID,
	); err != nil {
		t.Fatalf("grant bob direct on proj2: %v", err)
	}

	got1, err := store.GetForCaller(ctx, orgID, proj1.ID, aliceID, false)
	if err != nil {
		t.Fatalf("GetForCaller proj1: %v", err)
	}
	if got1.MemberCount != 4 {
		t.Fatalf("proj1 MemberCount = %d, want 4 (Alice + Bob + Carol + Dave)", got1.MemberCount)
	}

	got2, err := store.GetForCaller(ctx, orgID, proj2.ID, aliceID, false)
	if err != nil {
		t.Fatalf("GetForCaller proj2: %v", err)
	}
	if got2.MemberCount != 2 {
		t.Fatalf("proj2 MemberCount = %d, want 2 (Alice + Bob)", got2.MemberCount)
	}

	// Verify batched ListForCaller computes the exact same counts without N+1 queries.
	listed, err := store.ListForCaller(ctx, orgID, aliceID, false, false)
	if err != nil {
		t.Fatalf("ListForCaller: %v", err)
	}
	counts := make(map[string]int, len(listed))
	for _, p := range listed {
		counts[p.ID] = p.MemberCount
	}
	if counts[proj1.ID] != 4 || counts[proj2.ID] != 2 {
		t.Fatalf("ListForCaller MemberCounts = %v, want proj1=4 proj2=2", counts)
	}
}

func TestShareSpaceWithOrgVisibleProjectCopiesGrantsAndOwner(t *testing.T) {
	pool, store, _, _, orgID, aliceID, bobID, _ := setupProjectFixture(t)
	ctx := context.Background()

	carolID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1::uuid, $2::uuid, 'carol-org@example.com', '', 'member')`,
		carolID, orgID,
	); err != nil {
		t.Fatalf("insert carol: %v", err)
	}
	teamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO teams (id, org_id, name) VALUES ($1::uuid, $2::uuid, 'Eng Team')`,
		teamID, orgID,
	); err != nil {
		t.Fatalf("insert team: %v", err)
	}

	// Org-visible Project owned by Alice with explicit grants: Bob (edit), Carol (read), Team (edit).
	proj, err := store.CreateWithOptions(ctx, orgID, aliceID, projects.CreateOptions{Name: "Org Shared Proj"})
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE projects SET visibility = 'org' WHERE id = $1::uuid`, proj.ID); err != nil {
		t.Fatalf("set org visibility: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_access (project_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'edit'), ($1::uuid, $3::uuid, 'read')`,
		proj.ID, bobID, carolID,
	); err != nil {
		t.Fatalf("grant users on project: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO project_access (project_id, team_id, level) VALUES ($1::uuid, $2::uuid, 'edit')`,
		proj.ID, teamID,
	); err != nil {
		t.Fatalf("grant team on project: %v", err)
	}

	// Private standalone Space owned by Bob (differs from Project owner Alice), with Carol already at 'edit'.
	spaceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO spaces (id, org_id, owner_user_id, name, description, visibility, auto_search, agent_writable, kind)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Bob Space', 'Notes', 'private', false, true, 'standalone')`,
		spaceID, orgID, bobID,
	); err != nil {
		t.Fatalf("insert space: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO space_access (space_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'edit')`,
		spaceID, carolID,
	); err != nil {
		t.Fatalf("seed carol edit on space: %v", err)
	}

	if _, err := store.LinkSpace(ctx, orgID, proj.ID, spaceID, bobID, false); err != nil {
		t.Fatalf("link space: %v", err)
	}
	if _, err := store.ShareSpaceWithProject(ctx, orgID, proj.ID, spaceID, bobID, false); err != nil {
		t.Fatalf("ShareSpaceWithProject: %v", err)
	}

	var spaceVis string
	if err := pool.QueryRow(ctx, `SELECT visibility FROM spaces WHERE id = $1::uuid`, spaceID).Scan(&spaceVis); err != nil {
		t.Fatalf("query space visibility: %v", err)
	}
	if spaceVis != "org" {
		t.Fatalf("space visibility = %q, want 'org'", spaceVis)
	}

	// Verify Project owner (Alice) received 'edit', Carol kept 'edit' (no downgrade from project 'read'),
	// Team received 'edit', and Space owner (Bob) was not inserted into space_access.
	var aliceLevel, carolLevel, teamLevel string
	if err := pool.QueryRow(ctx,
		`SELECT level FROM space_access WHERE space_id = $1::uuid AND user_id = $2::uuid`, spaceID, aliceID,
	).Scan(&aliceLevel); err != nil || aliceLevel != "edit" {
		t.Fatalf("alice space_access = (%q, %v), want 'edit'", aliceLevel, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT level FROM space_access WHERE space_id = $1::uuid AND user_id = $2::uuid`, spaceID, carolID,
	).Scan(&carolLevel); err != nil || carolLevel != "edit" {
		t.Fatalf("carol space_access = (%q, %v), want 'edit' (must not downgrade)", carolLevel, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT level FROM space_access WHERE space_id = $1::uuid AND team_id = $2::uuid`, spaceID, teamID,
	).Scan(&teamLevel); err != nil || teamLevel != "edit" {
		t.Fatalf("team space_access = (%q, %v), want 'edit'", teamLevel, err)
	}
	var bobGrantCount int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM space_access WHERE space_id = $1::uuid AND user_id = $2::uuid`, spaceID, bobID,
	).Scan(&bobGrantCount); err != nil || bobGrantCount != 0 {
		t.Fatalf("bob (space owner) grant count = (%d, %v), want 0", bobGrantCount, err)
	}
}
