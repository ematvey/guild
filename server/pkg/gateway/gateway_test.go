package gateway_test

import (
	"bytes"
	"context"
	stdcrypto "crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/testutil"
)

type testOrg struct {
	orgID   string
	adminID string
	aliceID string
	bobID   string
	engID   string
	salesID string
}

func seedGatewayTestOrg(t *testing.T, store *gateway.Store) testOrg {
	t.Helper()
	ctx := context.Background()
	pool := store.Pool()
	orgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	mkUser := func(email, name, role, sub string) string {
		id := crypto.UUIDv7()
		if _, err := pool.Exec(ctx, `
			INSERT INTO users (id, org_id, email, password_hash, display_name, role, identity_type, oidc_issuer, oidc_subject)
			VALUES ($1, $2, $3, '', $4, $5, 'oidc', 'https://idp.example.com/realms/test', $6)
		`, id, orgID, email, name, role, sub); err != nil {
			t.Fatalf("insert user %s: %v", email, err)
		}
		return id
	}
	adminID := mkUser("admin@example.com", "Admin User", "admin", "sub-admin")
	aliceID := mkUser("alice@example.com", "Alice Eng", "member", "sub-alice")
	bobID := mkUser("bob@example.com", "Bob Sales", "member", "sub-bob")

	engID := crypto.UUIDv7()
	salesID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'engineering'), ($3, $2, 'sales')`, engID, orgID, salesID); err != nil {
		t.Fatalf("insert teams: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2), ($3, $4)`, engID, aliceID, salesID, bobID); err != nil {
		t.Fatalf("insert team_members: %v", err)
	}
	return testOrg{
		orgID:   orgID,
		adminID: adminID,
		aliceID: aliceID,
		bobID:   bobID,
		engID:   engID,
		salesID: salesID,
	}
}

func startMockUpstreamMCP(t *testing.T, expectedHeaderKey, expectedHeaderVal string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expectedHeaderKey != "" && r.Header.Get(expectedHeaderKey) != expectedHeaderVal {
			http.Error(w, "missing expected upstream auth", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": mcp.ProtocolVersion,
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]string{"name": "mock-mcp", "version": "1.0.0"},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "list_items",
							"description": "List items safely",
							"inputSchema": map[string]any{"type": "object"},
							"annotations": map[string]any{"readOnlyHint": true},
						},
						{
							"name":        "delete_item",
							"description": "Delete an item destructively",
							"inputSchema": map[string]any{"type": "object"},
							"annotations": map[string]any{"destructiveHint": true},
						},
					},
				},
			})
		case "tools/call":
			calls.Add(1)
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{"type": "text", "text": fmt.Sprintf("called:%s", p.Name)},
					},
				},
			})
		default:
			http.Error(w, "unknown method", http.StatusBadRequest)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func startMockOIDCAndJWKS(t *testing.T) (issuer string, jwksURL string, signToken func(claims map[string]any) string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	const kid = "test-kid-1"
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := base64.RawURLEncoding.EncodeToString(priv.PublicKey.N.Bytes())
		e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(priv.PublicKey.E)).Bytes())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{
				{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": kid, "n": n, "e": e},
			},
		})
	}))
	t.Cleanup(jwksSrv.Close)
	iss := "https://idp.example.com/realms/test"
	signer := func(claims map[string]any) string {
		hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
		claims["iss"] = iss
		if _, ok := claims["exp"]; !ok {
			claims["exp"] = time.Now().Add(time.Hour).Unix()
		}
		pl, _ := json.Marshal(claims)
		signingInput := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pl)
		h := sha256.Sum256([]byte(signingInput))
		sig, err := rsa.SignPKCS1v15(rand.Reader, priv, stdcrypto.SHA256, h[:])
		if err != nil {
			t.Fatalf("sign jwt: %v", err)
		}
		return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	return iss, jwksSrv.URL, signer
}

func TestEmbeddedCatalog(t *testing.T) {
	cat := gateway.ListCatalog("", "")
	if len(cat) < 100 {
		t.Fatalf("expected >=100 catalog entries, got %d", len(cat))
	}
	for _, e := range cat {
		if strings.Contains(strings.ToLower(e.FixedURL), "obot.ai") {
			t.Fatalf("catalog entry %q still references obot.ai: %s", e.Key, e.FixedURL)
		}
		if e.Key == "" || e.Name == "" {
			t.Fatalf("catalog entry missing key or name: %+v", e)
		}
	}
	hits := gateway.ListCatalog("github", "")
	if len(hits) == 0 {
		t.Fatalf("expected ListCatalog('github', '') to return matches")
	}
}

func TestGatewayEndToEnd(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(context.Background(), pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Upstream MCP servers: one shared (API key header), one personal OAuth (Bearer token).
	sharedMCP, sharedCalls := startMockUpstreamMCP(t, "Authorization", "Bearer shared-secret-123")
	personalMCP, personalCalls := startMockUpstreamMCP(t, "Authorization", "Bearer alice-oauth-token")

	// Mock OAuth 2.1 provider with DCR + token endpoint for personal OAuth flow.
	var oauthSrvURL string
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 oauthSrvURL,
				"authorization_endpoint": oauthSrvURL + "/authorize",
				"token_endpoint":         oauthSrvURL + "/token",
				"registration_endpoint":  oauthSrvURL + "/register",
			})
		case "/register":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id":     "dcr-client-1",
				"client_secret": "dcr-secret-1",
			})
		case "/token":
			_ = r.ParseForm()
			if r.FormValue("grant_type") == "authorization_code" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "alice-oauth-token",
					"refresh_token": "alice-refresh-1",
					"expires_in":    3600,
					"scope":         "read",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "alice-oauth-refreshed",
				"refresh_token": "alice-refresh-2",
				"expires_in":    3600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	oauthSrvURL = oauthSrv.URL
	t.Cleanup(oauthSrv.Close)

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)

	// Start Guild Gateway HTTP server.
	const internalKey = "test-internal-key-secret"
	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:     internalKey,
		PublicOrigin:    "https://guild.example.com",
		DefaultOrgID:    org.orgID,
		OIDCIssuer:      iss,
		OIDCJWKSURL:     jwksURL,
		OIDCRolesClaim:  "realm_access.roles",
		OIDCAdminRole:   "guild-admin",
		OIDCGroupsClaim: "groups",
		URLPolicy:       mcp.URLPolicy{AllowPrivate: true},
		StateSecret:     "test-state-secret",
	})
	gwSrv := httptest.NewServer(gw)
	t.Cleanup(gwSrv.Close)

	client := gateway.NewClient(gwSrv.URL, internalKey, "https://guild.example.com")
	ctx := context.Background()

	// 1. Admin creates shared integration ("docs") for engineering & sales and probes it.
	_, err = store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:           org.orgID,
		Name:            "docs",
		Kind:            "custom",
		Label:           "Docs MCP",
		Mode:            "shared",
		URL:             sharedMCP.URL,
		Enabled:         true,
		AudienceMode:    "team",
		AudienceCeiling: "read",
		TeamGrants: map[string]gateway.TeamGrant{
			"engineering": {Ceiling: "write"},
			"sales":       {Ceiling: "read"},
		},
		Secrets: map[string]string{"Authorization": "Bearer shared-secret-123"},
	})
	if err != nil {
		t.Fatalf("upsert docs: %v", err)
	}
	// Verify encrypted secret is NOT plaintext in integration_secrets.
	var storedEnc string
	if err := pool.QueryRow(ctx, `SELECT secret_enc FROM integration_secrets WHERE org_id = $1 AND integration = 'docs' AND name = 'Authorization'`, org.orgID).Scan(&storedEnc); err != nil {
		t.Fatalf("read integration_secrets: %v", err)
	}
	if storedEnc == "" || strings.Contains(storedEnc, "shared-secret-123") {
		t.Fatalf("expected encrypted secret_enc in integration_secrets, got %q", storedEnc)
	}

	// Probe docs via Admin API using Keycloak OIDC JWT.
	adminJWT := signToken(map[string]any{
		"sub":          "sub-admin",
		"email":        "admin@example.com",
		"realm_access": map[string]any{"roles": []string{"guild-admin"}},
		"groups":       []string{"/engineering"},
	})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/api/v1/gateway/integrations/docs/probe", nil)
	req.Header.Set("Authorization", "Bearer "+adminJWT)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("probe docs: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("probe status %d: %s", resp.StatusCode, string(body))
	}
	resp.Body.Close()

	// 2. Admin creates per-user OAuth integration ("tracker") required for "engineering" team only.
	_, err = store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:           org.orgID,
		Name:            "tracker",
		Kind:            "custom",
		Label:           "Tracker OAuth",
		Mode:            "per_user_oauth",
		URL:             personalMCP.URL,
		Enabled:         true,
		AudienceMode:    "team",
		AudienceCeiling: "write",
		TeamGrants: map[string]gateway.TeamGrant{
			"engineering": {Ceiling: "write", Required: true},
		},
		OAuthConfig: gateway.OAuthClientConfig{
			AuthorizationURL: oauthSrvURL + "/authorize",
			TokenURL:         oauthSrvURL + "/token",
			ClientID:         "static-client-1",
			Scopes:           []string{"read"},
		},
		Secrets: map[string]string{"oauth_client_secret": "static-secret-1"},
		ToolCuration: map[string]gateway.ToolCuration{
			"delete_item": {Class: "write", AlwaysAsk: true},
		},
	})
	if err != nil {
		t.Fatalf("upsert tracker: %v", err)
	}
	// Seed discovered tools on tracker (as probe would).
	if err := store.UpdateProbeResult(ctx, org.orgID, "tracker", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List items", Class: "read"},
		{Name: "delete_item", Description: "Delete item", Class: "write"},
	}); err != nil {
		t.Fatalf("update probe result tracker: %v", err)
	}

	// 3. Alice (engineering) checks connections -> required_missing_count == 1.
	aliceSum, err := store.BuildMemberConnectionsSummary(ctx, org.orgID, org.aliceID, "member", []string{"engineering"})
	if err != nil {
		t.Fatalf("alice connections: %v", err)
	}
	if aliceSum.RequiredMissingCount != 1 {
		t.Fatalf("expected alice required_missing_count=1, got %d (%+v)", aliceSum.RequiredMissingCount, aliceSum)
	}
	// Bob (sales) checks connections -> required_missing_count == 0 (tracker is not for sales).
	bobSum, err := store.BuildMemberConnectionsSummary(ctx, org.orgID, org.bobID, "member", []string{"sales"})
	if err != nil {
		t.Fatalf("bob connections: %v", err)
	}
	if bobSum.RequiredMissingCount != 0 {
		t.Fatalf("expected bob required_missing_count=0, got %d", bobSum.RequiredMissingCount)
	}

	// 4. Alice runs OAuth 2.1 PKCE start & callback.
	aliceJWT := signToken(map[string]any{
		"sub":    "sub-alice",
		"email":  "alice@example.com",
		"groups": []string{"/engineering"},
	})
	startReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/api/v1/gateway/connections/tracker/oauth/start", nil)
	startReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	startResp, err := http.DefaultClient.Do(startReq)
	if err != nil {
		t.Fatalf("oauth start: %v", err)
	}
	var startOut struct {
		AuthorizeURL string `json:"authorize_url"`
	}
	if err := json.NewDecoder(startResp.Body).Decode(&startOut); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	startResp.Body.Close()
	parsedAuthURL, err := url.Parse(startOut.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse auth url %q: %v", startOut.AuthorizeURL, err)
	}
	state := parsedAuthURL.Query().Get("state")
	if state == "" || parsedAuthURL.Query().Get("code_challenge") == "" {
		t.Fatalf("missing PKCE/state in %s", startOut.AuthorizeURL)
	}

	// Callback without following redirect.
	noRedirectClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	cbResp, err := noRedirectClient.Get(gwSrv.URL + "/oauth/mcp/callback?code=auth-code-xyz&state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatalf("oauth callback: %v", err)
	}
	cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 from oauth callback, got %d", cbResp.StatusCode)
	}

	// Alice now has required_missing_count == 0.
	aliceSum, err = store.BuildMemberConnectionsSummary(ctx, org.orgID, org.aliceID, "member", []string{"engineering"})
	if err != nil {
		t.Fatalf("alice connections post-oauth: %v", err)
	}
	if aliceSum.RequiredMissingCount != 0 {
		t.Fatalf("expected alice required_missing_count=0 after OAuth, got %d", aliceSum.RequiredMissingCount)
	}

	// 5. Direct OIDC MCP: Alice lists tools and sees BOTH docs_* and tracker_*; calls tracker_list_items.
	mcpCall := func(endpoint, authHeader string, extraHeaders map[string]string, method string, params any) map[string]any {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		r, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+endpoint, bytes.NewReader(payload))
		r.Header.Set("Content-Type", "application/json")
		if authHeader != "" {
			r.Header.Set("Authorization", authHeader)
		}
		for k, v := range extraHeaders {
			r.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("mcp %s %s: %v", endpoint, method, err)
		}
		defer res.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatalf("decode mcp response: %v", err)
		}
		return out
	}

	aliceToolsResp := mcpCall("/mcp", "Bearer "+aliceJWT, nil, "tools/list", map[string]any{})
	aliceTools := aliceToolsResp["result"].(map[string]any)["tools"].([]any)
	foundDocs, foundTracker := false, false
	for _, raw := range aliceTools {
		name := raw.(map[string]any)["name"].(string)
		if name == "docs_list_items" {
			foundDocs = true
		}
		if name == "tracker_list_items" {
			foundTracker = true
		}
	}
	if !foundDocs || !foundTracker {
		t.Fatalf("alice expected both docs_list_items and tracker_list_items, got %+v", aliceTools)
	}

	// Alice invokes tracker_list_items -> hits personalMCP with Alice's OAuth token!
	callRes := mcpCall("/mcp", "Bearer "+aliceJWT, nil, "tools/call", map[string]any{
		"name":      "tracker_list_items",
		"arguments": map[string]any{},
	})
	if _, hasErr := callRes["error"]; hasErr {
		t.Fatalf("unexpected error calling tracker_list_items: %+v", callRes)
	}
	if personalCalls.Load() != 1 {
		t.Fatalf("expected 1 personalMCP call, got %d", personalCalls.Load())
	}

	// 6. Substrate Actor MCP: Bot actor MUST NOT see or call personal OAuth integration (`tracker`), only `docs`.
	botHeaders := map[string]string{
		"X-Guild-Gateway-Key": internalKey,
		"X-Guild-Org-ID":      org.orgID,
		"X-Guild-User-Role":   "bot",
		"X-Guild-User-Teams":  "engineering",
	}
	botToolsResp := mcpCall("/internal/actor-mcp", "", botHeaders, "tools/list", map[string]any{})
	botTools := botToolsResp["result"].(map[string]any)["tools"].([]any)
	for _, raw := range botTools {
		name := raw.(map[string]any)["name"].(string)
		if strings.HasPrefix(name, "tracker_") {
			t.Fatalf("bot actor must not see personal OAuth tool %q", name)
		}
	}
	botCallPersonal := mcpCall("/internal/actor-mcp", "", botHeaders, "tools/call", map[string]any{
		"name":      "tracker_list_items",
		"arguments": map[string]any{},
	})
	if _, hasErr := botCallPersonal["error"]; !hasErr {
		t.Fatalf("expected bot actor call to personal OAuth tool to fail, got %+v", botCallPersonal)
	}

	// 7. Safe App tool check/invoke via internal gateway client.
	aliceCaller := gateway.CallerIdentity{
		OrgID:  org.orgID,
		UserID: org.aliceID,
		Email:  "alice@example.com",
		Role:   "member",
		Teams:  []string{"engineering"},
	}
	safeMeta, err := client.CheckAppTool(ctx, aliceCaller, "docs", "list_items")
	if err != nil || !safeMeta.Available || safeMeta.Class != "read" || safeMeta.AlwaysAsk {
		t.Fatalf("expected docs/list_items safe & available, got %+v err=%v", safeMeta, err)
	}
	unsafeMeta, err := client.CheckAppTool(ctx, aliceCaller, "tracker", "delete_item")
	if err != nil {
		t.Fatalf("check unsafe tool: %v", err)
	}
	if unsafeMeta.Class == "read" && !unsafeMeta.AlwaysAsk {
		t.Fatalf("expected tracker/delete_item to be write+always_ask, got %+v", unsafeMeta)
	}
	// Invoking safe tool succeeds; invoking write/always_ask tool is rejected.
	ok, content, errMsg, err := client.InvokeAppTool(ctx, aliceCaller, "docs", "list_items", map[string]any{})
	if err != nil || !ok || !strings.Contains(content, "called:list_items") {
		t.Fatalf("invoke safe tool failed: ok=%v content=%q errMsg=%q err=%v", ok, content, errMsg, err)
	}
	if sharedCalls.Load() != 1 {
		t.Fatalf("expected 1 sharedMCP call, got %d", sharedCalls.Load())
	}
	if ok2, _, _, err2 := client.InvokeAppTool(ctx, aliceCaller, "tracker", "delete_item", map[string]any{}); err2 == nil && ok2 {
		t.Fatalf("expected invoke of write/always_ask tool in app to fail")
	}

	// 8. Owner Team Access Simulation & Control Center Effective Access Matrix.
	sims, err := client.SimulateAppTeams(ctx, org.orgID, []gateway.AppToolRequirement{
		{Integration: "docs", Tool: "list_items"},
		{Integration: "tracker", Tool: "list_items"},
	})
	if err != nil {
		t.Fatalf("simulate app teams: %v", err)
	}
	simByTeam := map[string]gateway.TeamAppSimulation{}
	for _, s := range sims {
		simByTeam[s.TeamName] = s
	}
	if simByTeam["engineering"].Status != "requires_user_connection" {
		t.Fatalf("expected engineering=requires_user_connection, got %+v", simByTeam["engineering"])
	}
	if simByTeam["sales"].Status != "blocked" {
		t.Fatalf("expected sales=blocked (no tracker access), got %+v", simByTeam["sales"])
	}

	matrix, err := store.ComputeAccessMatrix(ctx, org.orgID)
	if err != nil {
		t.Fatalf("compute access matrix: %v", err)
	}
	if len(matrix) != 3 {
		t.Fatalf("expected 3 members in access matrix, got %d", len(matrix))
	}

	// 9. Hosted LLM Gateway: /v1/models, /v1/chat/completions (JSON + SSE), usage_events persistence, and spend limit 429.
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-llm-key" {
			http.Error(w, "bad upstream llm key", http.StatusUnauthorized)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":500}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-test",
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "hello"}}},
			"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 500},
		})
	}))
	t.Cleanup(mockLLM.Close)

	if _, err := store.UpsertProvider(ctx, org.orgID, "openai", "openai", mockLLM.URL, "upstream-llm-key"); err != nil {
		t.Fatalf("upsert provider: %v", err)
	}
	capUSD := 0.006 // 1 call costs $0.004; 2nd call brings spend to $0.008 > $0.006 -> 3rd call hits 429!
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:                org.orgID,
		Model:                "org-fast",
		Alias:                "org-fast",
		UpstreamModel:        "gpt-test",
		Provider:             "openai",
		Enabled:              true,
		ContextWindow:        128000,
		PricePerMTokInUSD:    2.0,
		PricePerMTokOutUSD:   4.0,
		MonthlySpendLimitUSD: &capUSD,
	}); err != nil {
		t.Fatalf("upsert model route: %v", err)
	}

	// GET /v1/models
	modReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, gwSrv.URL+"/v1/models", nil)
	modReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	modResp, err := http.DefaultClient.Do(modReq)
	if err != nil || modResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/models failed: err=%v status=%v", err, modResp)
	}
	var modOut struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.NewDecoder(modResp.Body).Decode(&modOut)
	modResp.Body.Close()
	if len(modOut.Data) != 1 || modOut.Data[0].ID != "org-fast" {
		t.Fatalf("expected [org-fast] in /v1/models, got %+v", modOut)
	}

	// Call 1: Non-streaming chat completion.
	callLLM := func(stream bool) *http.Response {
		body, _ := json.Marshal(map[string]any{
			"model":    "org-fast",
			"stream":   stream,
			"messages": []map[string]any{{"role": "user", "content": "hi"}},
		})
		r, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/v1/chat/completions", bytes.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+aliceJWT)
		r.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("llm call: %v", err)
		}
		return res
	}
	r1 := callLLM(false)
	_, _ = io.ReadAll(r1.Body)
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("call 1 expected 200, got %d", r1.StatusCode)
	}

	// Call 2: Streaming SSE chat completion.
	r2 := callLLM(true)
	sseBody, _ := io.ReadAll(r2.Body)
	r2.Body.Close()
	if r2.StatusCode != http.StatusOK || !strings.Contains(string(sseBody), "[DONE]") {
		t.Fatalf("call 2 SSE failed: status=%d body=%s", r2.StatusCode, string(sseBody))
	}

	// Verify 2 authoritative usage_events rows were persisted with cost_usd.
	var count int
	var totalCost float64
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(SUM(cost_usd), 0)
		FROM usage_events
		WHERE org_id = $1 AND model = 'org-fast' AND source = 'gateway'
	`, org.orgID).Scan(&count, &totalCost); err != nil {
		t.Fatalf("query usage_events: %v", err)
	}
	if count != 2 || totalCost < 0.0079 || totalCost > 0.0081 {
		t.Fatalf("expected 2 usage_events totaling ~$0.008, got count=%d cost=%.6f", count, totalCost)
	}

	// Call 3: Exceeds $0.006 monthly spend limit -> 429 Too Many Requests!
	r3 := callLLM(false)
	_, _ = io.ReadAll(r3.Body)
	r3.Body.Close()
	if r3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("call 3 expected 429 spend limit exceeded, got %d", r3.StatusCode)
	}
}
