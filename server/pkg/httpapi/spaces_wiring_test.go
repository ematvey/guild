package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"guild.dev/server/pkg/config"
	guildcrypto "guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func TestSpacesRoutesLargeUploadAndPreviewLink(t *testing.T) {
	ctx := context.Background()
	pool, connStr := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	masterKeyHex, _ := guildcrypto.RandomToken()
	masterKey, _ := guildcrypto.MasterKeyBytes(masterKeyHex)
	cfg := &config.Config{
		DatabaseURL: connStr,
		DevMode:     true,
		JWTSecret:   "test-jwt-secret-spaces-wiring",
		OrgName:     "Example Org",
	}

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "test", Commit: "abc"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
	)
	t.Cleanup(func() { app.Close(context.Background()) })

	srv := httptest.NewServer(app)
	t.Cleanup(srv.Close)

	orgID := guildcrypto.UUIDv7()
	aliceID := guildcrypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1::uuid, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1::uuid, $2::uuid, 'alice@example.com', '', 'member', 'Alice')
	`, aliceID, orgID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO org_space_settings (org_id, creation_policy)
		VALUES ($1::uuid, 'members')
	`, orgID); err != nil {
		t.Fatalf("insert org_space_settings: %v", err)
	}
	sessToken, err := app.Auth.Store().CreateSessionForCredential(ctx, aliceID, 0)
	if err != nil {
		t.Fatalf("CreateSessionForCredential: %v", err)
	}

	// 1. Create a Space via the Work surface.
	createReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/work/spaces",
		strings.NewReader(`{"name":"Specs","description":"Technical specs","visibility":"org"}`))
	createReq.Header.Set("Authorization", "Bearer "+sessToken)
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := http.DefaultClient.Do(createReq)
	if err != nil {
		t.Fatalf("POST /api/v1/work/spaces: %v", err)
	}
	defer createResp.Body.Close()
	if createResp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(createResp.Body)
		t.Fatalf("create space status=%d body=%s", createResp.StatusCode, string(b))
	}
	var createdSpace struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(createResp.Body).Decode(&createdSpace); err != nil || createdSpace.ID == "" {
		t.Fatalf("decode created space: %v", err)
	}

	// 2. Upload a >2 MiB text document to verify bodyLimitMiddleware exempts space uploads.
	largePayload := bytes.Repeat([]byte("Guild RAG space content line.\n"), 80*1024) // ~2.4 MiB
	uploadReq, _ := http.NewRequest(http.MethodPost,
		srv.URL+"/api/v1/work/spaces/"+createdSpace.ID+"/documents?filename=large.txt&content_type=text/plain",
		bytes.NewReader(largePayload))
	uploadReq.Header.Set("Authorization", "Bearer "+sessToken)
	uploadReq.Header.Set("Content-Type", "text/plain")
	uploadResp, err := http.DefaultClient.Do(uploadReq)
	if err != nil {
		t.Fatalf("POST large document: %v", err)
	}
	defer uploadResp.Body.Close()
	if uploadResp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(uploadResp.Body)
		t.Fatalf("upload large doc status=%d body=%s", uploadResp.StatusCode, string(b))
	}
	var uploadedDoc struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(uploadResp.Body).Decode(&uploadedDoc); err != nil || uploadedDoc.ID == "" {
		t.Fatalf("decode uploaded doc: %v", err)
	}

	// 3. Mint a signed preview link via GET /api/v1/work/preview_link?kind=space_doc&id=...
	previewReq, _ := http.NewRequest(http.MethodGet,
		srv.URL+"/api/v1/work/preview_link?kind=space_doc&id="+uploadedDoc.ID, nil)
	previewReq.Header.Set("Authorization", "Bearer "+sessToken)
	previewResp, err := http.DefaultClient.Do(previewReq)
	if err != nil {
		t.Fatalf("GET preview_link: %v", err)
	}
	defer previewResp.Body.Close()
	if previewResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(previewResp.Body)
		t.Fatalf("preview_link status=%d body=%s", previewResp.StatusCode, string(b))
	}
	var linkBody struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(previewResp.Body).Decode(&linkBody); err != nil {
		t.Fatalf("decode preview_link: %v", err)
	}
	wantPrefix := "/api/v1/space_documents/" + uploadedDoc.ID + "/original?inline=1&token="
	if !strings.HasPrefix(linkBody.Path, wantPrefix) {
		t.Fatalf("preview_link path = %q, want prefix %q", linkBody.Path, wantPrefix)
	}

	// 4. Fetch the signed preview URL without cookies/bearer token and verify body matches.
	dlResp, err := http.Get(srv.URL + linkBody.Path)
	if err != nil {
		t.Fatalf("GET signed original: %v", err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(dlResp.Body)
		t.Fatalf("signed original status=%d body=%s", dlResp.StatusCode, string(b))
	}
	gotBytes, err := io.ReadAll(dlResp.Body)
	if err != nil {
		t.Fatalf("read signed original: %v", err)
	}
	if !bytes.Equal(gotBytes, largePayload) {
		t.Fatalf("downloaded bytes length=%d want=%d", len(gotBytes), len(largePayload))
	}
}
