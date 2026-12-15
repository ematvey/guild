package httpapi_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"guild.dev/server/pkg/config"
	guildcrypto "guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/substrate/subtest"
	"guild.dev/server/pkg/testutil"
)

type stubHeadlessHarness struct {
	harnesspb.UnimplementedHarnessServiceServer
}

func (s *stubHeadlessHarness) GetCapabilities(_ context.Context, _ *harnesspb.GetCapabilitiesRequest) (*harnesspb.CapabilitiesResponse, error) {
	return &harnesspb.CapabilitiesResponse{
		HarnessId:           "guild-general",
		HarnessVersion:      "0.9.0",
		ContextWindowTokens: 128000,
	}, nil
}

func (s *stubHeadlessHarness) ConfigureSession(_ context.Context, _ *harnesspb.ConfigureSessionRequest) (*harnesspb.ConfigureSessionResponse, error) {
	return &harnesspb.ConfigureSessionResponse{Ok: true}, nil
}

func (s *stubHeadlessHarness) RunTurn(stream harnesspb.HarnessService_RunTurnServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	st := first.GetStartTurn()
	return stream.Send(&harnesspb.ServerFrame{
		Seq:    1,
		TurnId: st.GetTurnId(),
		Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
				FinalText: "headless ok",
			},
		},
	})
}

func startTestOIDCProvider(t *testing.T) (issuer string, verifier *gateway.JWKSVerifier, sign func(claims map[string]any) string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	const kid = "headless-test-key-1"
	jwksBody, _ := json.Marshal(map[string]any{
		"keys": []map[string]any{{
			"kty": "RSA",
			"alg": "RS256",
			"use": "sig",
			"kid": kid,
			"n":   base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.PublicKey.E)).Bytes()),
		}},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(jwksBody)
	}))
	t.Cleanup(srv.Close)

	iss := srv.URL
	verifier = gateway.NewJWKSVerifier(iss, srv.URL+"/jwks")
	sign = func(claims map[string]any) string {
		t.Helper()
		merged := map[string]any{
			"iss": iss,
			"exp": time.Now().Add(time.Hour).Unix(),
			"iat": time.Now().Unix(),
		}
		for k, v := range claims {
			merged[k] = v
		}
		hdrBytes, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
		payBytes, _ := json.Marshal(merged)
		signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." + base64.RawURLEncoding.EncodeToString(payBytes)
		digest := sha256.Sum256([]byte(signingInput))
		sig, serr := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
		if serr != nil {
			t.Fatalf("rsa.SignPKCS1v15: %v", serr)
		}
		return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	return iss, verifier, sign
}

func TestHeadlessRunsAuthSessionAPIKeyAndOIDC(t *testing.T) {
	ctx := context.Background()
	pool, connStr := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	iss, oidcVerifier, signJWT := startTestOIDCProvider(t)
	masterKeyHex, _ := guildcrypto.RandomToken()
	masterKey, _ := guildcrypto.MasterKeyBytes(masterKeyHex)

	mockSub := subtest.NewMockManager()
	mockSub.SetDefaultHarness(&stubHeadlessHarness{})
	if err := mockSub.EnsureAtespace(ctx, "guild"); err != nil {
		t.Fatalf("EnsureAtespace: %v", err)
	}
	cfg := &config.Config{
		DatabaseURL: connStr,
		DevMode:     true,
		OrgName:     "Example Org",
		OIDC: &config.OIDCConfig{
			Issuer:     iss,
			ClientID:   "guild-headless",
			RolesClaim: "roles",
			AdminRole:  "guild-admin",
		},
		Substrate: config.SubstrateConfig{
			Atespace:            "guild",
			DefaultGeneralImage: "registry.example.com/guild/harness-general@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		},
	}

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "test", Commit: "abc"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithSubstrateManager(mockSub),
		httpapi.WithOIDCJWKSVerifier(oidcVerifier),
	)
	t.Cleanup(func() { app.Close(context.Background()) })

	srv := httptest.NewServer(app)
	t.Cleanup(srv.Close)

	// Seed org, bound OIDC user Alice, browser session, personal API key, and default harness/profile.
	orgID := guildcrypto.UUIDv7()
	aliceID := guildcrypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1::uuid, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, role, identity_type, display_name, oidc_issuer, oidc_subject, oidc_roles)
		VALUES ($1::uuid, $2::uuid, 'alice@example.com', '', 'member', 'oidc', 'Alice', $3, 'sub-alice-headless', ARRAY['eng'])
	`, aliceID, orgID, iss); err != nil {
		t.Fatalf("insert alice: %v", err)
	}
	hRow, err := app.RuntimeStore.UpsertHarness(ctx, runtime.HarnessRow{
		Slug:       "general",
		Label:      "Guild General",
		ImageRef:   cfg.Substrate.DefaultGeneralImage,
		WorkerPool: runtime.DefaultWorkerPool,
		Builtin:    true,
		Enabled:    true,
	})
	if err != nil {
		t.Fatalf("UpsertHarness: %v", err)
	}
	if _, err := app.RuntimeStore.EnsureDefaultProfile(ctx, orgID, runtime.ProfileRow{
		Slug:             "default",
		Label:            "Default",
		HarnessID:        hRow.ID,
		ModelRoute:       "gpt-5",
		AvailableInWork:  true,
		IsDefaultThread:  true,
		IsDefaultRoutine: true,
	}); err != nil {
		t.Fatalf("EnsureDefaultProfile: %v", err)
	}

	// Browser session token for Alice.
	sessTok, err := app.Auth.Store().CreateSessionForCredential(ctx, aliceID, 0)
	if err != nil {
		t.Fatalf("CreateSessionForCredential: %v", err)
	}
	// Personal API key for Alice.
	apiKeyRow, rawAPIKey, err := app.Auth.Store().CreateAPIKey(ctx, orgID, aliceID, "ci-key", &aliceID, nil)
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	createAndFetchRun := func(authHeader string) (createStatus int, getStatus int, runID string) {
		t.Helper()
		body := bytes.NewBufferString(`{"input":{"text":"ping headless"}}`)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1/runs", body)
		req.Header.Set("Content-Type", "application/json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /api/v1/runs: %v", err)
		}
		defer resp.Body.Close()
		createStatus = resp.StatusCode
		if createStatus != http.StatusCreated {
			return createStatus, 0, ""
		}
		var created struct {
			RunID string `json:"run_id"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
			t.Fatalf("decode create response: %v", err)
		}
		runID = created.RunID

		getReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/runs/"+runID, nil)
		if authHeader != "" {
			getReq.Header.Set("Authorization", authHeader)
		}
		getResp, err := http.DefaultClient.Do(getReq)
		if err != nil {
			t.Fatalf("GET /api/v1/runs/%s: %v", runID, err)
		}
		defer getResp.Body.Close()
		return createStatus, getResp.StatusCode, runID
	}

	// 1. Unauthenticated / invalid bearer token rejected with 401.
	if st, _, _ := createAndFetchRun(""); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 without credentials, got %d", st)
	}
	if st, _, _ := createAndFetchRun("Bearer gk_invalid_nonexistent"); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid API key, got %d", st)
	}

	// 2. Browser session token succeeds on POST /api/v1/runs and GET /api/v1/runs/{id}.
	if cst, gst, rid := createAndFetchRun("Bearer " + sessTok); cst != http.StatusCreated || gst != http.StatusOK || rid == "" {
		t.Fatalf("expected session auth 201/200, got %d/%d run=%q", cst, gst, rid)
	}

	// 3. Guild personal API key succeeds on POST /api/v1/runs and GET /api/v1/runs/{id}, then fails after revocation.
	if cst, gst, rid := createAndFetchRun("Bearer " + rawAPIKey); cst != http.StatusCreated || gst != http.StatusOK || rid == "" {
		t.Fatalf("expected API key auth 201/200, got %d/%d run=%q", cst, gst, rid)
	}
	if err := app.Auth.Store().RevokeUserAPIKey(ctx, aliceID, apiKeyRow.ID); err != nil {
		t.Fatalf("RevokeUserAPIKey: %v", err)
	}
	if st, _, _ := createAndFetchRun("Bearer " + rawAPIKey); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked API key, got %d", st)
	}

	// 4. Direct OIDC human JWT bound by (oidc_issuer, oidc_subject) succeeds; unbound subject rejected with 401.
	aliceJWT := signJWT(map[string]any{
		"sub":   "sub-alice-headless",
		"email": "alice@example.com",
		"roles": []string{"eng"},
	})
	if cst, gst, rid := createAndFetchRun("Bearer " + aliceJWT); cst != http.StatusCreated || gst != http.StatusOK || rid == "" {
		t.Fatalf("expected bound human OIDC JWT 201/200, got %d/%d run=%q", cst, gst, rid)
	}
	unboundJWT := signJWT(map[string]any{
		"sub":   "sub-unbound-attacker",
		"email": "alice@example.com",
		"roles": []string{"eng"},
	})
	if st, _, _ := createAndFetchRun("Bearer " + unboundJWT); st != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unbound OIDC subject with matching email, got %d", st)
	}

	// 5. Direct Keycloak client_credentials workload JWT succeeds on POST /api/v1/runs and GET /api/v1/runs/{id}.
	workloadJWT := signJWT(map[string]any{
		"sub":                "sa-sub-ci-runner",
		"client_id":          "ci-runner",
		"preferred_username": "service-account-ci-runner",
		"roles":              []string{"ci-runner"},
	})
	if cst, gst, rid := createAndFetchRun("Bearer " + workloadJWT); cst != http.StatusCreated || gst != http.StatusOK || rid == "" {
		t.Fatalf("expected workload OIDC JWT 201/200, got %d/%d run=%q", cst, gst, rid)
	}

	// 6. Organization API key created by Alice gets its own isolated workload identity:
	//    cannot access Alice's private threads or runs, while succeeding on its own runs.
	aliceChat, err := app.ThreadsStore.CreateChat(ctx, orgID, aliceID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(alice): %v", err)
	}
	_, _, aliceRunID := createAndFetchRun("Bearer " + sessTok)
	if aliceRunID == "" {
		t.Fatal("expected Alice run ID")
	}

	_, rawOrgKey, err := app.Auth.Store().CreateAPIKey(ctx, orgID, aliceID, "org-automation-key", nil, nil)
	if err != nil {
		t.Fatalf("CreateAPIKey(org): %v", err)
	}
	orgAuth := "Bearer " + rawOrgKey

	// 6a. Org key CANNOT submit a run into Alice's private thread.
	privReqBody, _ := json.Marshal(map[string]any{
		"thread_id": aliceChat.ID,
		"input":     map[string]any{"text": "hijack private thread"},
	})
	privReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1/runs", bytes.NewReader(privReqBody))
	privReq.Header.Set("Content-Type", "application/json")
	privReq.Header.Set("Authorization", orgAuth)
	privResp, err := http.DefaultClient.Do(privReq)
	if err != nil {
		t.Fatalf("POST /api/v1/runs with private thread: %v", err)
	}
	_ = privResp.Body.Close()
	if privResp.StatusCode != http.StatusNotFound && privResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected org API key targeting creator's private thread to be rejected (403/404), got %d", privResp.StatusCode)
	}

	// 6b. Org key CANNOT read, stream, steer, or cancel Alice's private run.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/runs/" + aliceRunID, ""},
		{http.MethodGet, "/api/v1/runs/" + aliceRunID + "/events", ""},
		{http.MethodPost, "/api/v1/runs/" + aliceRunID + "/steer", `{"text":"hijack"}`},
		{http.MethodPost, "/api/v1/runs/" + aliceRunID + "/cancel", `{}`},
	} {
		var bodyReader *bytes.Reader
		if tc.body != "" {
			bodyReader = bytes.NewReader([]byte(tc.body))
		} else {
			bodyReader = bytes.NewReader(nil)
		}
		req, _ := http.NewRequestWithContext(ctx, tc.method, srv.URL+tc.path, bodyReader)
		req.Header.Set("Authorization", orgAuth)
		if tc.body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected org API key %s %s on creator's run to be rejected (403/404), got %d", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 6c. Org key succeeds on its own isolated headless run, owned by a distinct workload user (not Alice).
	cst, gst, orgRunID := createAndFetchRun(orgAuth)
	if cst != http.StatusCreated || gst != http.StatusOK || orgRunID == "" {
		t.Fatalf("expected org API key own run 201/200, got %d/%d run=%q", cst, gst, orgRunID)
	}
	var orgRunOwnerID string
	if err := pool.QueryRow(ctx, `SELECT user_id::text FROM turn_commands WHERE id = $1::uuid`, orgRunID).Scan(&orgRunOwnerID); err != nil {
		t.Fatalf("query org run owner: %v", err)
	}
	if orgRunOwnerID == aliceID {
		t.Fatalf("expected org API key run owner to be isolated workload user, got creator aliceID %s", aliceID)
	}
}
