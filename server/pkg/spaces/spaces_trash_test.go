package spaces_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/spaces"
	"guild.dev/server/pkg/testutil"
)

func setupSpacesTrashServer(t *testing.T) (
	ctx context.Context,
	orgID string,
	alice, bob, adminUser *auth.User,
	store *spaces.Store,
	objStore *s3.MemoryStore,
	svc *spaces.Service,
	ts *httptest.Server,
	setUser func(*auth.User),
	accessStore *access.Store,
) {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx = context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	orgID, alice, bob, adminUser = seedLibraryUsers(t, pool)
	store = spaces.NewStore(pool)
	objStore = s3.NewMemoryStore()
	svc = spaces.NewService(store, objStore, spaces.NewConverter("", nil)).
		WithJWTSecret("test-trash-preview-secret")
	accessStore = access.NewStore(pool)

	membersPolicy := spaces.CreationPolicyMembers
	if _, err := store.UpsertOrgSettings(ctx, orgID, spaces.UpdateOrgSettingsInput{
		CreationPolicy: &membersPolicy,
	}); err != nil {
		t.Fatalf("UpsertOrgSettings: %v", err)
	}

	var currentUserMu sync.RWMutex
	var currentUser = alice
	setUser = func(u *auth.User) {
		currentUserMu.Lock()
		currentUser = u
		currentUserMu.Unlock()
	}
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			currentUserMu.RLock()
			u := currentUser
			currentUserMu.RUnlock()
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
		})
	}
	requireAdmin := func(next http.Handler) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u := auth.UserFromContext(r.Context())
			if u == nil || u.Role != "admin" {
				http.Error(w, `{"error":{"code":"forbidden","message":"admin required"}}`, http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		}))
	}

	mux := http.NewServeMux()
	spaces.NewHandler(svc, requireUser, requireAdmin).RegisterRoutes(mux)
	ts = httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return
}

func waitForS3Purge(t *testing.T, objStore *s3.MemoryStore, keys []string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		allGone := true
		for _, k := range keys {
			if _, err := objStore.Get(context.Background(), k); err == nil {
				allGone = false
				break
			}
		}
		if allGone {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	for _, k := range keys {
		if _, err := objStore.Get(context.Background(), k); err == nil {
			t.Fatalf("expected S3 key %q to be purged", k)
		}
	}
}

func TestSpaces_SoftDeleteRestoreAndPermanentDelete(t *testing.T) {
	ctx, orgID, alice, bob, adminUser, store, objStore, svc, ts, setUser, accessStore := setupSpacesTrashServer(t)

	// 1. Alice creates an org-visible Space, adds a Markdown doc and an inline PNG asset.
	setUser(alice)
	createResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":        "Architecture Notes",
		"description": "Shared design docs",
		"visibility":  "org",
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create space status=%d body=%s", createResp.StatusCode, readBody(t, createResp))
	}
	var sp spaces.SpaceSummary
	if err := json.NewDecoder(createResp.Body).Decode(&sp); err != nil {
		t.Fatalf("decode space: %v", err)
	}
	_ = createResp.Body.Close()

	if sp.CanPermanentlyDelete {
		t.Fatalf("expected non-admin owner CanPermanentlyDelete=false")
	}

	docResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/markdown", map[string]any{
		"title":   "Failover Playbook",
		"content": "# Failover Playbook\n\nQuantum failover runbook token_alpha_991.",
	})
	if docResp.StatusCode != http.StatusCreated {
		t.Fatalf("create doc status=%d body=%s", docResp.StatusCode, readBody(t, docResp))
	}
	var doc spaces.SpaceDocument
	if err := json.NewDecoder(docResp.Body).Decode(&doc); err != nil {
		t.Fatalf("decode doc: %v", err)
	}
	_ = docResp.Body.Close()

	versions, err := store.ListVersions(ctx, orgID, sp.ID, doc.ID)
	if err != nil || len(versions) != 1 {
		t.Fatalf("ListVersions: len=%d err=%v", len(versions), err)
	}
	origS3Key := versions[0].OriginalS3Key

	asset, err := svc.UploadAsset(ctx, spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}, sp.ID, doc.ID, "diagram.png", "image/png", []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a})
	if err != nil {
		t.Fatalf("UploadAsset: %v", err)
	}
	assetS3Key := asset.S3Key

	// Admin sees CanPermanentlyDelete=true.
	setUser(adminUser)
	adminGet := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID, nil)
	if adminGet.StatusCode != http.StatusOK {
		t.Fatalf("admin get space status=%d body=%s", adminGet.StatusCode, readBody(t, adminGet))
	}
	var adminDetail spaces.SpaceDetail
	if err := json.NewDecoder(adminGet.Body).Decode(&adminDetail); err != nil {
		t.Fatalf("decode admin detail: %v", err)
	}
	_ = adminGet.Body.Close()
	if !adminDetail.Space.CanPermanentlyDelete {
		t.Fatalf("expected admin CanPermanentlyDelete=true")
	}

	// 2. Non-admin owner Alice attempting permanent delete gets 403 Forbidden.
	setUser(alice)
	permDeny := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+sp.ID+"?permanent=true", nil)
	if permDeny.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin permanent space delete, got %d body=%s", permDeny.StatusCode, readBody(t, permDeny))
	}
	_ = permDeny.Body.Close()

	// 3. Alice soft-deletes the Space (default DELETE without ?permanent=true).
	softDel := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+sp.ID, nil)
	if softDel.StatusCode != http.StatusOK {
		t.Fatalf("soft delete space status=%d body=%s", softDel.StatusCode, readBody(t, softDel))
	}
	_ = softDel.Body.Close()

	// S3 objects MUST remain intact after soft delete.
	if _, err := objStore.Get(ctx, origS3Key); err != nil {
		t.Fatalf("expected original S3 object to remain after soft-delete: %v", err)
	}
	if _, err := objStore.Get(ctx, assetS3Key); err != nil {
		t.Fatalf("expected asset S3 object to remain after soft-delete: %v", err)
	}

	// Hidden from default ListSpaces, ListVisibleJSON, GetSpace, Search, AdminListSpaces, Reindex, and Access store.
	listDefault := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces", nil)
	var listPayload struct {
		Spaces []spaces.SpaceSummary `json:"spaces"`
	}
	if err := json.NewDecoder(listDefault.Body).Decode(&listPayload); err != nil {
		t.Fatalf("decode default spaces: %v", err)
	}
	_ = listDefault.Body.Close()
	if len(listPayload.Spaces) != 0 {
		t.Fatalf("expected 0 active spaces after soft-delete, got %d", len(listPayload.Spaces))
	}

	visJSON, err := svc.ListVisibleJSON(ctx, orgID, alice.ID, false)
	if err != nil {
		t.Fatalf("ListVisibleJSON: %v", err)
	}
	if string(visJSON) != "[]" {
		t.Fatalf("expected empty ListVisibleJSON for WS hub, got %s", string(visJSON))
	}

	getHidden := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID, nil)
	if getHidden.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on default GET trashed space, got %d", getHidden.StatusCode)
	}
	_ = getHidden.Body.Close()

	searchRes := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "token_alpha_991",
	})
	var sOut spaces.SearchResponse
	if err := json.NewDecoder(searchRes.Body).Decode(&sOut); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	_ = searchRes.Body.Close()
	if len(sOut.Hits) != 0 {
		t.Fatalf("expected 0 search hits for trashed space, got %d", len(sOut.Hits))
	}

	reindexJobs, err := store.ListOrgDocumentsForReindex(ctx, orgID, "", "", adminUser.ID)
	if err != nil {
		t.Fatalf("ListOrgDocumentsForReindex: %v", err)
	}
	if len(reindexJobs) != 0 {
		t.Fatalf("expected 0 reindex jobs for trashed space, got %d", len(reindexJobs))
	}

	lv, err := accessStore.Level(ctx, orgID, access.KindSpace, sp.ID, alice.ID, false)
	if err != nil || lv != "" {
		t.Fatalf("expected empty access level for trashed space, got (%q, %v)", lv, err)
	}

	// Visible with ?include_deleted=true on both /api/v1/spaces and /api/v1/org/spaces and /api/v1/spaces/{id}.
	listWithDel := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces?include_deleted=true", nil)
	if err := json.NewDecoder(listWithDel.Body).Decode(&listPayload); err != nil {
		t.Fatalf("decode spaces include_deleted: %v", err)
	}
	_ = listWithDel.Body.Close()
	if len(listPayload.Spaces) != 1 || listPayload.Spaces[0].DeletedAt == nil || listPayload.Spaces[0].DeletedBy == nil || *listPayload.Spaces[0].DeletedBy != alice.ID {
		t.Fatalf("expected trashed space with deleted_at/deleted_by, got %+v", listPayload.Spaces)
	}

	getTrashed := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID+"?include_deleted=true", nil)
	if getTrashed.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on GET trashed space with include_deleted=true, got %d body=%s", getTrashed.StatusCode, readBody(t, getTrashed))
	}
	_ = getTrashed.Body.Close()

	setUser(adminUser)
	adminListDefault := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/org/spaces", nil)
	if err := json.NewDecoder(adminListDefault.Body).Decode(&listPayload); err != nil {
		t.Fatalf("decode admin spaces: %v", err)
	}
	_ = adminListDefault.Body.Close()
	if len(listPayload.Spaces) != 0 {
		t.Fatalf("expected 0 default admin spaces, got %d", len(listPayload.Spaces))
	}

	adminListDel := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/org/spaces?include_deleted=1", nil)
	if err := json.NewDecoder(adminListDel.Body).Decode(&listPayload); err != nil {
		t.Fatalf("decode admin spaces include_deleted: %v", err)
	}
	_ = adminListDel.Body.Close()
	if len(listPayload.Spaces) != 1 || listPayload.Spaces[0].DeletedAt == nil {
		t.Fatalf("expected 1 trashed space in admin list with include_deleted=1, got %+v", listPayload.Spaces)
	}

	// Mutations rejected while Space is in Trash.
	setUser(alice)
	patchTrashed := doJSON(t, ts.Client(), http.MethodPatch, ts.URL+"/api/v1/spaces/"+sp.ID, map[string]any{"name": "Renamed"})
	if patchTrashed.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 patching trashed space, got %d", patchTrashed.StatusCode)
	}
	_ = patchTrashed.Body.Close()

	folderTrashed := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/folders", map[string]any{"name": "Specs"})
	if folderTrashed.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 creating folder in trashed space, got %d", folderTrashed.StatusCode)
	}
	_ = folderTrashed.Body.Close()

	docTrashed := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/markdown", map[string]any{"title": "New", "content": "hi"})
	if docTrashed.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 creating doc in trashed space, got %d", docTrashed.StatusCode)
	}
	_ = docTrashed.Body.Close()

	// Bob (non-owner) cannot restore Alice's Space.
	setUser(bob)
	bobRestore := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/restore", nil)
	if bobRestore.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner restore space, got %d body=%s", bobRestore.StatusCode, readBody(t, bobRestore))
	}
	_ = bobRestore.Body.Close()

	// 4. Alice restores the Space from Trash.
	setUser(alice)
	restoreResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/restore", nil)
	if restoreResp.StatusCode != http.StatusOK {
		t.Fatalf("restore space status=%d body=%s", restoreResp.StatusCode, readBody(t, restoreResp))
	}
	var restored spaces.SpaceSummary
	if err := json.NewDecoder(restoreResp.Body).Decode(&restored); err != nil {
		t.Fatalf("decode restored space: %v", err)
	}
	_ = restoreResp.Body.Close()
	if restored.DeletedAt != nil || restored.DeletedBy != nil {
		t.Fatalf("expected cleared deleted_at/deleted_by after restore, got %+v", restored)
	}

	// Restoring an active (non-trashed) Space returns 404.
	restoreAgain := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/restore", nil)
	if restoreAgain.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 restoring active space, got %d", restoreAgain.StatusCode)
	}
	_ = restoreAgain.Body.Close()

	// Search finds the document again after restore!
	searchAfter := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "token_alpha_991",
	})
	if err := json.NewDecoder(searchAfter.Body).Decode(&sOut); err != nil {
		t.Fatalf("decode search after restore: %v", err)
	}
	_ = searchAfter.Body.Close()
	if len(sOut.Hits) == 0 {
		t.Fatalf("expected search hits after restoring space")
	}

	// 5. Soft-delete again, then Org admin permanently deletes -> rows removed and S3 keys purged!
	softDel2 := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+sp.ID, nil)
	if softDel2.StatusCode != http.StatusOK {
		t.Fatalf("second soft delete space status=%d", softDel2.StatusCode)
	}
	_ = softDel2.Body.Close()

	setUser(adminUser)
	permDel := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+sp.ID+"?permanent=true", nil)
	if permDel.StatusCode != http.StatusOK {
		t.Fatalf("admin permanent delete space status=%d body=%s", permDel.StatusCode, readBody(t, permDel))
	}
	_ = permDel.Body.Close()

	getGone := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID+"?include_deleted=true", nil)
	if getGone.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 even with include_deleted=true after permanent delete, got %d", getGone.StatusCode)
	}
	_ = getGone.Body.Close()

	waitForS3Purge(t, objStore, []string{origS3Key, assetS3Key})
}

func TestSpaces_DocumentSoftDeleteRestoreAndPermanentDelete(t *testing.T) {
	ctx, orgID, alice, _, adminUser, store, objStore, _, ts, setUser, _ := setupSpacesTrashServer(t)

	setUser(alice)
	createResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
		"name":       "Product Wiki",
		"visibility": "org",
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create space status=%d", createResp.StatusCode)
	}
	var sp spaces.SpaceSummary
	if err := json.NewDecoder(createResp.Body).Decode(&sp); err != nil {
		t.Fatalf("decode space: %v", err)
	}
	_ = createResp.Body.Close()

	// Create target doc B, then source doc A linking to doc B.
	docBResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/markdown", map[string]any{
		"title":   "Target Spec",
		"content": "# Target Spec\n\nTarget body content.",
	})
	if docBResp.StatusCode != http.StatusCreated {
		t.Fatalf("create docB status=%d", docBResp.StatusCode)
	}
	var docB spaces.SpaceDocument
	if err := json.NewDecoder(docBResp.Body).Decode(&docB); err != nil {
		t.Fatalf("decode docB: %v", err)
	}
	_ = docBResp.Body.Close()

	docAResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/markdown", map[string]any{
		"title":   "Source Note",
		"content": fmt.Sprintf("# Source Note\n\nSee [Target](/spaces/%s/doc/%s) for token_beta_442.", sp.ID, docB.ID),
	})
	if docAResp.StatusCode != http.StatusCreated {
		t.Fatalf("create docA status=%d", docAResp.StatusCode)
	}
	var docA spaces.SpaceDocument
	if err := json.NewDecoder(docAResp.Body).Decode(&docA); err != nil {
		t.Fatalf("decode docA: %v", err)
	}
	_ = docAResp.Body.Close()

	versionsA, err := store.ListVersions(ctx, orgID, sp.ID, docA.ID)
	if err != nil || len(versionsA) != 1 {
		t.Fatalf("ListVersions(docA): len=%d err=%v", len(versionsA), err)
	}
	docAS3Key := versionsA[0].OriginalS3Key

	// Mint a preview token BEFORE soft-delete.
	preTokResp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docA.ID+"/preview-token", nil)
	if preTokResp.StatusCode != http.StatusOK {
		t.Fatalf("preview-token status=%d", preTokResp.StatusCode)
	}
	var tokObj struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(preTokResp.Body).Decode(&tokObj); err != nil {
		t.Fatalf("decode token: %v", err)
	}
	_ = preTokResp.Body.Close()
	preDeleteToken := tokObj.Token

	// Confirm backlink exists before soft-delete.
	bDetailResp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docB.ID, nil)
	var bDetail spaces.DocumentDetail
	if err := json.NewDecoder(bDetailResp.Body).Decode(&bDetail); err != nil {
		t.Fatalf("decode docB detail: %v", err)
	}
	_ = bDetailResp.Body.Close()
	if len(bDetail.Backlinks) != 1 || bDetail.Backlinks[0].ID != docA.ID {
		t.Fatalf("expected backlink from docA, got %+v", bDetail.Backlinks)
	}

	// Non-admin cannot permanently delete docA.
	permDeny := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docA.ID+"?permanent=true", nil)
	if permDeny.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin permanent doc delete, got %d body=%s", permDeny.StatusCode, readBody(t, permDeny))
	}
	_ = permDeny.Body.Close()

	// Soft-delete docA.
	delA := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docA.ID, nil)
	if delA.StatusCode != http.StatusOK {
		t.Fatalf("soft delete docA status=%d body=%s", delA.StatusCode, readBody(t, delA))
	}
	_ = delA.Body.Close()

	// S3 object remains intact.
	if _, err := objStore.Get(ctx, docAS3Key); err != nil {
		t.Fatalf("expected docA S3 object to remain after soft-delete: %v", err)
	}

	// Default GET Space shows document_count=1, deleted_document_count=1, and only docB.
	spDefResp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID, nil)
	var spDef spaces.SpaceDetail
	if err := json.NewDecoder(spDefResp.Body).Decode(&spDef); err != nil {
		t.Fatalf("decode space detail: %v", err)
	}
	_ = spDefResp.Body.Close()
	if spDef.Space.DocumentCount != 1 || spDef.Space.DeletedDocumentCount != 1 || len(spDef.Documents) != 1 || spDef.Documents[0].ID != docB.ID {
		t.Fatalf("unexpected default space detail after doc soft-delete: counts=(%d,%d) docs=%d", spDef.Space.DocumentCount, spDef.Space.DeletedDocumentCount, len(spDef.Documents))
	}

	// GET Space with ?include_deleted=true includes docA with deleted metadata.
	spAllResp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID+"?include_deleted=true", nil)
	var spAll spaces.SpaceDetail
	if err := json.NewDecoder(spAllResp.Body).Decode(&spAll); err != nil {
		t.Fatalf("decode space detail include_deleted: %v", err)
	}
	_ = spAllResp.Body.Close()
	if len(spAll.Documents) != 2 {
		t.Fatalf("expected 2 docs with include_deleted=true, got %d", len(spAll.Documents))
	}
	var foundTrashed *spaces.SpaceDocument
	for i := range spAll.Documents {
		if spAll.Documents[i].ID == docA.ID {
			foundTrashed = &spAll.Documents[i]
		}
	}
	if foundTrashed == nil || foundTrashed.DeletedAt == nil || foundTrashed.DeletedBy == nil || *foundTrashed.DeletedBy != alice.ID {
		t.Fatalf("expected trashed docA metadata, got %+v", foundTrashed)
	}

	// Default doc GETs return 404; pre-deletion preview token returns 404.
	for _, path := range []string{
		"/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID,
		"/api/v1/spaces/documents/" + docA.ID,
		"/api/v1/space_documents/" + docA.ID,
		"/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/markdown",
		"/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/versions",
		"/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/chunks",
		"/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/original",
		"/api/v1/space_documents/" + docA.ID + "/original?token=" + preDeleteToken,
	} {
		resp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+path, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for default GET %s, got %d body=%s", path, resp.StatusCode, readBody(t, resp))
		}
		_ = resp.Body.Close()
	}

	// Preview endpoints work with ?include_deleted=true.
	for _, path := range []string{
		"/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "?include_deleted=true",
		"/api/v1/spaces/documents/" + docA.ID + "?include_deleted=true",
		"/api/v1/space_documents/" + docA.ID + "?include_deleted=true",
		"/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/markdown?include_deleted=true",
		"/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/versions?include_deleted=true",
		"/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/chunks?include_deleted=true",
		"/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/original?include_deleted=true",
	} {
		resp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 for GET %s, got %d body=%s", path, resp.StatusCode, readBody(t, resp))
		}
		_ = resp.Body.Close()
	}

	// Preview token minted with ?include_deleted=true works on /original?token=...
	trashTokResp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docA.ID+"/preview-token?include_deleted=true", nil)
	if trashTokResp.StatusCode != http.StatusOK {
		t.Fatalf("trash preview-token status=%d", trashTokResp.StatusCode)
	}
	if err := json.NewDecoder(trashTokResp.Body).Decode(&tokObj); err != nil {
		t.Fatalf("decode trash token: %v", err)
	}
	_ = trashTokResp.Body.Close()
	origWithTrashTok := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/space_documents/"+docA.ID+"/original?token="+tokObj.Token, nil)
	if origWithTrashTok.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for original with trash preview token, got %d body=%s", origWithTrashTok.StatusCode, readBody(t, origWithTrashTok))
	}
	_ = origWithTrashTok.Body.Close()

	// Search excludes trashed docA.
	searchResp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "token_beta_442",
	})
	var sOut spaces.SearchResponse
	if err := json.NewDecoder(searchResp.Body).Decode(&sOut); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	_ = searchResp.Body.Close()
	if len(sOut.Hits) != 0 {
		t.Fatalf("expected 0 hits for trashed document, got %d", len(sOut.Hits))
	}

	// Backlinks on docB exclude trashed docA.
	bDetailResp2 := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docB.ID, nil)
	if err := json.NewDecoder(bDetailResp2.Body).Decode(&bDetail); err != nil {
		t.Fatalf("decode docB detail after trash: %v", err)
	}
	_ = bDetailResp2.Body.Close()
	if len(bDetail.Backlinks) != 0 {
		t.Fatalf("expected 0 backlinks on docB while docA is trashed, got %+v", bDetail.Backlinks)
	}

	// Mutations on trashed docA are rejected with 404.
	mutations := []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodPatch, "/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID, map[string]any{"title": "Nope"}},
		{http.MethodPut, "/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/content", map[string]any{"content": "# Nope"}},
		{http.MethodPut, "/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/draft", map[string]any{"title": "Draft", "content": "Nope"}},
		{http.MethodDelete, "/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/draft", nil},
		{http.MethodPost, "/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/reindex", nil},
		{http.MethodPost, "/api/v1/spaces/" + sp.ID + "/documents/" + docA.ID + "/versions/" + versionsA[0].ID + "/restore", nil},
		{http.MethodPost, "/api/v1/spaces/" + sp.ID + "/reorder", map[string]any{"kind": "document", "id": docA.ID, "ordered_ids": []string{docA.ID}}},
	}
	for _, tc := range mutations {
		resp := doJSON(t, ts.Client(), tc.method, ts.URL+tc.path, tc.body)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("expected 404 for %s %s on trashed doc, got %d body=%s", tc.method, tc.path, resp.StatusCode, readBody(t, resp))
		}
		_ = resp.Body.Close()
	}

	// Replace upload on trashed docA rejected with 404.
	repReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docA.ID+"/replace?filename=updated.md", bytes.NewReader([]byte("# Updated")))
	repReq.Header.Set("Content-Type", "text/markdown")
	repResp, err := ts.Client().Do(repReq)
	if err != nil {
		t.Fatalf("replace request: %v", err)
	}
	if repResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for replace on trashed doc, got %d body=%s", repResp.StatusCode, readBody(t, repResp))
	}
	_ = repResp.Body.Close()

	// Restore docA from Trash.
	restoreA := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docA.ID+"/restore", nil)
	if restoreA.StatusCode != http.StatusOK {
		t.Fatalf("restore docA status=%d body=%s", restoreA.StatusCode, readBody(t, restoreA))
	}
	var restoredDoc spaces.SpaceDocument
	if err := json.NewDecoder(restoreA.Body).Decode(&restoredDoc); err != nil {
		t.Fatalf("decode restored docA: %v", err)
	}
	_ = restoreA.Body.Close()
	if restoredDoc.DeletedAt != nil || restoredDoc.DeletedBy != nil {
		t.Fatalf("expected cleared deleted_at/deleted_by on restored docA, got %+v", restoredDoc)
	}

	// Restoring active docA returns 404.
	restoreActive := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docA.ID+"/restore", nil)
	if restoreActive.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 restoring active docA, got %d", restoreActive.StatusCode)
	}
	_ = restoreActive.Body.Close()

	// Backlinks and search work again after restore!
	bDetailResp3 := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docB.ID, nil)
	if err := json.NewDecoder(bDetailResp3.Body).Decode(&bDetail); err != nil {
		t.Fatalf("decode docB detail after restore: %v", err)
	}
	_ = bDetailResp3.Body.Close()
	if len(bDetail.Backlinks) != 1 || bDetail.Backlinks[0].ID != docA.ID {
		t.Fatalf("expected backlink restored on docB, got %+v", bDetail.Backlinks)
	}

	searchRestored := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/search", map[string]any{
		"query": "token_beta_442",
	})
	if err := json.NewDecoder(searchRestored.Body).Decode(&sOut); err != nil {
		t.Fatalf("decode search restored: %v", err)
	}
	_ = searchRestored.Body.Close()
	if len(sOut.Hits) == 0 {
		t.Fatalf("expected search hits after restoring docA")
	}

	// Soft-delete docA again, then Admin permanently deletes it -> row removed and S3 key purged!
	delA2 := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docA.ID, nil)
	if delA2.StatusCode != http.StatusOK {
		t.Fatalf("second soft delete docA status=%d", delA2.StatusCode)
	}
	_ = delA2.Body.Close()

	setUser(adminUser)
	permDelA := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docA.ID+"?permanent=true", nil)
	if permDelA.StatusCode != http.StatusOK {
		t.Fatalf("admin permanent delete docA status=%d body=%s", permDelA.StatusCode, readBody(t, permDelA))
	}
	_ = permDelA.Body.Close()

	goneResp := doJSON(t, ts.Client(), http.MethodGet, ts.URL+"/api/v1/spaces/"+sp.ID+"/documents/"+docA.ID+"?include_deleted=true", nil)
	if goneResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 even with include_deleted=true after permanent delete, got %d", goneResp.StatusCode)
	}
	_ = goneResp.Body.Close()

	waitForS3Purge(t, objStore, []string{docAS3Key})
}

type recordingIngestDispatcher struct {
	mu   sync.Mutex
	jobs []spaces.IngestJob
}

func (d *recordingIngestDispatcher) DispatchIngest(_ context.Context, job spaces.IngestJob) error {
	d.mu.Lock()
	d.jobs = append(d.jobs, job)
	d.mu.Unlock()
	return nil
}

func (d *recordingIngestDispatcher) DispatchReindex(_ context.Context, _ spaces.ReindexJob) error {
	return nil
}

func (d *recordingIngestDispatcher) reset() {
	d.mu.Lock()
	d.jobs = nil
	d.mu.Unlock()
}

func (d *recordingIngestDispatcher) snapshot() []spaces.IngestJob {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]spaces.IngestJob, len(d.jobs))
	copy(out, d.jobs)
	return out
}

func TestSpaces_EventSnapshotsForTrashAndRestore(t *testing.T) {
	ctx, orgID, alice, bob, adminUser, _, _, svc, _, _, _ := setupSpacesTrashServer(t)

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	bobViewer := spaces.Viewer{OrgID: orgID, UserID: bob.ID, Email: bob.Email, Role: bob.Role}
	adminViewer := spaces.Viewer{OrgID: orgID, UserID: adminUser.ID, Email: adminUser.Email, Role: adminUser.Role}

	// Alice creates a Space shared with admin (not with Bob), a folder with a doc, and two root docs.
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Private Trash Space", "Snapshot test", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}
	if _, err := svc.Store().Pool().Exec(ctx,
		`INSERT INTO space_access (space_id, user_id, level) VALUES ($1::uuid, $2::uuid, 'read')`,
		sp.ID, adminUser.ID,
	); err != nil {
		t.Fatalf("share space with admin: %v", err)
	}
	folder, err := svc.CreateFolder(ctx, aliceViewer, sp.ID, nil, "ArchiveFolder")
	if err != nil {
		t.Fatalf("CreateFolder: %v", err)
	}
	folderDoc, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		FolderID: &folder.ID,
		Title:    "Folder Doc",
		Content:  "# Folder Doc",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument(folderDoc): %v", err)
	}
	doc1, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Root Doc",
		Content: "# Root Doc",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument(doc1): %v", err)
	}

	// 1. Soft-delete doc1 -> document_deleted snapshot carries trashed doc + updated space counts.
	if err := svc.DeleteDocument(ctx, aliceViewer, sp.ID, doc1.ID, false); err != nil {
		t.Fatalf("DeleteDocument(soft): %v", err)
	}
	snap, err := svc.BuildSpaceEventSnapshot(ctx, aliceViewer, sp.ID, doc1.ID, "document_deleted")
	if err != nil {
		t.Fatalf("BuildSpaceEventSnapshot(document_deleted soft): %v", err)
	}
	if len(snap.Space) == 0 || len(snap.Document) == 0 {
		t.Fatalf("expected non-empty space and document on soft document_deleted, got space=%s doc=%s", string(snap.Space), string(snap.Document))
	}
	var docSnap spaces.SpaceDocument
	if err := json.Unmarshal(snap.Document, &docSnap); err != nil {
		t.Fatalf("unmarshal docSnap: %v", err)
	}
	if docSnap.DeletedAt == nil || docSnap.DeletedBy == nil || *docSnap.DeletedBy != alice.ID {
		t.Fatalf("expected deleted_at/deleted_by on soft-deleted doc snapshot, got %+v", docSnap)
	}
	var spSnap spaces.SpaceSummary
	if err := json.Unmarshal(snap.Space, &spSnap); err != nil {
		t.Fatalf("unmarshal spSnap: %v", err)
	}
	if spSnap.DeletedDocumentCount != 1 || spSnap.DocumentCount != 1 {
		t.Fatalf("expected counts (active=1, deleted=1), got (%d, %d)", spSnap.DocumentCount, spSnap.DeletedDocumentCount)
	}

	// 2. DeleteFolder moves folderDoc to Trash -> folder_updated snapshot includes BOTH trashed docs!
	if err := svc.DeleteFolder(ctx, aliceViewer, sp.ID, folder.ID); err != nil {
		t.Fatalf("DeleteFolder: %v", err)
	}
	folderSnap, err := svc.BuildSpaceEventSnapshot(ctx, aliceViewer, sp.ID, "", "folder_updated")
	if err != nil {
		t.Fatalf("BuildSpaceEventSnapshot(folder_updated): %v", err)
	}
	var snapDocs []spaces.SpaceDocument
	if err := json.Unmarshal(folderSnap.Documents, &snapDocs); err != nil {
		t.Fatalf("unmarshal folderSnap.Documents: %v", err)
	}
	seenTrashed := map[string]bool{}
	for _, d := range snapDocs {
		if d.DeletedAt != nil {
			seenTrashed[d.ID] = true
		}
	}
	if !seenTrashed[doc1.ID] || !seenTrashed[folderDoc.ID] {
		t.Fatalf("expected folder_updated snapshot documents to preserve existing trashed doc1 and include folder-deleted folderDoc, got %+v", snapDocs)
	}

	// 3. Restore doc1 -> document_updated snapshot explicitly serializes deleted_at: null, deleted_by: null, deleted_by_name: "".
	if _, err := svc.RestoreDocument(ctx, aliceViewer, sp.ID, doc1.ID); err != nil {
		t.Fatalf("RestoreDocument: %v", err)
	}
	restoreDocSnap, err := svc.BuildSpaceEventSnapshot(ctx, aliceViewer, sp.ID, doc1.ID, "document_updated")
	if err != nil {
		t.Fatalf("BuildSpaceEventSnapshot(document_updated after restore): %v", err)
	}
	var rawDoc map[string]any
	if err := json.Unmarshal(restoreDocSnap.Document, &rawDoc); err != nil {
		t.Fatalf("unmarshal rawDoc: %v", err)
	}
	if v, ok := rawDoc["deleted_at"]; !ok || v != nil {
		t.Fatalf("expected explicit \"deleted_at\": null on restored doc snapshot, got present=%v val=%#v", ok, v)
	}
	if v, ok := rawDoc["deleted_by"]; !ok || v != nil {
		t.Fatalf("expected explicit \"deleted_by\": null on restored doc snapshot, got present=%v val=%#v", ok, v)
	}
	if v, ok := rawDoc["deleted_by_name"]; !ok || v != "" {
		t.Fatalf("expected explicit \"deleted_by_name\": \"\" on restored doc snapshot, got present=%v val=%#v", ok, v)
	}

	// 4. Permanently delete folderDoc -> document_deleted snapshot has empty snap.Document AND space has deleted_document_count: 0!
	if err := svc.DeleteDocument(ctx, adminViewer, sp.ID, folderDoc.ID, true); err != nil {
		t.Fatalf("DeleteDocument(permanent): %v", err)
	}
	permDocSnap, err := svc.BuildSpaceEventSnapshot(ctx, adminViewer, sp.ID, folderDoc.ID, "document_deleted")
	if err != nil {
		t.Fatalf("BuildSpaceEventSnapshot(document_deleted permanent): %v", err)
	}
	if len(permDocSnap.Document) != 0 {
		t.Fatalf("expected nil/empty snap.Document on permanent document_deleted, got %s", string(permDocSnap.Document))
	}
	var rawSpace map[string]any
	if err := json.Unmarshal(permDocSnap.Space, &rawSpace); err != nil {
		t.Fatalf("unmarshal permDocSnap.Space: %v", err)
	}
	if v, ok := rawSpace["deleted_document_count"]; !ok || v != float64(0) {
		t.Fatalf("expected explicit \"deleted_document_count\": 0 on space snapshot, got present=%v val=%#v", ok, v)
	}

	// 5. Soft-delete Space -> CanViewSpace(includeDeleted=true) authorizes Alice & admin, denies Bob;
	// space_deleted snapshot carries trashed SpaceSummary for Alice & admin, empty for Bob.
	if err := svc.DeleteSpace(ctx, aliceViewer, sp.ID, false); err != nil {
		t.Fatalf("DeleteSpace(soft): %v", err)
	}
	if ok, err := svc.CanViewSpace(ctx, orgID, alice.ID, false, sp.ID); err != nil || ok {
		t.Fatalf("expected default CanViewSpace=false for trashed space, got (%v, %v)", ok, err)
	}
	if ok, err := svc.CanViewSpace(ctx, orgID, alice.ID, false, sp.ID, true); err != nil || !ok {
		t.Fatalf("expected CanViewSpace(includeDeleted=true)=true for owner Alice, got (%v, %v)", ok, err)
	}
	if ok, err := svc.CanViewSpace(ctx, orgID, bob.ID, false, sp.ID, true); err != nil || ok {
		t.Fatalf("expected CanViewSpace(includeDeleted=true)=false for unauthorized Bob, got (%v, %v)", ok, err)
	}

	aliceDelSpaceSnap, err := svc.BuildSpaceEventSnapshot(ctx, aliceViewer, sp.ID, "", "space_deleted")
	if err != nil {
		t.Fatalf("BuildSpaceEventSnapshot(space_deleted alice): %v", err)
	}
	if len(aliceDelSpaceSnap.Space) == 0 {
		t.Fatalf("expected trashed SpaceSummary on space_deleted snapshot for authorized owner")
	}
	var trashedSpace spaces.SpaceSummary
	if err := json.Unmarshal(aliceDelSpaceSnap.Space, &trashedSpace); err != nil {
		t.Fatalf("unmarshal trashedSpace: %v", err)
	}
	if trashedSpace.DeletedAt == nil || trashedSpace.DeletedBy == nil || *trashedSpace.DeletedBy != alice.ID {
		t.Fatalf("expected deleted_at/deleted_by on trashed space snapshot, got %+v", trashedSpace)
	}

	bobDelSpaceSnap, err := svc.BuildSpaceEventSnapshot(ctx, bobViewer, sp.ID, "", "space_deleted")
	if err != nil {
		t.Fatalf("BuildSpaceEventSnapshot(space_deleted bob): %v", err)
	}
	if len(bobDelSpaceSnap.Space) != 0 {
		t.Fatalf("expected empty space snapshot for unauthorized Bob on private space_deleted, got %s", string(bobDelSpaceSnap.Space))
	}

	// 6. Restore Space -> space_updated snapshot explicitly serializes deleted_at: null, deleted_by: null, deleted_by_name: "".
	if _, err := svc.RestoreSpace(ctx, aliceViewer, sp.ID); err != nil {
		t.Fatalf("RestoreSpace: %v", err)
	}
	restoreSpaceSnap, err := svc.BuildSpaceEventSnapshot(ctx, aliceViewer, sp.ID, "", "space_updated")
	if err != nil {
		t.Fatalf("BuildSpaceEventSnapshot(space_updated after restore): %v", err)
	}
	rawSpace = nil
	if err := json.Unmarshal(restoreSpaceSnap.Space, &rawSpace); err != nil {
		t.Fatalf("unmarshal restoreSpaceSnap.Space: %v", err)
	}
	if v, ok := rawSpace["deleted_at"]; !ok || v != nil {
		t.Fatalf("expected explicit \"deleted_at\": null on restored space snapshot, got present=%v val=%#v", ok, v)
	}
	if v, ok := rawSpace["deleted_by"]; !ok || v != nil {
		t.Fatalf("expected explicit \"deleted_by\": null on restored space snapshot, got present=%v val=%#v", ok, v)
	}
	if v, ok := rawSpace["deleted_by_name"]; !ok || v != "" {
		t.Fatalf("expected explicit \"deleted_by_name\": \"\" on restored space snapshot, got present=%v val=%#v", ok, v)
	}

	// 7. Permanently delete Space -> space_deleted snapshot has empty snap.Space.
	if err := svc.DeleteSpace(ctx, adminViewer, sp.ID, true); err != nil {
		t.Fatalf("DeleteSpace(permanent): %v", err)
	}
	permSpaceSnap, err := svc.BuildSpaceEventSnapshot(ctx, adminViewer, sp.ID, "", "space_deleted")
	if err != nil {
		t.Fatalf("BuildSpaceEventSnapshot(space_deleted permanent): %v", err)
	}
	if len(permSpaceSnap.Space) != 0 {
		t.Fatalf("expected empty snap.Space on permanent space_deleted, got %s", string(permSpaceSnap.Space))
	}
}

func TestSpaces_RestoreResumesInterruptedIngestion(t *testing.T) {
	ctx, orgID, alice, _, _, store, _, svc, _, _, _ := setupSpacesTrashServer(t)

	disp := &recordingIngestDispatcher{}
	svc.WithDispatcher(disp)

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Ingest Space", "", spaces.VisibilityPrivate)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}

	// Upload a plain text file -> stays in StatusPending because recordingIngestDispatcher does not execute it.
	pendingDoc, err := svc.UploadDocument(ctx, aliceViewer, sp.ID, spaces.UploadDocumentInput{
		Filename:    "notes.txt",
		ContentType: "text/plain",
		Data:        []byte("Pending ingestion body"),
	})
	if err != nil {
		t.Fatalf("UploadDocument(pendingDoc): %v", err)
	}
	// Upload a markdown file (has MarkdownS3Key set at upload) and move its status to embedding.
	embeddingDoc, err := svc.UploadDocument(ctx, aliceViewer, sp.ID, spaces.UploadDocumentInput{
		Filename:    "guide.md",
		ContentType: "text/markdown",
		Data:        []byte("# Guide\n\nEmbedding interrupted body."),
	})
	if err != nil {
		t.Fatalf("UploadDocument(embeddingDoc): %v", err)
	}
	if err := store.SetDocumentStatus(ctx, orgID, sp.ID, embeddingDoc.ID, spaces.StatusEmbedding, "", nil, nil, *embeddingDoc.CurrentVersionID); err != nil {
		t.Fatalf("SetDocumentStatus(embedding): %v", err)
	}
	// Upload a third file and move its status to converting, then trash it individually before space trash.
	indivTrashedDoc, err := svc.UploadDocument(ctx, aliceViewer, sp.ID, spaces.UploadDocumentInput{
		Filename:    "trashed.txt",
		ContentType: "text/plain",
		Data:        []byte("Individually trashed doc"),
	})
	if err != nil {
		t.Fatalf("UploadDocument(indivTrashedDoc): %v", err)
	}
	if err := store.SetDocumentStatus(ctx, orgID, sp.ID, indivTrashedDoc.ID, spaces.StatusConverting, "", nil, nil, *indivTrashedDoc.CurrentVersionID); err != nil {
		t.Fatalf("SetDocumentStatus(converting): %v", err)
	}
	// Create a ready inline Markdown doc (must NOT be re-dispatched on restore).
	readyDoc, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Ready Doc",
		Content: "# Ready\n\nAlready indexed.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument(readyDoc): %v", err)
	}

	// 1. Soft-delete and restore pendingDoc -> re-dispatches IngestJob (SkipConvert=false).
	if err := svc.DeleteDocument(ctx, aliceViewer, sp.ID, pendingDoc.ID, false); err != nil {
		t.Fatalf("DeleteDocument(pendingDoc): %v", err)
	}
	disp.reset()
	if _, err := svc.RestoreDocument(ctx, aliceViewer, sp.ID, pendingDoc.ID); err != nil {
		t.Fatalf("RestoreDocument(pendingDoc): %v", err)
	}
	jobs := disp.snapshot()
	if len(jobs) != 1 || jobs[0].DocumentID != pendingDoc.ID || jobs[0].VersionID != *pendingDoc.CurrentVersionID || jobs[0].SkipConvert {
		t.Fatalf("expected 1 resumed IngestJob (SkipConvert=false) for pendingDoc, got %+v", jobs)
	}

	// 2. Soft-delete and restore embeddingDoc -> re-dispatches IngestJob (SkipConvert=true since MarkdownS3Key exists).
	if err := svc.DeleteDocument(ctx, aliceViewer, sp.ID, embeddingDoc.ID, false); err != nil {
		t.Fatalf("DeleteDocument(embeddingDoc): %v", err)
	}
	disp.reset()
	if _, err := svc.RestoreDocument(ctx, aliceViewer, sp.ID, embeddingDoc.ID); err != nil {
		t.Fatalf("RestoreDocument(embeddingDoc): %v", err)
	}
	jobs = disp.snapshot()
	if len(jobs) != 1 || jobs[0].DocumentID != embeddingDoc.ID || !jobs[0].SkipConvert {
		t.Fatalf("expected 1 resumed IngestJob (SkipConvert=true) for embeddingDoc, got %+v", jobs)
	}

	// 3. Soft-delete and restore readyDoc -> must NOT re-dispatch ingestion.
	if err := svc.DeleteDocument(ctx, aliceViewer, sp.ID, readyDoc.ID, false); err != nil {
		t.Fatalf("DeleteDocument(readyDoc): %v", err)
	}
	disp.reset()
	if _, err := svc.RestoreDocument(ctx, aliceViewer, sp.ID, readyDoc.ID); err != nil {
		t.Fatalf("RestoreDocument(readyDoc): %v", err)
	}
	if jobs := disp.snapshot(); len(jobs) != 0 {
		t.Fatalf("expected 0 dispatched jobs restoring ready doc, got %+v", jobs)
	}

	// 4. Trash indivTrashedDoc, then soft-delete and restore the whole Space ->
	// ONLY active interrupted docs (pendingDoc, embeddingDoc) are re-dispatched; readyDoc and indivTrashedDoc are NOT.
	if err := svc.DeleteDocument(ctx, aliceViewer, sp.ID, indivTrashedDoc.ID, false); err != nil {
		t.Fatalf("DeleteDocument(indivTrashedDoc): %v", err)
	}
	if err := svc.DeleteSpace(ctx, aliceViewer, sp.ID, false); err != nil {
		t.Fatalf("DeleteSpace(soft): %v", err)
	}
	disp.reset()
	if _, err := svc.RestoreSpace(ctx, aliceViewer, sp.ID); err != nil {
		t.Fatalf("RestoreSpace: %v", err)
	}
	jobs = disp.snapshot()
	if len(jobs) != 2 {
		t.Fatalf("expected 2 resumed jobs on RestoreSpace (pendingDoc + embeddingDoc), got %d: %+v", len(jobs), jobs)
	}
	gotIDs := map[string]bool{jobs[0].DocumentID: true, jobs[1].DocumentID: true}
	if !gotIDs[pendingDoc.ID] || !gotIDs[embeddingDoc.ID] || gotIDs[readyDoc.ID] || gotIDs[indivTrashedDoc.ID] {
		t.Fatalf("unexpected resumed doc IDs on RestoreSpace: %+v", jobs)
	}
}

func TestSoftDeletePreservesBacklinksAcrossRepublish(t *testing.T) {
	ctx, orgID, alice, _, _, store, _, svc, _, _, _ := setupSpacesTrashServer(t)

	aliceViewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}
	sp, err := svc.CreateSpace(ctx, aliceViewer, "Backlinks Trash Space", "", spaces.VisibilityOrg)
	if err != nil {
		t.Fatalf("CreateSpace: %v", err)
	}

	targetDoc, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Target Page",
		Content: "# Target Page",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument(target): %v", err)
	}

	linkURL := "/spaces/" + sp.ID + "/doc/" + targetDoc.ID
	sourceDoc, err := svc.CreateMarkdownDocument(ctx, aliceViewer, sp.ID, spaces.CreateMarkdownInput{
		Title:   "Source Page",
		Content: "See [Target Page](" + linkURL + ") for details.",
	})
	if err != nil {
		t.Fatalf("CreateMarkdownDocument(source): %v", err)
	}

	// Verify initial backlink exists.
	links, err := store.ListBacklinks(ctx, orgID, sp.ID, targetDoc.ID)
	if err != nil || len(links) != 1 || links[0].ID != sourceDoc.ID {
		t.Fatalf("expected initial backlink from sourceDoc, got links=%+v err=%v", links, err)
	}

	// Soft-delete targetDoc, then republish sourceDoc keeping the link intact.
	if err := svc.DeleteDocument(ctx, aliceViewer, sp.ID, targetDoc.ID, false); err != nil {
		t.Fatalf("DeleteDocument(target): %v", err)
	}
	v1 := sourceDoc.CurrentVersionNum
	if _, err := svc.SaveMarkdownContent(ctx, aliceViewer, sp.ID, sourceDoc.ID, spaces.SaveMarkdownInput{
		Content:            "Updated copy still linking to [Target Page](" + linkURL + ").",
		ExpectedVersionNum: &v1,
	}); err != nil {
		t.Fatalf("SaveMarkdownContent(source): %v", err)
	}

	// Restore targetDoc -> backlink from sourceDoc must still be intact.
	if _, err := svc.RestoreDocument(ctx, aliceViewer, sp.ID, targetDoc.ID); err != nil {
		t.Fatalf("RestoreDocument(target): %v", err)
	}
	restoredLinks, err := store.ListBacklinks(ctx, orgID, sp.ID, targetDoc.ID)
	if err != nil || len(restoredLinks) != 1 || restoredLinks[0].ID != sourceDoc.ID {
		t.Fatalf("expected preserved backlink after target restore, got links=%+v err=%v", restoredLinks, err)
	}
}

func TestSpaces_TitleSearchExcludesTrashedDocumentsAndSpaces(t *testing.T) {
	ctx, orgID, alice, _, _, store, _, svc, ts, setUser, _ := setupSpacesTrashServer(t)
	setUser(alice)

	createSpace := func(name string) spaces.SpaceSummary {
		resp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces", map[string]any{
			"name":       name,
			"visibility": "org",
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create space %q status=%d body=%s", name, resp.StatusCode, readBody(t, resp))
		}
		defer resp.Body.Close()
		var sp spaces.SpaceSummary
		if err := json.NewDecoder(resp.Body).Decode(&sp); err != nil {
			t.Fatalf("decode space: %v", err)
		}
		return sp
	}
	createDoc := func(spaceID, title, content string) spaces.SpaceDocument {
		resp := doJSON(t, ts.Client(), http.MethodPost, ts.URL+"/api/v1/spaces/"+spaceID+"/documents/markdown", map[string]any{
			"title":   title,
			"content": content,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create doc %q status=%d body=%s", title, resp.StatusCode, readBody(t, resp))
		}
		defer resp.Body.Close()
		var doc spaces.SpaceDocument
		if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
			t.Fatalf("decode doc: %v", err)
		}
		return doc
	}

	sp1 := createSpace("Active Space")
	doc1 := createDoc(sp1.ID, "Unique Trashed Document Title", "# Unique Trashed Document Title\n\nchunk token trash_doc_771.")
	sp2 := createSpace("Trashed Space")
	doc2 := createDoc(sp2.ID, "Unique Trashed Space Title", "# Unique Trashed Space Title\n\nchunk token trash_space_882.")

	viewer := spaces.Viewer{OrgID: orgID, UserID: alice.ID, Email: alice.Email, Role: alice.Role}

	// Both documents are visible to title and chunk search before Trash.
	hasDoc := func(hits []spaces.SearchHit, id string) bool {
		for _, h := range hits {
			if h.DocumentID == id {
				return true
			}
		}
		return false
	}
	preTitle1, err := store.SearchDocumentTitles(ctx, orgID, alice.ID, false, "Unique Trashed Document Title", nil, 10)
	if err != nil {
		t.Fatalf("SearchDocumentTitles active doc: %v", err)
	}
	if !hasDoc(preTitle1, doc1.ID) {
		t.Fatalf("expected active doc %s in title search, got %+v", doc1.ID, preTitle1)
	}
	preTitle2, err := store.SearchDocumentTitles(ctx, orgID, alice.ID, false, "Unique Trashed Space Title", nil, 10)
	if err != nil {
		t.Fatalf("SearchDocumentTitles active space doc: %v", err)
	}
	if !hasDoc(preTitle2, doc2.ID) {
		t.Fatalf("expected doc %s in active space title search, got %+v", doc2.ID, preTitle2)
	}
	preFast1, err := svc.SearchFast(ctx, viewer, "trash_doc_771", nil, 10)
	if err != nil {
		t.Fatalf("SearchFast active chunk: %v", err)
	}
	if !hasDoc(preFast1, doc1.ID) {
		t.Fatalf("expected active doc %s in SearchFast chunk results, got %+v", doc1.ID, preFast1)
	}
	preFast2, err := svc.SearchFast(ctx, viewer, "trash_space_882", nil, 10)
	if err != nil {
		t.Fatalf("SearchFast active space chunk: %v", err)
	}
	if !hasDoc(preFast2, doc2.ID) {
		t.Fatalf("expected doc %s in SearchFast chunk results, got %+v", doc2.ID, preFast2)
	}

	delDoc := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+sp1.ID+"/documents/"+doc1.ID, nil)
	if delDoc.StatusCode != http.StatusOK {
		t.Fatalf("soft delete doc status=%d body=%s", delDoc.StatusCode, readBody(t, delDoc))
	}
	_ = delDoc.Body.Close()
	delSpace := doJSON(t, ts.Client(), http.MethodDelete, ts.URL+"/api/v1/spaces/"+sp2.ID, nil)
	if delSpace.StatusCode != http.StatusOK {
		t.Fatalf("soft delete space status=%d body=%s", delSpace.StatusCode, readBody(t, delSpace))
	}
	_ = delSpace.Body.Close()

	// Title search excludes a trashed document and a document in a trashed Space.
	for _, tc := range []struct {
		query string
		id    string
	}{
		{"Unique Trashed Document Title", doc1.ID},
		{"Unique Trashed Space Title", doc2.ID},
	} {
		hits, err := store.SearchDocumentTitles(ctx, orgID, alice.ID, false, tc.query, nil, 10)
		if err != nil {
			t.Fatalf("SearchDocumentTitles(%q): %v", tc.query, err)
		}
		if hasDoc(hits, tc.id) {
			t.Fatalf("trashed doc %s appeared in title search %q: %+v", tc.id, tc.query, hits)
		}
		fast, err := svc.SearchFast(ctx, viewer, tc.query, nil, 10)
		if err != nil {
			t.Fatalf("SearchFast(%q): %v", tc.query, err)
		}
		if hasDoc(fast, tc.id) {
			t.Fatalf("trashed doc %s appeared in SearchFast title query %q: %+v", tc.id, tc.query, fast)
		}
	}

	// Chunk search stays consistent: both tokens disappear after Trash.
	for _, tc := range []struct {
		query string
		id    string
	}{
		{"trash_doc_771", doc1.ID},
		{"trash_space_882", doc2.ID},
	} {
		res, err := store.Search(ctx, orgID, alice.ID, false, spaces.SearchRequest{
			Query: tc.query,
			Limit: 10,
			Mode:  "fts",
		}, nil, "")
		if err != nil {
			t.Fatalf("store.Search(%q): %v", tc.query, err)
		}
		if hasDoc(res.Hits, tc.id) {
			t.Fatalf("trashed doc %s appeared in chunk search %q: %+v", tc.id, tc.query, res.Hits)
		}
		fast, err := svc.SearchFast(ctx, viewer, tc.query, nil, 10)
		if err != nil {
			t.Fatalf("SearchFast(%q): %v", tc.query, err)
		}
		if hasDoc(fast, tc.id) {
			t.Fatalf("trashed doc %s appeared in SearchFast chunk query %q: %+v", tc.id, tc.query, fast)
		}
	}
}
