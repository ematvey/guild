package integration_test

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
	"math/big"
	"net"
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
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

// startMockJWKS starts an RSA-256 JWKS server and returns (issuer, jwksURL, signToken)
// for signing Direct OIDC Bearer JWTs verified by guild-gateway.
func startMockJWKS(t *testing.T, issuer string) (string, string, func(claims map[string]any) string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	const kid = "gw-int-kid-1"
	jwksSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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

	if issuer == "" {
		issuer = "https://idp.example.com/realms/guild-test"
	}
	signer := func(claims map[string]any) string {
		hdr, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
		cp := make(map[string]any, len(claims)+2)
		for k, v := range claims {
			cp[k] = v
		}
		cp["iss"] = issuer
		if _, ok := cp["exp"]; !ok {
			cp["exp"] = time.Now().Add(time.Hour).Unix()
		}
		pl, _ := json.Marshal(cp)
		signingInput := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pl)
		h := sha256.Sum256([]byte(signingInput))
		sig, err := rsa.SignPKCS1v15(rand.Reader, priv, stdcrypto.SHA256, h[:])
		if err != nil {
			t.Fatalf("sign rs256 jwt: %v", err)
		}
		return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	return issuer, jwksSrv.URL, signer
}

// startMockGitLabMCP starts a mock upstream MCP server with read/write/admin tools.
// When oauthIssuerURL is non-empty, unauthenticated requests return HTTP 401 with
// RFC 9728 protected-resource metadata for OAuth 2.1 DCR discovery.
func startMockGitLabMCP(
	t *testing.T,
	expectedAuth string,
	tag string,
	oauthIssuerURL string,
) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/.well-known/oauth-protected-resource") && oauthIssuerURL != "" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              srvURL,
				"authorization_servers": []string{oauthIssuerURL},
				"scopes_supported":      []string{"api"},
			})
			return
		}
		if expectedAuth != "" && r.Header.Get("Authorization") != expectedAuth {
			if oauthIssuerURL != "" {
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource", scope="api"`, srvURL))
			}
			http.Error(w, "unauthorized for "+tag, http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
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
					"serverInfo":      map[string]string{"name": "mock-gitlab-" + tag, "version": "1.0.0"},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "list_projects",
							"description": "List GitLab projects",
							"inputSchema": map[string]any{"type": "object"},
							"annotations": map[string]any{"readOnlyHint": true},
						},
						{
							"name":        "create_issue",
							"description": "Create a GitLab issue",
							"inputSchema": map[string]any{"type": "object"},
						},
						{
							"name":        "delete_project",
							"description": "Delete a GitLab project",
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
						{"type": "text", "text": tag + ":" + p.Name},
					},
				},
			})
		default:
			http.Error(w, "unknown method", http.StatusBadRequest)
		}
	}))
	srvURL = srv.URL
	t.Cleanup(srv.Close)
	return srv, &calls
}

// startMockOAuth21DCR starts a mock OAuth 2.1 authorization server supporting RFC 8414 metadata,
// Dynamic Client Registration (/register), S256 PKCE, and token exchange (/token).
func startMockOAuth21DCR(t *testing.T, issuedAccessToken string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var registrations atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                                srvURL,
				"authorization_endpoint":                srvURL + "/authorize",
				"token_endpoint":                        srvURL + "/token",
				"registration_endpoint":                 srvURL + "/register",
				"code_challenge_methods_supported":      []string{"S256"},
				"response_types_supported":              []string{"code"},
				"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
				"token_endpoint_auth_methods_supported": []string{"none"},
			})
		case "/register":
			registrations.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id":     "dcr-gitlab-client",
				"client_secret": "dcr-gitlab-secret",
			})
		case "/token":
			_ = r.ParseForm()
			if r.FormValue("grant_type") == "authorization_code" && r.FormValue("code_verifier") == "" {
				http.Error(w, "missing code_verifier", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  issuedAccessToken,
				"refresh_token": "dcr-refresh-token-1",
				"token_type":    "Bearer",
				"expires_in":    3600,
				"scope":         "api",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	srvURL = srv.URL
	t.Cleanup(srv.Close)
	return srv, &registrations
}

func doJSONWithHeaders(
	t *testing.T,
	method, targetURL, token string,
	extraHeaders map[string]string,
	body any,
) (int, map[string]any, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, targetURL, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, targetURL, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out, string(raw)
}

func postMCPJSONRPC(
	t *testing.T,
	targetURL, bearer string,
	extraHeaders map[string]string,
	method string,
	params any,
) (int, map[string]any, string) {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	}
	return doJSONWithHeaders(t, http.MethodPost, targetURL, bearer, extraHeaders, payload)
}

func TestGatewayServerEndToEndIntegration(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	masterKey, err := crypto.MasterKeyBytes(testMasterKeyHex)
	if err != nil {
		t.Fatalf("MasterKeyBytes: %v", err)
	}

	// Mock upstream OAuth 2.1 DCR server and 3 distinct GitLab MCP servers (basic, extended, personal).
	const (
		basicToken    = "gitlab-basic-secret"
		extendedToken = "gitlab-extended-secret"
		personalToken = "gitlab-alice-dcr-access-token"
	)
	oauthSrv, dcrRegistrations := startMockOAuth21DCR(t, personalToken)
	basicMCP, basicCalls := startMockGitLabMCP(t, "Bearer "+basicToken, "basic", "")
	extendedMCP, extendedCalls := startMockGitLabMCP(t, "Bearer "+extendedToken, "extended", "")
	personalMCP, personalCalls := startMockGitLabMCP(t, "Bearer "+personalToken, "personal", oauthSrv.URL)

	// Mock OIDC server for guild-server browser login + RS256 JWKS server for Direct OIDC JWTs on /mcp.
	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-gw-admin",
		Email:         "admin@example.com",
		EmailVerified: true,
		Name:          "Admin Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/ops"},
	})
	defer oidcSrv.Close()

	jwksIssuer, jwksURL, signDirectJWT := startMockJWKS(t, oidcSrv.Issuer())

	// Pre-allocate listener for guild-server so guild-gateway and guild-server share the exact public origin.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	guildPublicURL := "http://" + ln.Addr().String()

	const internalKey = "test-gateway-internal-hmac-key"

	// Start real in-process guild-gateway backed by the same embedded Postgres.
	gwStore := gateway.NewStore(pool, masterKey)
	gw := gateway.NewServer(gwStore, gateway.ServerConfig{
		InternalKey:     internalKey,
		PublicOrigin:    guildPublicURL,
		OIDCIssuer:      jwksIssuer,
		OIDCJWKSURL:     jwksURL,
		OIDCRolesClaim:  "realm_access.roles",
		OIDCAdminRole:   "guild-admin",
		OIDCGroupsClaim: "groups",
		RolePrefix:      "mcp:",
		URLPolicy:       mcp.URLPolicy{AllowPrivate: true},
		StateSecret:     "test-oauth-state-secret",
	})
	gwSrv := httptest.NewServer(gw)
	defer gwSrv.Close()

	// Start real in-process guild-server with full surfaceMiddleware wired to guild-gateway.
	cfg := newTestConfig(connStr, guildPublicURL, oidcSrv)
	cfg.GatewayURL = gwSrv.URL
	cfg.GatewayInternalKey = internalKey
	cfg.MCPAllowPrivate = true

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.8.0-gw-int", Commit: "0000001"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithMCPURLPolicy(mcp.URLPolicy{AllowPrivate: true}),
	)
	orgID, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}

	guildSrv := &httptest.Server{
		Listener: ln,
		Config:   &http.Server{Handler: app},
	}
	guildSrv.Start()
	defer guildSrv.Close()

	// Sign in 3 real users via guild-server OIDC flow:
	// - admin@example.com (guild-admin, /ops)
	// - bob@example.com (member, no extra roles, /engineering)
	// - alice@example.com (member, role mcp:gitlab:extended, /engineering)
	adminTok, resp, body := performOIDCLogin(t, guildSrv.URL, orgID)
	if resp.StatusCode != http.StatusFound || adminTok == "" {
		t.Fatalf("admin OIDC login failed: %d %s", resp.StatusCode, body)
	}

	oidcSrv.SetProfile(testutil.MockOIDCProfile{
		Subject:       "kc-gw-bob",
		Email:         "bob@example.com",
		EmailVerified: true,
		Name:          "Bob Basic",
		Roles:         []string{},
		Groups:        []string{"/engineering"},
	})
	bobTok, resp, body := performOIDCLogin(t, guildSrv.URL, orgID)
	if resp.StatusCode != http.StatusFound || bobTok == "" {
		t.Fatalf("bob OIDC login failed: %d %s", resp.StatusCode, body)
	}
	_, bobMe := doJSON(t, http.MethodGet, guildSrv.URL+"/api/v1/auth/me", bobTok, nil)
	bobID := bobMe["id"].(string)

	oidcSrv.SetProfile(testutil.MockOIDCProfile{
		Subject:       "kc-gw-alice",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Extended",
		Roles:         []string{"mcp:gitlab:extended"},
		Groups:        []string{"/engineering"},
	})
	aliceTok, resp, body := performOIDCLogin(t, guildSrv.URL, orgID)
	if resp.StatusCode != http.StatusFound || aliceTok == "" {
		t.Fatalf("alice OIDC login failed: %d %s", resp.StatusCode, body)
	}
	_, aliceMe := doJSON(t, http.MethodGet, guildSrv.URL+"/api/v1/auth/me", aliceTok, nil)
	aliceID := aliceMe["id"].(string)

	// Direct OIDC RS256 JWTs for /mcp pass-through testing.
	bobJWT := signDirectJWT(map[string]any{
		"sub":          "kc-gw-bob",
		"email":        "bob@example.com",
		"realm_access": map[string]any{"roles": []string{}},
		"groups":       []string{"/engineering"},
	})
	aliceJWT := signDirectJWT(map[string]any{
		"sub":          "kc-gw-alice",
		"email":        "alice@example.com",
		"realm_access": map[string]any{"roles": []string{"mcp:gitlab:extended"}},
		"groups":       []string{"/engineering"},
	})

	workHeaders := map[string]string{"X-Guild-Client-Surface": "guild"}

	// =========================================================================
	// 1. Surface routing & proxy chain (regression guard for `no such route`)
	// =========================================================================

	// Admin Control Center catalog & integrations listing through guild-server.
	st, catOut, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/control/gateway/catalog", adminTok, nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /control/gateway/catalog: status=%d body=%s", st, raw)
	}
	catEntries, _ := catOut["entries"].([]any)
	if len(catEntries) < 100 {
		t.Fatalf("expected >=100 catalog entries via Control Center proxy, got %d", len(catEntries))
	}

	st, listOut, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/control/gateway/integrations", adminTok, nil, nil)
	if st != http.StatusOK || listOut["role_prefix"] != "mcp:" {
		t.Fatalf("GET /control/gateway/integrations: status=%d body=%s", st, raw)
	}

	// Non-admin (bob) MUST be rejected with 403 (never 200 or 404) on Control Center gateway routes.
	for _, tc := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/control/gateway/catalog", nil},
		{http.MethodGet, "/api/v1/control/gateway/integrations", nil},
		{http.MethodPut, "/api/v1/control/gateway/integrations/gitlab", map[string]any{"label": "Nope"}},
		{http.MethodPut, "/api/v1/control/gateway/integrations/gitlab/connections/basic", map[string]any{"label": "Nope"}},
		{http.MethodPost, "/api/v1/control/gateway/integrations/gitlab/connections/reorder", map[string]any{"order": []string{"basic"}}},
		{http.MethodGet, "/api/v1/control/gateway/integrations/gitlab/access-test", nil},
		{http.MethodGet, "/api/v1/control/gateway/teams/engineering/onboarding", nil},
		{http.MethodPut, "/api/v1/control/gateway/teams/engineering/onboarding", map[string]any{"integrations": []string{}}},
		{http.MethodGet, "/api/v1/control/gateway/audit", nil},
	} {
		st, _, raw = doJSONWithHeaders(t, tc.method, guildSrv.URL+tc.path, bobTok, nil, tc.body)
		if st != http.StatusForbidden {
			t.Fatalf("non-admin %s %s expected 403, got %d: %s", tc.method, tc.path, st, raw)
		}
	}

	// Work surface (X-Guild-Client-Surface: guild) MUST block admin /api/v1/gateway/* with 404.
	st, _, _ = doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/gateway/integrations", adminTok, workHeaders, nil)
	if st != http.StatusNotFound {
		t.Fatalf("Work surface must reject /api/v1/gateway/integrations with 404, got %d", st)
	}

	// Configure custom self-hosted `gitlab` integration + `extended` & `basic` shared connections + `oauth_dcr` Member Auth
	// completely through guild-server's Control Center routes!
	st, _, raw = doJSONWithHeaders(t, http.MethodPut, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab", adminTok, nil, map[string]any{
		"kind":    "custom-mcp",
		"label":   "GitLab MCP",
		"url":     basicMCP.URL,
		"enabled": true,
		"member_auth": map[string]any{
			"enabled":        true,
			"method":         "oauth_dcr",
			"url_override":   personalMCP.URL,
			"ceiling":        "write",
			"audience_mode":  "org",
			"required_teams": []string{"engineering"},
		},
	})
	if st != http.StatusOK {
		t.Fatalf("PUT /control/gateway/integrations/gitlab: status=%d body=%s", st, raw)
	}

	st, _, raw = doJSONWithHeaders(t, http.MethodPut, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab/connections/extended", adminTok, nil, map[string]any{
		"label":            "Extended Write",
		"priority":         200,
		"enabled":          true,
		"url_override":     extendedMCP.URL,
		"ceiling":          "write",
		"audience_mode":    "roles",
		"allowed_roles":    []string{"mcp:gitlab:extended"},
		"allow_autonomous": false,
		"secrets":          map[string]string{"Authorization": "Bearer " + extendedToken},
	})
	if st != http.StatusOK {
		t.Fatalf("PUT extended connection: status=%d body=%s", st, raw)
	}

	st, _, raw = doJSONWithHeaders(t, http.MethodPut, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab/connections/basic", adminTok, nil, map[string]any{
		"label":            "Basic Read",
		"priority":         100,
		"enabled":          true,
		"url_override":     basicMCP.URL,
		"ceiling":          "read",
		"audience_mode":    "org",
		"allow_autonomous": true,
		"secrets":          map[string]string{"Authorization": "Bearer " + basicToken},
	})
	if st != http.StatusOK {
		t.Fatalf("PUT basic connection: status=%d body=%s", st, raw)
	}

	// Probe gitlab through Control Center proxy to populate discovered_tools.
	st, probeOut, raw := doJSONWithHeaders(t, http.MethodPost, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab/probe", adminTok, nil, map[string]any{
		"connection": "extended",
	})
	if st != http.StatusOK || probeOut["probed_connection"] != "shared:extended" {
		t.Fatalf("POST probe gitlab failed: status=%d body=%s", st, raw)
	}

	// Verify Work surface GET /api/v1/connections returns gitlab with required_missing_count=1 for engineering member.
	st, bobConns, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/connections", bobTok, workHeaders, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/connections (Work surface) failed: status=%d body=%s", st, raw)
	}
	if int(bobConns["required_missing_count"].(float64)) != 1 {
		t.Fatalf("expected bob required_missing_count=1, got %v", bobConns)
	}

	// Verify Work surface POST /api/v1/connections/{slug}/token and DELETE /api/v1/connections/{slug} proxy cleanly.
	st, tokSaveOut, raw := doJSONWithHeaders(t, http.MethodPost, guildSrv.URL+"/api/v1/connections/gitlab/token", bobTok, workHeaders, map[string]any{
		"token":         "bob-temporary-pat",
		"account_label": "bob@gitlab",
	})
	if st != http.StatusOK || tokSaveOut["connected"] != true {
		t.Fatalf("POST /api/v1/connections/gitlab/token failed: status=%d body=%s", st, raw)
	}
	st, delOut, raw := doJSONWithHeaders(t, http.MethodDelete, guildSrv.URL+"/api/v1/connections/gitlab", bobTok, workHeaders, nil)
	if st != http.StatusOK || delOut["disconnected"] != true {
		t.Fatalf("DELETE /api/v1/connections/gitlab failed: status=%d body=%s", st, raw)
	}

	// =========================================================================
	// 2. Multi-connection priority & Keycloak role matrix via guild-server /mcp
	// =========================================================================

	// Unauthenticated POST /mcp on guild-server MUST be rejected with 401 (never elevated to bot!).
	st, _, raw = postMCPJSONRPC(t, guildSrv.URL+"/mcp", "", nil, "tools/list", map[string]any{})
	if st != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated POST /mcp on guild-server, got %d: %s", st, raw)
	}

	// 2a. Bob (NO extra roles, NO personal connection):
	//     gets read tools via shared:basic, blocked on write tools; audit records "shared:basic".
	st, bobList, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", bobJWT, nil, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("bob /mcp tools/list failed: status=%d body=%s", st, raw)
	}
	bobTools := bobList["result"].(map[string]any)["tools"].([]any)
	if len(bobTools) != 1 || bobTools[0].(map[string]any)["name"] != "gitlab_list_projects" {
		t.Fatalf("expected bob to see only [gitlab_list_projects], got %+v", bobTools)
	}
	if connLabel := bobTools[0].(map[string]any)["annotations"].(map[string]any)["guildConnection"]; connLabel != "shared:basic" {
		t.Fatalf("expected bob gitlab_list_projects guildConnection=shared:basic, got %v", connLabel)
	}

	st, bobReadCall, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", bobJWT, nil, "tools/call", map[string]any{
		"name":      "gitlab_list_projects",
		"arguments": map[string]any{},
	})
	if st != http.StatusOK || bobReadCall["error"] != nil {
		t.Fatalf("bob gitlab_list_projects call failed: status=%d body=%s", st, raw)
	}
	if basicCalls.Load() != 1 || extendedCalls.Load() != 0 || personalCalls.Load() != 0 {
		t.Fatalf("expected basic=1 extended=0 personal=0, got basic=%d extended=%d personal=%d",
			basicCalls.Load(), extendedCalls.Load(), personalCalls.Load())
	}

	// Bob write tool MUST be blocked (returns isError: true asking for personal connection; no upstream call).
	st, bobWriteCall, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", bobJWT, nil, "tools/call", map[string]any{
		"name":      "gitlab_create_issue",
		"arguments": map[string]any{},
	})
	if st != http.StatusOK {
		t.Fatalf("bob write call unexpected HTTP status %d: %s", st, raw)
	}
	if bobWriteCall["error"] == nil {
		resMap, _ := bobWriteCall["result"].(map[string]any)
		if isErr, _ := resMap["isError"].(bool); !isErr {
			t.Fatalf("expected bob write tool to be blocked, got %s", raw)
		}
	}
	if basicCalls.Load() != 1 || extendedCalls.Load() != 0 || personalCalls.Load() != 0 {
		t.Fatalf("blocked write call must not reach upstream: basic=%d extended=%d personal=%d",
			basicCalls.Load(), extendedCalls.Load(), personalCalls.Load())
	}

	// 2b. Alice (HAS Keycloak role mcp:gitlab:extended, NO personal connection yet):
	//     extended (priority 200, write) beats basic (priority 100, read) for both read & write!
	st, aliceList, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", aliceJWT, nil, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("alice /mcp tools/list failed: status=%d body=%s", st, raw)
	}
	aliceTools := aliceList["result"].(map[string]any)["tools"].([]any)
	aliceToolConns := map[string]string{}
	for _, item := range aliceTools {
		m := item.(map[string]any)
		ann := m["annotations"].(map[string]any)
		aliceToolConns[m["name"].(string)] = ann["guildConnection"].(string)
	}
	if aliceToolConns["gitlab_list_projects"] != "shared:extended" || aliceToolConns["gitlab_create_issue"] != "shared:extended" {
		t.Fatalf("expected alice read+write tools via shared:extended, got %+v", aliceToolConns)
	}
	if _, hasAdmin := aliceToolConns["gitlab_delete_project"]; hasAdmin {
		t.Fatalf("alice write ceiling must not expose admin tool gitlab_delete_project: %+v", aliceToolConns)
	}

	st, aliceExtCall, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", aliceJWT, nil, "tools/call", map[string]any{
		"name":      "gitlab_create_issue",
		"arguments": map[string]any{},
	})
	if st != http.StatusOK || aliceExtCall["error"] != nil || extendedCalls.Load() != 1 {
		t.Fatalf("expected alice create_issue to hit extendedMCP (calls=%d), status=%d body=%s", extendedCalls.Load(), st, raw)
	}

	// 2c. Alice connects personal OAuth 2.1 (DCR) via Work surface + guild-server public /oauth/mcp/callback!
	startPayload, _ := json.Marshal(map[string]any{"return_to": "/connections"})
	startReq, err := http.NewRequest(http.MethodPost, guildSrv.URL+"/api/v1/connections/gitlab/oauth/start", bytes.NewReader(startPayload))
	if err != nil {
		t.Fatalf("new oauth/start req: %v", err)
	}
	startReq.Header.Set("Content-Type", "application/json")
	startReq.Header.Set("Authorization", "Bearer "+aliceTok)
	for k, v := range workHeaders {
		startReq.Header.Set(k, v)
	}
	startHTTPResp, err := http.DefaultClient.Do(startReq)
	if err != nil {
		t.Fatalf("POST /api/v1/connections/gitlab/oauth/start: %v", err)
	}
	rawBytes, _ := io.ReadAll(startHTTPResp.Body)
	startCookies := startHTTPResp.Cookies()
	st = startHTTPResp.StatusCode
	raw = string(rawBytes)
	startHTTPResp.Body.Close()
	if st != http.StatusOK {
		t.Fatalf("POST /api/v1/connections/gitlab/oauth/start failed: status=%d body=%s", st, raw)
	}
	var startOut map[string]any
	_ = json.Unmarshal(rawBytes, &startOut)
	var oauthNonceCookie *http.Cookie
	for _, c := range startCookies {
		if gateway.IsOAuthBrowserNonceCookie(c.Name) {
			oauthNonceCookie = c
		}
	}
	if oauthNonceCookie == nil || oauthNonceCookie.Value == "" || !oauthNonceCookie.HttpOnly || oauthNonceCookie.Name != gateway.OAuthBrowserNonceCookieName(oauthNonceCookie.Value) {
		t.Fatalf("expected HttpOnly flow-scoped %s* cookie from /api/v1/connections/gitlab/oauth/start, got %+v", gateway.OAuthBrowserNonceCookiePrefix, startCookies)
	}
	if dcrRegistrations.Load() < 1 {
		t.Fatalf("expected OAuth 2.1 DCR /register to be called, count=%d", dcrRegistrations.Load())
	}
	authorizeURLStr, _ := startOut["authorize_url"].(string)
	parsedAuthURL, err := url.Parse(authorizeURLStr)
	if err != nil {
		t.Fatalf("parse authorize_url %q: %v", authorizeURLStr, err)
	}
	oauthState := parsedAuthURL.Query().Get("state")
	if oauthState == "" || parsedAuthURL.Query().Get("code_challenge") == "" {
		t.Fatalf("authorize_url missing state or PKCE challenge: %s", authorizeURLStr)
	}
	if redir := parsedAuthURL.Query().Get("redirect_uri"); redir != guildSrv.URL+"/oauth/mcp/callback" {
		t.Fatalf("expected redirect_uri=%q, got %q", guildSrv.URL+"/oauth/mcp/callback", redir)
	}

	// Callback without the browser binding cookie MUST be rejected (login-CSRF defense).
	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	unauthCB, err := noRedirect.Get(guildSrv.URL + "/oauth/mcp/callback?code=dcr-auth-code&state=" + url.QueryEscape(oauthState))
	if err != nil {
		t.Fatalf("GET /oauth/mcp/callback (no cookie): %v", err)
	}
	unauthBody, _ := io.ReadAll(unauthCB.Body)
	unauthCB.Body.Close()
	if unauthCB.StatusCode != http.StatusBadRequest || unauthCB.Header.Get("Location") != "" || !strings.Contains(string(unauthBody), "session_mismatch") {
		t.Fatalf("expected 400 session_mismatch completion page without cookie, got status=%d Location=%q body=%q", unauthCB.StatusCode, unauthCB.Header.Get("Location"), string(unauthBody))
	}

	// Complete OAuth via public pass-through GET /oauth/mcp/callback WITH the initiating browser's cookie.
	cbReq, _ := http.NewRequest(http.MethodGet, guildSrv.URL+"/oauth/mcp/callback?code=dcr-auth-code&state="+url.QueryEscape(oauthState), nil)
	cbReq.AddCookie(oauthNonceCookie)
	cbResp, err := noRedirect.Do(cbReq)
	if err != nil {
		t.Fatalf("GET /oauth/mcp/callback: %v", err)
	}
	cbBody, _ := io.ReadAll(cbResp.Body)
	cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /oauth/mcp/callback, got %d", cbResp.StatusCode)
	}
	if loc := cbResp.Header.Get("Location"); loc != "" {
		t.Fatalf("expected no redirect from /oauth/mcp/callback, got %q", loc)
	}
	if !strings.Contains(string(cbBody), "Connected gitlab") {
		t.Fatalf("expected callback completion page to contain Connected gitlab, got %q", string(cbBody))
	}

	// Once connected, Personal wins Priority #1 over extended (200) & basic (100)!
	st, alicePersonalCall, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", aliceJWT, nil, "tools/call", map[string]any{
		"name":      "gitlab_create_issue",
		"arguments": map[string]any{},
	})
	if st != http.StatusOK || alicePersonalCall["error"] != nil || personalCalls.Load() != 1 {
		t.Fatalf("expected personal OAuth to win Priority #1 (personalCalls=%d), status=%d body=%s", personalCalls.Load(), st, raw)
	}
	personalText := alicePersonalCall["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if personalText != "personal:create_issue" {
		t.Fatalf("expected personal:create_issue, got %q", personalText)
	}

	// Verify Control Center Audit API records all 3 connection names: shared:basic, shared:extended, personal.
	st, auditOut, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/control/gateway/audit?integration=gitlab&limit=20", adminTok, nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /control/gateway/audit failed: status=%d body=%s", st, raw)
	}
	seenAuditConns := map[string]bool{}
	for _, evRaw := range auditOut["events"].([]any) {
		ev := evRaw.(map[string]any)
		if cn, ok := ev["connection_name"].(string); ok {
			seenAuditConns[cn] = true
		}
	}
	for _, want := range []string{"shared:basic", "shared:extended", "personal"} {
		if !seenAuditConns[want] {
			t.Fatalf("expected audit connection_name=%q in %+v", want, seenAuditConns)
		}
	}

	// =========================================================================
	// 3. Access Tester & Team Onboarding round-trip through guild-server
	// =========================================================================

	// 3a. Access Tester directory.
	st, dirOut, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab/access-test", adminTok, nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET access-test directory failed: status=%d body=%s", st, raw)
	}
	if len(dirOut["users"].([]any)) != 3 || len(dirOut["teams"].([]any)) != 2 {
		t.Fatalf("expected 3 users and 2 teams in access-test directory, got %+v", dirOut)
	}

	// 3b. Access Tester user evaluation for Alice (connected personal + mcp:gitlab:extended + engineering).
	st, aliceEval, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab/access-test?user_id="+aliceID, adminTok, nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET access-test?user_id=alice failed: status=%d body=%s", st, raw)
	}
	if aliceEval["personal_status"] != "connected" || aliceEval["onboarding_required"] != true {
		t.Fatalf("unexpected alice access-test status: %+v", aliceEval)
	}
	hasExtRole := false
	for _, r := range aliceEval["roles"].([]any) {
		if r.(string) == "mcp:gitlab:extended" {
			hasExtRole = true
		}
	}
	if !hasExtRole {
		t.Fatalf("expected mcp:gitlab:extended in alice access-test roles, got %+v", aliceEval["roles"])
	}
	aliceEvalWinner := ""
	for _, cRaw := range aliceEval["connections"].([]any) {
		cm := cRaw.(map[string]any)
		if w, _ := cm["is_winner"].(bool); w {
			aliceEvalWinner = cm["name"].(string)
		}
	}
	if aliceEvalWinner != "personal" {
		t.Fatalf("expected winning connection=personal for connected alice, got %q", aliceEvalWinner)
	}
	aliceEvalTools := map[string]map[string]any{}
	for _, tRaw := range aliceEval["tools"].([]any) {
		tm := tRaw.(map[string]any)
		aliceEvalTools[tm["name"].(string)] = tm
	}
	if aliceEvalTools["list_projects"]["winning_connection"] != "personal" ||
		aliceEvalTools["create_issue"]["winning_connection"] != "personal" ||
		aliceEvalTools["delete_project"]["allowed"] != false {
		t.Fatalf("unexpected alice access-test tools: %+v", aliceEvalTools)
	}

	// 3c. Access Tester user evaluation for Bob (no roles, unconnected personal -> wins shared:basic).
	st, bobEval, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab/access-test?user_id="+bobID, adminTok, nil, nil)
	if st != http.StatusOK || bobEval["personal_status"] != "not_connected" || bobEval["onboarding_required"] != true {
		t.Fatalf("GET access-test?user_id=bob failed: status=%d body=%s", st, raw)
	}
	bobEvalWinner := ""
	for _, cRaw := range bobEval["connections"].([]any) {
		cm := cRaw.(map[string]any)
		if w, _ := cm["is_winner"].(bool); w {
			bobEvalWinner = cm["name"].(string)
		}
	}
	if bobEvalWinner != "basic" {
		t.Fatalf("expected winning connection=basic for bob, got %q", bobEvalWinner)
	}

	// 3d. Access Tester team evaluation for engineering (2 members: alice connected, bob missing -> partial).
	st, teamEval, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab/access-test?team=engineering", adminTok, nil, nil)
	if st != http.StatusOK {
		t.Fatalf("GET access-test?team=engineering failed: status=%d body=%s", st, raw)
	}
	if teamEval["subject_type"] != "team" || teamEval["onboarding_required"] != true || teamEval["personal_status"] != "partial" {
		t.Fatalf("unexpected engineering team access-test: %+v", teamEval)
	}
	memSum := teamEval["member_summary"].(map[string]any)
	if int(memSum["total"].(float64)) != 2 || int(memSum["connected"].(float64)) != 1 || int(memSum["missing"].(float64)) != 1 {
		t.Fatalf("unexpected engineering member_summary: %+v", memSum)
	}

	// 3e. Team Onboarding GET/PUT through guild-server updates Work GET /api/v1/connections required_missing_count.
	st, onbGet, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/control/gateway/teams/engineering/onboarding", adminTok, nil, nil)
	if st != http.StatusOK || len(onbGet["integrations"].([]any)) != 1 {
		t.Fatalf("GET engineering onboarding failed: status=%d body=%s", st, raw)
	}

	// Clear engineering onboarding -> bob's required_missing_count drops from 1 to 0 immediately.
	st, onbClear, raw := doJSONWithHeaders(t, http.MethodPut, guildSrv.URL+"/api/v1/control/gateway/teams/engineering/onboarding", adminTok, nil, map[string]any{
		"integrations": []string{},
	})
	if st != http.StatusOK || len(onbClear["integrations"].([]any)) != 0 {
		t.Fatalf("PUT clear engineering onboarding failed: status=%d body=%s", st, raw)
	}
	st, bobConnsAfterClear, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/connections", bobTok, workHeaders, nil)
	if st != http.StatusOK || int(bobConnsAfterClear["required_missing_count"].(float64)) != 0 {
		t.Fatalf("expected bob required_missing_count=0 after clearing onboarding, got %d %s", st, raw)
	}

	// Re-enable gitlab in engineering onboarding -> bob's required_missing_count returns to 1 immediately.
	st, onbRestore, raw := doJSONWithHeaders(t, http.MethodPut, guildSrv.URL+"/api/v1/control/gateway/teams/engineering/onboarding", adminTok, nil, map[string]any{
		"integrations": []string{"gitlab"},
	})
	if st != http.StatusOK || len(onbRestore["integrations"].([]any)) != 1 {
		t.Fatalf("PUT restore engineering onboarding failed: status=%d body=%s", st, raw)
	}
	st, bobConnsRestored, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/connections", bobTok, workHeaders, nil)
	if st != http.StatusOK || int(bobConnsRestored["required_missing_count"].(float64)) != 1 {
		t.Fatalf("expected bob required_missing_count=1 after restoring onboarding, got %d %s", st, raw)
	}

	// =========================================================================
	// 2d. Reorder shared connections (in-RAM write-through invalidation) & Bot
	// =========================================================================

	// Disconnect Alice's personal connection so shared priority determines her routing.
	st, _, raw = doJSONWithHeaders(t, http.MethodDelete, guildSrv.URL+"/api/v1/connections/gitlab", aliceTok, workHeaders, nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE alice personal connection failed: status=%d body=%s", st, raw)
	}

	// Reorder shared connections to ["basic", "extended"] through guild-server.
	st, reorderOut, raw := doJSONWithHeaders(t, http.MethodPost, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab/connections/reorder", adminTok, nil, map[string]any{
		"order": []string{"basic", "extended"},
	})
	if st != http.StatusOK {
		t.Fatalf("POST reorder failed: status=%d body=%s", st, raw)
	}
	reordered := reorderOut["shared_connections"].([]any)
	if len(reordered) != 2 || reordered[0].(map[string]any)["name"] != "basic" {
		t.Fatalf("expected basic first after reorder, got %+v", reordered)
	}

	// Immediately (no manual RefreshCache): basic is now Alice's SINGLE winning connection (ceiling: read),
	// so read routes to basicMCP and write is strictly blocked (NO fallback to lower-priority extendedMCP!).
	basicBefore := basicCalls.Load()
	extBefore := extendedCalls.Load()
	st, aliceReadAfterReorder, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", aliceJWT, nil, "tools/call", map[string]any{
		"name":      "gitlab_list_projects",
		"arguments": map[string]any{},
	})
	if st != http.StatusOK || aliceReadAfterReorder["error"] != nil || basicCalls.Load() != basicBefore+1 {
		t.Fatalf("expected reordered basic to win read immediately (basicCalls=%d->%d), status=%d body=%s",
			basicBefore, basicCalls.Load(), st, raw)
	}
	st, aliceWriteAfterReorder, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", aliceJWT, nil, "tools/call", map[string]any{
		"name":      "gitlab_create_issue",
		"arguments": map[string]any{},
	})
	if st != http.StatusOK {
		t.Fatalf("alice write after reorder unexpected HTTP status %d: %s", st, raw)
	}
	if aliceWriteAfterReorder["error"] == nil {
		resMap, _ := aliceWriteAfterReorder["result"].(map[string]any)
		if isErr, _ := resMap["isError"].(bool); !isErr {
			t.Fatalf("expected write to be strictly blocked while read-only basic wins, got %s", raw)
		}
	}
	if extendedCalls.Load() != extBefore {
		t.Fatalf("blocked write must NOT fall back to lower-priority extended (extendedCalls=%d->%d)", extBefore, extendedCalls.Load())
	}

	// Restore ["extended", "basic"] order -> extended wins exclusively again and write succeeds.
	st, _, raw = doJSONWithHeaders(t, http.MethodPost, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab/connections/reorder", adminTok, nil, map[string]any{
		"order": []string{"extended", "basic"},
	})
	if st != http.StatusOK {
		t.Fatalf("restore reorder failed: status=%d body=%s", st, raw)
	}
	st, aliceWriteRestored, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", aliceJWT, nil, "tools/call", map[string]any{
		"name":      "gitlab_create_issue",
		"arguments": map[string]any{},
	})
	if st != http.StatusOK || aliceWriteRestored["error"] != nil || extendedCalls.Load() != extBefore+1 {
		t.Fatalf("expected write to succeed via extended once ranked #1 (extendedCalls=%d->%d), status=%d body=%s",
			extBefore, extendedCalls.Load(), st, raw)
	}

	// 2e. Autonomous bot (IsBot: true): MUST only see `basic` (allow_autonomous: true), NEVER `extended` or `personal`.
	botHeaders := map[string]string{
		"X-Guild-Gateway-Key": internalKey,
		"X-Guild-Org-ID":      orgID,
		"X-Guild-User-Role":   "bot",
		"X-Guild-Roles":       "mcp:gitlab:extended", // even if role header present, IsBot ignores non-autonomous conns
	}
	st, botList, raw := postMCPJSONRPC(t, gwSrv.URL+"/internal/actor-mcp", "", botHeaders, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("bot /internal/actor-mcp tools/list failed: status=%d body=%s", st, raw)
	}
	botTools := botList["result"].(map[string]any)["tools"].([]any)
	if len(botTools) != 1 || botTools[0].(map[string]any)["name"] != "gitlab_list_projects" {
		t.Fatalf("expected autonomous bot to see ONLY [gitlab_list_projects], got %+v", botTools)
	}
	if conn := botTools[0].(map[string]any)["annotations"].(map[string]any)["guildConnection"]; conn != "shared:basic" {
		t.Fatalf("expected autonomous bot connection=shared:basic, got %v", conn)
	}
	basicBeforeBot := basicCalls.Load()
	st, botReadCall, raw := postMCPJSONRPC(t, gwSrv.URL+"/internal/actor-mcp", "", botHeaders, "tools/call", map[string]any{
		"name":      "gitlab_list_projects",
		"arguments": map[string]any{},
	})
	if st != http.StatusOK || botReadCall["error"] != nil || basicCalls.Load() != basicBeforeBot+1 {
		t.Fatalf("expected bot read call to hit basicMCP, status=%d body=%s", st, raw)
	}
	st, botWriteCall, raw := postMCPJSONRPC(t, gwSrv.URL+"/internal/actor-mcp", "", botHeaders, "tools/call", map[string]any{
		"name":      "gitlab_create_issue",
		"arguments": map[string]any{},
	})
	if st != http.StatusOK || botWriteCall["error"] == nil {
		t.Fatalf("expected bot write call to be denied, got status=%d body=%s", st, raw)
	}

	// =========================================================================
	// 4. In-RAM cache hot-path proof
	// =========================================================================

	snap, err := gwStore.Snapshot(ctx)
	if err != nil || snap == nil {
		t.Fatalf("gwStore.Snapshot: snap=%v err=%v", snap, err)
	}
	snapGitLab := snap.Integrations[orgID]["gitlab"]
	if snapGitLab == nil || snapGitLab.Label != "GitLab MCP" || len(snapGitLab.SharedConnections) != 2 {
		t.Fatalf("unexpected in-RAM snapshot for gitlab: %+v", snapGitLab)
	}

	// Mutate Postgres out-of-band (bypassing write-through cache) and confirm /mcp serves from RAM snapshot.
	if _, err := pool.Exec(ctx, `UPDATE integrations SET label = 'OutOfBand Uncached Label' WHERE org_id = $1 AND name = 'gitlab'`, orgID); err != nil {
		t.Fatalf("out-of-band label update: %v", err)
	}
	st, cachedList, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", bobJWT, nil, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("cached tools/list failed: status=%d body=%s", st, raw)
	}
	cachedDesc := cachedList["result"].(map[string]any)["tools"].([]any)[0].(map[string]any)["description"].(string)
	if !strings.HasPrefix(cachedDesc, "[GitLab MCP] ") {
		t.Fatalf("expected /mcp tools/list to serve from in-RAM snapshot ([GitLab MCP]), got %q", cachedDesc)
	}

	// Now perform a write-through mutation via Control Center API and verify Snapshot() + /mcp reflect it immediately.
	st, _, raw = doJSONWithHeaders(t, http.MethodPut, guildSrv.URL+"/api/v1/control/gateway/integrations/gitlab", adminTok, nil, map[string]any{
		"kind":    "custom-mcp",
		"label":   "GitLab Enterprise",
		"url":     basicMCP.URL,
		"enabled": true,
		"member_auth": map[string]any{
			"enabled":        true,
			"method":         "oauth_dcr",
			"url_override":   personalMCP.URL,
			"ceiling":        "write",
			"audience_mode":  "org",
			"required_teams": []string{"engineering"},
		},
	})
	if st != http.StatusOK {
		t.Fatalf("write-through PUT gitlab failed: status=%d body=%s", st, raw)
	}
	snapAfter, err := gwStore.Snapshot(ctx)
	if err != nil || snapAfter == nil || snapAfter.Integrations[orgID]["gitlab"].Label != "GitLab Enterprise" {
		t.Fatalf("expected Snapshot() to reflect write-through label immediately, got %+v err=%v", snapAfter, err)
	}
	st, freshList, raw := postMCPJSONRPC(t, guildSrv.URL+"/mcp", bobJWT, nil, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("post-write-through tools/list failed: status=%d body=%s", st, raw)
	}
	freshDesc := freshList["result"].(map[string]any)["tools"].([]any)[0].(map[string]any)["description"].(string)
	if !strings.HasPrefix(freshDesc, "[GitLab Enterprise] ") {
		t.Fatalf("expected /mcp tools/list to immediately reflect write-through label ([GitLab Enterprise]), got %q", freshDesc)
	}
}

func TestWorkUserLLMGatewayEndToEndWithAPIKey(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	masterKey, err := crypto.MasterKeyBytes(testMasterKeyHex)
	if err != nil {
		t.Fatalf("MasterKeyBytes: %v", err)
	}

	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-openai-secret" {
			http.Error(w, "bad openai key", http.StatusUnauthorized)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"stream-ok\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":500,\"completion_tokens\":250}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-int",
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "json-ok"}}},
			"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 500},
		})
	}))
	defer mockOpenAI.Close()

	mockAnthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "upstream-anthropic-secret" {
			http.Error(w, "bad anthropic key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":800,\"output_tokens\":10}}}\n\n")
		fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":0,\"output_tokens\":200}}\n\n")
	}))
	defer mockAnthropic.Close()

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-llm-alice",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Member",
		Roles:         []string{},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	const internalKey = "test-llm-gateway-internal-key"
	gwStore := gateway.NewStore(pool, masterKey)
	gw := gateway.NewServer(gwStore, gateway.ServerConfig{
		InternalKey: internalKey,
		URLPolicy:   mcp.URLPolicy{AllowPrivate: true},
	})
	gwSrv := httptest.NewServer(gw)
	defer gwSrv.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	guildPublicURL := "http://" + ln.Addr().String()

	cfg := newTestConfig(connStr, guildPublicURL, oidcSrv)
	cfg.GatewayURL = gwSrv.URL
	cfg.GatewayInternalKey = internalKey
	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.9.0-llm-int", Commit: "0000001"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithMCPURLPolicy(mcp.URLPolicy{AllowPrivate: true}),
	)
	orgID, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	guildSrv := &httptest.Server{
		Listener: ln,
		Config:   &http.Server{Handler: app},
	}
	guildSrv.Start()
	defer guildSrv.Close()

	// Seed providers and model routes.
	if _, err := gwStore.UpsertProvider(ctx, orgID, "openai", "openai", mockOpenAI.URL, "upstream-openai-secret"); err != nil {
		t.Fatalf("UpsertProvider(openai): %v", err)
	}
	if _, err := gwStore.UpsertProvider(ctx, orgID, "anthropic", "anthropic", mockAnthropic.URL, "upstream-anthropic-secret"); err != nil {
		t.Fatalf("UpsertProvider(anthropic): %v", err)
	}
	capUSD := 25.0
	if _, err := gwStore.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID: orgID, Model: "org-default", Alias: "Org Default", UpstreamModel: "gpt-4o-mini",
		Provider: "openai", Enabled: true, ContextWindow: 128000,
		PricePerMTokInUSD: 2.0, PricePerMTokOutUSD: 4.0, MonthlySpendLimitUSD: &capUSD,
	}); err != nil {
		t.Fatalf("UpsertModelRoute(org-default): %v", err)
	}
	if _, err := gwStore.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID: orgID, Model: "org-claude", Alias: "Org Claude", UpstreamModel: "claude-sonnet-4",
		Provider: "anthropic", Enabled: true, ContextWindow: 200000,
		PricePerMTokInUSD: 3.0, PricePerMTokOutUSD: 15.0,
	}); err != nil {
		t.Fatalf("UpsertModelRoute(org-claude): %v", err)
	}
	if _, err := gwStore.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID: orgID, Model: "org-hidden", Alias: "Hidden", UpstreamModel: "gpt-3.5",
		Provider: "openai", Enabled: false, ContextWindow: 16000,
	}); err != nil {
		t.Fatalf("UpsertModelRoute(org-hidden): %v", err)
	}

	// Sign in Alice as a non-admin Work user.
	aliceTok, resp, loginBody := performOIDCLogin(t, guildSrv.URL, orgID)
	if resp.StatusCode != http.StatusFound || aliceTok == "" {
		t.Fatalf("alice login failed: %d %s", resp.StatusCode, loginBody)
	}
	_, aliceMe := doJSON(t, http.MethodGet, guildSrv.URL+"/api/v1/auth/me", aliceTok, nil)
	aliceID := aliceMe["id"].(string)

	workHeaders := map[string]string{"X-Guild-Client-Surface": "guild"}

	// 1. Work Settings: GET /api/v1/models returns enabled models & metadata.
	st, modelsOut, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/models", aliceTok, workHeaders, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/models (Work surface) failed: %d %s", st, raw)
	}
	modelIDs := modelsOut["models"].([]any)
	if len(modelIDs) != 2 || modelIDs[0] != "org-claude" || modelIDs[1] != "org-default" {
		t.Fatalf("unexpected GET /api/v1/models list: %+v", modelsOut)
	}

	// 2. Work Settings: create and list personal API key.
	st, createdOut, raw := doJSONWithHeaders(t, http.MethodPost, guildSrv.URL+"/api/v1/api-keys", aliceTok, workHeaders, map[string]any{
		"name": "Claude Code CLI",
	})
	if st != http.StatusOK {
		t.Fatalf("POST /api/v1/api-keys failed: %d %s", st, raw)
	}
	gkKey, _ := createdOut["plaintext"].(string)
	keyID := createdOut["key"].(map[string]any)["id"].(string)
	if !strings.HasPrefix(gkKey, "gk_") || keyID == "" {
		t.Fatalf("unexpected created key payload: %s", raw)
	}

	st, listOut, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/api-keys", aliceTok, workHeaders, nil)
	if st != http.StatusOK || len(listOut["keys"].([]any)) != 1 {
		t.Fatalf("GET /api/v1/api-keys failed: %d %s", st, raw)
	}

	// 3. Personal gk_... key works via guild-server /v1/* AND never works on browser management /api/v1/*.
	st, _, raw = doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/api-keys", gkKey, workHeaders, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("gk_ API key must be rejected 401 on /api/v1/api-keys, got %d (%s)", st, raw)
	}

	st, gwModels, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/v1/models", gkKey, nil, nil)
	if st != http.StatusOK || len(gwModels["data"].([]any)) != 2 {
		t.Fatalf("GET /v1/models with gk_ key failed: %d %s", st, raw)
	}

	// OpenAI non-streaming + streaming SSE through guild-server -> guild-gateway.
	st, chatJSON, raw := doJSONWithHeaders(t, http.MethodPost, guildSrv.URL+"/v1/chat/completions", gkKey, nil, map[string]any{
		"model":    "org-default",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if st != http.StatusOK || chatJSON["id"] != "chatcmpl-int" {
		t.Fatalf("POST /v1/chat/completions JSON failed: %d %s", st, raw)
	}

	st, _, sseRaw := doJSONWithHeaders(t, http.MethodPost, guildSrv.URL+"/v1/chat/completions", gkKey, nil, map[string]any{
		"model":    "org-default",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if st != http.StatusOK || !strings.Contains(sseRaw, "stream-ok") || !strings.Contains(sseRaw, "[DONE]") {
		t.Fatalf("POST /v1/chat/completions SSE failed: %d %s", st, sseRaw)
	}

	// Anthropic Messages SSE via x-api-key through guild-server -> guild-gateway.
	st, _, anthRaw := doJSONWithHeaders(t, http.MethodPost, guildSrv.URL+"/v1/messages", "", map[string]string{"x-api-key": gkKey}, map[string]any{
		"model":    "org-claude",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "hello"}},
	})
	if st != http.StatusOK || !strings.Contains(anthRaw, "message_delta") {
		t.Fatalf("POST /v1/messages SSE with x-api-key failed: %d %s", st, anthRaw)
	}

	// 4. Verify attributed usage_events & Work personal usage summary GET /api/v1/me/usage.
	var evCount int
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM usage_events
		WHERE org_id = $1 AND user_id = $2 AND source = 'gateway'
	`, orgID, aliceID).Scan(&evCount); err != nil || evCount != 3 {
		t.Fatalf("expected 3 attributed gateway usage_events for Alice, got count=%d err=%v", evCount, err)
	}

	st, myUsage, raw := doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/api/v1/me/usage", aliceTok, workHeaders, nil)
	if st != http.StatusOK || int(myUsage["month_requests"].(float64)) != 3 || int(myUsage["month_tokens"].(float64)) != 3250 {
		t.Fatalf("unexpected GET /api/v1/me/usage summary: %d %s", st, raw)
	}

	// 5. Revoke key -> /v1/* immediately rejects with 401.
	st, _, raw = doJSONWithHeaders(t, http.MethodDelete, guildSrv.URL+"/api/v1/api-keys/"+keyID, aliceTok, workHeaders, nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE /api/v1/api-keys/{id} failed: %d %s", st, raw)
	}
	st, _, raw = doJSONWithHeaders(t, http.MethodGet, guildSrv.URL+"/v1/models", gkKey, nil, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("expected revoked key on /v1/models to return 401, got %d (%s)", st, raw)
	}
	st, _, raw = doJSONWithHeaders(t, http.MethodPost, guildSrv.URL+"/v1/messages", "", map[string]string{"x-api-key": gkKey}, map[string]any{
		"model":    "org-claude",
		"messages": []map[string]any{{"role": "user", "content": "hello"}},
	})
	if st != http.StatusUnauthorized {
		t.Fatalf("expected revoked x-api-key on /v1/messages to return 401, got %d (%s)", st, raw)
	}

	// 6. Without guild-gateway configured, /v1/* fails closed with 503 JSON (never 200 HTML).
	noGWApp := httpapi.NewApp(newTestConfig(connStr, "http://127.0.0.1:0", nil), httpapi.BuildInfo{Version: "0.9.0", Commit: "0"}, pool, s3.NewMemoryStore(), masterKey, nil)
	noGWSrv := httptest.NewServer(noGWApp)
	defer noGWSrv.Close()
	st, noGWOut, raw := doJSONWithHeaders(t, http.MethodPost, noGWSrv.URL+"/v1/chat/completions", gkKey, nil, map[string]any{"model": "org-default"})
	if st != http.StatusServiceUnavailable || noGWOut["error"] == nil {
		t.Fatalf("expected 503 JSON when gateway disabled, got %d %s", st, raw)
	}
}
