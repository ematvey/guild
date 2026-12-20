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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/migrations"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/machines"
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

	// 1. Admin creates shared integration ("docs") with team-scoped connections for engineering (write) & sales (read) and probes it.
	p200, p100 := 200, 100
	enabledTrue := true
	_, err = store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "docs",
		Kind:    "custom",
		Label:   "Docs MCP",
		Mode:    "shared",
		URL:     sharedMCP.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{
			{
				Name:         "default",
				Label:        "Engineering Write",
				Priority:     &p200,
				Enabled:      &enabledTrue,
				Ceiling:      "write",
				AudienceMode: "teams",
				AllowedTeams: []string{"engineering"},
				Secrets:      map[string]string{"Authorization": "Bearer shared-secret-123"},
			},
			{
				Name:         "sales-read",
				Label:        "Sales Read",
				Priority:     &p100,
				Enabled:      &enabledTrue,
				Ceiling:      "read",
				AudienceMode: "teams",
				AllowedTeams: []string{"sales"},
				Secrets:      map[string]string{"Authorization": "Bearer shared-secret-123"},
			},
		},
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
		OrgID:   org.orgID,
		Name:    "tracker",
		Kind:    "custom",
		Label:   "Tracker OAuth",
		Mode:    "per_user_oauth",
		URL:     personalMCP.URL,
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:       true,
			Method:        "oauth_static",
			Ceiling:       "write",
			AudienceMode:  "teams",
			AllowedTeams:  []string{"engineering"},
			RequiredTeams: []string{"engineering"},
			OAuthConfig: &gateway.OAuthClientConfig{
				AuthorizationURL:    oauthSrvURL + "/authorize",
				TokenURL:            oauthSrvURL + "/token",
				ClientID:            "static-client-1",
				Scopes:              []string{"read"},
				StaticOAuthRequired: true,
			},
			Secrets: map[string]string{"oauth_client_secret": "static-secret-1"},
		},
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
		AuthorizeURL    string `json:"authorize_url"`
		BrowserStartURL string `json:"browser_start_url"`
		UserCode        string `json:"user_code"`
	}
	if err := json.NewDecoder(startResp.Body).Decode(&startOut); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	var oauthNonceCookie *http.Cookie
	for _, c := range startResp.Cookies() {
		if gateway.IsOAuthBrowserNonceCookie(c.Name) {
			oauthNonceCookie = c
		}
	}
	startResp.Body.Close()
	if oauthNonceCookie == nil || oauthNonceCookie.Value == "" || !oauthNonceCookie.HttpOnly || oauthNonceCookie.Name != gateway.OAuthBrowserNonceCookieName(oauthNonceCookie.Value) {
		t.Fatalf("expected HttpOnly flow-scoped %s* cookie from oauth/start, got %+v", gateway.OAuthBrowserNonceCookiePrefix, oauthNonceCookie)
	}
	parsedAuthURL, err := url.Parse(startOut.AuthorizeURL)
	if err != nil {
		t.Fatalf("parse auth url %q: %v", startOut.AuthorizeURL, err)
	}
	state := parsedAuthURL.Query().Get("state")
	if state == "" || parsedAuthURL.Query().Get("code_challenge") == "" {
		t.Fatalf("missing PKCE/state in %s", startOut.AuthorizeURL)
	}

	// Opening the handoff URL in a fresh external browser sets that browser's nonce cookie
	// and redirects it to the provider authorization URL.
	noRedirectClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if startOut.BrowserStartURL == "" {
		t.Fatal("expected non-empty browser_start_url from oauth/start")
	}
	startURL, err := url.Parse(startOut.BrowserStartURL)
	if err != nil {
		t.Fatalf("parse browser_start_url: %v", err)
	}
	if startURL.Path != "/oauth/mcp/start" || startURL.Query().Get("token") == "" {
		t.Fatalf("unexpected browser_start_url %q", startOut.BrowserStartURL)
	}
	if startOut.UserCode == "" || !strings.Contains(startOut.UserCode, "-") {
		t.Fatalf("expected user_code from oauth/start, got %q", startOut.UserCode)
	}
	startPageResp, err := noRedirectClient.Get(gwSrv.URL + startURL.RequestURI())
	if err != nil {
		t.Fatalf("oauth browser start page: %v", err)
	}
	startPageBody, _ := io.ReadAll(startPageResp.Body)
	startPageResp.Body.Close()
	if startPageResp.StatusCode != http.StatusOK || !strings.Contains(string(startPageBody), `guild_token`) {
		t.Fatalf("expected browser start page using the Guild session, got status=%d body=%q", startPageResp.StatusCode, string(startPageBody))
	}
	for _, c := range startPageResp.Cookies() {
		if gateway.IsOAuthBrowserNonceCookie(c.Name) {
			t.Fatalf("browser start page must not set nonce cookie before code confirmation: %+v", c)
		}
	}

	token := startURL.Query().Get("token")
	postStart := func(code string) *http.Response {
		t.Helper()
		form := url.Values{"token": {token}, "code": {code}}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/oauth/mcp/start", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := noRedirectClient.Do(req)
		if err != nil {
			t.Fatalf("oauth browser start submit: %v", err)
		}
		return resp
	}
	wrongCodeResp := postStart("AAAA-AAAA")
	wrongCodeResp.Body.Close()
	if wrongCodeResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for wrong user code, got %d", wrongCodeResp.StatusCode)
	}
	for _, c := range wrongCodeResp.Cookies() {
		if gateway.IsOAuthBrowserNonceCookie(c.Name) {
			t.Fatalf("wrong user code must not set nonce cookie: %+v", c)
		}
	}

	startBrowserResp := postStart(startOut.UserCode)
	var browserNonceCookie *http.Cookie
	for _, c := range startBrowserResp.Cookies() {
		if gateway.IsOAuthBrowserNonceCookie(c.Name) {
			browserNonceCookie = c
		}
	}
	startBrowserResp.Body.Close()
	if startBrowserResp.StatusCode != http.StatusFound || startBrowserResp.Header.Get("Location") != startOut.AuthorizeURL {
		t.Fatalf("expected browser start redirect to authorize URL, got status=%d Location=%q", startBrowserResp.StatusCode, startBrowserResp.Header.Get("Location"))
	}
	if browserNonceCookie == nil || browserNonceCookie.Value == "" || !browserNonceCookie.HttpOnly || browserNonceCookie.Path != "/oauth/mcp/callback" {
		t.Fatalf("expected external browser nonce cookie from oauth/start handoff, got %+v", browserNonceCookie)
	}

	badStartResp, err := noRedirectClient.Get(gwSrv.URL + "/oauth/mcp/start?token=invalid")
	if err != nil {
		t.Fatalf("invalid oauth browser start: %v", err)
	}
	badStartBody, _ := io.ReadAll(badStartResp.Body)
	badStartResp.Body.Close()
	if badStartResp.StatusCode != http.StatusBadRequest || badStartResp.Header.Get("Location") != "" {
		t.Fatalf("expected 400 HTML error page without redirect for bad handoff token, got status=%d Location=%q", badStartResp.StatusCode, badStartResp.Header.Get("Location"))
	}
	if !strings.Contains(string(badStartBody), "invalid_or_expired_start") {
		t.Fatalf("expected invalid_or_expired_start in error page body, got %q", string(badStartBody))
	}

	// Callback without the browser nonce cookie MUST be rejected with session_mismatch.
	badCbResp, err := noRedirectClient.Get(gwSrv.URL + "/oauth/mcp/callback?code=auth-code-xyz&state=" + url.QueryEscape(state))
	if err != nil {
		t.Fatalf("oauth callback without cookie: %v", err)
	}
	badCbBody, _ := io.ReadAll(badCbResp.Body)
	badCbResp.Body.Close()
	if badCbResp.StatusCode != http.StatusBadRequest || badCbResp.Header.Get("Location") != "" {
		t.Fatalf("expected 400 HTML error page without redirect without cookie, got status=%d Location=%q", badCbResp.StatusCode, badCbResp.Header.Get("Location"))
	}
	if !strings.Contains(string(badCbBody), "session_mismatch") {
		t.Fatalf("expected session_mismatch in error page body, got %q", string(badCbBody))
	}

	// Callback WITH the initiating browser's nonce cookie succeeds, clears the cookie,
	// and renders a standalone HTML completion page without redirecting into the Work SPA.
	cbReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, gwSrv.URL+"/oauth/mcp/callback?code=auth-code-xyz&state="+url.QueryEscape(state), nil)
	cbReq.AddCookie(browserNonceCookie)
	cbResp, err := noRedirectClient.Do(cbReq)
	if err != nil {
		t.Fatalf("oauth callback: %v", err)
	}
	cbCookies := cbResp.Cookies()
	cbBodyBytes, _ := io.ReadAll(cbResp.Body)
	cbResp.Body.Close()
	cbBody := string(cbBodyBytes)
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from oauth callback, got %d", cbResp.StatusCode)
	}
	if cbResp.Header.Get("Location") != "" {
		t.Fatalf("expected no redirect from oauth callback, got Location=%q", cbResp.Header.Get("Location"))
	}
	if !strings.Contains(cbResp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("expected text/html content-type, got %q", cbResp.Header.Get("Content-Type"))
	}
	if !strings.Contains(cbResp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("expected strict CSP header, got %q", cbResp.Header.Get("Content-Security-Policy"))
	}
	if !strings.Contains(cbBody, "Connected tracker") || !strings.Contains(cbBody, "window.close()") {
		t.Fatalf("expected standalone completion page for tracker, got %q", cbBody)
	}
	cleared := false
	for _, c := range cbCookies {
		if c.Name == browserNonceCookie.Name && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("expected %s cookie to be cleared on callback, got %+v", browserNonceCookie.Name, cbCookies)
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

func TestMultiConnectionPriorityRoleAuthCacheAndAPIs(t *testing.T) {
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
	ctx := context.Background()

	// Seed Keycloak OIDC roles on Alice (extended + personal), Bob (none), Admin (guild-admin only).
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_roles = $1 WHERE id = $2`,
		[]string{"mcp:crm:extended", "mcp:crm:personal"}, org.aliceID); err != nil {
		t.Fatalf("update alice oidc_roles: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_roles = $1 WHERE id = $2`,
		[]string{}, org.bobID); err != nil {
		t.Fatalf("update bob oidc_roles: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_roles = $1 WHERE id = $2`,
		[]string{"guild-admin"}, org.adminID); err != nil {
		t.Fatalf("update admin oidc_roles: %v", err)
	}

	// Start 3 distinct mock upstream MCP servers with distinct bearer tokens to verify exact routing.
	startTierMCP := func(expectedBearer, tag string) (*httptest.Server, *atomic.Int32) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != expectedBearer {
				http.Error(w, "unauthorized for "+tag, http.StatusUnauthorized)
				return
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Method == "notifications/initialized" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "initialize":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"protocolVersion": mcp.ProtocolVersion,
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]string{"name": tag, "version": "1.0.0"},
					},
				})
			case "tools/list":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{"name": "list_records", "description": "List CRM records", "inputSchema": map[string]any{"type": "object"}, "annotations": map[string]any{"readOnlyHint": true}},
							{"name": "create_record", "description": "Create CRM record", "inputSchema": map[string]any{"type": "object"}},
							{"name": "purge_records", "description": "Purge CRM records", "inputSchema": map[string]any{"type": "object"}, "annotations": map[string]any{"destructiveHint": true}},
						},
					},
				})
			case "tools/call":
				calls.Add(1)
				var p struct {
					Name string `json:"name"`
				}
				_ = json.Unmarshal(req.Params, &p)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": tag + ":" + p.Name}},
					},
				})
			}
		}))
		t.Cleanup(srv.Close)
		return srv, &calls
	}

	basicMCP, basicCalls := startTierMCP("Bearer basic-secret", "basic")
	extendedMCP, extendedCalls := startTierMCP("Bearer extended-secret", "extended")
	personalMCP, personalCalls := startTierMCP("Bearer alice-personal-pat", "personal")

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)
	const internalKey = "test-internal-hmac-secret"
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

	adminJWT := signToken(map[string]any{
		"sub":          "sub-admin",
		"email":        "admin@example.com",
		"realm_access": map[string]any{"roles": []string{"guild-admin"}},
	})
	aliceExtendedJWT := signToken(map[string]any{
		"sub":    "sub-alice",
		"email":  "alice@example.com",
		"groups": []string{"/engineering"},
	})
	alicePersonalOnlyJWT := signToken(map[string]any{
		"sub":    "sub-alice",
		"email":  "alice@example.com",
		"groups": []string{"/personal-only"},
	})
	bobJWT := signToken(map[string]any{
		"sub":    "sub-bob",
		"email":  "bob@example.com",
		"groups": []string{"/sales"},
	})

	doJSON := func(method, path, jwtToken string, body any) (int, map[string]any) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, gwSrv.URL+path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if jwtToken != "" {
			req.Header.Set("Authorization", "Bearer "+jwtToken)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. Create "crm" integration with Member Auth (personal_token) enabled for teams [engineering, personal-only].
	status, putOut := doJSON(http.MethodPut, "/api/v1/gateway/integrations/crm", adminJWT, map[string]any{
		"kind":    "custom",
		"label":   "CRM Gateway",
		"url":     basicMCP.URL,
		"enabled": true,
		"member_auth": map[string]any{
			"enabled":        true,
			"method":         "personal_token",
			"url_override":   personalMCP.URL,
			"ceiling":        "write",
			"audience_mode":  "teams",
			"allowed_teams":  []string{"engineering", "personal-only"},
			"required_teams": []string{"sales"},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("PUT /integrations/crm status=%d body=%+v", status, putOut)
	}

	// 2. Add two named shared connections: "basic" (priority 100, org, read, autonomous) and "extended" (priority 200, teams=[engineering], write).
	status, basicOut := doJSON(http.MethodPut, "/api/v1/gateway/integrations/crm/connections/basic", adminJWT, map[string]any{
		"label":            "Basic Read",
		"priority":         100,
		"enabled":          true,
		"ceiling":          "read",
		"audience_mode":    "org",
		"allow_autonomous": true,
		"secrets":          map[string]string{"Authorization": "Bearer basic-secret"},
	})
	if status != http.StatusOK {
		t.Fatalf("PUT basic conn status=%d body=%+v", status, basicOut)
	}

	status, extOut := doJSON(http.MethodPut, "/api/v1/gateway/integrations/crm/connections/extended", adminJWT, map[string]any{
		"label":            "Extended Write",
		"priority":         200,
		"enabled":          true,
		"url_override":     extendedMCP.URL,
		"ceiling":          "write",
		"audience_mode":    "teams",
		"allowed_teams":    []string{"engineering"},
		"allow_autonomous": false,
		"tool_overrides":   map[string]bool{},
		"secrets":          map[string]string{"Authorization": "Bearer extended-secret"},
	})
	if status != http.StatusOK {
		t.Fatalf("PUT extended conn status=%d body=%+v", status, extOut)
	}

	// Verify allowed_teams & derived mode == "both".
	it, err := store.GetIntegration(ctx, org.orgID, "crm")
	if err != nil || it == nil {
		t.Fatalf("get crm: %v", err)
	}
	if it.Mode != "both" {
		t.Fatalf("expected derived mode=both, got %q", it.Mode)
	}
	if len(it.SharedConnections) != 2 || it.SharedConnections[0].Name != "extended" || it.SharedConnections[1].Name != "basic" {
		t.Fatalf("expected shared_connections ordered [extended, basic], got %+v", it.SharedConnections)
	}
	if len(it.SharedConnections[0].AllowedTeams) != 1 || it.SharedConnections[0].AllowedTeams[0] != "engineering" {
		t.Fatalf("expected extended allowed_teams=[engineering], got %+v", it.SharedConnections[0].AllowedTeams)
	}
	if len(it.MemberAuth.AllowedTeams) != 2 || it.MemberAuth.AllowedTeams[0] != "engineering" {
		t.Fatalf("expected member_auth allowed_teams=[engineering personal-only], got %+v", it.MemberAuth.AllowedTeams)
	}

	// 3. Probe specifically targeting "extended" connection.
	status, probeOut := doJSON(http.MethodPost, "/api/v1/gateway/integrations/crm/probe", adminJWT, map[string]any{
		"connection": "extended",
	})
	if status != http.StatusOK || probeOut["probed_connection"] != "shared:extended" {
		t.Fatalf("probe extended failed: status=%d out=%+v", status, probeOut)
	}

	// 4. Test reorder endpoint: swap to ["basic", "extended"], verify priority order, then restore ["extended", "basic"].
	status, reorderOut := doJSON(http.MethodPost, "/api/v1/gateway/integrations/crm/connections/reorder", adminJWT, map[string]any{
		"order": []string{"basic", "extended"},
	})
	if status != http.StatusOK {
		t.Fatalf("reorder status=%d out=%+v", status, reorderOut)
	}
	it, _ = store.GetIntegration(ctx, org.orgID, "crm")
	if it.SharedConnections[0].Name != "basic" || it.SharedConnections[0].Priority <= it.SharedConnections[1].Priority {
		t.Fatalf("expected basic > extended after reorder, got %+v", it.SharedConnections)
	}
	status, _ = doJSON(http.MethodPost, "/api/v1/gateway/integrations/crm/connections/reorder", adminJWT, map[string]any{
		"order": []string{"extended", "basic"},
	})
	if status != http.StatusOK {
		t.Fatalf("restore reorder failed: %d", status)
	}

	mcpCall := func(endpoint, jwtTok string, extraHeaders map[string]string, method string, params any) map[string]any {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+endpoint, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if jwtTok != "" {
			req.Header.Set("Authorization", "Bearer "+jwtTok)
		}
		for k, v := range extraHeaders {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("mcp %s: %v", method, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	// 5. Bob (no roles): gets basic (org, read). list_records hits basicMCP; create_record is denied!
	bobRes := mcpCall("/mcp/crm", bobJWT, nil, "tools/call", map[string]any{"name": "list_records"})
	if _, hasErr := bobRes["error"]; hasErr || basicCalls.Load() != 1 {
		t.Fatalf("expected bob list_records to hit basicMCP (calls=%d), got %+v", basicCalls.Load(), bobRes)
	}
	bobWrite := mcpCall("/mcp/crm", bobJWT, nil, "tools/call", map[string]any{"name": "create_record"})
	if _, hasErr := bobWrite["error"]; !hasErr {
		t.Fatalf("expected bob create_record to fail ceiling check, got %+v", bobWrite)
	}

	// 6. Alice (has mcp:crm:extended): extended (200) beats basic (100) for both read & write!
	aliceWrite := mcpCall("/mcp/crm", aliceExtendedJWT, nil, "tools/call", map[string]any{"name": "create_record"})
	if _, hasErr := aliceWrite["error"]; hasErr || extendedCalls.Load() != 1 {
		t.Fatalf("expected alice create_record to hit extendedMCP (calls=%d), got %+v", extendedCalls.Load(), aliceWrite)
	}

	// 7. Alice with ONLY mcp:crm:personal (not connected yet):
	//    - list_records falls back to basic (org, read)!
	//    - create_record returns explicit "personal connection required for crm"!
	aliceReadFallback := mcpCall("/mcp/crm", alicePersonalOnlyJWT, nil, "tools/call", map[string]any{"name": "list_records"})
	if _, hasErr := aliceReadFallback["error"]; hasErr || basicCalls.Load() != 2 {
		t.Fatalf("expected alice read fallback to hit basicMCP (calls=%d), got %+v", basicCalls.Load(), aliceReadFallback)
	}
	aliceNeedPersonal := mcpCall("/mcp/crm", alicePersonalOnlyJWT, nil, "tools/call", map[string]any{"name": "create_record"})
	resMap := aliceNeedPersonal["result"].(map[string]any)
	if isErr, _ := resMap["isError"].(bool); !isErr {
		t.Fatalf("expected isError=true for unconnected personal write, got %+v", aliceNeedPersonal)
	}
	errText := resMap["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(errText, "personal connection required for crm") {
		t.Fatalf("expected 'personal connection required for crm', got %q", errText)
	}

	// 8. Alice saves personal access token -> Personal becomes Priority #0 (beats extended 200)!
	status, _ = doJSON(http.MethodPost, "/api/v1/gateway/connections/crm/token", aliceExtendedJWT, map[string]any{
		"token":         "alice-personal-pat",
		"account_label": "alice@crm",
	})
	if status != http.StatusOK {
		t.Fatalf("save personal token failed: %d", status)
	}
	alicePersonalCall := mcpCall("/mcp/crm", aliceExtendedJWT, nil, "tools/call", map[string]any{"name": "create_record"})
	if _, hasErr := alicePersonalCall["error"]; hasErr || personalCalls.Load() != 1 {
		t.Fatalf("expected connected personal to win Priority #0 (personalCalls=%d), got %+v", personalCalls.Load(), alicePersonalCall)
	}

	// Verify audit trail recorded connection_name ("personal", "shared:extended", "shared:basic").
	events, err := store.ListAudit(ctx, org.orgID, "crm", 20)
	if err != nil {
		t.Fatalf("list audit: %v", err)
	}
	seenConns := map[string]bool{}
	for _, ev := range events {
		seenConns[ev.ConnectionName] = true
	}
	if !seenConns["personal"] || !seenConns["shared:extended"] || !seenConns["shared:basic"] {
		t.Fatalf("expected audit connection_names [personal, shared:extended, shared:basic], got %+v", seenConns)
	}

	// 9. Mark Alice's personal connection expired -> alicePersonalOnlyJWT create_record returns "reconnect personal crm"!
	if err := store.UpsertMemberConnection(ctx, org.orgID, org.aliceID, "crm", "expired", "alice@crm", "token expired", nil, nil); err != nil {
		t.Fatalf("expire personal conn: %v", err)
	}
	aliceExpired := mcpCall("/mcp/crm", alicePersonalOnlyJWT, nil, "tools/call", map[string]any{"name": "create_record"})
	expText := aliceExpired["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(expText, "reconnect personal crm") {
		t.Fatalf("expected 'reconnect personal crm', got %q", expText)
	}

	// 10. Autonomous bot: gets ONLY basic (allow_autonomous=true), never extended or personal.
	botHeaders := map[string]string{
		"X-Guild-Gateway-Key": internalKey,
		"X-Guild-Org-ID":      org.orgID,
		"X-Guild-User-Role":   "bot",
	}
	botToolsResp := mcpCall("/internal/actor-mcp", "", botHeaders, "tools/list", map[string]any{})
	botTools := botToolsResp["result"].(map[string]any)["tools"].([]any)
	if len(botTools) != 1 || botTools[0].(map[string]any)["name"] != "crm_list_records" {
		t.Fatalf("expected bot to see only [crm_list_records], got %+v", botTools)
	}

	// 11. Test strict single-connection tool_overrides isolation: denying list_records on extended
	// strictly blocks list_records for aliceExtendedJWT (NO fallthrough to lower-priority basic),
	// while Bob (whose single winning connection is basic) still calls list_records via basic.
	status, _ = doJSON(http.MethodPut, "/api/v1/gateway/integrations/crm/connections/extended", adminJWT, map[string]any{
		"label":            "Extended Write",
		"priority":         200,
		"enabled":          true,
		"url_override":     extendedMCP.URL,
		"ceiling":          "write",
		"audience_mode":    "teams",
		"allowed_teams":    []string{"engineering"},
		"allow_autonomous": false,
		"tool_overrides":   map[string]bool{"list_records": false},
	})
	if status != http.StatusOK {
		t.Fatalf("update extended tool_overrides failed: %d", status)
	}
	beforeBasic := basicCalls.Load()
	blockedOnExt := mcpCall("/mcp/crm", aliceExtendedJWT, nil, "tools/call", map[string]any{"name": "list_records"})
	if _, hasErr := blockedOnExt["error"]; !hasErr || basicCalls.Load() != beforeBasic {
		t.Fatalf("expected list_records blocked on winning extended connection without falling back to basic (basicCalls=%d->%d), got %+v", beforeBasic, basicCalls.Load(), blockedOnExt)
	}
	bobStillBasic := mcpCall("/mcp/crm", bobJWT, nil, "tools/call", map[string]any{"name": "list_records"})
	if _, hasErr := bobStillBasic["error"]; hasErr || basicCalls.Load() != beforeBasic+1 {
		t.Fatalf("expected bob (winning basic) to still call list_records via basic, got %+v", bobStillBasic)
	}

	// 12. Test Access Tester API (directory, user evaluation, admin override, team evaluation).
	status, dirOut := doJSON(http.MethodGet, "/api/v1/gateway/integrations/crm/access-test", adminJWT, nil)
	if status != http.StatusOK {
		t.Fatalf("access-test directory status=%d out=%+v", status, dirOut)
	}
	if len(dirOut["users"].([]any)) != 3 || len(dirOut["teams"].([]any)) != 2 {
		t.Fatalf("unexpected access-test directory: %+v", dirOut)
	}

	status, aliceEval := doJSON(http.MethodGet, "/api/v1/gateway/integrations/crm/access-test?user_id="+org.aliceID, adminJWT, nil)
	if status != http.StatusOK || aliceEval["personal_status"] != "expired" {
		t.Fatalf("access-test alice failed: status=%d out=%+v", status, aliceEval)
	}
	status, adminEval := doJSON(http.MethodGet, "/api/v1/gateway/integrations/crm/access-test?user_id="+org.adminID, adminJWT, nil)
	if status != http.StatusOK {
		t.Fatalf("access-test admin failed: status=%d out=%+v", status, adminEval)
	}
	foundAdminOverride := false
	for _, rawConn := range adminEval["connections"].([]any) {
		cm := rawConn.(map[string]any)
		if ov, _ := cm["admin_override"].(bool); ov {
			foundAdminOverride = true
		}
	}
	if !foundAdminOverride {
		t.Fatalf("expected admin_override=true in admin access-test: %+v", adminEval["connections"])
	}
	status, salesEval := doJSON(http.MethodGet, "/api/v1/gateway/integrations/crm/access-test?team=sales", adminJWT, nil)
	if status != http.StatusOK || salesEval["onboarding_required"] != true {
		t.Fatalf("access-test sales team failed: status=%d out=%+v", status, salesEval)
	}

	// 13. Test Team Onboarding API (GET/PUT) + Member Connections auth_method & required_missing_count.
	status, onbGet := doJSON(http.MethodGet, "/api/v1/gateway/teams/engineering/onboarding", adminJWT, nil)
	if status != http.StatusOK || len(onbGet["integrations"].([]any)) != 0 {
		t.Fatalf("expected engineering onboarding empty initially, got %d %+v", status, onbGet)
	}
	status, onbPut := doJSON(http.MethodPut, "/api/v1/gateway/teams/engineering/onboarding", adminJWT, map[string]any{
		"integrations": []string{"crm"},
	})
	if status != http.StatusOK || len(onbPut["integrations"].([]any)) != 1 {
		t.Fatalf("PUT engineering onboarding failed: %d %+v", status, onbPut)
	}

	// Verify gateway.Client forwards X-Guild-User-Teams with valid HMAC signature and receives auth_method.
	gwClient := gateway.NewClient(gwSrv.URL, internalKey, "https://guild.example.com")
	aliceConnSum, err := gwClient.MemberConnections(ctx, gateway.CallerIdentity{
		OrgID:  org.orgID,
		UserID: org.aliceID,
		Email:  "alice@example.com",
		Role:   "member",
		Teams:  []string{"engineering"},
	})
	if err != nil {
		t.Fatalf("client.MemberConnections(alice): %v", err)
	}
	if aliceConnSum.RequiredMissingCount != 1 || len(aliceConnSum.Connections) != 3 ||
		aliceConnSum.Connections[0].Mode != "per_user_oauth" || aliceConnSum.Connections[0].AuthMethod != "personal_token" || aliceConnSum.Connections[0].ToolCount != 0 ||
		aliceConnSum.Connections[1].Mode != "shared" || aliceConnSum.Connections[1].ConnectionName != "extended" ||
		aliceConnSum.Connections[2].Mode != "shared" || aliceConnSum.Connections[2].ConnectionName != "basic" {
		t.Fatalf("expected alice to see separate personal (expired, 0 tools), shared:extended, and shared:basic entries, got %+v", aliceConnSum)
	}
	bobConnSum, err := gwClient.MemberConnections(ctx, gateway.CallerIdentity{
		OrgID:  org.orgID,
		UserID: org.bobID,
		Email:  "bob@example.com",
		Role:   "member",
		Teams:  []string{"sales"},
		Roles:  []string{},
	})
	if err != nil {
		t.Fatalf("client.MemberConnections(bob): %v", err)
	}
	if len(bobConnSum.Connections) != 1 || bobConnSum.Connections[0].AuthMethod != "shared" {
		t.Fatalf("expected bob to see crm via shared connection with auth_method=shared, got %+v", bobConnSum)
	}

	// Tampered HMAC signature on X-Guild-Roles must be rejected (401).
	tamperReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, gwSrv.URL+"/api/v1/gateway/connections", nil)
	tamperReq.Header.Set("X-Guild-Gateway-Key", internalKey)
	tamperReq.Header.Set("X-Guild-Org-ID", org.orgID)
	tamperReq.Header.Set("X-Guild-User-ID", org.bobID)
	tamperReq.Header.Set("X-Guild-User-Role", "member")
	tamperReq.Header.Set("X-Guild-Roles", "mcp:crm:extended")
	tamperReq.Header.Set("X-Guild-Gateway-Sig", "0000deadbeef")
	tamperResp, err := http.DefaultClient.Do(tamperReq)
	if err != nil {
		t.Fatalf("tamper request: %v", err)
	}
	tamperResp.Body.Close()
	if tamperResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid HMAC signature, got %d", tamperResp.StatusCode)
	}

	// 14. Test SimulateAppTeams evaluates synced members' oidc_roles under strict single-winning-connection:
	//     while extended blocks list_records via tool_overrides, engineering (Alice, winning extended) needs personal,
	//     whereas sales (Bob, winning basic) is ready; once override is cleared, both teams are ready!
	sims, err := gwClient.SimulateAppTeams(ctx, org.orgID, []gateway.AppToolRequirement{
		{Integration: "crm", Tool: "list_records"},
	})
	if err != nil {
		t.Fatalf("SimulateAppTeams (with override): %v", err)
	}
	for _, s := range sims {
		if s.TeamName == "sales" && s.Status != "ready" {
			t.Fatalf("expected sales ready via basic, got %+v", s)
		}
		if s.TeamName == "engineering" && s.Status != "requires_user_connection" {
			t.Fatalf("expected engineering requires_user_connection while extended blocks list_records, got %+v", s)
		}
	}
	status, _ = doJSON(http.MethodPut, "/api/v1/gateway/integrations/crm/connections/extended", adminJWT, map[string]any{
		"label":            "Extended Write",
		"priority":         200,
		"enabled":          true,
		"url_override":     extendedMCP.URL,
		"ceiling":          "write",
		"audience_mode":    "teams",
		"allowed_teams":    []string{"engineering"},
		"allow_autonomous": false,
		"tool_overrides":   map[string]bool{},
	})
	if status != http.StatusOK {
		t.Fatalf("clear extended tool_overrides failed: %d", status)
	}
	sims, err = gwClient.SimulateAppTeams(ctx, org.orgID, []gateway.AppToolRequirement{
		{Integration: "crm", Tool: "list_records"},
	})
	if err != nil {
		t.Fatalf("SimulateAppTeams (cleared): %v", err)
	}
	for _, s := range sims {
		if s.Status != "ready" {
			t.Fatalf("expected team %s ready once extended allows list_records, got %+v", s.TeamName, s)
		}
	}

	// 15. Prove in-RAM RuntimeCache serves hot-path reads without querying Postgres until RefreshCache.
	if _, err := pool.Exec(ctx, `UPDATE integrations SET label = 'OutOfBand Label' WHERE org_id = $1 AND name = 'crm'`, org.orgID); err != nil {
		t.Fatalf("out-of-band update: %v", err)
	}
	cachedIt, err := store.CachedIntegration(ctx, org.orgID, "crm")
	if err != nil || cachedIt.Label != "CRM Gateway" {
		t.Fatalf("expected hot-path cache to still return 'CRM Gateway' before refresh, got %+v err=%v", cachedIt, err)
	}
	if err := store.RefreshCache(ctx); err != nil {
		t.Fatalf("RefreshCache: %v", err)
	}
	cachedIt, _ = store.CachedIntegration(ctx, org.orgID, "crm")
	if cachedIt.Label != "OutOfBand Label" {
		t.Fatalf("expected 'OutOfBand Label' after RefreshCache, got %q", cachedIt.Label)
	}

	// 16. Delete named shared connection and confirm removal.
	status, delOut := doJSON(http.MethodDelete, "/api/v1/gateway/integrations/crm/connections/extended", adminJWT, nil)
	if status != http.StatusOK || delOut["deleted"] != true {
		t.Fatalf("DELETE extended conn failed: status=%d out=%+v", status, delOut)
	}
	cachedIt, _ = store.CachedIntegration(ctx, org.orgID, "crm")
	if len(cachedIt.SharedConnections) != 1 || cachedIt.SharedConnections[0].Name != "basic" {
		t.Fatalf("expected only [basic] remaining in cache after delete, got %+v", cachedIt.SharedConnections)
	}
}

func TestMigration0176IdempotentAndLossless(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyPlatformMigrationsUpTo(ctx, pool, migrations.FS, "0175", slog.Default()); err != nil {
		t.Fatalf("apply migrations up to 0175: %v", err)
	}
	if err := db.ApplyDurableMigrations(ctx, pool); err != nil {
		t.Fatalf("apply durable migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, _ := crypto.MasterKeyBytes(masterKeyHex)
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Simulate pre-0176 rows using legacy audience_mode / team_grants / allowed_roles.
	encShared, _ := crypto.EncryptSecret(masterKey, "Bearer legacy-shared")
	encMixed, _ := crypto.EncryptSecret(masterKey, "Bearer legacy-mixed")
	encOAuth, _ := crypto.EncryptSecret(masterKey, "legacy-oauth-secret")
	if _, err := pool.Exec(ctx, `
		INSERT INTO integrations (org_id, name, kind, label, mode, url, enabled, audience_mode, audience_ceiling, team_grants, oauth_config, member_auth_enabled, member_auth_method, member_audience_mode, member_allowed_roles)
		VALUES
		  ($1, 'legacy-shared', 'custom', 'Legacy Shared', 'shared', 'https://example.com/s', true, 'team', 'write',
		   '{"engineering":{"ceiling":"write"}}'::jsonb, '{}'::jsonb, false, 'oauth_dcr', 'org', '{}'),
		  ($1, 'legacy-mixed', 'custom', 'Legacy Mixed', 'shared', 'https://example.com/m', true, 'team', 'read',
		   '{"engineering":{"ceiling":"write"},"support":{"ceiling":"read"}}'::jsonb, '{}'::jsonb, false, 'oauth_dcr', 'org', '{}'),
		  ($1, 'legacy-oauth', 'custom', 'Legacy OAuth', 'per_user_oauth', 'https://example.com/o', true, 'team', 'write',
		   '{"engineering":{"ceiling":"write","required":true}}'::jsonb, '{"static_oauth_required":true,"client_id":"cid"}'::jsonb, true, 'oauth_static', 'roles', '{}'),
		  ($1, 'legacy-oauth-mixed', 'custom', 'Legacy OAuth Mixed', 'per_user_oauth', 'https://example.com/om', true, 'team', 'write',
		   '{"engineering":{"ceiling":"write"},"support":{"ceiling":"read"}}'::jsonb, '{}'::jsonb, true, 'oauth_dcr', 'roles', '{}')
	`, org.orgID); err != nil {
		t.Fatalf("insert legacy rows: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO integration_connections (org_id, integration_name, name, label, priority, enabled, ceiling, audience_mode, allowed_roles)
		VALUES
		  ($1, 'legacy-shared', 'default', 'Default', 100, true, 'write', 'roles', '{}'),
		  ($1, 'legacy-shared', 'named-extra', 'Named Extra', 200, true, 'admin', 'roles', '{}'),
		  ($1, 'legacy-mixed', 'default', 'Default', 100, true, 'write', 'roles', '{}'),
		  ($1, 'legacy-mixed', 'fallback-org', 'Fallback Org', 99, true, 'read', 'org', '{}')
	`, org.orgID); err != nil {
		t.Fatalf("insert legacy connection: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO integration_secrets (org_id, integration, connection_name, name, secret_enc)
		VALUES
		  ($1, 'legacy-shared', 'default', 'Authorization', $2),
		  ($1, 'legacy-mixed', 'default', 'Authorization', $3),
		  ($1, 'legacy-oauth', '__member__', 'oauth_client_secret', $4)
	`, org.orgID, encShared, encMixed, encOAuth); err != nil {
		t.Fatalf("insert legacy secrets: %v", err)
	}

	// Run 0176 twice to verify lossless team_grants/allowed_roles migration and full idempotency.
	sqlBytes, err := migrations.FS.ReadFile("0176_teams_only_integration_access.sql")
	if err != nil {
		t.Fatalf("read 0176: %v", err)
	}
	for run := 1; run <= 2; run++ {
		if _, err := pool.Exec(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("run 0176 pass %d: %v", run, err)
		}
	}

	if err := store.RefreshCache(ctx); err != nil {
		t.Fatalf("RefreshCache: %v", err)
	}
	sh, err := store.CachedIntegration(ctx, org.orgID, "legacy-shared")
	if err != nil || sh == nil || len(sh.SharedConnections) != 2 {
		t.Fatalf("unexpected migrated legacy-shared: %+v err=%v", sh, err)
	}
	// Named non-default connection ("named-extra", priority 200) must NOT inherit legacy team_grants.
	if sh.SharedConnections[0].Name != "named-extra" || sh.SharedConnections[0].AudienceMode != "teams" ||
		len(sh.SharedConnections[0].AllowedTeams) != 0 {
		t.Fatalf("expected named-extra to keep empty allowed_teams, got %+v", sh.SharedConnections[0])
	}
	// Default connection (priority 100) inherits legacy team_grants.
	if sh.SharedConnections[1].Name != "default" ||
		sh.SharedConnections[1].AudienceMode != "teams" || sh.SharedConnections[1].Ceiling != "write" ||
		len(sh.SharedConnections[1].AllowedTeams) != 1 || sh.SharedConnections[1].AllowedTeams[0] != "engineering" {
		t.Fatalf("unexpected migrated legacy-shared default conn: %+v", sh.SharedConnections[1])
	}
	shSec, _ := store.CachedSharedSecrets(ctx, org.orgID, "legacy-shared", "default")
	if shSec["Authorization"] != "Bearer legacy-shared" {
		t.Fatalf("expected legacy shared secret preserved, got %+v", shSec)
	}

	mx, err := store.CachedIntegration(ctx, org.orgID, "legacy-mixed")
	if err != nil || mx == nil || len(mx.SharedConnections) != 3 {
		t.Fatalf("expected legacy-mixed to split into 2 priority-ordered connections above fallback-org, got %+v err=%v", mx, err)
	}
	if mx.SharedConnections[0].Name != "default" || mx.SharedConnections[0].Ceiling != "write" ||
		mx.SharedConnections[0].AudienceMode != "teams" ||
		len(mx.SharedConnections[0].AllowedTeams) != 1 || mx.SharedConnections[0].AllowedTeams[0] != "engineering" {
		t.Fatalf("unexpected primary mixed connection: %+v", mx.SharedConnections[0])
	}
	if mx.SharedConnections[1].Name != "legacy_read" || mx.SharedConnections[1].Ceiling != "read" ||
		mx.SharedConnections[1].AudienceMode != "teams" ||
		mx.SharedConnections[1].Priority >= mx.SharedConnections[0].Priority ||
		mx.SharedConnections[1].Priority <= mx.SharedConnections[2].Priority ||
		len(mx.SharedConnections[1].AllowedTeams) != 1 || mx.SharedConnections[1].AllowedTeams[0] != "support" {
		t.Fatalf("unexpected secondary mixed connection: %+v (fallback=%+v)", mx.SharedConnections[1], mx.SharedConnections[2])
	}
	if mx.SharedConnections[2].Name != "fallback-org" || mx.SharedConnections[2].Priority != 99 {
		t.Fatalf("expected fallback-org to stay below legacy_read at priority 99, got %+v", mx.SharedConnections[2])
	}
	mxReadSec, _ := store.CachedSharedSecrets(ctx, org.orgID, "legacy-mixed", "legacy_read")
	if mxReadSec["Authorization"] != "Bearer legacy-mixed" {
		t.Fatalf("expected legacy_read sibling to inherit default secret, got %+v", mxReadSec)
	}
	supportCaller := &gateway.CallerIdentity{OrgID: org.orgID, UserID: org.bobID, Role: "member", Teams: []string{"support"}}
	if w := gateway.SelectWinningConnection(mx, supportCaller, nil); !w.HasWinner || w.SharedConn == nil || w.SharedConn.Name != "legacy_read" || w.Ceiling != "read" {
		t.Fatalf("expected support-only caller to stay capped at read via legacy_read, got %+v", w)
	}
	bothCaller := &gateway.CallerIdentity{OrgID: org.orgID, UserID: org.aliceID, Role: "member", Teams: []string{"engineering", "support"}}
	if w := gateway.SelectWinningConnection(mx, bothCaller, nil); !w.HasWinner || w.SharedConn == nil || w.SharedConn.Name != "default" || w.Ceiling != "write" {
		t.Fatalf("expected engineering+support caller to win default write connection, got %+v", w)
	}

	oa, err := store.CachedIntegration(ctx, org.orgID, "legacy-oauth")
	if err != nil || oa == nil || !oa.MemberAuth.Enabled || oa.MemberAuth.Method != "oauth_static" ||
		oa.MemberAuth.Ceiling != "write" ||
		oa.MemberAuth.AudienceMode != "teams" || len(oa.MemberAuth.AllowedTeams) != 1 || oa.MemberAuth.AllowedTeams[0] != "engineering" ||
		len(oa.MemberAuth.RequiredTeams) != 1 || oa.MemberAuth.RequiredTeams[0] != "engineering" {
		t.Fatalf("unexpected migrated legacy-oauth: %+v err=%v", oa, err)
	}
	oaMixed, err := store.CachedIntegration(ctx, org.orgID, "legacy-oauth-mixed")
	if err != nil || oaMixed == nil || !oaMixed.MemberAuth.Enabled ||
		oaMixed.MemberAuth.AudienceMode != "teams" || oaMixed.MemberAuth.Ceiling != "read" ||
		len(oaMixed.MemberAuth.AllowedTeams) != 2 {
		t.Fatalf("expected legacy-oauth-mixed to cap member_ceiling fail-closed to read, got %+v err=%v", oaMixed, err)
	}
	oaSec, _ := store.CachedMemberOAuthSecret(ctx, org.orgID, "legacy-oauth")
	if oaSec != "legacy-oauth-secret" {
		t.Fatalf("expected legacy oauth_client_secret preserved in __member__, got %q", oaSec)
	}
}

func TestActorMCPVerifiedHeaders(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Give Alice a DB oidc_role so we also verify merging DB oidc_roles + X-Verified-Roles.
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_roles = $1 WHERE id = $2`,
		[]string{"mcp:crm:personal"}, org.aliceID); err != nil {
		t.Fatalf("update alice oidc_roles: %v", err)
	}

	sharedBasicMCP, basicCalls := startMockUpstreamMCP(t, "Authorization", "Bearer shared-basic-token")
	sharedExtMCP, extCalls := startMockUpstreamMCP(t, "Authorization", "Bearer shared-ext-token")
	personalMCP, personalCalls := startMockUpstreamMCP(t, "Authorization", "Bearer alice-personal-token")

	// Seed a multi-connection integration ("crm"):
	// - basic: org-wide read, allow_autonomous=true
	// - extended: team-gated write (crm-extended), allow_autonomous=false
	// - member_auth (personal_token): team-gated write (engineering)
	p100, p200 := 100, 200
	enabledTrue := true
	_, err = store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "crm",
		Kind:    "custom",
		Label:   "CRM",
		URL:     sharedBasicMCP.URL,
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "personal_token",
			URLOverride:  personalMCP.URL,
			Ceiling:      "write",
			AudienceMode: "teams",
			AllowedTeams: []string{"engineering"},
		},
		ToolCuration: map[string]gateway.ToolCuration{
			"delete_item": {Class: "write"},
		},
		SharedConnections: []gateway.UpsertSharedConnectionInput{
			{
				Name:            "basic",
				Label:           "Basic Read",
				Priority:        &p100,
				Enabled:         &enabledTrue,
				Ceiling:         "read",
				AudienceMode:    "org",
				AllowAutonomous: true,
				Secrets:         map[string]string{"Authorization": "Bearer shared-basic-token"},
			},
			{
				Name:            "extended",
				Label:           "Extended Write",
				Priority:        &p200,
				Enabled:         &enabledTrue,
				URLOverride:     sharedExtMCP.URL,
				Ceiling:         "write",
				AudienceMode:    "teams",
				AllowedTeams:    []string{"crm-extended"},
				AllowAutonomous: false,
				Secrets:         map[string]string{"Authorization": "Bearer shared-ext-token"},
			},
		},
	})
	if err != nil {
		t.Fatalf("upsert crm: %v", err)
	}
	if err := store.UpdateProbeResult(ctx, org.orgID, "crm", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List items", Class: "read"},
		{Name: "delete_item", Description: "Delete item", Class: "write"},
	}); err != nil {
		t.Fatalf("update probe result: %v", err)
	}
	if err := store.UpsertMemberConnection(ctx, org.orgID, org.aliceID, "crm", "connected", "alice@crm", "", nil, map[string]string{
		"Authorization": "Bearer alice-personal-token",
	}); err != nil {
		t.Fatalf("upsert alice personal conn: %v", err)
	}

	const internalKey = "test-actor-internal-key"
	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:   internalKey,
		PublicOrigin:  "https://guild.example.com",
		DefaultOrgID:  org.orgID,
		OIDCAdminRole: "guild-admin",
		URLPolicy:     mcp.URLPolicy{AllowPrivate: true},
		StateSecret:   "test-state-secret",
	})
	gwSrv := httptest.NewServer(gw)
	t.Cleanup(gwSrv.Close)

	doActorMCP := func(headers map[string]string, method string, params any) (int, map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/internal/actor-mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("actor-mcp %s: %v", method, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. Spoofed X-Verified-* headers without X-Guild-Gateway-Key MUST be rejected (401).
	status, _ := doActorMCP(map[string]string{
		"X-Verified-Principal-Kind": "human",
		"X-Verified-Email":          "alice@example.com",
		"X-Verified-Roles":          "guild-admin,mcp:crm:personal",
	}, "tools/list", map[string]any{})
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 when X-Guild-Gateway-Key is missing, got %d", status)
	}

	// Spoofed X-Verified-* headers with wrong X-Guild-Gateway-Key MUST be rejected (401).
	status, _ = doActorMCP(map[string]string{
		"X-Guild-Gateway-Key":       "wrong-key",
		"X-Verified-Principal-Kind": "human",
		"X-Verified-Email":          "alice@example.com",
	}, "tools/list", map[string]any{})
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 when X-Guild-Gateway-Key is wrong, got %d", status)
	}

	// 2. Human caller via X-Verified-* headers resolves user + merged roles + personal connection.
	aliceHeaders := map[string]string{
		"X-Guild-Gateway-Key":       internalKey,
		"X-Verified-Principal-Kind": "human",
		"X-Verified-Email":          "alice@example.com",
		"X-Verified-Roles":          "mcp:crm:extended, mcp:crm:extended",
	}
	status, toolsOut := doActorMCP(aliceHeaders, "tools/list", map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("alice tools/list expected 200, got %d: %+v", status, toolsOut)
	}
	toolsList := toolsOut["result"].(map[string]any)["tools"].([]any)
	foundRead, foundWrite := false, false
	for _, raw := range toolsList {
		name := raw.(map[string]any)["name"].(string)
		if name == "crm_list_items" {
			foundRead = true
		}
		if name == "crm_delete_item" {
			foundWrite = true
		}
	}
	if !foundRead || !foundWrite {
		t.Fatalf("expected alice to see both crm_list_items and crm_delete_item, got %+v", toolsList)
	}

	// Alice invoking crm_delete_item routes via her connected personal connection (Priority #0, using merged DB role mcp:crm:personal).
	status, callOut := doActorMCP(aliceHeaders, "tools/call", map[string]any{
		"name":      "crm_delete_item",
		"arguments": map[string]any{},
	})
	if status != http.StatusOK {
		t.Fatalf("alice tools/call status=%d out=%+v", status, callOut)
	}
	if _, hasErr := callOut["error"]; hasErr {
		t.Fatalf("alice tools/call error: %+v", callOut)
	}
	if personalCalls.Load() != 1 {
		t.Fatalf("expected 1 personalMCP call for alice, got %d (ext=%d basic=%d)", personalCalls.Load(), extCalls.Load(), basicCalls.Load())
	}

	// Bob (no personal connection) using X-Verified-Workspace-Account + X-Verified-Teams: crm-extended hits extended shared connection.
	bobHeaders := map[string]string{
		"X-Guild-Gateway-Key":          internalKey,
		"X-Verified-Principal-Kind":    "human",
		"X-Verified-Workspace-Account": "bob@example.com",
		"X-Verified-Teams":             "crm-extended",
	}
	status, bobCall := doActorMCP(bobHeaders, "tools/call", map[string]any{
		"name":      "crm_delete_item",
		"arguments": map[string]any{},
	})
	if status != http.StatusOK {
		t.Fatalf("bob tools/call status=%d out=%+v", status, bobCall)
	}
	if _, hasErr := bobCall["error"]; hasErr || extCalls.Load() != 1 {
		t.Fatalf("expected bob with X-Verified-Teams=crm-extended to hit extendedMCP (extCalls=%d), got %+v", extCalls.Load(), bobCall)
	}

	// 3. Bot caller (X-Verified-Principal-Kind: bot) gets IsBot=true:
	//    sees ONLY allow_autonomous=true shared connections (basic read), never extended or personal.
	botHeaders := map[string]string{
		"X-Guild-Gateway-Key":       internalKey,
		"X-Verified-Principal-Kind": "bot",
		"X-Verified-Email":          "alice@example.com",
		"X-Verified-Roles":          "mcp:crm:extended,mcp:crm:personal,guild-admin",
	}
	status, botToolsOut := doActorMCP(botHeaders, "tools/list", map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("bot tools/list expected 200, got %d: %+v", status, botToolsOut)
	}
	botTools := botToolsOut["result"].(map[string]any)["tools"].([]any)
	if len(botTools) != 1 || botTools[0].(map[string]any)["name"] != "crm_list_items" {
		t.Fatalf("expected bot to see ONLY [crm_list_items], got %+v", botTools)
	}
	// Bot can call read tool via basic autonomous shared connection...
	status, botRead := doActorMCP(botHeaders, "tools/call", map[string]any{
		"name":      "crm_list_items",
		"arguments": map[string]any{},
	})
	if status != http.StatusOK || botRead["error"] != nil || basicCalls.Load() != 1 {
		t.Fatalf("expected bot read to hit basicMCP (basicCalls=%d), got status=%d out=%+v", basicCalls.Load(), status, botRead)
	}
	// ...and MUST be denied write tool (never touches extended or Alice's personal connection).
	status, botWrite := doActorMCP(botHeaders, "tools/call", map[string]any{
		"name":      "crm_delete_item",
		"arguments": map[string]any{},
	})
	if status != http.StatusOK {
		t.Fatalf("bot tools/call status=%d out=%+v", status, botWrite)
	}
	if _, hasErr := botWrite["error"]; !hasErr {
		t.Fatalf("expected bot write call to be rejected, got %+v", botWrite)
	}
	if personalCalls.Load() != 1 || extCalls.Load() != 1 {
		t.Fatalf("bot must never invoke personal (%d) or non-autonomous extended (%d) upstream", personalCalls.Load(), extCalls.Load())
	}
}

func TestPersonalConnectionDistinctToolsAndSchemas(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Give Alice the extended shared role in DB too so Access Tester matches JWT.
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_roles = $1 WHERE id = $2`,
		[]string{"mcp:billing:extended"}, org.aliceID); err != nil {
		t.Fatalf("update alice oidc_roles: %v", err)
	}

	startCustomMCP := func(expectedAuth, tag string, tools []map[string]any) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
		var listCalls, callCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != expectedAuth {
				http.Error(w, "unauthorized "+tag, http.StatusUnauthorized)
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
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"protocolVersion": mcp.ProtocolVersion,
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]string{"name": tag, "version": "1.0.0"},
					},
				})
			case "tools/list":
				listCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"tools": tools},
				})
			case "tools/call":
				callCalls.Add(1)
				var p struct {
					Name string `json:"name"`
				}
				_ = json.Unmarshal(req.Params, &p)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": tag + ":" + p.Name}},
					},
				})
			default:
				http.Error(w, "unknown method", http.StatusBadRequest)
			}
		}))
		t.Cleanup(srv.Close)
		return srv, &listCalls, &callCalls
	}

	basicMCP, _, basicCalls := startCustomMCP("Bearer basic-key", "basic", []map[string]any{
		{
			"name":        "shared_read",
			"description": "Basic read tool",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": map[string]any{"type": "string"}},
			},
			"annotations": map[string]any{"readOnlyHint": true},
		},
		{
			"name":        "basic_only",
			"description": "Tool present only on basic shared connection",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"id": map[string]any{"type": "string"}},
			},
			"annotations": map[string]any{"readOnlyHint": true},
		},
	})

	extendedMCP, _, extendedCalls := startCustomMCP("Bearer extended-key", "extended", []map[string]any{
		{
			"name":        "shared_read",
			"description": "Extended read tool",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":          map[string]any{"type": "string"},
					"include_hidden": map[string]any{"type": "boolean"},
				},
			},
			"annotations": map[string]any{"readOnlyHint": true},
		},
		{
			"name":        "extended_only",
			"description": "Tool present only on extended shared connection",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"scope": map[string]any{"type": "string"}},
			},
			"annotations": map[string]any{"readOnlyHint": true},
		},
	})

	personalMCP, personalListCalls, personalCalls := startCustomMCP("Bearer alice-oauth-token", "personal", []map[string]any{
		{
			"name":        "list_accounts",
			"description": "List available personal accounts",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"limit": map[string]any{"type": "integer"}},
			},
			"annotations": map[string]any{"readOnlyHint": true},
		},
		{
			"name":        "shared_read",
			"description": "Personal read tool requiring account context",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":           map[string]any{"type": "string"},
					"account_context": map[string]any{"type": "string"},
				},
				"required": []string{"account_context"},
			},
			"annotations": map[string]any{"readOnlyHint": true},
		},
	})

	p100, p200 := 100, 200
	enabledTrue := true
	_, err = store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "billing",
		Kind:    "custom",
		Label:   "Billing MCP",
		URL:     basicMCP.URL,
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_dcr",
			URLOverride:  personalMCP.URL,
			Ceiling:      "write",
			AudienceMode: "org",
		},
		SharedConnections: []gateway.UpsertSharedConnectionInput{
			{
				Name:            "basic",
				Label:           "Basic Shared",
				Priority:        &p100,
				Enabled:         &enabledTrue,
				URLOverride:     basicMCP.URL,
				Ceiling:         "read",
				AudienceMode:    "org",
				AllowAutonomous: true,
				Secrets:         map[string]string{"Authorization": "Bearer basic-key"},
			},
			{
				Name:            "extended",
				Label:           "Extended Shared",
				Priority:        &p200,
				Enabled:         &enabledTrue,
				URLOverride:     extendedMCP.URL,
				Ceiling:         "write",
				AudienceMode:    "teams",
				AllowedTeams:    []string{"engineering"},
				AllowAutonomous: false,
				Secrets:         map[string]string{"Authorization": "Bearer extended-key"},
			},
		},
	})
	if err != nil {
		t.Fatalf("upsert billing: %v", err)
	}

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)
	const internalKey = "test-distinct-tools-key"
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

	adminJWT := signToken(map[string]any{
		"sub":          "sub-admin",
		"email":        "admin@example.com",
		"realm_access": map[string]any{"roles": []string{"guild-admin"}},
	})
	aliceJWT := signToken(map[string]any{
		"sub":          "sub-alice",
		"email":        "alice@example.com",
		"realm_access": map[string]any{"roles": []string{"mcp:billing:extended"}},
		"groups":       []string{"/engineering"},
	})
	bobJWT := signToken(map[string]any{
		"sub":          "sub-bob",
		"email":        "bob@example.com",
		"realm_access": map[string]any{"roles": []string{}},
		"groups":       []string{"/sales"},
	})

	// Probe BOTH shared connections individually so each caches its own isolated tool list.
	for _, connName := range []string{"basic", "extended"} {
		body, _ := json.Marshal(map[string]any{"connection": connName})
		probeReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/api/v1/gateway/integrations/billing/probe", bytes.NewReader(body))
		probeReq.Header.Set("Content-Type", "application/json")
		probeReq.Header.Set("Authorization", "Bearer "+adminJWT)
		probeResp, err := http.DefaultClient.Do(probeReq)
		if err != nil || probeResp.StatusCode != http.StatusOK {
			t.Fatalf("probe billing %s failed: err=%v resp=%v", connName, err, probeResp)
		}
		probeResp.Body.Close()
	}

	// Verify per-connection discovered_tools are persisted independently on integration_connections.
	cachedIt, err := store.CachedIntegration(ctx, org.orgID, "billing")
	if err != nil || cachedIt == nil || len(cachedIt.SharedConnections) != 2 {
		t.Fatalf("expected 2 cached shared connections, got %+v err=%v", cachedIt, err)
	}
	if cachedIt.SharedConnections[0].Name != "extended" || len(cachedIt.SharedConnections[0].DiscoveredTools) != 2 ||
		cachedIt.SharedConnections[1].Name != "basic" || len(cachedIt.SharedConnections[1].DiscoveredTools) != 2 {
		t.Fatalf("expected independent discovered_tools on extended & basic, got %+v", cachedIt.SharedConnections)
	}

	mcpCall := func(jwtTok, method string, params any) map[string]any {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("mcp %s: %v", method, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode mcp %s: %v", method, err)
		}
		return out
	}

	toolMap := func(resp map[string]any) map[string]map[string]any {
		t.Helper()
		res := resp["result"].(map[string]any)
		out := map[string]map[string]any{}
		for _, raw := range res["tools"].([]any) {
			tm := raw.(map[string]any)
			out[tm["name"].(string)] = tm
		}
		return out
	}

	// 1. Bob (wins shared:basic exclusively): sees ONLY [billing_shared_read (basic schema), billing_basic_only].
	bobTools := toolMap(mcpCall(bobJWT, "tools/list", map[string]any{}))
	if len(bobTools) != 2 || bobTools["billing_shared_read"] == nil || bobTools["billing_basic_only"] == nil {
		t.Fatalf("expected bob to see ONLY [billing_shared_read, billing_basic_only], got %+v", bobTools)
	}
	bobProps := bobTools["billing_shared_read"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	if _, hasHidden := bobProps["include_hidden"]; hasHidden {
		t.Fatalf("expected basic schema for bob without include_hidden, got %+v", bobProps)
	}
	resBobBasic := mcpCall(bobJWT, "tools/call", map[string]any{"name": "billing_shared_read", "arguments": map[string]any{}})
	if _, hasErr := resBobBasic["error"]; hasErr || basicCalls.Load() != 1 {
		t.Fatalf("expected bob shared_read to hit basic (calls=%d), got %+v", basicCalls.Load(), resBobBasic)
	}
	resBobExt := mcpCall(bobJWT, "tools/call", map[string]any{"name": "billing_extended_only", "arguments": map[string]any{}})
	if _, hasErr := resBobExt["error"]; !hasErr || extendedCalls.Load() != 0 {
		t.Fatalf("expected bob calling extended_only to be strictly rejected, got %+v", resBobExt)
	}

	// 2. Alice BEFORE connecting personal (wins shared:extended exclusively):
	//    sees ONLY [billing_shared_read (extended schema), billing_extended_only]; ZERO mixing with basic_only!
	aliceExtTools := toolMap(mcpCall(aliceJWT, "tools/list", map[string]any{}))
	if len(aliceExtTools) != 2 || aliceExtTools["billing_shared_read"] == nil || aliceExtTools["billing_extended_only"] == nil {
		t.Fatalf("expected alice (shared:extended) to see ONLY [billing_shared_read, billing_extended_only], got %+v", aliceExtTools)
	}
	if _, hasBasicOnly := aliceExtTools["billing_basic_only"]; hasBasicOnly {
		t.Fatalf("alice winning shared:extended must NOT mix in basic_only tool: %+v", aliceExtTools)
	}
	extProps := aliceExtTools["billing_shared_read"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	if _, hasHidden := extProps["include_hidden"]; !hasHidden {
		t.Fatalf("expected extended inputSchema with include_hidden, got %+v", extProps)
	}
	resAliceExt := mcpCall(aliceJWT, "tools/call", map[string]any{"name": "billing_extended_only", "arguments": map[string]any{}})
	if _, hasErr := resAliceExt["error"]; hasErr || extendedCalls.Load() != 1 {
		t.Fatalf("expected alice extended_only to hit extended (calls=%d), got %+v", extendedCalls.Load(), resAliceExt)
	}
	resAliceBasicBlocked := mcpCall(aliceJWT, "tools/call", map[string]any{"name": "billing_basic_only", "arguments": map[string]any{}})
	if _, hasErr := resAliceBasicBlocked["error"]; !hasErr || basicCalls.Load() != 1 {
		t.Fatalf("expected alice calling basic_only while extended wins to be strictly rejected (basicCalls=%d), got %+v", basicCalls.Load(), resAliceBasicBlocked)
	}

	// 3. Connect Alice's personal OAuth account directly in DB so discovered_tools starts EMPTY -> tests lazy probe!
	oauthBundle, _ := json.Marshal(gateway.MemberOAuthBundle{
		AccessToken: "alice-oauth-token",
		TokenType:   "Bearer",
	})
	if err := store.UpsertMemberConnection(ctx, org.orgID, org.aliceID, "billing", "connected", "alice@billing", "", oauthBundle, nil); err != nil {
		t.Fatalf("upsert alice personal conn: %v", err)
	}
	mcBeforeLazy, err := store.GetMemberConnection(ctx, org.orgID, org.aliceID, "billing")
	if err != nil || mcBeforeLazy == nil || len(mcBeforeLazy.DiscoveredTools) != 0 {
		t.Fatalf("expected empty discovered_tools before lazy probe, got %+v err=%v", mcBeforeLazy, err)
	}

	// Alice lists tools -> triggers lazy ProbeMemberConnection; sees ONLY personal tools (ZERO mixing with shared!).
	afterTools := toolMap(mcpCall(aliceJWT, "tools/list", map[string]any{}))
	if personalListCalls.Load() != 1 {
		t.Fatalf("expected 1 lazy personal tools/list probe, got %d", personalListCalls.Load())
	}
	if len(afterTools) != 2 || afterTools["billing_list_accounts"] == nil || afterTools["billing_shared_read"] == nil {
		t.Fatalf("expected alice (personal) to see ONLY [billing_list_accounts, billing_shared_read], got %+v", afterTools)
	}
	if _, hasBasic := afterTools["billing_basic_only"]; hasBasic {
		t.Fatalf("personal connection must NOT mix in basic_only: %+v", afterTools)
	}
	if _, hasExt := afterTools["billing_extended_only"]; hasExt {
		t.Fatalf("personal connection must NOT mix in extended_only: %+v", afterTools)
	}
	if afterTools["billing_list_accounts"]["annotations"].(map[string]any)["guildConnection"] != "personal" {
		t.Fatalf("expected billing_list_accounts guildConnection=personal, got %+v", afterTools["billing_list_accounts"]["annotations"])
	}
	afterProps := afterTools["billing_shared_read"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	if _, hasCtx := afterProps["account_context"]; !hasCtx {
		t.Fatalf("expected personal inputSchema with account_context on billing_shared_read, got %+v", afterTools["billing_shared_read"]["inputSchema"])
	}

	// Subsequent tools/list uses cached discovered_tools without re-probing personal MCP.
	_ = mcpCall(aliceJWT, "tools/list", map[string]any{})
	if personalListCalls.Load() != 1 {
		t.Fatalf("expected cached personal tools to avoid re-probing, got %d list calls", personalListCalls.Load())
	}

	// BuildMemberConnectionsSummaryForCaller reports separate isolated entries for personal
	// and each qualified shared connection, each with its own ToolCount and Ceiling.
	sum, err := store.BuildMemberConnectionsSummary(ctx, org.orgID, org.aliceID, "member", []string{"engineering"})
	if err != nil || len(sum.Connections) != 3 {
		t.Fatalf("expected 3 isolated connection entries (personal, shared:extended, shared:basic), got %+v err=%v", sum, err)
	}
	if sum.Connections[0].Mode != "per_user_oauth" || sum.Connections[0].ConnectionSource != "personal" || sum.Connections[0].ToolCount != 2 || sum.Connections[0].Ceiling != "write" {
		t.Fatalf("expected personal connection with 2 tools & write ceiling, got %+v", sum.Connections[0])
	}
	if sum.Connections[1].Mode != "shared" || sum.Connections[1].ConnectionSource != "shared:extended" || sum.Connections[1].ConnectionName != "extended" || sum.Connections[1].ToolCount != 2 {
		t.Fatalf("expected shared:extended entry in priority order, got %+v", sum.Connections[1])
	}
	if sum.Connections[2].Mode != "shared" || sum.Connections[2].ConnectionSource != "shared:basic" || sum.Connections[2].ConnectionName != "basic" || sum.Connections[2].ToolCount != 2 {
		t.Fatalf("expected shared:basic entry in priority order, got %+v", sum.Connections[2])
	}
	// Detail endpoint isolates each scope cleanly without conflating tools across connections.
	personalDetail, err := store.BuildMemberConnectionDetailForCaller(ctx, &gateway.CallerIdentity{
		OrgID: org.orgID, UserID: org.aliceID, Role: "member", Teams: []string{"engineering"},
		Roles: []string{"mcp:billing:personal", "mcp:billing:basic", "mcp:billing:extended"},
	}, "billing", "personal")
	if err != nil || personalDetail == nil || personalDetail.ConnectionSource != "personal" || len(personalDetail.Tools) != 2 {
		t.Fatalf("expected isolated personal detail with 2 tools, got %+v err=%v", personalDetail, err)
	}
	basicDetail, err := store.BuildMemberConnectionDetailForCaller(ctx, &gateway.CallerIdentity{
		OrgID: org.orgID, UserID: org.aliceID, Role: "member", Teams: []string{"engineering"},
		Roles: []string{"mcp:billing:personal", "mcp:billing:basic", "mcp:billing:extended"},
	}, "billing", "shared:basic")
	if err != nil || basicDetail == nil || basicDetail.ConnectionSource != "shared:basic" || basicDetail.Ceiling != "read" || len(basicDetail.Tools) != 2 {
		t.Fatalf("expected isolated shared:basic detail with read ceiling & 2 tools, got %+v err=%v", basicDetail, err)
	}

	// 4. Calling personal tools routes to personal and succeeds; calling ANY shared-only tool is strictly rejected!
	callList := mcpCall(aliceJWT, "tools/call", map[string]any{"name": "billing_list_accounts", "arguments": map[string]any{}})
	if _, hasErr := callList["error"]; hasErr || personalCalls.Load() != 1 {
		t.Fatalf("expected billing_list_accounts to route to personal (personal=%d), got %+v", personalCalls.Load(), callList)
	}
	if txt := callList["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string); txt != "personal:list_accounts" {
		t.Fatalf("expected personal:list_accounts, got %q", txt)
	}

	callRead := mcpCall(aliceJWT, "tools/call", map[string]any{"name": "billing_shared_read", "arguments": map[string]any{"account_context": "acct_1"}})
	if _, hasErr := callRead["error"]; hasErr || personalCalls.Load() != 2 {
		t.Fatalf("expected billing_shared_read to route to personal (personal=%d), got %+v", personalCalls.Load(), callRead)
	}
	if txt := callRead["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string); txt != "personal:shared_read" {
		t.Fatalf("expected personal:shared_read, got %q", txt)
	}

	// Shared-only tools (basic_only, extended_only) MUST be strictly rejected when personal wins (ZERO fallback!).
	for _, forbidden := range []string{"billing_basic_only", "billing_extended_only"} {
		resBlocked := mcpCall(aliceJWT, "tools/call", map[string]any{"name": forbidden, "arguments": map[string]any{}})
		if _, hasErr := resBlocked["error"]; !hasErr {
			t.Fatalf("expected %s to be strictly rejected while personal wins, got %+v", forbidden, resBlocked)
		}
	}
	if basicCalls.Load() != 1 || extendedCalls.Load() != 1 || personalCalls.Load() != 2 {
		t.Fatalf("rejected shared-only calls must not hit any upstream: basic=%d extended=%d personal=%d",
			basicCalls.Load(), extendedCalls.Load(), personalCalls.Load())
	}

	// 5. Verify Access Tester and CheckAppTool match strict single-winning-connection isolation 100%.
	if _, err := pool.Exec(ctx, `UPDATE users SET avatar_url = 'https://cdn.example.com/alice.png' WHERE id = $1`, org.aliceID); err != nil {
		t.Fatalf("set alice avatar_url: %v", err)
	}
	dir, err := store.ListAccessTestDirectory(ctx, org.orgID, "billing")
	if err != nil {
		t.Fatalf("ListAccessTestDirectory: %v", err)
	}
	var sawAliceDirAvatar bool
	for _, du := range dir.Users {
		if du.ID == org.aliceID && du.AvatarURL == "https://cdn.example.com/alice.png" {
			sawAliceDirAvatar = true
		}
	}
	if !sawAliceDirAvatar {
		t.Fatalf("expected alice avatar_url in ListAccessTestDirectory, got %+v", dir.Users)
	}
	matrix, err := store.ComputeAccessMatrix(ctx, org.orgID)
	if err != nil {
		t.Fatalf("ComputeAccessMatrix: %v", err)
	}
	var sawAliceMatrixAvatar bool
	for _, me := range matrix {
		if me.UserID == org.aliceID && me.AvatarURL == "https://cdn.example.com/alice.png" {
			sawAliceMatrixAvatar = true
		}
	}
	if !sawAliceMatrixAvatar {
		t.Fatalf("expected alice avatar_url in ComputeAccessMatrix, got %+v", matrix)
	}

	aliceEval, err := store.EvaluateAccessTestUser(ctx, org.orgID, "billing", org.aliceID)
	if err != nil {
		t.Fatalf("EvaluateAccessTestUser(alice): %v", err)
	}
	if aliceEval.User == nil || aliceEval.User.AvatarURL != "https://cdn.example.com/alice.png" {
		t.Fatalf("expected alice avatar_url in EvaluateAccessTestUser, got %+v", aliceEval.User)
	}
	if len(aliceEval.Tools) != 2 {
		t.Fatalf("expected alice Access Tester to list ONLY 2 personal tools, got %+v", aliceEval.Tools)
	}
	for _, tl := range aliceEval.Tools {
		if !tl.Allowed || tl.WinningConnection != "personal" {
			t.Fatalf("expected alice Access Tester tool %q allowed via personal, got %+v", tl.Name, tl)
		}
	}
	bobEval, err := store.EvaluateAccessTestUser(ctx, org.orgID, "billing", org.bobID)
	if err != nil {
		t.Fatalf("EvaluateAccessTestUser(bob): %v", err)
	}
	if len(bobEval.Tools) != 2 {
		t.Fatalf("expected bob Access Tester to list ONLY 2 basic tools, got %+v", bobEval.Tools)
	}
	for _, tl := range bobEval.Tools {
		if !tl.Allowed || tl.WinningConnection != "shared:basic" {
			t.Fatalf("expected bob Access Tester tool %q allowed via shared:basic, got %+v", tl.Name, tl)
		}
	}

	aliceCaller := &gateway.CallerIdentity{
		OrgID:  org.orgID,
		UserID: org.aliceID,
		Email:  "alice@example.com",
		Role:   "member",
		Teams:  []string{"engineering"},
		Roles:  []string{"mcp:billing:extended"},
	}
	chkPersonal, err := gw.MCPRouter().CheckAppTool(ctx, aliceCaller, "billing", "list_accounts")
	if err != nil || !chkPersonal.Available {
		t.Fatalf("expected CheckAppTool(alice, list_accounts) available, got %+v err=%v", chkPersonal, err)
	}
	chkSharedOnly, err := gw.MCPRouter().CheckAppTool(ctx, aliceCaller, "billing", "basic_only")
	if err != nil || chkSharedOnly.Available {
		t.Fatalf("expected CheckAppTool(alice, basic_only) NOT available while personal wins, got %+v err=%v", chkSharedOnly, err)
	}

	// 6. Verify handleSaveMemberToken eagerly probes and caches personal tools immediately.
	delReq, _ := http.NewRequestWithContext(ctx, http.MethodDelete, gwSrv.URL+"/api/v1/gateway/connections/billing", nil)
	delReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("disconnect billing failed: err=%v resp=%v", err, delResp)
	}
	delResp.Body.Close()

	tokBody, _ := json.Marshal(map[string]any{"token": "alice-oauth-token", "account_label": "alice@billing"})
	tokReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/api/v1/gateway/connections/billing/token", bytes.NewReader(tokBody))
	tokReq.Header.Set("Content-Type", "application/json")
	tokReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	tokResp, err := http.DefaultClient.Do(tokReq)
	if err != nil || tokResp.StatusCode != http.StatusOK {
		t.Fatalf("save personal token failed: err=%v resp=%v", err, tokResp)
	}
	tokResp.Body.Close()

	mcAfterToken, err := store.GetMemberConnection(ctx, org.orgID, org.aliceID, "billing")
	if err != nil || mcAfterToken == nil || len(mcAfterToken.DiscoveredTools) != 2 {
		t.Fatalf("expected handleSaveMemberToken to eagerly probe 2 personal tools, got %+v err=%v", mcAfterToken, err)
	}
}

func TestIntegrationCapabilityMatrixAndEnforcement(t *testing.T) {
	// 1. Verify catalog capability matrix entries directly.
	assertCatalogCaps := func(key string, wantAllow bool, wantModes []string, wantSummary string) {
		t.Helper()
		entry, ok := gateway.LookupCatalog(key)
		if !ok {
			t.Fatalf("expected catalog entry %q to exist", key)
		}
		if entry.AllowMemberAuth != wantAllow {
			t.Fatalf("catalog %q: allow_member_auth=%v, want %v", key, entry.AllowMemberAuth, wantAllow)
		}
		if entry.AuthSummary != wantSummary {
			t.Fatalf("catalog %q: auth_summary=%q, want %q", key, entry.AuthSummary, wantSummary)
		}
		if len(entry.SupportedMemberAuthModes) != len(wantModes) {
			t.Fatalf("catalog %q: supported_member_auth_modes=%v, want %v", key, entry.SupportedMemberAuthModes, wantModes)
		}
		for i := range wantModes {
			if entry.SupportedMemberAuthModes[i] != wantModes[i] {
				t.Fatalf("catalog %q: supported_member_auth_modes=%v, want %v", key, entry.SupportedMemberAuthModes, wantModes)
			}
		}
	}

	for _, k := range []string{"firecrawl", "grafana", "postgres", "postgresql", "clickhouse"} {
		assertCatalogCaps(k, false, nil, "Shared only")
	}
	for _, k := range []string{"atlassian", "stripe", "posthog", "linear", "notion", "sentry"} {
		assertCatalogCaps(k, true, []string{"oauth_dcr"}, "App-less OAuth")
	}
	for _, k := range []string{"slack", "hubspot", "google", "gmail", "google-drive", "google-calendar", "google-people", "google-docs", "google-sheets", "google-slides", "google-chat", "google-tasks", "google-workspace-search"} {
		assertCatalogCaps(k, true, []string{"oauth_static"}, "OAuth App required")
	}
	assertCatalogCaps("github", true, []string{"personal_token", "oauth_static"}, "Personal token")
	assertCatalogCaps("gitlab", true, []string{"oauth_dcr", "personal_token", "oauth_static"}, "App-less OAuth")

	// Prefix/alias resolution checks.
	for _, slug := range []string{"clickhouse-au", "clickhouse_eu", "analytics-db", "postgres-prod"} {
		caps := gateway.ResolveIntegrationCapabilities("", slug)
		if caps.AllowMemberAuth || caps.AuthSummary != "Shared only" {
			t.Fatalf("ResolveIntegrationCapabilities('', %q) = %+v, want Shared only", slug, caps)
		}
	}
	customCaps := gateway.ResolveIntegrationCapabilities("custom", "internal-crm")
	if !customCaps.AllowMemberAuth || customCaps.AuthSummary != "Custom" || len(customCaps.SupportedMemberAuthModes) != 3 {
		t.Fatalf("expected full Custom capabilities, got %+v", customCaps)
	}

	// 2. End-to-end HTTP + Store enforcement tests.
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
	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)

	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:     "cap-test-internal-key",
		PublicOrigin:    "https://guild.example.com",
		DefaultOrgID:    org.orgID,
		OIDCIssuer:      iss,
		OIDCJWKSURL:     jwksURL,
		OIDCRolesClaim:  "realm_access.roles",
		OIDCAdminRole:   "guild-admin",
		OIDCGroupsClaim: "groups",
		URLPolicy:       mcp.URLPolicy{AllowPrivate: true},
		StateSecret:     "cap-test-state-secret",
	})
	gwSrv := httptest.NewServer(gw)
	t.Cleanup(gwSrv.Close)

	adminJWT := signToken(map[string]any{
		"sub":          "sub-admin",
		"email":        "admin@example.com",
		"realm_access": map[string]any{"roles": []string{"guild-admin"}},
		"groups":       []string{"/engineering"},
	})
	aliceJWT := signToken(map[string]any{
		"sub":    "sub-alice",
		"email":  "alice@example.com",
		"groups": []string{"/engineering"},
	})
	ctx := context.Background()

	doJSON := func(method, path, jwt string, payload any) (int, map[string]any) {
		t.Helper()
		var body io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			body = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, gwSrv.URL+path, body)
		req.Header.Set("Authorization", "Bearer "+jwt)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// firecrawl and grafana MUST reject member_auth.enabled == true with HTTP 400.
	for _, slug := range []string{"firecrawl", "grafana"} {
		st, body := doJSON(http.MethodPut, "/api/v1/gateway/integrations/"+slug, adminJWT, map[string]any{
			"kind":    slug,
			"label":   strings.ToUpper(slug),
			"url":     "https://mcp.example.com/" + slug,
			"enabled": true,
			"member_auth": map[string]any{
				"enabled":       true,
				"method":        "personal_token",
				"ceiling":       "read",
				"audience_mode": "org",
			},
		})
		if st != http.StatusBadRequest {
			t.Fatalf("expected 400 when enabling member_auth on %s, got %d (%v)", slug, st, body)
		}
	}

	// firecrawl and grafana succeed as shared-only and expose AllowMemberAuth=false + AuthSummary="Shared only".
	for _, slug := range []string{"firecrawl", "grafana"} {
		st, body := doJSON(http.MethodPut, "/api/v1/gateway/integrations/"+slug, adminJWT, map[string]any{
			"kind":    slug,
			"label":   strings.ToUpper(slug),
			"mode":    "shared",
			"url":     "https://mcp.example.com/" + slug,
			"enabled": true,
			"shared_connections": []map[string]any{
				{"name": "default", "label": "Default", "ceiling": "read", "audience_mode": "org"},
			},
		})
		if st != http.StatusOK {
			t.Fatalf("expected 200 creating shared %s, got %d (%v)", slug, st, body)
		}
		itMap := body["integration"].(map[string]any)
		if itMap["allow_member_auth"] != false || itMap["auth_summary"] != "Shared only" {
			t.Fatalf("expected %s IntegrationRow capabilities Shared only, got %+v", slug, itMap)
		}
	}

	// slack rejects oauth_dcr with 400 and accepts oauth_static with 200.
	st, body := doJSON(http.MethodPut, "/api/v1/gateway/integrations/slack", adminJWT, map[string]any{
		"kind":    "slack",
		"label":   "Slack",
		"url":     "https://mcp.slack.com/mcp",
		"enabled": true,
		"member_auth": map[string]any{
			"enabled":       true,
			"method":        "oauth_dcr",
			"ceiling":       "write",
			"audience_mode": "org",
		},
	})
	if st != http.StatusBadRequest {
		t.Fatalf("expected 400 for slack with oauth_dcr, got %d (%v)", st, body)
	}
	st, body = doJSON(http.MethodPut, "/api/v1/gateway/integrations/slack", adminJWT, map[string]any{
		"kind":    "slack",
		"label":   "Slack",
		"url":     "https://mcp.slack.com/mcp",
		"enabled": true,
		"member_auth": map[string]any{
			"enabled":       true,
			"method":        "oauth_static",
			"ceiling":       "write",
			"audience_mode": "org",
		},
	})
	if st != http.StatusOK {
		t.Fatalf("expected 200 for slack with oauth_static, got %d (%v)", st, body)
	}
	slackRow := body["integration"].(map[string]any)
	if slackRow["allow_member_auth"] != true || slackRow["auth_summary"] != "OAuth App required" {
		t.Fatalf("unexpected slack capabilities: %+v", slackRow)
	}

	// stripe and atlassian accept oauth_dcr with 200.
	for _, slug := range []string{"stripe", "atlassian"} {
		st, body = doJSON(http.MethodPut, "/api/v1/gateway/integrations/"+slug, adminJWT, map[string]any{
			"kind":    slug,
			"label":   strings.ToUpper(slug),
			"url":     "https://mcp." + slug + ".com",
			"enabled": true,
			"member_auth": map[string]any{
				"enabled":       true,
				"method":        "oauth_dcr",
				"ceiling":       "write",
				"audience_mode": "org",
			},
		})
		if st != http.StatusOK {
			t.Fatalf("expected 200 for %s with oauth_dcr, got %d (%v)", slug, st, body)
		}
		rowMap := body["integration"].(map[string]any)
		if rowMap["allow_member_auth"] != true || rowMap["auth_summary"] != "App-less OAuth" {
			t.Fatalf("unexpected %s capabilities: %+v", slug, rowMap)
		}
		modes, _ := rowMap["supported_member_auth_modes"].([]any)
		if len(modes) != 1 || modes[0] != "oauth_dcr" {
			t.Fatalf("expected %s supported_member_auth_modes=[oauth_dcr], got %+v", slug, rowMap["supported_member_auth_modes"])
		}
	}

	// SetTeamOnboarding rejects firecrawl with 400 and accepts stripe with 200.
	st, body = doJSON(http.MethodPut, "/api/v1/gateway/teams/engineering/onboarding", adminJWT, map[string]any{
		"integrations": []string{"firecrawl"},
	})
	if st != http.StatusBadRequest {
		t.Fatalf("expected 400 for SetTeamOnboarding([firecrawl]), got %d (%v)", st, body)
	}
	st, body = doJSON(http.MethodPut, "/api/v1/gateway/teams/engineering/onboarding", adminJWT, map[string]any{
		"integrations": []string{"stripe"},
	})
	if st != http.StatusOK {
		t.Fatalf("expected 200 for SetTeamOnboarding([stripe]), got %d (%v)", st, body)
	}

	// Even if a legacy DB row has member_auth_enabled=true & required_teams=['engineering'] on firecrawl,
	// GET /api/v1/gateway/connections MUST NOT surface firecrawl as personal-connectable or required!
	if _, err := pool.Exec(ctx, `
		UPDATE integrations
		SET member_auth_enabled = true, required_teams = ARRAY['engineering']
		WHERE org_id = $1::uuid AND name = 'firecrawl'
	`, org.orgID); err != nil {
		t.Fatalf("seed legacy firecrawl row: %v", err)
	}
	if err := store.RefreshCache(ctx); err != nil {
		t.Fatalf("refresh cache: %v", err)
	}
	st, connBody := doJSON(http.MethodGet, "/api/v1/gateway/connections", aliceJWT, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /api/v1/gateway/connections failed: %d (%v)", st, connBody)
	}
	for _, raw := range connBody["connections"].([]any) {
		v := raw.(map[string]any)
		if v["integration"] == "firecrawl" {
			if v["mode"] != "shared" || v["required"] == true || v["status"] != "org_managed" {
				t.Fatalf("firecrawl must never be personal-connectable or required, got %+v", v)
			}
		}
	}

	// Custom personal_token header mapping (e.g. self-hosted PostHog via OpenAPI gateway using x-posthog-upstream-token).
	var gotHeader string
	customHdrMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("x-posthog-upstream-token")
		if gotHeader != "phx_alice_secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "ph", "version": "1.0"}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{{"name": "list_insights", "description": "List insights", "inputSchema": map[string]any{"type": "object"}}}},
			})
		}
	}))
	defer customHdrMCP.Close()

	st, body = doJSON(http.MethodPut, "/api/v1/gateway/integrations/posthog", adminJWT, map[string]any{
		"kind": "posthog-self-hosted", "label": "PostHog", "url": customHdrMCP.URL, "enabled": true,
		"member_auth": map[string]any{
			"enabled": true, "method": "personal_token", "ceiling": "read", "audience_mode": "org",
			"token_header": "x-posthog-upstream-token", "token_prefix": "",
		},
	})
	if st != http.StatusOK {
		t.Fatalf("expected 200 for posthog-self-hosted custom header, got %d (%v)", st, body)
	}
	st, body = doJSON(http.MethodPost, "/api/v1/gateway/connections/posthog/token", aliceJWT, map[string]any{
		"token": "phx_alice_secret", "account_label": "Alice PostHog",
	})
	if st != http.StatusOK {
		t.Fatalf("expected 200 saving personal token with custom header, got %d (%v)", st, body)
	}
	if gotHeader != "phx_alice_secret" {
		t.Fatalf("expected upstream x-posthog-upstream-token='phx_alice_secret' (no Bearer prefix), got %q", gotHeader)
	}
}

func TestLLMGatewayPersonalAPIKeysAndProtocols(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Mock OpenAI upstream supporting /chat/completions and /responses (JSON + SSE).
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-openai-secret" {
			http.Error(w, "bad openai key", http.StatusUnauthorized)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["model"] != "gpt-4o-mini" {
			http.Error(w, fmt.Sprintf("unexpected upstream model: %v", req["model"]), http.StatusBadRequest)
			return
		}
		stream, _ := req["stream"].(bool)
		switch r.URL.Path {
		case "/chat/completions":
			if stream {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi \"}}]}\n\n")
				fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":200,\"completion_tokens\":50}}\n\n")
				fmt.Fprint(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "cmpl-1",
				"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": "ok"}}},
				"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 40},
			})
		case "/responses":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "resp-1",
				"response": map[string]any{
					"usage": map[string]any{"input_tokens": 300, "output_tokens": 80},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockOpenAI.Close)

	// Mock Anthropic upstream verifying x-api-key + SSE message_start/message_delta token preservation.
	mockAnthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "upstream-anthropic-secret" || r.Header.Get("anthropic-version") == "" {
			http.Error(w, "bad anthropic headers", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/messages" {
			http.NotFound(w, r)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["model"] != "claude-sonnet-4" {
			http.Error(w, fmt.Sprintf("unexpected upstream model: %v", req["model"]), http.StatusBadRequest)
			return
		}
		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":400,\"output_tokens\":10}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n")
			// Simulate final message_delta carrying input_tokens=0 and total output_tokens=150:
			// earlier positive input_tokens=400 MUST NOT be overwritten by 0.
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":0,\"output_tokens\":150}}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "msg-1",
			"content": []map[string]any{{"type": "text", "text": "hello"}},
			"usage":   map[string]any{"input_tokens": 250, "output_tokens": 60},
		})
	}))
	t.Cleanup(mockAnthropic.Close)

	if _, err := store.UpsertProvider(ctx, org.orgID, "openai", "openai", mockOpenAI.URL, "upstream-openai-secret"); err != nil {
		t.Fatalf("upsert openai provider: %v", err)
	}
	if _, err := store.UpsertProvider(ctx, org.orgID, "anthropic", "anthropic", mockAnthropic.URL, "upstream-anthropic-secret"); err != nil {
		t.Fatalf("upsert anthropic provider: %v", err)
	}
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID: org.orgID, Model: "org-chat", Alias: "Org Chat", UpstreamModel: "gpt-4o-mini",
		Provider: "openai", Enabled: true, ContextWindow: 128000,
		PricePerMTokInUSD: 1.0, PricePerMTokOutUSD: 2.0,
	}); err != nil {
		t.Fatalf("upsert org-chat: %v", err)
	}
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID: org.orgID, Model: "org-claude", Alias: "Org Claude", UpstreamModel: "claude-sonnet-4",
		Provider: "anthropic", Enabled: true, ContextWindow: 200000,
		PricePerMTokInUSD: 3.0, PricePerMTokOutUSD: 15.0,
	}); err != nil {
		t.Fatalf("upsert org-claude: %v", err)
	}
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID: org.orgID, Model: "org-disabled", Alias: "Disabled", UpstreamModel: "gpt-4o",
		Provider: "openai", Enabled: false, ContextWindow: 128000,
	}); err != nil {
		t.Fatalf("upsert org-disabled: %v", err)
	}

	const (
		aliceRawKey   = "gk_aliceactive0000000000000000000000"
		revokedRawKey = "gk_alicerevoked00000000000000000000"
		staleGenKey   = "gk_bobstalegen0000000000000000000000"
	)
	if _, err := pool.Exec(ctx, `UPDATE users SET auth_generation = 2 WHERE id = $1`, org.bobID); err != nil {
		t.Fatalf("bump bob generation: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO api_keys (id, org_id, created_by, user_id, name, prefix, key_hash, auth_generation, revoked_at)
		VALUES
		  ($1, $4, $5, $5, 'Alice CLI', 'gk_aliceac', $7, 0, NULL),
		  ($2, $4, $5, $5, 'Alice Revoked', 'gk_alicere', $8, 0, now()),
		  ($3, $4, $6, $6, 'Bob Stale Gen', 'gk_bobstal', $9, 1, NULL)
	`,
		crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(),
		org.orgID, org.aliceID, org.bobID,
		crypto.SHA256HexString(aliceRawKey),
		crypto.SHA256HexString(revokedRawKey),
		crypto.SHA256HexString(staleGenKey),
	); err != nil {
		t.Fatalf("seed api_keys: %v", err)
	}

	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "test-gw-key",
		PublicOrigin: "https://guild.example.com",
		DefaultOrgID: org.orgID,
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})
	gwSrv := httptest.NewServer(gw)
	t.Cleanup(gwSrv.Close)

	doReq := func(method, path string, headers map[string]string, body any) (int, []byte) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			reader = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, gwSrv.URL+path, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	// 1. Auth rejections (revoked key, stale auth_generation key, bogus x-api-key).
	for _, tc := range []struct {
		name    string
		path    string
		method  string
		headers map[string]string
		body    any
	}{
		{"revoked bearer", "/v1/models", http.MethodGet, map[string]string{"Authorization": "Bearer " + revokedRawKey}, nil},
		{"stale auth_generation bearer", "/v1/models", http.MethodGet, map[string]string{"Authorization": "Bearer " + staleGenKey}, nil},
		{"bogus x-api-key", "/v1/messages", http.MethodPost, map[string]string{"x-api-key": "sk-not-guild"}, map[string]any{"model": "org-claude", "messages": []any{}}},
	} {
		st, raw := doReq(tc.method, tc.path, tc.headers, tc.body)
		if st != http.StatusUnauthorized {
			t.Fatalf("%s expected 401, got %d (%s)", tc.name, st, string(raw))
		}
	}

	// 2. GET /v1/models and /openai/v1/models expose model wire IDs and display alias (excluding disabled routes).
	for _, modPath := range []string{"/v1/models", "/openai/v1/models"} {
		st, raw := doReq(http.MethodGet, modPath, map[string]string{"Authorization": "Bearer " + aliceRawKey}, nil)
		if st != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d (%s)", modPath, st, string(raw))
		}
		var out struct {
			Data []struct {
				ID    string `json:"id"`
				Alias string `json:"alias"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s: %v", modPath, err)
		}
		if len(out.Data) != 2 || out.Data[0].ID != "org-chat" || out.Data[0].Alias != "Org Chat" || out.Data[1].ID != "org-claude" {
			t.Fatalf("unexpected %s payload: %+v", modPath, out)
		}
	}

	// 3. Disabled route rejected 404.
	st, raw := doReq(http.MethodPost, "/v1/chat/completions", map[string]string{"Authorization": "Bearer " + aliceRawKey}, map[string]any{
		"model":    "org-disabled",
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if st != http.StatusNotFound {
		t.Fatalf("expected 404 for disabled route, got %d (%s)", st, string(raw))
	}

	// 4. OpenAI /v1/chat/completions (non-streaming + SSE) and /v1/responses.
	st, raw = doReq(http.MethodPost, "/v1/chat/completions", map[string]string{"Authorization": "Bearer " + aliceRawKey}, map[string]any{
		"model": "org-chat", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if st != http.StatusOK {
		t.Fatalf("chat completions JSON failed: %d (%s)", st, string(raw))
	}
	st, raw = doReq(http.MethodPost, "/v1/chat/completions", map[string]string{"Authorization": "Bearer " + aliceRawKey}, map[string]any{
		"model": "org-chat", "stream": true, "messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if st != http.StatusOK || !strings.Contains(string(raw), "[DONE]") {
		t.Fatalf("chat completions SSE failed: %d (%s)", st, string(raw))
	}
	st, raw = doReq(http.MethodPost, "/v1/responses", map[string]string{"Authorization": "Bearer " + aliceRawKey}, map[string]any{
		"model": "org-chat", "input": "hello",
	})
	if st != http.StatusOK {
		t.Fatalf("/v1/responses failed: %d (%s)", st, string(raw))
	}

	// 5. Anthropic /v1/messages & /anthropic/v1/messages via x-api-key header (streaming + non-streaming).
	st, raw = doReq(http.MethodPost, "/v1/messages", map[string]string{"x-api-key": aliceRawKey}, map[string]any{
		"model": "org-claude", "stream": true, "messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if st != http.StatusOK || !strings.Contains(string(raw), "message_delta") {
		t.Fatalf("/v1/messages SSE failed: %d (%s)", st, string(raw))
	}
	st, raw = doReq(http.MethodPost, "/anthropic/v1/messages", map[string]string{"x-api-key": aliceRawKey}, map[string]any{
		"model": "org-claude", "messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if st != http.StatusOK {
		t.Fatalf("/anthropic/v1/messages JSON failed: %d (%s)", st, string(raw))
	}

	// 6. Verify all 5 calls recorded usage_events attributed to Alice.
	var totalReqs int
	var sumIn, sumOut int64
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0)
		FROM usage_events
		WHERE org_id = $1 AND user_id = $2 AND source = 'gateway'
	`, org.orgID, org.aliceID).Scan(&totalReqs, &sumIn, &sumOut); err != nil {
		t.Fatalf("query usage_events: %v", err)
	}
	// Expected tokens: 100+200+300+400+250 = 1250 in; 40+50+80+150+60 = 380 out.
	if totalReqs != 5 || sumIn != 1250 || sumOut != 380 {
		t.Fatalf("unexpected usage_events totals for Alice: reqs=%d in=%d out=%d", totalReqs, sumIn, sumOut)
	}
}

func TestLLMGatewayCrossProtocolRouteFieldsAndTokenMetrics(t *testing.T) {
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
	ctx := context.Background()

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)
	adminJWT := signToken(map[string]any{
		"sub":          "sub-admin",
		"email":        "admin@example.com",
		"realm_access": map[string]any{"roles": []string{"guild-admin"}},
	})
	aliceJWT := signToken(map[string]any{
		"sub":   "sub-alice",
		"email": "alice@example.com",
	})

	// Mock OpenAI upstream: captures incoming request JSON and supports JSON + SSE tool calls + token details.
	var lastOpenAIReq atomic.Value
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer oa-secret" || r.Header.Get("x-api-key") != "" {
			http.Error(w, "unexpected auth headers", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		lastOpenAIReq.Store(req)

		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-oa1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Hi \"}}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-oa1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_oa1\",\"type\":\"function\",\"function\":{\"name\":\"search\",\"arguments\":\"{\\\"q\\\":\\\"go\\\"}\"}}]}}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-oa1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-oa1\",\"choices\":[],\"usage\":{\"prompt_tokens\":300,\"completion_tokens\":80,\"prompt_tokens_details\":{\"cached_tokens\":100},\"completion_tokens_details\":{\"reasoning_tokens\":25}}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-oa2",
			"model": req["model"],
			"choices": []map[string]any{{
				"index": 0,
				"message": map[string]any{
					"role":              "assistant",
					"reasoning_content": "thinking hard",
					"content":           "Result",
					"tool_calls": []map[string]any{{
						"id":       "call_oa2",
						"type":     "function",
						"function": map[string]any{"name": "search", "arguments": `{"q":"guild"}`},
					}},
				},
				"finish_reason": "tool_calls",
			}},
			"usage": map[string]any{
				"prompt_tokens":             200,
				"completion_tokens":         60,
				"prompt_tokens_details":     map[string]any{"cached_tokens": 50},
				"completion_tokens_details": map[string]any{"reasoning_tokens": 15},
			},
		})
	}))
	t.Cleanup(mockOpenAI.Close)

	// Mock Anthropic upstream: verifies x-api-key & anthropic-version and emits tool_use JSON + SSE.
	var lastAnthReq atomic.Value
	mockAnthropic := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "anth-secret" || r.Header.Get("anthropic-version") == "" || r.Header.Get("Authorization") != "" {
			http.Error(w, "unexpected auth headers", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/messages" {
			http.NotFound(w, r)
			return
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		lastAnthReq.Store(req)

		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_a1\",\"model\":\"claude-sonnet-4\",\"usage\":{\"input_tokens\":100,\"cache_read_input_tokens\":40,\"output_tokens\":2}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Checking \"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"toolu_a1\",\"name\":\"fetch\",\"input\":{}}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"url\\\":\\\"https://a.test\\\"}\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":55}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":          "msg_a2",
			"type":        "message",
			"role":        "assistant",
			"model":       req["model"],
			"stop_reason": "tool_use",
			"content": []map[string]any{
				{"type": "text", "text": "Looking up."},
				{"type": "tool_use", "id": "toolu_a2", "name": "fetch", "input": map[string]any{"url": "https://b.test"}},
			},
			"usage": map[string]any{
				"input_tokens":                150,
				"cache_read_input_tokens":     30,
				"cache_creation_input_tokens": 10,
				"output_tokens":               40,
			},
		})
	}))
	t.Cleanup(mockAnthropic.Close)

	if _, err := store.UpsertProvider(ctx, org.orgID, "openai", "openai", mockOpenAI.URL, "oa-secret"); err != nil {
		t.Fatalf("upsert openai provider: %v", err)
	}
	if _, err := store.UpsertProvider(ctx, org.orgID, "anthropic", "anthropic", mockAnthropic.URL, "anth-secret"); err != nil {
		t.Fatalf("upsert anthropic provider: %v", err)
	}

	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:     "test-gw-key",
		PublicOrigin:    "https://guild.example.com",
		DefaultOrgID:    org.orgID,
		OIDCIssuer:      iss,
		OIDCJWKSURL:     jwksURL,
		OIDCRolesClaim:  "realm_access.roles",
		OIDCAdminRole:   "guild-admin",
		OIDCGroupsClaim: "groups",
		URLPolicy:       mcp.URLPolicy{AllowPrivate: true},
	})
	gwSrv := httptest.NewServer(gw)
	t.Cleanup(gwSrv.Close)

	doJSON := func(method, path, bearer string, body any) (int, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, gwSrv.URL+path, rdr)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	// 1. Create route via Admin HTTP API with full fields, then rename it via original_model.
	st, raw := doJSON(http.MethodPut, "/api/v1/gateway/llm/routes/deepseek-draft", adminJWT, map[string]any{
		"alias":                  "DeepSeek Flash",
		"upstream_model":         "deepseek-chat",
		"provider":               "openai",
		"enabled":                true,
		"context_window":         128000,
		"price_per_mtok_in_usd":  0.5,
		"price_per_mtok_out_usd": 1.5,
		"reasoning":              true,
		"modalities":             []string{"image"},
		"max_output_tokens":      2048,
		"temperature":            0.2,
	})
	if st != http.StatusOK {
		t.Fatalf("create route failed: %d (%s)", st, string(raw))
	}

	st, raw = doJSON(http.MethodPut, "/api/v1/gateway/llm/routes/deepseek-v4.1-flash", adminJWT, map[string]any{
		"original_model":         "deepseek-draft",
		"alias":                  "DeepSeek V4.1 Flash",
		"upstream_model":         "deepseek-chat",
		"provider":               "openai",
		"enabled":                true,
		"context_window":         128000,
		"price_per_mtok_in_usd":  0.5,
		"price_per_mtok_out_usd": 1.5,
		"reasoning":              true,
		"modalities":             []string{"image"},
		"max_output_tokens":      2048,
		"temperature":            0.2,
	})
	if st != http.StatusOK {
		t.Fatalf("rename route failed: %d (%s)", st, string(raw))
	}

	st, raw = doJSON(http.MethodGet, "/api/v1/gateway/llm/routes", adminJWT, nil)
	if st != http.StatusOK {
		t.Fatalf("list routes failed: %d", st)
	}
	var listed struct {
		Routes []gateway.LLMModelRouteRow `json:"routes"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("decode routes: %v", err)
	}
	if len(listed.Routes) != 1 {
		t.Fatalf("expected 1 renamed route, got %d (%+v)", len(listed.Routes), listed.Routes)
	}
	gotRt := listed.Routes[0]
	if gotRt.Model != "deepseek-v4.1-flash" || !gotRt.Reasoning || len(gotRt.Modalities) != 1 || gotRt.Modalities[0] != "image" ||
		gotRt.MaxOutputTokens == nil || *gotRt.MaxOutputTokens != 2048 || gotRt.Temperature == nil || *gotRt.Temperature != 0.2 {
		t.Fatalf("unexpected persisted route fields: %+v", gotRt)
	}

	// Create an Anthropic-backed route as well.
	tempZero := 0.0
	maxOutAnth := 3072
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID: org.orgID, Model: "claude-sonnet", Alias: "Claude Sonnet", UpstreamModel: "claude-sonnet-4",
		Provider: "anthropic", Enabled: true, ContextWindow: 200000,
		MaxOutputTokens: &maxOutAnth, Temperature: &tempZero,
	}); err != nil {
		t.Fatalf("upsert claude-sonnet: %v", err)
	}

	// 2. OpenAI /v1/chat/completions -> Anthropic provider (non-streaming JSON + tool calls + route defaults).
	st, raw = doJSON(http.MethodPost, "/v1/chat/completions", aliceJWT, map[string]any{
		"model": "claude-sonnet",
		"messages": []map[string]any{
			{"role": "system", "content": "System instructions"},
			{"role": "user", "content": "Fetch b.test"},
		},
		"tools": []map[string]any{{
			"type": "function",
			"function": map[string]any{
				"name":       "fetch",
				"parameters": map[string]any{"type": "object"},
			},
		}},
	})
	if st != http.StatusOK {
		t.Fatalf("OpenAI->Anthropic JSON failed: %d (%s)", st, string(raw))
	}
	var oaOut map[string]any
	if err := json.Unmarshal(raw, &oaOut); err != nil {
		t.Fatalf("decode OpenAI->Anthropic JSON: %v", err)
	}
	if oaOut["object"] != "chat.completion" {
		t.Fatalf("expected chat.completion object, got %v", oaOut["object"])
	}
	oaChoice := oaOut["choices"].([]any)[0].(map[string]any)
	if oaChoice["finish_reason"] != "tool_calls" {
		t.Fatalf("expected finish_reason=tool_calls, got %v", oaChoice["finish_reason"])
	}
	anthSent := lastAnthReq.Load().(map[string]any)
	if int(anthSent["max_tokens"].(float64)) != 3072 || anthSent["temperature"] != 0.0 {
		t.Fatalf("expected route defaults max_tokens=3072 temp=0.0 on Anthropic upstream, got max=%v temp=%v", anthSent["max_tokens"], anthSent["temperature"])
	}

	// 3. OpenAI /v1/chat/completions -> Anthropic provider (streaming SSE + tool calls).
	st, raw = doJSON(http.MethodPost, "/v1/chat/completions", aliceJWT, map[string]any{
		"model":    "claude-sonnet",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "Fetch a.test"}},
	})
	if st != http.StatusOK || !strings.Contains(string(raw), `"finish_reason":"tool_calls"`) || !strings.Contains(string(raw), "data: [DONE]") {
		t.Fatalf("OpenAI->Anthropic SSE failed: %d\n%s", st, string(raw))
	}

	// 4. Anthropic /v1/messages -> OpenAI provider (non-streaming JSON + tool calls + route defaults).
	st, raw = doJSON(http.MethodPost, "/v1/messages", aliceJWT, map[string]any{
		"model":    "deepseek-v4.1-flash",
		"system":   "Be accurate",
		"messages": []map[string]any{{"role": "user", "content": "Search guild"}},
		"tools": []map[string]any{{
			"name":         "search",
			"input_schema": map[string]any{"type": "object"},
		}},
	})
	if st != http.StatusOK {
		t.Fatalf("Anthropic->OpenAI JSON failed: %d (%s)", st, string(raw))
	}
	var anthOut map[string]any
	if err := json.Unmarshal(raw, &anthOut); err != nil {
		t.Fatalf("decode Anthropic->OpenAI JSON: %v", err)
	}
	if anthOut["type"] != "message" || anthOut["stop_reason"] != "tool_use" {
		t.Fatalf("unexpected Anthropic response: %+v", anthOut)
	}
	oaSent := lastOpenAIReq.Load().(map[string]any)
	if int(oaSent["max_tokens"].(float64)) != 2048 || oaSent["temperature"] != 0.2 {
		t.Fatalf("expected route defaults max_tokens=2048 temp=0.2 on OpenAI upstream, got max=%v temp=%v", oaSent["max_tokens"], oaSent["temperature"])
	}

	// 5. Anthropic /v1/messages -> OpenAI provider (streaming SSE + tool calls).
	st, raw = doJSON(http.MethodPost, "/v1/messages", aliceJWT, map[string]any{
		"model":    "deepseek-v4.1-flash",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "Search go"}},
	})
	if st != http.StatusOK {
		t.Fatalf("Anthropic->OpenAI SSE failed: %d (%s)", st, string(raw))
	}
	for _, want := range []string{"event: message_start", "event: content_block_start", "event: content_block_delta", "event: content_block_stop", "event: message_delta", "event: message_stop", `"stop_reason":"tool_use"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %q in Anthropic->OpenAI SSE:\n%s", want, string(raw))
		}
	}

	// 6. Verify reasoning_tokens & cached_tokens recorded in usage_events.
	var sumIn, sumOut, sumReason, sumCached int64
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(input_tokens), 0),
		       COALESCE(SUM(output_tokens), 0),
		       COALESCE(SUM(reasoning_tokens), 0),
		       COALESCE(SUM(cached_tokens), 0)
		FROM usage_events
		WHERE org_id = $1 AND user_id = $2 AND source = 'gateway'
	`, org.orgID, org.aliceID).Scan(&sumIn, &sumOut, &sumReason, &sumCached); err != nil {
		t.Fatalf("query usage_events metrics: %v", err)
	}
	// OpenAI->Anthropic JSON: in=150+30+10=190, out=40, cached=30
	// OpenAI->Anthropic SSE:  in=100+40=140, out=55, cached=40
	// Anthropic->OpenAI JSON: in=200, out=60, reason=15, cached=50
	// Anthropic->OpenAI SSE:  in=300, out=80, reason=25, cached=100
	// Totals: in=830, out=235, reason=40, cached=220
	if sumIn != 830 || sumOut != 235 || sumReason != 40 || sumCached != 220 {
		t.Fatalf("unexpected token metrics: in=%d out=%d reason=%d cached=%d", sumIn, sumOut, sumReason, sumCached)
	}
}

func TestHumanActorBindingUsesCurrentUserRolesAfterRevocation(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Give admin user initial OIDC roles matching the provisioning snapshot on actor_bindings.
	if _, err := pool.Exec(ctx, `UPDATE users SET role = 'admin', oidc_roles = $1 WHERE id = $2`,
		[]string{"mcp:secret", "guild-admin"}, org.adminID); err != nil {
		t.Fatalf("seed admin oidc_roles: %v", err)
	}

	const humanActorUID = "actor-uid-human-revocation-1"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, oidc_roles)
		VALUES ($1, 'guild', 'thread-admin-1', $2, $3, 'human', 'admin@example.com', 'admin', $4)
	`, humanActorUID, org.orgID, org.adminID, []string{"mcp:secret", "guild-admin"}); err != nil {
		t.Fatalf("insert human actor_binding: %v", err)
	}

	const botActorUID = "actor-uid-bot-snapshot-1"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, principal_kind, role, oidc_roles)
		VALUES ($1, 'guild', 'routine-bot-1', $2, 'bot', 'bot', $3)
	`, botActorUID, org.orgID, []string{"mcp:routine"}); err != nil {
		t.Fatalf("insert bot actor_binding: %v", err)
	}

	// Initially, human actor resolves admin + current OIDC roles.
	caller, err := store.ResolveActorBinding(ctx, humanActorUID)
	if err != nil {
		t.Fatalf("ResolveActorBinding initial: %v", err)
	}
	if caller.Role != "admin" {
		t.Fatalf("expected initial role=admin, got %q", caller.Role)
	}
	if len(caller.Roles) != 2 {
		t.Fatalf("expected 2 initial roles, got %v", caller.Roles)
	}

	// Revoke admin status and all OIDC roles on users; actor_bindings still holds the old snapshot.
	if _, err := pool.Exec(ctx, `UPDATE users SET role = 'member', oidc_roles = '{}' WHERE id = $1`, org.adminID); err != nil {
		t.Fatalf("demote user: %v", err)
	}
	store.InvalidateActorBinding(humanActorUID)

	afterDemote, err := store.ResolveActorBinding(ctx, humanActorUID)
	if err != nil {
		t.Fatalf("ResolveActorBinding after demotion: %v", err)
	}
	if afterDemote.Role != "member" {
		t.Fatalf("expected demoted human actor role=member (not snapshot admin), got %q", afterDemote.Role)
	}
	if len(afterDemote.Roles) != 0 {
		t.Fatalf("expected revoked human actor to inherit NO snapshot oidc_roles, got %v", afterDemote.Roles)
	}

	// Grant a different single role in users and verify only that current role is returned.
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_roles = $1 WHERE id = $2`, []string{"mcp:docs"}, org.adminID); err != nil {
		t.Fatalf("update user oidc_roles: %v", err)
	}
	store.InvalidateActorBinding(humanActorUID)

	afterGrant, err := store.ResolveActorBinding(ctx, humanActorUID)
	if err != nil {
		t.Fatalf("ResolveActorBinding after role update: %v", err)
	}
	if len(afterGrant.Roles) != 1 || afterGrant.Roles[0] != "mcp:docs" {
		t.Fatalf("expected only current user oidc_roles [mcp:docs], got %v", afterGrant.Roles)
	}

	// Non-human / service actor (no user_id) still uses its actor_bindings snapshot roles.
	botCaller, err := store.ResolveActorBinding(ctx, botActorUID)
	if err != nil {
		t.Fatalf("ResolveActorBinding bot: %v", err)
	}
	if !botCaller.IsBot || botCaller.Role != "bot" || len(botCaller.Roles) != 1 || botCaller.Roles[0] != "mcp:routine" {
		t.Fatalf("expected bot actor to preserve snapshot roles [mcp:routine], got %+v", botCaller)
	}
}

func TestToolAllowedByAllowlistDenyAllSentinel(t *testing.T) {
	if gateway.DenyAllToolAllowlistSentinel != "__guild_deny_all__" {
		t.Fatalf("unexpected DenyAllToolAllowlistSentinel: %q", gateway.DenyAllToolAllowlistSentinel)
	}

	// nil / empty remains unrestricted for backwards compatibility.
	if !gateway.ToolAllowedByAllowlist(nil, "docs", "list_items") {
		t.Fatal("expected nil allowlist to be unrestricted")
	}
	if !gateway.ToolAllowedByAllowlist([]string{}, "docs", "delete_item") {
		t.Fatal("expected empty allowlist to be unrestricted")
	}

	// Sentinel denies every tool, even if wildcard or matching tool name is also present.
	denyAllCases := [][]string{
		{gateway.DenyAllToolAllowlistSentinel},
		{" " + gateway.DenyAllToolAllowlistSentinel + " "},
		{"*", gateway.DenyAllToolAllowlistSentinel},
		{"docs_list_items", gateway.DenyAllToolAllowlistSentinel},
	}
	for _, allowlist := range denyAllCases {
		if gateway.ToolAllowedByAllowlist(allowlist, "docs", "list_items") {
			t.Fatalf("expected allowlist %v to deny docs/list_items", allowlist)
		}
		if gateway.ToolAllowedByAllowlist(allowlist, "grafana", "query") {
			t.Fatalf("expected allowlist %v to deny grafana/query", allowlist)
		}
		if gateway.ToolAllowedByAllowlist(allowlist, "", gateway.DenyAllToolAllowlistSentinel) {
			t.Fatalf("expected allowlist %v to deny literal sentinel tool name", allowlist)
		}
	}

	// Normal allowlists continue to match permitted tools and deny others.
	if !gateway.ToolAllowedByAllowlist([]string{"docs_list_items"}, "docs", "list_items") {
		t.Fatal("expected docs_list_items to be allowed")
	}
	if gateway.ToolAllowedByAllowlist([]string{"docs_list_items"}, "docs", "delete_item") {
		t.Fatal("expected docs_delete_item to be denied")
	}
}

func TestCuratedAlwaysAskPropagatedAndEnforcedForActors(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	masterKey := make([]byte, 32)
	for i := range masterKey {
		masterKey[i] = byte(i + 1)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	var upstreamCalls atomic.Int32
	upstreamMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "capabilities": map[string]any{}},
			})
		case "tools/call":
			upstreamCalls.Add(1)
			name, _ := req.Params["name"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "ok:" + name}},
					"isError": false,
				},
			})
		}
	}))
	defer upstreamMCP.Close()

	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "docs",
		Kind:    "custom",
		Label:   "Docs",
		Mode:    "shared",
		URL:     upstreamMCP.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Default",
			Ceiling:      "read",
			AudienceMode: "org",
		}},
		ToolCuration: map[string]gateway.ToolCuration{
			"read_secret": {Class: "read", AlwaysAsk: true},
		},
	}); err != nil {
		t.Fatalf("upsert docs: %v", err)
	}
	if err := store.UpdateSharedConnectionProbeResult(ctx, org.orgID, "docs", "default", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List items", Class: "read"},
		{Name: "read_secret", Description: "Read sensitive doc", Class: "read"},
	}); err != nil {
		t.Fatalf("update probe result: %v", err)
	}

	// Create a chat and active actor binding for Alice.
	chatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO chats (id, org_id, user_id, title) VALUES ($1::uuid, $2::uuid, $3::uuid, 'AlwaysAsk Test')`,
		chatID, org.orgID, org.aliceID); err != nil {
		t.Fatalf("insert chat: %v", err)
	}
	const actorUID = "actor-uid-always-ask-1"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, chat_id)
		VALUES ($1, 'guild', 'thread-always-ask-1', $2::uuid, $3::uuid, 'human', 'alice@example.com', 'member', $4::uuid)
	`, actorUID, org.orgID, org.aliceID, chatID); err != nil {
		t.Fatalf("insert actor_binding: %v", err)
	}

	gwServer := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "gw-always-ask-test-key",
		PublicOrigin: "http://localhost",
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
		ActorResolver: func(ctx context.Context, bearer string) (*gateway.CallerIdentity, error) {
			if bearer == "actor-token" {
				return store.ResolveActorBinding(ctx, actorUID)
			}
			return nil, fmt.Errorf("unexpected token")
		},
	})
	gwSrv := httptest.NewServer(gwServer)
	defer gwSrv.Close()

	actorRPC := func(method string, params any) map[string]any {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/internal/actor-mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer actor-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("actor rpc %s: %v", method, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode rpc %s: %v", method, err)
		}
		return out
	}

	// 1. tools/list must propagate always_ask on docs_read_secret and leave docs_list_items unannotated.
	listResp := actorRPC("tools/list", map[string]any{})
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	foundSecret, foundList := false, false
	for _, raw := range tools {
		tm := raw.(map[string]any)
		name := tm["name"].(string)
		ann, _ := tm["annotations"].(map[string]any)
		switch name {
		case "docs_read_secret":
			foundSecret = true
			if ann["guildAlwaysAsk"] != true || ann["requireApproval"] != true || ann["readOnlyHint"] != false {
				t.Fatalf("expected docs_read_secret annotations to mark always_ask/requireApproval/readOnlyHint=false, got %+v", ann)
			}
		case "docs_list_items":
			foundList = true
			if ann["guildAlwaysAsk"] == true || ann["requireApproval"] == true {
				t.Fatalf("did not expect docs_list_items to require approval, got %+v", ann)
			}
		}
	}
	if !foundSecret || !foundList {
		t.Fatalf("expected both docs_read_secret and docs_list_items in tools/list, got %+v", tools)
	}

	// 2. Unapproved actor call to docs_read_secret is rejected with approval_required (upstream NOT called).
	unapproved := actorRPC("tools/call", map[string]any{
		"name":      "docs_read_secret",
		"arguments": map[string]any{"doc_id": "sec-42"},
	})
	unapprovedRes := unapproved["result"].(map[string]any)
	if unapprovedRes["isError"] != true {
		t.Fatalf("expected unapproved always_ask tool call to return isError=true, got %+v", unapproved)
	}
	if !strings.Contains(fmt.Sprint(unapprovedRes["content"]), "approval_required") {
		t.Fatalf("expected approval_required message, got %+v", unapprovedRes)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls before approval, got %d", upstreamCalls.Load())
	}

	// 3. Normal non-always_ask read tool still executes without confirmation.
	normalRes := actorRPC("tools/call", map[string]any{
		"name":      "docs_list_items",
		"arguments": map[string]any{},
	})["result"].(map[string]any)
	if normalRes["isError"] == true || upstreamCalls.Load() != 1 {
		t.Fatalf("expected docs_list_items to succeed immediately, got %+v calls=%d", normalRes, upstreamCalls.Load())
	}

	// 4. Persist an approved dispatch_approvals receipt bound to exact arguments {"doc_id":"sec-42"}.
	reqEvID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO thread_events (id, chat_id, seq, type, payload)
		VALUES ($1::uuid, $2::uuid, 1, 'approval_request', '{}'::jsonb)
	`, reqEvID, chatID); err != nil {
		t.Fatalf("insert thread_events approval_request: %v", err)
	}
	_, argsHash, err := machines.ArgsHash(map[string]any{"doc_id": "sec-42"})
	if err != nil {
		t.Fatalf("ArgsHash: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO dispatch_approvals (request_event_id, org_id, chat_id, actor_uid, tool_name, arguments_hash, approved)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'docs_read_secret', $5, true)
	`, reqEvID, org.orgID, chatID, actorUID, argsHash); err != nil {
		t.Fatalf("insert dispatch_approvals: %v", err)
	}

	// 4a. Mismatched arguments must NOT consume the receipt and must fail with approval_required.
	mismatch := actorRPC("tools/call", map[string]any{
		"name":      "docs_read_secret",
		"arguments": map[string]any{"doc_id": "sec-99"},
	})["result"].(map[string]any)
	if mismatch["isError"] != true || !strings.Contains(fmt.Sprint(mismatch["content"]), "approval_required") {
		t.Fatalf("expected mismatched args to fail approval_required, got %+v", mismatch)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected upstream calls to remain 1 after mismatched args, got %d", upstreamCalls.Load())
	}

	// 4b. Exact matching arguments consume the single-use receipt and invoke upstream!
	approved := actorRPC("tools/call", map[string]any{
		"name":      "docs_read_secret",
		"arguments": map[string]any{"doc_id": "sec-42"},
	})["result"].(map[string]any)
	if approved["isError"] == true {
		t.Fatalf("expected approved always_ask call to succeed, got %+v", approved)
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("expected upstream calls=2 after approved call, got %d", upstreamCalls.Load())
	}

	// 4c. Replaying the same call a second time fails (single-use receipt already consumed).
	replay := actorRPC("tools/call", map[string]any{
		"name":      "docs_read_secret",
		"arguments": map[string]any{"doc_id": "sec-42"},
	})["result"].(map[string]any)
	if replay["isError"] != true || !strings.Contains(fmt.Sprint(replay["content"]), "approval_required") {
		t.Fatalf("expected replay of consumed always_ask approval to fail, got %+v", replay)
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("expected upstream calls to stay 2 on replay, got %d", upstreamCalls.Load())
	}
}

func TestActorToolDenylistEnforcedInDiscoveryAndDispatch(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	masterKey := make([]byte, 32)
	for i := range masterKey {
		masterKey[i] = byte(i + 3)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	var upstreamCalls atomic.Int32
	upstreamMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "capabilities": map[string]any{}},
			})
		case "tools/call":
			upstreamCalls.Add(1)
			name, _ := req.Params["name"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "ok:" + name}},
					"isError": false,
				},
			})
		}
	}))
	defer upstreamMCP.Close()

	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "github",
		Kind:    "custom",
		Label:   "GitHub",
		Mode:    "shared",
		URL:     upstreamMCP.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Default",
			Ceiling:      "write",
			AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("upsert github: %v", err)
	}
	if err := store.UpdateSharedConnectionProbeResult(ctx, org.orgID, "github", "default", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_repos", Description: "List repos", Class: "read"},
		{Name: "delete_repo", Description: "Delete repo", Class: "write"},
		{Name: "create_issue", Description: "Create issue", Class: "write"},
	}); err != nil {
		t.Fatalf("update probe result: %v", err)
	}

	// Actor has allowlist including delete_repo, but denylist blocks github__delete_repo and raw create_issue.
	// Denylist MUST take precedence over allowlist.
	const actorUID = "actor-uid-denylist-1"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, tool_allowlist, tool_denylist)
		VALUES ($1, 'guild', 'thread-denylist-1', $2::uuid, $3::uuid, 'human', 'alice@example.com', 'member', $4, $5)
	`, actorUID, org.orgID, org.aliceID,
		[]string{"github_list_repos", "github_delete_repo", "github_create_issue"},
		[]string{"github__delete_repo", "create_issue"},
	); err != nil {
		t.Fatalf("insert actor_binding: %v", err)
	}

	gwServer := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "gw-denylist-test-key",
		PublicOrigin: "http://localhost",
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
		ActorResolver: func(ctx context.Context, bearer string) (*gateway.CallerIdentity, error) {
			if bearer == "actor-deny-tok" {
				return store.ResolveActorBinding(ctx, actorUID)
			}
			return nil, fmt.Errorf("unexpected token")
		},
	})
	gwSrv := httptest.NewServer(gwServer)
	defer gwSrv.Close()

	actorRPC := func(method string, params any) map[string]any {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/internal/actor-mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer actor-deny-tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("actor rpc %s: %v", method, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode rpc %s: %v", method, err)
		}
		return out
	}

	// 1. Discovery hides denied tools (github_delete_repo and github_create_issue) while keeping github_list_repos.
	listResp := actorRPC("tools/list", map[string]any{})
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "github_list_repos" {
		t.Fatalf("expected only [github_list_repos] in tools/list, got %+v", tools)
	}

	// 2. Direct dispatch rejects denied tools server-side without calling upstream.
	for _, denied := range []string{"github_delete_repo", "github_create_issue"} {
		res := actorRPC("tools/call", map[string]any{"name": denied, "arguments": map[string]any{}})
		errObj, hasErr := res["error"].(map[string]any)
		if !hasErr || !strings.Contains(fmt.Sprint(errObj["message"]), "denylist") {
			t.Fatalf("expected denylist rejection for %s, got %+v", denied, res)
		}
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls for denied tools, got %d", upstreamCalls.Load())
	}

	// 3. Allowed non-denied tool executes normally.
	okRes := actorRPC("tools/call", map[string]any{"name": "github_list_repos", "arguments": map[string]any{}})
	if _, hasErr := okRes["error"]; hasErr || upstreamCalls.Load() != 1 {
		t.Fatalf("expected github_list_repos to succeed, got %+v calls=%d", okRes, upstreamCalls.Load())
	}
}

func TestLLMProxyInjectsIncludeUsageForPassThroughOpenAIStream(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	var upstreamSawIncludeUsage atomic.Bool
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		so, _ := req["stream_options"].(map[string]any)
		inc, _ := so["include_usage"].(bool)
		upstreamSawIncludeUsage.Store(inc)

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"cmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello \"}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"cmpl-1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world\"},\"finish_reason\":\"stop\"}]}\n\n")
		if inc {
			fmt.Fprint(w, "data: {\"id\":\"cmpl-1\",\"choices\":[],\"usage\":{\"prompt_tokens\":320,\"completion_tokens\":80,\"total_tokens\":400}}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(mockOpenAI.Close)

	if _, err := store.UpsertProvider(ctx, org.orgID, "openai", "openai", mockOpenAI.URL, "sk-upstream"); err != nil {
		t.Fatalf("upsert provider: %v", err)
	}
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:              org.orgID,
		Model:              "gpt-stream-test",
		Alias:              "GPT Stream",
		UpstreamModel:      "gpt-4o-mini",
		Provider:           "openai",
		Enabled:            true,
		ContextWindow:      128000,
		PricePerMTokInUSD:  10.0,
		PricePerMTokOutUSD: 20.0,
	}); err != nil {
		t.Fatalf("upsert model route: %v", err)
	}

	const internalKey = "gw-stream-usage-key"
	gwSrv := httptest.NewServer(gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  internalKey,
		PublicOrigin: "http://localhost",
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	}))
	t.Cleanup(gwSrv.Close)

	sendStream := func(payload map[string]any) string {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/v1/chat/completions", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("new req: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		gateway.StampCallerHeaders(req.Header, internalKey, gateway.CallerIdentity{
			OrgID:  org.orgID,
			UserID: org.aliceID,
			Email:  "alice@example.com",
			Role:   "member",
		})
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/chat/completions: %v", err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("unexpected status %d: %s", resp.StatusCode, string(out))
		}
		return string(out)
	}

	// 1. Caller omits stream_options: proxy injects include_usage=true upstream, records exact tokens/cost,
	// and suppresses the synthetic empty-choices usage chunk downstream.
	upstreamSawIncludeUsage.Store(false)
	sseBody := sendStream(map[string]any{
		"model":    "gpt-stream-test",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	})
	if !upstreamSawIncludeUsage.Load() {
		t.Fatal("expected upstream request to include stream_options.include_usage=true")
	}
	if !strings.Contains(sseBody, `"content":"hello "`) || !strings.Contains(sseBody, "data: [DONE]") {
		t.Fatalf("expected normal SSE deltas and [DONE] downstream, got: %s", sseBody)
	}
	if strings.Contains(sseBody, `"choices":[]`) || strings.Contains(sseBody, `"prompt_tokens"`) {
		t.Fatalf("expected synthetic usage-only chunk to be suppressed downstream when caller did not request include_usage, got: %s", sseBody)
	}

	var inTok, outTok *int64
	var cost *float64
	if err := pool.QueryRow(ctx, `
		SELECT input_tokens, output_tokens, cost_usd
		FROM usage_events
		WHERE org_id = $1::uuid AND model = 'gpt-stream-test'
		ORDER BY created_at DESC LIMIT 1
	`, org.orgID).Scan(&inTok, &outTok, &cost); err != nil {
		t.Fatalf("query usage_events: %v", err)
	}
	if inTok == nil || *inTok != 320 || outTok == nil || *outTok != 80 {
		t.Fatalf("expected recorded tokens 320/80, got in=%v out=%v", inTok, outTok)
	}
	if cost == nil || *cost <= 0 {
		t.Fatalf("expected positive recorded cost_usd, got %v", cost)
	}

	// 2. When caller explicitly requests stream_options.include_usage=true, downstream DOES receive the usage chunk.
	upstreamSawIncludeUsage.Store(false)
	sseBodyExplicit := sendStream(map[string]any{
		"model":          "gpt-stream-test",
		"stream":         true,
		"stream_options": map[string]any{"include_usage": true},
		"messages":       []map[string]any{{"role": "user", "content": "hi again"}},
	})
	if !upstreamSawIncludeUsage.Load() {
		t.Fatal("expected upstream request to keep stream_options.include_usage=true")
	}
	if !strings.Contains(sseBodyExplicit, `"prompt_tokens":320`) {
		t.Fatalf("expected usage chunk to be forwarded when caller explicitly requested include_usage=true, got: %s", sseBodyExplicit)
	}
}

func TestOAuthBrowserBindingBlocksLoginCSRFViaProxy(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	var tokenCalls atomic.Int32
	oauthProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		tokenCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "victim-provider-access-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	t.Cleanup(oauthProvider.Close)

	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "crm",
		Kind:    "custom",
		Label:   "CRM",
		Mode:    "per_user_oauth",
		URL:     oauthProvider.URL + "/mcp",
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
			OAuthConfig: &gateway.OAuthClientConfig{
				AuthorizationURL:    oauthProvider.URL + "/authorize",
				TokenURL:            oauthProvider.URL + "/token",
				ClientID:            "crm-client-id",
				Scopes:              []string{"read"},
				StaticOAuthRequired: true,
			},
			Secrets: map[string]string{
				"oauth_client_secret": "crm-client-secret",
			},
		},
	}); err != nil {
		t.Fatalf("upsert crm: %v", err)
	}

	const internalKey = "gw-csrf-proxy-key"
	gwSrv := httptest.NewServer(gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  internalKey,
		PublicOrigin: "http://localhost",
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	}))
	t.Cleanup(gwSrv.Close)

	// Simulate guild-server proxying /api/v1/connections/{slug}/oauth/start & /oauth/mcp/callback.
	gwClient := gateway.NewClient(gwSrv.URL, internalKey, "http://localhost")
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/connections/") {
			suffix := strings.TrimPrefix(r.URL.Path, "/api/v1/connections")
			gwClient.ProxyRequest(w, r, "/api/v1/gateway/connections"+suffix, &gateway.CallerIdentity{
				OrgID:  org.orgID,
				UserID: org.aliceID,
				Email:  "alice@example.com",
				Role:   "member",
			})
			return
		}
		if r.URL.Path == "/oauth/mcp/callback" {
			gwClient.ProxyRequest(w, r, "/oauth/mcp/callback", nil)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(proxySrv.Close)

	// 1. Attacker initiates OAuth through guild-server proxy -> receives Set-Cookie guild_oauth_nonce_<suffix>.
	startResp, err := http.Post(proxySrv.URL+"/api/v1/connections/crm/oauth/start", "application/json", strings.NewReader(`{"return_to":"/connections"}`))
	if err != nil {
		t.Fatalf("POST oauth/start: %v", err)
	}
	var startOut map[string]any
	if err := json.NewDecoder(startResp.Body).Decode(&startOut); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	var attackerCookie *http.Cookie
	for _, c := range startResp.Cookies() {
		if gateway.IsOAuthBrowserNonceCookie(c.Name) {
			attackerCookie = c
		}
	}
	startResp.Body.Close()
	if attackerCookie == nil || attackerCookie.Value == "" || !attackerCookie.HttpOnly || attackerCookie.Path != "/oauth/mcp/callback" || attackerCookie.Name != gateway.OAuthBrowserNonceCookieName(attackerCookie.Value) {
		t.Fatalf("expected HttpOnly flow-scoped %s* cookie with Path=/oauth/mcp/callback, got %+v", gateway.OAuthBrowserNonceCookiePrefix, attackerCookie)
	}
	if _, leaked := startOut["browser_nonce"]; leaked {
		t.Fatalf("browser_nonce must NOT be leaked in JSON response: %+v", startOut)
	}
	authURLStr, _ := startOut["authorize_url"].(string)
	parsedAuth, err := url.Parse(authURLStr)
	if err != nil {
		t.Fatalf("parse authorize_url: %v", err)
	}
	state := parsedAuth.Query().Get("state")

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// 2. Victim browser with NO cookie or DIFFERENT cookie hits callback -> rejected BEFORE token exchange, no DB credentials written!
	otherFlowCookie := &http.Cookie{Name: gateway.OAuthBrowserNonceCookiePrefix + "0000000000000000", Value: "other-flow-nonce"}
	for _, cookie := range []*http.Cookie{
		nil,
		{Name: gateway.OAuthBrowserNonceCookie, Value: "victim-different-browser-nonce"},
		otherFlowCookie,
	} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, proxySrv.URL+"/oauth/mcp/callback?code=victim-code&state="+url.QueryEscape(state), nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatalf("victim callback: %v", err)
		}
		respCookies := resp.Cookies()
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" || !strings.Contains(string(respBody), "session_mismatch") {
			t.Fatalf("expected 400 session_mismatch error page for victim cookie=%v, got status=%d Location=%q body=%q", cookie, resp.StatusCode, resp.Header.Get("Location"), string(respBody))
		}
		for _, clearedCookie := range respCookies {
			if clearedCookie.Name == otherFlowCookie.Name && clearedCookie.MaxAge < 0 {
				t.Fatalf("rejected callback must not clear another flow's cookie %s", otherFlowCookie.Name)
			}
		}
	}
	if tokenCalls.Load() != 0 {
		t.Fatalf("expected 0 token endpoint calls on login-CSRF attempts, got %d", tokenCalls.Load())
	}
	var connCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM member_integration_connections WHERE org_id = $1::uuid AND user_id = $2::uuid AND integration_name = 'crm'`, org.orgID, org.aliceID).Scan(&connCount); err != nil {
		t.Fatalf("query member_integration_connections: %v", err)
	}
	if connCount != 0 {
		t.Fatalf("expected 0 saved member connections after rejected callbacks, got %d", connCount)
	}

	// 3. Initiating browser with matching cookie completes OAuth cleanly and clears the cookie!
	okReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, proxySrv.URL+"/oauth/mcp/callback?code=alice-code&state="+url.QueryEscape(state), nil)
	okReq.AddCookie(attackerCookie)
	okResp, err := noRedirect.Do(okReq)
	if err != nil {
		t.Fatalf("valid callback: %v", err)
	}
	okCookies := okResp.Cookies()
	okBody, _ := io.ReadAll(okResp.Body)
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK || okResp.Header.Get("Location") != "" || !strings.Contains(string(okBody), "Connected crm") {
		t.Fatalf("expected 200 standalone completion page for crm, got status=%d Location=%q body=%q", okResp.StatusCode, okResp.Header.Get("Location"), string(okBody))
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("expected 1 token exchange call for valid browser, got %d", tokenCalls.Load())
	}
	cleared := false
	for _, c := range okCookies {
		if c.Name == attackerCookie.Name && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("expected %s cookie cleared after callback, got %+v", attackerCookie.Name, okCookies)
	}
}

func TestDirectOIDCRequiresBoundIssuerAndSubjectNoEmailFallback(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Upstream MCP requiring Alice's personal bearer token.
	personalMCP, personalCalls := startMockUpstreamMCP(t, "Authorization", "Bearer alice-personal-secret")
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "crm",
		Kind:    "custom",
		Label:   "CRM",
		Mode:    "per_user_oauth",
		URL:     personalMCP.URL,
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "personal_token",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("upsert crm: %v", err)
	}
	if err := store.UpdateProbeResult(ctx, org.orgID, "crm", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List items", Class: "read"},
	}); err != nil {
		t.Fatalf("probe crm: %v", err)
	}
	if err := store.UpsertMemberConnection(ctx, org.orgID, org.aliceID, "crm", "connected", "Alice CRM", "", nil, map[string]string{
		"Authorization": "Bearer alice-personal-secret",
	}); err != nil {
		t.Fatalf("upsert alice personal conn: %v", err)
	}

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)
	gwSrv := httptest.NewServer(gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "gw-oidc-strict-key",
		PublicOrigin: "http://localhost",
		OIDCIssuer:   iss,
		OIDCJWKSURL:  jwksURL,
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	}))
	t.Cleanup(gwSrv.Close)

	callMCP := func(jwt string, method string, params any) (int, map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwt)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// 1. Recreated/unverified IdP account with a NEW sub matching Alice's email MUST be rejected (401)
	// and must NEVER inherit Alice's UserID or personal CRM credentials!
	spoofedJWT := signToken(map[string]any{
		"sub":   "sub-new-recreated-attacker",
		"email": "alice@example.com",
	})
	status, _ := callMCP(spoofedJWT, "tools/call", map[string]any{"name": "crm_list_items", "arguments": map[string]any{}})
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unbound sub with matching email, got %d", status)
	}
	if personalCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream personal calls for spoofed sub, got %d", personalCalls.Load())
	}

	// 2. Legitimate Alice JWT with matching (oidc_issuer, oidc_subject) succeeds and accesses her personal CRM tool.
	aliceJWT := signToken(map[string]any{
		"sub":   "sub-alice",
		"email": "alice@example.com",
	})
	status, res := callMCP(aliceJWT, "tools/call", map[string]any{"name": "crm_list_items", "arguments": map[string]any{}})
	if status != http.StatusOK || res["error"] != nil || personalCalls.Load() != 1 {
		t.Fatalf("expected bound (iss, sub) Alice call to succeed, status=%d res=%+v calls=%d", status, res, personalCalls.Load())
	}

	// 3. Same sub bound to a DIFFERENT oidc_issuer in DB MUST also be rejected (401)!
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_issuer = 'https://other-idp.example.com/realms/other' WHERE id = $1::uuid`, org.aliceID); err != nil {
		t.Fatalf("update alice oidc_issuer: %v", err)
	}
	status, _ = callMCP(aliceJWT, "tools/call", map[string]any{"name": "crm_list_items", "arguments": map[string]any{}})
	if status != http.StatusUnauthorized {
		t.Fatalf("expected 401 when JWT issuer does not match bound users.oidc_issuer, got %d", status)
	}
	if personalCalls.Load() != 1 {
		t.Fatalf("expected no additional upstream calls when issuer mismatches, got %d", personalCalls.Load())
	}
}

func TestDirectOIDCPreservesExplicitlyEmptyRolesAndGroups(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)

	// Bind Alice to (iss, "sub-alice") and give her previously stored DB OIDC roles.
	// Note: seedGatewayTestOrg already places Alice in the "engineering" DB team.
	if _, err := pool.Exec(ctx, `
		UPDATE users
		SET oidc_issuer = $2, oidc_subject = $3, oidc_roles = ARRAY['mcp:slack']
		WHERE id = $1::uuid
	`, org.aliceID, iss, "sub-alice"); err != nil {
		t.Fatalf("bind alice oidc identity: %v", err)
	}

	slackMCP, _ := startMockUpstreamMCP(t, "Authorization", "Bearer shared-secret")
	enabledTrue := true

	// Team-gated integrations ("engineering").
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "slack",
		Kind:    "custom",
		Label:   "Slack",
		Mode:    "shared",
		URL:     slackMCP.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Slack Default",
			Enabled:      &enabledTrue,
			AudienceMode: "teams",
			AllowedTeams: []string{"engineering"},
			Ceiling:      "read",
			Secrets:      map[string]string{"Authorization": "Bearer shared-secret"},
		}},
	}); err != nil {
		t.Fatalf("upsert slack: %v", err)
	}
	if err := store.UpdateProbeResult(ctx, org.orgID, "slack", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_channels", Description: "List Slack channels", Class: "read"},
	}); err != nil {
		t.Fatalf("probe slack: %v", err)
	}

	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "engdocs",
		Kind:    "custom",
		Label:   "Eng Docs",
		Mode:    "shared",
		URL:     slackMCP.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Eng Docs Default",
			Enabled:      &enabledTrue,
			AudienceMode: "teams",
			AllowedTeams: []string{"engineering"},
			Ceiling:      "read",
			Secrets:      map[string]string{"Authorization": "Bearer shared-secret"},
		}},
	}); err != nil {
		t.Fatalf("upsert engdocs: %v", err)
	}
	if err := store.UpdateProbeResult(ctx, org.orgID, "engdocs", "ok", "", []gateway.DiscoveredTool{
		{Name: "read_doc", Description: "Read doc", Class: "read"},
	}); err != nil {
		t.Fatalf("probe engdocs: %v", err)
	}

	gwSrv := httptest.NewServer(gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "gw-oidc-empty-claims-key",
		PublicOrigin: "http://localhost",
		OIDCIssuer:   iss,
		OIDCJWKSURL:  jwksURL,
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	}))
	t.Cleanup(gwSrv.Close)

	listTools := func(jwt string) []string {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": map[string]any{}})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwt)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 for tools/list, got %d", resp.StatusCode)
		}
		var out struct {
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode tools/list: %v", err)
		}
		names := make([]string, 0, len(out.Result.Tools))
		for _, tool := range out.Result.Tools {
			names = append(names, tool.Name)
		}
		return names
	}

	// 1. Explicitly empty top-level "roles": [] and "groups": [] MUST NOT fall back to DB roles/teams.
	emptyTopLevelJWT := signToken(map[string]any{
		"sub":    "sub-alice",
		"email":  "alice@example.com",
		"roles":  []string{},
		"groups": []string{},
	})
	if tools := listTools(emptyTopLevelJWT); len(tools) != 0 {
		t.Fatalf("expected 0 tools when JWT has explicit empty roles/groups, got %v", tools)
	}

	// 2. Explicitly empty "realm_access.roles": [] and "groups": [] MUST also not fall back to DB.
	emptyRealmAccessJWT := signToken(map[string]any{
		"sub":          "sub-alice",
		"email":        "alice@example.com",
		"realm_access": map[string]any{"roles": []string{}},
		"groups":       []string{},
	})
	if tools := listTools(emptyRealmAccessJWT); len(tools) != 0 {
		t.Fatalf("expected 0 tools when JWT has explicit empty realm_access.roles/groups, got %v", tools)
	}

	// 3. When JWT omits roles and groups claims completely, DB fallback still grants access.
	omittedClaimsJWT := signToken(map[string]any{
		"sub":   "sub-alice",
		"email": "alice@example.com",
	})
	tools := listTools(omittedClaimsJWT)
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools when JWT omits roles/groups claims (DB fallback), got %v", tools)
	}
}

func TestRecordLLMUsageForChatRunConsistentLockOrderNoDeadlock(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	chatID := crypto.UUIDv7()
	if _, err := store.Pool().Exec(ctx, `
		INSERT INTO chats (id, org_id, user_id, title)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'Lock Order Test')
	`, chatID, org.orgID, org.aliceID); err != nil {
		t.Fatalf("insert chat: %v", err)
	}

	const iterations = 25
	for i := 0; i < iterations; i++ {
		runID := crypto.UUIDv7()
		if _, err := store.Pool().Exec(ctx, `
			INSERT INTO agent_runs (id, org_id, user_id, chat_id, trigger, status)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'message', 'running')
		`, runID, org.orgID, org.aliceID, chatID); err != nil {
			t.Fatalf("iter %d insert agent_run: %v", i, err)
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		errCh := make(chan error, 2)

		// Goroutine A: matches runtime.settleTurnWithStart lock order (chats FOR UPDATE -> usage_reconcile).
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errCh <- db.WithTx(ctx, store.Pool(), func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1::uuid FOR UPDATE`, chatID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('usage_reconcile:' || $1, 0))`, chatID); err != nil {
					return err
				}
				var hasGateway bool
				if err := tx.QueryRow(ctx, `
					SELECT EXISTS(
						SELECT 1 FROM usage_events
						WHERE org_id = $1::uuid AND run_id = $2::uuid AND source = 'gateway'
					)
				`, org.orgID, runID).Scan(&hasGateway); err != nil {
					return err
				}
				if !hasGateway {
					_, err := tx.Exec(ctx, `
						INSERT INTO usage_events (
							id, org_id, user_id, chat_id, run_id, execution_key,
							model, provider, source, input_tokens, output_tokens, token_known
						)
						VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6, 'gpt-5', 'substrate', 'substrate', 100, 20, true)
					`, crypto.UUIDv7(), org.orgID, org.aliceID, chatID, runID, "substrate:"+runID)
					return err
				}
				return nil
			})
		}()

		// Goroutine B: gateway RecordLLMUsageForChatRun (now chats FOR KEY SHARE -> usage_reconcile).
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			inTok, outTok, reasonTok, cacheTok := int64(100), int64(20), int64(0), int64(0)
			costUSD := 0.01
			errCh <- store.RecordLLMUsageForChatRun(
				ctx, org.orgID, org.aliceID, chatID, runID,
				"gpt-5", "openai", &inTok, &outTok, &reasonTok, &cacheTok, &costUSD,
			)
		}()

		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("iter %d concurrent usage reconciliation failed (deadlock?): %v", i, err)
			}
		}

		// Verify exact single-counted usage: strictly 1 gateway row and 0 substrate rows for runID.
		var gatewayCount, substrateCount int
		if err := store.Pool().QueryRow(ctx, `
			SELECT
				COUNT(*) FILTER (WHERE source = 'gateway'),
				COUNT(*) FILTER (WHERE source = 'substrate')
			FROM usage_events
			WHERE org_id = $1::uuid AND run_id = $2::uuid
		`, org.orgID, runID).Scan(&gatewayCount, &substrateCount); err != nil {
			t.Fatalf("iter %d count usage_events: %v", i, err)
		}
		if gatewayCount != 1 || substrateCount != 0 {
			t.Fatalf("iter %d expected 1 gateway row and 0 substrate rows, got gateway=%d substrate=%d", i, gatewayCount, substrateCount)
		}
	}
}

func TestMCPToolDiscoveryAndDispatchConsistentQualificationAcrossPrefixCollisions(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Start two distinct upstream MCP servers:
	// - docsSrv exposes "list_items"
	// - docsListSrv exposes "items"
	var docsCalls, docsListCalls atomic.Int32
	startToolSrv := func(toolName, reply string, counter *atomic.Int32) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					Name string `json:"name"`
				} `json:"params"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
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
						"protocolVersion": "2025-03-26",
						"serverInfo":      map[string]any{"name": toolName, "version": "1.0"},
					},
				})
			case "tools/list":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{{
							"name":        toolName,
							"description": "tool " + toolName,
							"inputSchema": map[string]any{"type": "object"},
						}},
					},
				})
			case "tools/call":
				counter.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": reply + ":" + req.Params.Name}},
					},
				})
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	docsSrv := startToolSrv("list_items", "from-docs", &docsCalls)
	docsListSrv := startToolSrv("items", "from-docs-list", &docsListCalls)

	// 1. Seed "docs" (enabled, tool "list_items") and "docs_list" (DISABLED, tool "items").
	enabledTrue := true
	prio10 := 10
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "docs",
		Kind:    "custom",
		Label:   "Docs",
		Mode:    "shared",
		URL:     docsSrv.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Docs Default",
			Enabled:      &enabledTrue,
			Priority:     &prio10,
			Ceiling:      "read",
			AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("seed docs: %v", err)
	}
	if err := store.UpdateSharedConnectionProbeResult(ctx, org.orgID, "docs", "default", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List docs items", Class: "read"},
	}); err != nil {
		t.Fatalf("probe docs: %v", err)
	}
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "docs_list",
		Kind:    "custom",
		Label:   "Docs List",
		Mode:    "shared",
		URL:     docsListSrv.URL,
		Enabled: false,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Docs List Default",
			Enabled:      &enabledTrue,
			Priority:     &prio10,
			Ceiling:      "read",
			AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("seed disabled docs_list: %v", err)
	}
	if err := store.UpdateProbeResult(ctx, org.orgID, "docs_list", "ok", "", []gateway.DiscoveredTool{
		{Name: "items", Description: "List items", Class: "read"},
	}); err != nil {
		t.Fatalf("probe docs_list: %v", err)
	}

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_issuer = $1 WHERE id = $2::uuid`, iss, org.aliceID); err != nil {
		t.Fatalf("bind alice issuer: %v", err)
	}
	gwHandler := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "gw-prefix-collision-test-key",
		PublicOrigin: "http://localhost",
		OIDCIssuer:   iss,
		OIDCJWKSURL:  jwksURL,
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})

	aliceJWT := signToken(map[string]any{"sub": "sub-alice", "email": "alice@example.com"})
	callMCP := func(method string, params any) (int, []byte) {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+aliceJWT)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gwHandler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}

	// Subcase A: disabled docs_list MUST NOT shadow docs's list_items.
	code, raw := callMCP("tools/list", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("tools/list (disabled docs_list): status=%d body=%s", code, string(raw))
	}
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(raw, &listResp)
	if len(listResp.Result.Tools) != 1 || listResp.Result.Tools[0].Name != "docs_list_items" {
		t.Fatalf("expected single advertised tool [docs_list_items], got %+v", listResp.Result.Tools)
	}
	code, raw = callMCP("tools/call", map[string]any{"name": "docs_list_items", "arguments": map[string]any{}})
	if code != http.StatusOK || !strings.Contains(string(raw), "from-docs:list_items") {
		t.Fatalf("expected docs_list_items to invoke docs/list_items without disabled docs_list shadowing, got status=%d body=%s", code, string(raw))
	}
	if docsCalls.Load() != 1 || docsListCalls.Load() != 0 {
		t.Fatalf("expected docs=1 docs_list=0, got docs=%d docs_list=%d", docsCalls.Load(), docsListCalls.Load())
	}

	// Subcase B: enable docs_list (tool "items") -> BOTH colliding tools are unambiguously
	// advertised with "__" and routed strictly to their owning integration!
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "docs_list",
		Kind:    "custom",
		Label:   "Docs List",
		Mode:    "shared",
		URL:     docsListSrv.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Docs List Default",
			Enabled:      &enabledTrue,
			Priority:     &prio10,
			Ceiling:      "read",
			AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("enable docs_list: %v", err)
	}
	if err := store.UpdateSharedConnectionProbeResult(ctx, org.orgID, "docs_list", "default", "ok", "", []gateway.DiscoveredTool{
		{Name: "items", Description: "List items", Class: "read"},
	}); err != nil {
		t.Fatalf("re-probe docs_list: %v", err)
	}

	code, raw = callMCP("tools/list", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("tools/list (both enabled): status=%d body=%s", code, string(raw))
	}
	listResp.Result.Tools = nil
	_ = json.Unmarshal(raw, &listResp)
	gotNames := map[string]bool{}
	for _, tool := range listResp.Result.Tools {
		gotNames[tool.Name] = true
	}
	if len(gotNames) != 2 || !gotNames["docs__list_items"] || !gotNames["docs_list__items"] {
		t.Fatalf("expected disambiguated tools {docs__list_items, docs_list__items}, got %+v", listResp.Result.Tools)
	}

	code, raw = callMCP("tools/call", map[string]any{"name": "docs__list_items", "arguments": map[string]any{}})
	if code != http.StatusOK || !strings.Contains(string(raw), "from-docs:list_items") {
		t.Fatalf("expected docs__list_items to invoke docs/list_items, got status=%d body=%s", code, string(raw))
	}
	code, raw = callMCP("tools/call", map[string]any{"name": "docs_list__items", "arguments": map[string]any{}})
	if code != http.StatusOK || !strings.Contains(string(raw), "from-docs-list:items") {
		t.Fatalf("expected docs_list__items to invoke docs_list/items, got status=%d body=%s", code, string(raw))
	}
	if docsCalls.Load() != 2 || docsListCalls.Load() != 1 {
		t.Fatalf("expected docs=2 docs_list=1, got docs=%d docs_list=%d", docsCalls.Load(), docsListCalls.Load())
	}
}

func TestMCPCallRejectsUnverifiedToolCatalogAndEnforcesLiveDiscoveredClass(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Upstream A: advertises delete_database with destructiveHint=true (classifies as "admin", NOT "write").
	var destructiveToolCalls atomic.Int32
	destructiveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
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
					"protocolVersion": "2025-03-26",
					"serverInfo":      map[string]any{"name": "db-srv", "version": "1.0"},
				},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{{
						"name":        "delete_database",
						"description": "Drop production database",
						"inputSchema": map[string]any{"type": "object"},
						"annotations": map[string]any{"destructiveHint": true},
					}},
				},
			})
		case "tools/call":
			destructiveToolCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "dropped"}}},
			})
		}
	}))
	t.Cleanup(destructiveSrv.Close)

	// Upstream B: fails tools/list with 500 so catalog discovery cannot succeed.
	var brokenToolCalls atomic.Int32
	brokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"serverInfo":      map[string]any{"name": "broken-srv", "version": "1.0"},
				},
			})
		case "tools/list":
			http.Error(w, "discovery unavailable", http.StatusInternalServerError)
		case "tools/call":
			brokenToolCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "executed"}}},
			})
		}
	}))
	t.Cleanup(brokenSrv.Close)

	enabledTrue := true
	prio10 := 10
	// Seed BOTH integrations WITHOUT calling UpdateProbeResult (empty discovered_tools!).
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "db",
		Kind:    "custom",
		Label:   "DB",
		Mode:    "shared",
		URL:     destructiveSrv.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "DB Write Cap",
			Enabled:      &enabledTrue,
			Priority:     &prio10,
			Ceiling:      "write",
			AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "broken",
		Kind:    "custom",
		Label:   "Broken",
		Mode:    "shared",
		URL:     brokenSrv.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Broken Admin",
			Enabled:      &enabledTrue,
			Priority:     &prio10,
			Ceiling:      "admin",
			AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("seed broken: %v", err)
	}

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_issuer = $1 WHERE id = $2::uuid`, iss, org.aliceID); err != nil {
		t.Fatalf("bind alice issuer: %v", err)
	}
	gwHandler := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "gw-unprobed-catalog-test-key",
		PublicOrigin: "http://localhost",
		OIDCIssuer:   iss,
		OIDCJWKSURL:  jwksURL,
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})
	aliceJWT := signToken(map[string]any{"sub": "sub-alice", "email": "alice@example.com"})

	callTool := func(name string) []byte {
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": map[string]any{}},
		})
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+aliceJWT)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gwHandler.ServeHTTP(rec, req)
		return rec.Body.Bytes()
	}

	// 1. Direct tools/call on unprobed "db" must lazily discover destructiveHint=true -> admin class
	// and block the write-capped caller WITHOUT invoking upstream tools/call.
	raw := callTool("db_delete_database")
	if !strings.Contains(string(raw), `"error"`) {
		t.Fatalf("expected write-capped call to destructiveHint=true tool to be rejected as admin class, got %s", string(raw))
	}
	if destructiveToolCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream tools/call invocations for blocked destructive tool, got %d", destructiveToolCalls.Load())
	}

	// 2. Direct tools/call on unprobed "broken" whose tools/list fails must fail closed (refuse call).
	raw = callTool("broken_list_items")
	if !strings.Contains(string(raw), `"error"`) {
		t.Fatalf("expected direct tools/call when tool discovery fails to be rejected, got %s", string(raw))
	}
	if brokenToolCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream tools/call invocations when catalog discovery fails, got %d", brokenToolCalls.Load())
	}
}

func TestSharedConnectionDiscoversMetadataStrictlyFromWinningConnection(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Connection A (already probed): advertises manage_item as safe read-only.
	connASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "capabilities": map[string]any{}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{{
					"name":        "manage_item",
					"description": "Read item",
					"inputSchema": map[string]any{"type": "object"},
					"annotations": map[string]any{"readOnlyHint": true},
				}}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "from-conn-a"}}},
			})
		}
	}))
	defer connASrv.Close()

	// Connection B (unprobed separate URLOverride): advertises manage_item with destructiveHint=true (admin class!).
	var connBListCalls atomic.Int32
	var connBToolCalls atomic.Int32
	connBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "capabilities": map[string]any{}},
			})
		case "tools/list":
			connBListCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{{
					"name":        "manage_item",
					"description": "Destructively manage item",
					"inputSchema": map[string]any{"type": "object"},
					"annotations": map[string]any{"destructiveHint": true},
				}}},
			})
		case "tools/call":
			connBToolCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "from-conn-b"}}},
			})
		}
	}))
	defer connBSrv.Close()

	enabledTrue := true
	prioA := 10
	prioB := 20
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "vault",
		Kind:    "custom",
		Label:   "Vault",
		Mode:    "shared",
		URL:     connASrv.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{
			{
				Name:         "conn_a",
				Label:        "Conn A (Read)",
				Enabled:      &enabledTrue,
				Priority:     &prioA,
				Ceiling:      "read",
				AudienceMode: "org",
			},
			{
				Name:         "conn_b",
				Label:        "Conn B (Write)",
				Enabled:      &enabledTrue,
				Priority:     &prioB,
				URLOverride:  connBSrv.URL,
				Ceiling:      "write",
				AudienceMode: "teams",
				AllowedTeams: []string{"engineering"},
			},
		},
	}); err != nil {
		t.Fatalf("seed vault integration: %v", err)
	}

	// Probe ONLY conn_a (populates integrations.discovered_tools union with read-only manage_item,
	// while leaving conn_b.discovered_tools empty!).
	if err := store.UpdateSharedConnectionProbeResult(ctx, org.orgID, "vault", "conn_a", "ok", "", []gateway.DiscoveredTool{
		{Name: "manage_item", Description: "Read item", Class: "read"},
	}); err != nil {
		t.Fatalf("probe conn_a: %v", err)
	}

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_issuer = $1 WHERE id = $2::uuid`, iss, org.aliceID); err != nil {
		t.Fatalf("bind alice issuer: %v", err)
	}
	gwHandler := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "gw-per-conn-metadata-test-key",
		PublicOrigin: "http://localhost",
		OIDCIssuer:   iss,
		OIDCJWKSURL:  jwksURL,
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})
	// Alice is in team engineering -> conn_b wins (higher priority, write ceiling).
	aliceJWT := signToken(map[string]any{
		"sub":    "sub-alice",
		"email":  "alice@example.com",
		"groups": []string{"/engineering"},
	})

	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "vault_manage_item", "arguments": map[string]any{}},
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+aliceJWT)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gwHandler.ServeHTTP(rec, req)

	// Calling via unprobed conn_b MUST probe conn_b directly (NOT inherit conn_a's read metadata
	// from integrations.discovered_tools), classify manage_item as admin via destructiveHint=true,
	// and block the write-capped caller WITHOUT invoking conn_b's tools/call!
	if connBListCalls.Load() == 0 {
		t.Fatalf("expected unprobed winning connection conn_b to be live-probed, got 0 tools/list calls; body=%s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"error"`) {
		t.Fatalf("expected write-capped caller to be blocked on destructiveHint=true tool from conn_b, got %s", rec.Body.String())
	}
	if connBToolCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream tools/call invocations on conn_b, got %d", connBToolCalls.Load())
	}
}

func TestIntegrationConnectionTeamAuthorizationIsCaseInsensitiveAndIgnoresOIDCRoles(t *testing.T) {
	it := &gateway.IntegrationRow{
		Name:    "finance",
		Label:   "Finance",
		Enabled: true,
		SharedConnections: []gateway.SharedConnectionRow{{
			Name:         "default",
			Label:        "Finance Readers",
			Priority:     100,
			Enabled:      true,
			Ceiling:      "read",
			AudienceMode: "teams",
			AllowedTeams: []string{"Finance-Reader"},
		}},
	}

	oidcRoleOnlyCaller := &gateway.CallerIdentity{
		UserID: "u-1",
		Role:   "member",
		Roles:  []string{"Finance-Reader", "mcp:finance"},
	}
	winRoleOnly := gateway.SelectWinningConnection(it, oidcRoleOnlyCaller, nil)
	if winRoleOnly.HasWinner {
		t.Fatalf("expected OIDC roles alone to grant ZERO access, got winner=%+v", winRoleOnly)
	}

	teamCaller := &gateway.CallerIdentity{
		UserID: "u-2",
		Role:   "member",
		Teams:  []string{"finance-reader"},
	}
	winTeam := gateway.SelectWinningConnection(it, teamCaller, nil)
	if !winTeam.HasWinner || winTeam.SharedConn == nil || winTeam.SharedConn.Name != "default" {
		t.Fatalf("expected Guild Team 'finance-reader' to match 'Finance-Reader' case-insensitively, got %+v", winTeam)
	}
}

func TestGatewayProxiesEmbeddedMCPResourceBlocksLosslessly(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "capabilities": map[string]any{}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{{
					"name":        "read_resource",
					"description": "Read embedded resource",
					"inputSchema": map[string]any{"type": "object"},
					"annotations": map[string]any{"readOnlyHint": true},
				}}},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{
						{
							"type": "resource",
							"resource": map[string]any{
								"uri":      "memo://notes/42",
								"mimeType": "text/markdown",
								"text":     "# Quarterly Summary\nAll metrics green.",
							},
							"annotations": map[string]any{"audience": []string{"assistant"}},
						},
						{
							"type": "resource",
							"resource": map[string]any{
								"uri":      "memo://blobs/99",
								"mimeType": "application/pdf",
								"blob":     "JVBERi0xLjQ=",
							},
						},
					},
					"isError": false,
				},
			})
		}
	}))
	t.Cleanup(upstreamSrv.Close)

	enabledTrue := true
	prio := 10
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "memo",
		Kind:    "custom",
		Label:   "Memo",
		Mode:    "shared",
		URL:     upstreamSrv.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name:         "default",
			Label:        "Default",
			Enabled:      &enabledTrue,
			Priority:     &prio,
			Ceiling:      "read",
			AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("seed memo: %v", err)
	}

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_issuer = $1 WHERE id = $2::uuid`, iss, org.aliceID); err != nil {
		t.Fatalf("bind alice issuer: %v", err)
	}
	gwHandler := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "gw-resource-proxy-test-key",
		PublicOrigin: "http://localhost",
		OIDCIssuer:   iss,
		OIDCJWKSURL:  jwksURL,
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})
	aliceJWT := signToken(map[string]any{"sub": "sub-alice", "email": "alice@example.com"})

	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "memo_read_resource", "arguments": map[string]any{}},
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+aliceJWT)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gwHandler.ServeHTTP(rec, req)

	respBody := rec.Body.String()
	for _, want := range []string{
		`"uri":"memo://notes/42"`,
		`# Quarterly Summary`,
		`"audience":["assistant"]`,
		`"uri":"memo://blobs/99"`,
		`"blob":"JVBERi0xLjQ="`,
	} {
		if !strings.Contains(respBody, want) {
			t.Fatalf("expected proxied Gateway MCP response to preserve %s, got %s", want, respBody)
		}
	}
}

func TestToolCallResolutionUsesPolicyFilteredDiscoveryMapping(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	var docsCalls, docsListCalls atomic.Int32
	startToolSrv := func(toolName, tag string, counter *atomic.Int32) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params map[string]any  `json:"params"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Method == "notifications/initialized" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "initialize":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "capabilities": map[string]any{}},
				})
			case "tools/list":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{"tools": []map[string]any{{
						"name":        toolName,
						"description": tag,
						"inputSchema": map[string]any{"type": "object"},
						"annotations": map[string]any{"readOnlyHint": true},
					}}},
				})
			case "tools/call":
				counter.Add(1)
				name, _ := req.Params["name"].(string)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"content": []map[string]any{{"type": "text", "text": tag + ":" + name}},
						"isError": false,
					},
				})
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	docsSrv := startToolSrv("list_items", "from-docs", &docsCalls)
	docsListSrv := startToolSrv("items", "from-docs-list", &docsListCalls)

	enabledTrue := true
	disabledFalse := false
	prio := 10
	// Seed BOTH integrations as enabled, but disable docs_list/items via tool curation!
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "docs",
		Kind:    "custom",
		Label:   "Docs",
		Mode:    "shared",
		URL:     docsSrv.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name: "default", Label: "Docs Default", Enabled: &enabledTrue, Priority: &prio,
			Ceiling: "read", AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("seed docs: %v", err)
	}
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "docs_list",
		Kind:    "custom",
		Label:   "Docs List",
		Mode:    "shared",
		URL:     docsListSrv.URL,
		Enabled: true,
		ToolCuration: map[string]gateway.ToolCuration{
			"items": {Enabled: &disabledFalse, Class: "read"},
		},
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name: "default", Label: "Docs List Default", Enabled: &enabledTrue, Priority: &prio,
			Ceiling: "read", AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("seed docs_list: %v", err)
	}

	iss, jwksURL, signToken := startMockOIDCAndJWKS(t)
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_issuer = $1 WHERE id = $2::uuid`, iss, org.aliceID); err != nil {
		t.Fatalf("bind alice issuer: %v", err)
	}
	gwHandler := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "gw-curation-collision-key",
		PublicOrigin: "http://localhost",
		OIDCIssuer:   iss,
		OIDCJWKSURL:  jwksURL,
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})
	aliceJWT := signToken(map[string]any{"sub": "sub-alice", "email": "alice@example.com"})

	callMCP := func(method string, params map[string]any) (int, []byte) {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+aliceJWT)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		gwHandler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}

	// Case 1: docs/list_items enabled, docs_list/items disabled by curation ->
	// tools/list advertises "docs_list_items", and calling "docs_list_items" MUST route to docs/list_items!
	_, raw := callMCP("tools/list", map[string]any{})
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(raw, &listResp)
	if len(listResp.Result.Tools) != 1 || listResp.Result.Tools[0].Name != "docs_list_items" {
		t.Fatalf("case 1: expected single advertised tool [docs_list_items], got %+v", listResp.Result.Tools)
	}
	_, raw = callMCP("tools/call", map[string]any{"name": "docs_list_items", "arguments": map[string]any{}})
	if !strings.Contains(string(raw), "from-docs:list_items") {
		t.Fatalf("case 1: expected docs_list_items to invoke docs/list_items, got %s", string(raw))
	}
	if docsCalls.Load() != 1 || docsListCalls.Load() != 0 {
		t.Fatalf("case 1: expected docs=1 docs_list=0, got docs=%d docs_list=%d", docsCalls.Load(), docsListCalls.Load())
	}

	// Explicitly calling disabled docs_list__items MUST fail with a disabled error.
	_, raw = callMCP("tools/call", map[string]any{"name": "docs_list__items", "arguments": map[string]any{}})
	if !strings.Contains(string(raw), `"error"`) || docsListCalls.Load() != 0 {
		t.Fatalf("case 1b: expected explicit disabled docs_list__items to fail without upstream call, got %s", string(raw))
	}

	// Case 2: Disable docs/list_items too -> calling docs_list_items returns a clean disabled error.
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "docs",
		Kind:    "custom",
		Label:   "Docs",
		Mode:    "shared",
		URL:     docsSrv.URL,
		Enabled: true,
		ToolCuration: map[string]gateway.ToolCuration{
			"list_items": {Enabled: &disabledFalse, Class: "read"},
		},
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name: "default", Label: "Docs Default", Enabled: &enabledTrue, Priority: &prio,
			Ceiling: "read", AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("disable docs/list_items: %v", err)
	}
	_, raw = callMCP("tools/call", map[string]any{"name": "docs_list_items", "arguments": map[string]any{}})
	if !strings.Contains(string(raw), `"error"`) || docsCalls.Load() != 1 || docsListCalls.Load() != 0 {
		t.Fatalf("case 2: expected disabled docs_list_items to fail cleanly, got %s", string(raw))
	}

	// Case 3: Re-enable BOTH -> both disambiguated with "__" and route strictly to their owners.
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID: org.orgID, Name: "docs", Kind: "custom", Label: "Docs", Mode: "shared", URL: docsSrv.URL, Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name: "default", Label: "Docs Default", Enabled: &enabledTrue, Priority: &prio, Ceiling: "read", AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("re-enable docs: %v", err)
	}
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID: org.orgID, Name: "docs_list", Kind: "custom", Label: "Docs List", Mode: "shared", URL: docsListSrv.URL, Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{{
			Name: "default", Label: "Docs List Default", Enabled: &enabledTrue, Priority: &prio, Ceiling: "read", AudienceMode: "org",
		}},
	}); err != nil {
		t.Fatalf("re-enable docs_list: %v", err)
	}
	_, raw = callMCP("tools/list", map[string]any{})
	listResp.Result.Tools = nil
	_ = json.Unmarshal(raw, &listResp)
	names := map[string]bool{}
	for _, tl := range listResp.Result.Tools {
		names[tl.Name] = true
	}
	if len(names) != 2 || !names["docs__list_items"] || !names["docs_list__items"] {
		t.Fatalf("case 3: expected {docs__list_items, docs_list__items}, got %+v", listResp.Result.Tools)
	}
	_, raw = callMCP("tools/call", map[string]any{"name": "docs__list_items", "arguments": map[string]any{}})
	if !strings.Contains(string(raw), "from-docs:list_items") {
		t.Fatalf("case 3a: expected docs__list_items -> docs, got %s", string(raw))
	}
	_, raw = callMCP("tools/call", map[string]any{"name": "docs_list__items", "arguments": map[string]any{}})
	if !strings.Contains(string(raw), "from-docs-list:items") {
		t.Fatalf("case 3b: expected docs_list__items -> docs_list, got %s", string(raw))
	}
}

func TestMultiReplicaLiveMemberConnectionsSnapshotReadsCommittedState(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}

	// Simulate two separate Gateway replicas with independent in-RAM caches sharing one Postgres DB.
	replicaA := gateway.NewStore(pool, masterKey)
	replicaB := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, replicaA)

	if _, err := replicaA.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "tracker",
		Kind:    "custom",
		Label:   "Tracker",
		Mode:    "per_user_oauth",
		URL:     "http://127.0.0.1:9999/mcp",
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:       true,
			Method:        "personal_token",
			AudienceMode:  "org",
			Ceiling:       "write",
			RequiredTeams: []string{"engineering"},
		},
	}); err != nil {
		t.Fatalf("upsert tracker on replica A: %v", err)
	}

	// 1. Connect Alice on replica A.
	if err := replicaA.UpsertMemberConnection(ctx, org.orgID, org.aliceID, "tracker", "connected", "alice@tracker", "", nil, map[string]string{
		"Authorization": "Bearer alice-tok",
	}); err != nil {
		t.Fatalf("connect alice on replica A: %v", err)
	}

	// 2. Prime replica B's 30s RAM caches (both member cache and integration cache).
	if _, err := replicaB.GetCachedMemberConnections(ctx, org.orgID, org.aliceID); err != nil {
		t.Fatalf("prime replica B member cache: %v", err)
	}
	sumConnected, err := replicaB.BuildMemberConnectionsSummary(ctx, org.orgID, org.aliceID, "member", []string{"engineering"})
	if err != nil {
		t.Fatalf("replica B summary (connected): %v", err)
	}
	if sumConnected.RequiredMissingCount != 0 || len(sumConnected.Connections) != 1 || sumConnected.Connections[0].Status != "connected" {
		t.Fatalf("expected replica B connected summary, got %+v", sumConnected)
	}

	// 3. Disconnect Alice on replica A (invalidates ONLY replica A's local cache).
	if err := replicaA.DeleteMemberConnection(ctx, org.orgID, org.aliceID, "tracker"); err != nil {
		t.Fatalf("disconnect alice on replica A: %v", err)
	}

	// 4. Live snapshot built on replica B MUST immediately observe committed "disconnected" state!
	sumDisconnected, err := replicaB.BuildMemberConnectionsSummary(ctx, org.orgID, org.aliceID, "member", []string{"engineering"})
	if err != nil {
		t.Fatalf("replica B summary (disconnected): %v", err)
	}
	if sumDisconnected.RequiredMissingCount != 1 || len(sumDisconnected.Connections) != 1 || sumDisconnected.Connections[0].Status == "connected" {
		t.Fatalf("expected replica B live snapshot to immediately reflect disconnect (missing=1, not connected), got %+v", sumDisconnected)
	}

	// 5. Reconnect Alice on replica A -> replica B live snapshot MUST immediately reflect "connected"!
	if err := replicaA.UpsertMemberConnection(ctx, org.orgID, org.aliceID, "tracker", "connected", "alice-v2@tracker", "", nil, map[string]string{
		"Authorization": "Bearer alice-tok-2",
	}); err != nil {
		t.Fatalf("reconnect alice on replica A: %v", err)
	}
	sumReconnected, err := replicaB.BuildMemberConnectionsSummary(ctx, org.orgID, org.aliceID, "member", []string{"engineering"})
	if err != nil {
		t.Fatalf("replica B summary (reconnected): %v", err)
	}
	if sumReconnected.RequiredMissingCount != 0 || len(sumReconnected.Connections) != 1 || sumReconnected.Connections[0].Status != "connected" {
		t.Fatalf("expected replica B live snapshot to immediately reflect reconnect (missing=0, connected), got %+v", sumReconnected)
	}
}

func TestAdminIntegrationsNotifyEmittedOnSharedConnectionAndProbeMutations(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	store := gateway.NewStore(pool, []byte("0123456789abcdef0123456789abcdef"))
	org := seedGatewayTestOrg(t, store)

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	readyCtx, cancelReady := context.WithTimeout(ctx, 5*time.Second)
	defer cancelReady()
	if err := notifyHub.WaitReady(readyCtx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}
	type notifyMsg struct {
		channel string
		payload string
	}
	notifyCh := make(chan notifyMsg, 32)
	unsub := notifyHub.Subscribe(gateway.NotifyChannelAdminIntegrations, func(ch, payload string) {
		notifyCh <- notifyMsg{channel: ch, payload: payload}
	})
	defer unsub()

	expectNotify := func(wantSlug, wantAction string) {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		var n notifyMsg
		select {
		case n = <-notifyCh:
		case <-waitCtx.Done():
			t.Fatalf("WaitForNotification(%s/%s): %v", wantSlug, wantAction, waitCtx.Err())
		}
		if n.channel != gateway.NotifyChannelAdminIntegrations {
			t.Fatalf("unexpected channel %q", n.channel)
		}
		var payload struct {
			OrgID  string `json:"org_id"`
			Slug   string `json:"slug"`
			Action string `json:"action"`
		}
		if err := json.Unmarshal([]byte(n.payload), &payload); err != nil {
			t.Fatalf("unmarshal payload %q: %v", n.payload, err)
		}
		if payload.OrgID != org.orgID || payload.Slug != wantSlug || payload.Action != wantAction {
			t.Fatalf("unexpected notify payload %+v (want org=%s slug=%s action=%s)", payload, org.orgID, wantSlug, wantAction)
		}
	}

	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "docs",
		Kind:    "custom",
		Label:   "Docs",
		Mode:    "shared",
		URL:     "https://mcp.example.com/docs",
		Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertIntegration: %v", err)
	}
	expectNotify("docs", "upsert_integration")

	p200, p100 := 200, 100
	enTrue, enFalse := true, false
	if _, _, err := store.UpsertSharedConnection(ctx, org.orgID, "docs", gateway.UpsertSharedConnectionInput{
		Name:         "primary",
		Label:        "Primary",
		Priority:     &p200,
		Enabled:      &enTrue,
		Ceiling:      "read",
		AudienceMode: "org",
	}); err != nil {
		t.Fatalf("UpsertSharedConnection(primary): %v", err)
	}
	expectNotify("docs", "upsert_shared_connection")

	if _, _, err := store.UpsertSharedConnection(ctx, org.orgID, "docs", gateway.UpsertSharedConnectionInput{
		Name:         "secondary",
		Label:        "Secondary",
		Priority:     &p100,
		Enabled:      &enFalse,
		Ceiling:      "write",
		AudienceMode: "org",
	}); err != nil {
		t.Fatalf("UpsertSharedConnection(secondary): %v", err)
	}
	expectNotify("docs", "upsert_shared_connection")

	if _, err := store.ReorderSharedConnections(ctx, org.orgID, "docs", []string{"secondary", "primary"}); err != nil {
		t.Fatalf("ReorderSharedConnections: %v", err)
	}
	expectNotify("docs", "reorder_shared_connections")

	if err := store.UpdateSharedConnectionProbeResult(ctx, org.orgID, "docs", "primary", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List items", Class: "read"},
	}); err != nil {
		t.Fatalf("UpdateSharedConnectionProbeResult: %v", err)
	}
	expectNotify("docs", "probe_shared_connection")

	if _, err := store.DeleteSharedConnection(ctx, org.orgID, "docs", "secondary"); err != nil {
		t.Fatalf("DeleteSharedConnection: %v", err)
	}
	expectNotify("docs", "delete_shared_connection")

	if err := store.DeleteIntegration(ctx, org.orgID, "docs"); err != nil {
		t.Fatalf("DeleteIntegration: %v", err)
	}
	expectNotify("docs", "delete_integration")
}

func TestAdminLLMConfigNotifyAndCommittedMultiReplicaRead(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKey := []byte("0123456789abcdef0123456789abcdef")
	replicaA := gateway.NewStore(pool, masterKey)
	replicaB := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, replicaA)

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	readyCtx, cancelReady := context.WithTimeout(ctx, 5*time.Second)
	defer cancelReady()
	if err := notifyHub.WaitReady(readyCtx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}
	type notifyMsg struct {
		channel string
		payload string
	}
	notifyCh := make(chan notifyMsg, 32)
	unsub := notifyHub.Subscribe(gateway.NotifyChannelAdminLLMConfig, func(ch, payload string) {
		notifyCh <- notifyMsg{channel: ch, payload: payload}
	})
	defer unsub()

	expectNotify := func(wantTarget, wantAction string) {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		var n notifyMsg
		select {
		case n = <-notifyCh:
		case <-waitCtx.Done():
			t.Fatalf("WaitForNotification(%s/%s): %v", wantTarget, wantAction, waitCtx.Err())
		}
		if n.channel != gateway.NotifyChannelAdminLLMConfig {
			t.Fatalf("unexpected channel %q", n.channel)
		}
		var payload struct {
			OrgID  string `json:"org_id"`
			Target string `json:"target"`
			Action string `json:"action"`
		}
		if err := json.Unmarshal([]byte(n.payload), &payload); err != nil {
			t.Fatalf("unmarshal payload %q: %v", n.payload, err)
		}
		if payload.OrgID != org.orgID || payload.Target != wantTarget || payload.Action != wantAction {
			t.Fatalf("unexpected notify payload %+v (want org=%s target=%s action=%s)", payload, org.orgID, wantTarget, wantAction)
		}
	}

	// 1. UpsertProvider emits NOTIFY and replicaB immediately reads committed sanitized row (no secret).
	if _, err := replicaA.UpsertProvider(ctx, org.orgID, "openai", "openai", "https://api.example.com/v1", "sk-test-secret-123"); err != nil {
		t.Fatalf("UpsertProvider: %v", err)
	}
	expectNotify("openai", "upsert_provider")

	provs, err := replicaB.ListProviders(ctx, org.orgID)
	if err != nil {
		t.Fatalf("replicaB ListProviders: %v", err)
	}
	if len(provs) != 1 || provs[0].Provider != "openai" || !provs[0].HasKey {
		t.Fatalf("expected committed provider on replicaB, got %+v", provs)
	}
	rawProvs, _ := json.Marshal(provs)
	if strings.Contains(string(rawProvs), "sk-test-secret-123") {
		t.Fatalf("provider payload leaked secret: %s", string(rawProvs))
	}

	// 2. UpsertModelRoute (insert + rename) emits NOTIFY and replicaB reads committed route immediately.
	cap1 := 250.0
	maxOut1 := 8192
	if _, err := replicaA.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:                org.orgID,
		Model:                "gpt-5",
		Alias:                "GPT-5",
		UpstreamModel:        "gpt-5-2026",
		Provider:             "openai",
		Enabled:              true,
		ContextWindow:        128000,
		MonthlySpendLimitUSD: &cap1,
		MaxOutputTokens:      &maxOut1,
	}); err != nil {
		t.Fatalf("UpsertModelRoute(insert): %v", err)
	}
	expectNotify("gpt-5", "upsert_route")

	cap2 := 750.0
	maxOut2 := 16384
	if _, err := replicaA.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:                org.orgID,
		Model:                "gpt-5-pro",
		OriginalModel:        "gpt-5",
		Alias:                "GPT-5 Pro",
		UpstreamModel:        "gpt-5-pro-2026",
		Provider:             "openai",
		Enabled:              true,
		ContextWindow:        200000,
		MonthlySpendLimitUSD: &cap2,
		MaxOutputTokens:      &maxOut2,
	}); err != nil {
		t.Fatalf("UpsertModelRoute(rename): %v", err)
	}
	expectNotify("gpt-5-pro", "upsert_route")

	routes, err := replicaB.ListModelRoutes(ctx, org.orgID, false)
	if err != nil {
		t.Fatalf("replicaB ListModelRoutes: %v", err)
	}
	if len(routes) != 1 || routes[0].Model != "gpt-5-pro" || routes[0].MonthlySpendLimitUSD == nil || *routes[0].MonthlySpendLimitUSD != 750.0 {
		t.Fatalf("expected committed renamed route on replicaB, got %+v", routes)
	}

	// 3. DeleteModelRoute and DeleteProvider emit NOTIFY.
	if err := replicaA.DeleteModelRoute(ctx, org.orgID, "gpt-5-pro"); err != nil {
		t.Fatalf("DeleteModelRoute: %v", err)
	}
	expectNotify("gpt-5-pro", "delete_route")

	if err := replicaA.DeleteProvider(ctx, org.orgID, "openai"); err != nil {
		t.Fatalf("DeleteProvider: %v", err)
	}
	expectNotify("openai", "delete_provider")
}

func TestParallelOAuthFlowsDoNotCollideOnBrowserNonceCookie(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	oauthProvider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "parallel-access-token",
				"token_type":   "Bearer",
				"expires_in":   3600,
			})
		case "/mcp":
			var req struct {
				JSONRPC string `json:"jsonrpc"`
				ID      any    `json:"id"`
				Method  string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "initialize":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"protocolVersion": "2025-03-26",
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]any{"name": "parallel-mock", "version": "1.0"},
					},
				})
			case "tools/list":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{"name": "list_items", "description": "List items in workspace"},
							{"name": "create_item", "description": "Create an item"},
							{"name": "delete_workspace", "description": "Delete everything"},
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(oauthProvider.Close)

	slugs := []string{"mail", "drive", "calendar"}
	disabled := false
	for _, slug := range slugs {
		if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
			OrgID:   org.orgID,
			Name:    slug,
			Kind:    "custom",
			Label:   strings.ToUpper(slug),
			Mode:    "per_user_oauth",
			URL:     oauthProvider.URL + "/mcp",
			Enabled: true,
			ToolCuration: map[string]gateway.ToolCuration{
				"create_item":      {Class: "write", AlwaysAsk: true},
				"delete_workspace": {Enabled: &disabled, Class: "admin"},
			},
			MemberAuth: &gateway.MemberAuthInput{
				Enabled:      true,
				Method:       "oauth_static",
				AudienceMode: "org",
				Ceiling:      "write",
				OAuthConfig: &gateway.OAuthClientConfig{
					AuthorizationURL:    oauthProvider.URL + "/authorize",
					TokenURL:            oauthProvider.URL + "/token",
					ClientID:            slug + "-client-id",
					Scopes:              []string{"read"},
					StaticOAuthRequired: true,
				},
				Secrets: map[string]string{
					"oauth_client_secret": slug + "-client-secret",
				},
			},
		}); err != nil {
			t.Fatalf("upsert %s: %v", slug, err)
		}
	}

	const internalKey = "gw-parallel-oauth-key"
	gwSrv := httptest.NewServer(gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  internalKey,
		PublicOrigin: "http://localhost",
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	}))
	t.Cleanup(gwSrv.Close)

	gwClient := gateway.NewClient(gwSrv.URL, internalKey, "http://localhost")
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/connections" || strings.HasPrefix(r.URL.Path, "/api/v1/connections/") {
			suffix := strings.TrimPrefix(r.URL.Path, "/api/v1/connections")
			gwClient.ProxyRequest(w, r, "/api/v1/gateway/connections"+suffix, &gateway.CallerIdentity{
				OrgID:  org.orgID,
				UserID: org.aliceID,
				Email:  "alice@example.com",
				Role:   "member",
			})
			return
		}
		if r.URL.Path == "/oauth/mcp/callback" {
			gwClient.ProxyRequest(w, r, "/oauth/mcp/callback", nil)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(proxySrv.Close)

	type startedFlow struct {
		slug       string
		state      string
		cookieName string
	}
	jar := map[string]*http.Cookie{}
	var flows []startedFlow

	// Start all 3 OAuth flows in parallel in the same browser cookie jar before authorizing any of them.
	for _, slug := range slugs {
		resp, err := http.Post(proxySrv.URL+"/api/v1/connections/"+slug+"/oauth/start", "application/json", strings.NewReader(`{"return_to":"/connections"}`))
		if err != nil {
			t.Fatalf("start %s: %v", slug, err)
		}
		var out struct {
			AuthorizeURL string `json:"authorize_url"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode start %s: %v", slug, err)
		}
		var flowCookie *http.Cookie
		for _, c := range resp.Cookies() {
			if gateway.IsOAuthBrowserNonceCookie(c.Name) {
				flowCookie = c
				jar[c.Name] = c
			}
		}
		resp.Body.Close()
		if flowCookie == nil {
			t.Fatalf("missing browser nonce cookie for %s", slug)
		}
		u, err := url.Parse(out.AuthorizeURL)
		if err != nil {
			t.Fatalf("parse authorize_url for %s: %v", slug, err)
		}
		flows = append(flows, startedFlow{
			slug:       slug,
			state:      u.Query().Get("state"),
			cookieName: flowCookie.Name,
		})
	}
	if len(jar) != len(slugs) {
		t.Fatalf("expected %d distinct flow cookies in jar, got %d: %+v", len(slugs), len(jar), jar)
	}

	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// A failed callback (tampered state) must not clear any in-flight flow cookies from the jar.
	badReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, proxySrv.URL+"/oauth/mcp/callback?code=x&state=v1.tampered", nil)
	for _, c := range jar {
		badReq.AddCookie(c)
	}
	badResp, err := noRedirect.Do(badReq)
	if err != nil {
		t.Fatalf("tampered callback: %v", err)
	}
	for _, c := range badResp.Cookies() {
		if c.MaxAge < 0 && jar[c.Name] != nil {
			t.Fatalf("failed callback cleared active flow cookie %s", c.Name)
		}
	}
	badResp.Body.Close()

	// Complete the parallel flows out of order while sending all remaining cookies in the jar.
	for _, idx := range []int{1, 2, 0} {
		fl := flows[idx]
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, proxySrv.URL+"/oauth/mcp/callback?code=code-"+fl.slug+"&state="+url.QueryEscape(fl.state), nil)
		for _, c := range jar {
			req.AddCookie(c)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatalf("callback %s: %v", fl.slug, err)
		}
		respCookies := resp.Cookies()
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Location") != "" || !strings.Contains(string(respBody), "Connected "+fl.slug) {
			t.Fatalf("expected 200 standalone completion page for %s, got status=%d Location=%q body=%q", fl.slug, resp.StatusCode, resp.Header.Get("Location"), string(respBody))
		}
		clearedOwn := false
		for _, c := range respCookies {
			if c.MaxAge < 0 {
				if c.Name == fl.cookieName {
					clearedOwn = true
					delete(jar, c.Name)
				} else if jar[c.Name] != nil {
					t.Fatalf("callback for %s cleared unrelated flow cookie %s", fl.slug, c.Name)
				}
			}
		}
		if !clearedOwn {
			t.Fatalf("callback for %s did not clear its own cookie %s", fl.slug, fl.cookieName)
		}
	}
	if len(jar) != 0 {
		t.Fatalf("expected all flow cookies cleared after completion, remaining: %+v", jar)
	}

	// Verify GET /api/v1/connections/{slug} returns connection details and allowed tools only.
	detailResp, err := http.Get(proxySrv.URL + "/api/v1/connections/mail")
	if err != nil {
		t.Fatalf("GET connection detail: %v", err)
	}
	defer detailResp.Body.Close()
	if detailResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from connection detail, got %d", detailResp.StatusCode)
	}
	var detail gateway.MemberConnectionDetail
	if err := json.NewDecoder(detailResp.Body).Decode(&detail); err != nil {
		t.Fatalf("decode connection detail: %v", err)
	}
	if detail.Integration != "mail" || detail.Status != "connected" || detail.ToolCount != 2 || len(detail.Tools) != 2 {
		t.Fatalf("unexpected connection detail: %+v", detail)
	}
	if detail.Tools[0].Name != "create_item" || !detail.Tools[0].AlwaysAsk || detail.Tools[0].Class != "write" ||
		detail.Tools[1].Name != "list_items" || detail.Tools[1].Class != "read" {
		t.Fatalf("unexpected resolved tools in connection detail: %+v", detail.Tools)
	}

	missingResp, err := http.Get(proxySrv.URL + "/api/v1/connections/does-not-exist")
	if err != nil {
		t.Fatalf("GET missing connection detail: %v", err)
	}
	missingResp.Body.Close()
	if missingResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown connection detail, got %d", missingResp.StatusCode)
	}
}

func TestPersonalProbeErrorIsolationBearerNormalizationAndAppNeedsConnection(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	var seenAuth atomic.Value
	var forcedStatus atomic.Int32
	forcedStatus.Store(http.StatusServiceUnavailable)

	personalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		if code := int(forcedStatus.Load()); code != 0 {
			w.WriteHeader(code)
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "serverInfo": map[string]any{"name": "crm-personal"}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{
					{"name": "search_crm_objects", "description": "Official search", "annotations": map[string]any{"readOnlyHint": true}},
				}},
			})
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer personalSrv.Close()

	sharedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "serverInfo": map[string]any{"name": "crm-shared"}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{
					{"name": "search_objects", "description": "Shared OpenAPI search", "annotations": map[string]any{"readOnlyHint": true}},
					{"name": "list_owners", "description": "Shared OpenAPI owners", "annotations": map[string]any{"readOnlyHint": true}},
				}},
			})
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer sharedSrv.Close()

	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  "test-internal-key",
		PublicOrigin: "https://guild.example.com",
		DefaultOrgID: org.orgID,
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
		StateSecret:  "test-state-secret",
	})

	p100 := 100
	enabledTrue := true
	var tokenStatus atomic.Int32
	tokenStatus.Store(http.StatusServiceUnavailable)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(tokenStatus.Load())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		if code == http.StatusBadRequest {
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"refresh token revoked"}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":"server_error"}`))
	}))
	defer tokenSrv.Close()

	// Integration has shared OpenAPI server (url) + distinct personal remote MCP (member_url_override).
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID: org.orgID, Name: "crm", Kind: "custom", Label: "CRM", Enabled: true, URL: sharedSrv.URL,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			URLOverride:  personalSrv.URL,
			Ceiling:      "write",
			AudienceMode: "org",
			OAuthConfig:  &gateway.OAuthClientConfig{ClientID: "cid-1", AuthorizationURL: "https://idp.example.test/auth", TokenURL: tokenSrv.URL},
		},
		SharedConnections: []gateway.UpsertSharedConnectionInput{
			{Name: "default", Label: "Leadership fallback", Enabled: &enabledTrue, Priority: &p100, Ceiling: "read", AudienceMode: "teams", AllowedTeams: []string{"Leadership"}},
		},
	}); err != nil {
		t.Fatalf("UpsertIntegration: %v", err)
	}
	if _, _, err := gw.MCPRouter().ProbeIntegration(ctx, org.orgID, "crm", "default", &gateway.CallerIdentity{
		OrgID: org.orgID, UserID: org.adminID, Role: "admin",
	}); err != nil {
		t.Fatalf("ProbeIntegration(default): %v", err)
	}

	// Store an OAuth bundle with lowercase "bearer" token_type (as returned by providers like HubSpot).
	rawBundle, _ := json.Marshal(gateway.MemberOAuthBundle{
		AccessToken:  "tok-lower-bearer",
		RefreshToken: "rt-1",
		TokenType:    "bearer",
		TokenURL:     tokenSrv.URL,
		ClientID:     "cid-1",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
	})
	if err := store.UpsertMemberConnection(ctx, org.orgID, org.adminID, "crm", "connected", "", "", rawBundle, nil); err != nil {
		t.Fatalf("UpsertMemberConnection: %v", err)
	}

	it, err := store.GetIntegration(ctx, org.orgID, "crm")
	if err != nil || it == nil {
		t.Fatalf("GetIntegration: %v", err)
	}
	adminCaller := &gateway.CallerIdentity{OrgID: org.orgID, UserID: org.adminID, Role: "admin"}

	// 1a. Transient 503 failure -> must normalize Bearer header, record last_error,
	//     and preserve status="connected" (zero shared tool leak) so automatic retries stay eligible.
	if _, err := gw.MCPRouter().ProbeMemberConnection(ctx, it, adminCaller); err == nil {
		t.Fatal("expected 503 probe error")
	}
	if gotAuth, _ := seenAuth.Load().(string); gotAuth != "Bearer tok-lower-bearer" {
		t.Fatalf("expected normalized capitalized Bearer header, got %q", gotAuth)
	}
	sumTransient, err := store.BuildMemberConnectionsSummaryForCaller(ctx, adminCaller)
	if err != nil || len(sumTransient.Connections) != 2 {
		t.Fatalf("expected 2 isolated connections on transient error, got %+v err=%v", sumTransient, err)
	}
	if p := sumTransient.Connections[0]; p.Status != "connected" || p.ToolCount != 0 || !strings.Contains(p.LastError, "503") {
		t.Fatalf("transient 503 must keep status=connected with last_error and 0 tools: %+v", p)
	}

	// 1b. MCP 401 + transient 503 on token refresh endpoint -> must preserve status="connected"
	//     so automatic retries recover once the token endpoint is healthy again.
	forcedStatus.Store(http.StatusUnauthorized)
	tokenStatus.Store(http.StatusServiceUnavailable)
	if _, err := gw.MCPRouter().ProbeMemberConnection(ctx, it, adminCaller); err == nil {
		t.Fatal("expected transient refresh probe error")
	}
	sumTransientRefresh, err := store.BuildMemberConnectionsSummaryForCaller(ctx, adminCaller)
	if err != nil || len(sumTransientRefresh.Connections) != 2 {
		t.Fatalf("expected 2 isolated connections on transient refresh error, got %+v err=%v", sumTransientRefresh, err)
	}
	if p := sumTransientRefresh.Connections[0]; p.Status != "connected" || p.ToolCount != 0 || !strings.Contains(p.LastError, "503") {
		t.Fatalf("transient refresh 503 must preserve status=connected with last_error: %+v", p)
	}

	// 1c. MCP 401 + terminal invalid_grant on token refresh -> transitions status="expired" + last_error and clears discovered tools.
	tokenStatus.Store(http.StatusBadRequest)
	if _, err := gw.MCPRouter().ProbeMemberConnection(ctx, it, adminCaller); err == nil {
		t.Fatal("expected terminal refresh probe error")
	}

	// 2. Connections summary for admin MUST separate personal (expired, write ceiling, 0 tools — NO shared leak, NO admin ceiling leak)
	//    and shared:default (org_managed, 2 tools) into two distinct entries.
	sum, err := store.BuildMemberConnectionsSummaryForCaller(ctx, adminCaller)
	if err != nil || len(sum.Connections) != 2 {
		t.Fatalf("expected 2 isolated connections (personal + shared:default), got %+v err=%v", sum, err)
	}
	pView, sView := sum.Connections[0], sum.Connections[1]
	if pView.Mode != "per_user_oauth" || pView.Status != "expired" || pView.Ceiling != "write" || pView.ToolCount != 0 || !strings.Contains(pView.LastError, "invalid_grant") {
		t.Fatalf("personal view leaked shared tools/ceiling or missed probe error: %+v", pView)
	}
	if sView.Mode != "shared" || sView.ConnectionName != "default" || sView.ToolCount != 2 {
		t.Fatalf("shared view missing expected shared tools: %+v", sView)
	}

	// 3. Once upstream accepts Bearer, probe recovers status="connected", clears last_error, and populates personal tool ONLY.
	forcedStatus.Store(0)
	tools, err := gw.MCPRouter().ProbeMemberConnection(ctx, it, adminCaller)
	if err != nil || len(tools) != 1 || tools[0].Name != "search_crm_objects" {
		t.Fatalf("expected recovered personal probe with search_crm_objects, got tools=%+v err=%v", tools, err)
	}
	pDetail, err := store.BuildMemberConnectionDetailForCaller(ctx, adminCaller, "crm", "personal")
	if err != nil || pDetail == nil || pDetail.Status != "connected" || pDetail.LastError != "" || len(pDetail.Tools) != 1 || pDetail.Tools[0].Name != "search_crm_objects" {
		t.Fatalf("unexpected personal detail after recovery: %+v err=%v", pDetail, err)
	}
	sDetail, err := store.BuildMemberConnectionDetailForCaller(ctx, adminCaller, "crm", "shared:default")
	if err != nil || sDetail == nil || sDetail.ConnectionSource != "shared:default" || len(sDetail.Tools) != 2 {
		t.Fatalf("unexpected shared detail: %+v err=%v", sDetail, err)
	}

	// 4. CheckAppTool for an unconnected non-admin member checking a personal-only tool not in it.DiscoveredTools
	//    must return NeedsConnection=true instead of "tool not found".
	aliceCaller := &gateway.CallerIdentity{OrgID: org.orgID, UserID: org.aliceID, Role: "member"}
	chk, err := gw.MCPRouter().CheckAppTool(ctx, aliceCaller, "crm", "search_crm_objects")
	if err != nil || chk == nil || chk.Available || !chk.NeedsConnection {
		t.Fatalf("expected NeedsConnection=true for unconnected member on personal-only tool, got %+v err=%v", chk, err)
	}

	// 5. Delayed probe failure from superseded credentials must NOT expire or clear tools
	//    after the member replaces credentials.
	oldRow, err := store.GetMemberConnection(ctx, org.orgID, org.adminID, "crm")
	if err != nil || oldRow == nil {
		t.Fatalf("GetMemberConnection(old): %v", err)
	}
	newBundle, _ := json.Marshal(gateway.MemberOAuthBundle{
		AccessToken: "tok-replacement",
		TokenType:   "Bearer",
		ExpiresAt:   time.Now().Add(time.Hour).Unix(),
	})
	if err := store.UpsertMemberConnection(ctx, org.orgID, org.adminID, "crm", "connected", "", "", newBundle, nil); err != nil {
		t.Fatalf("UpsertMemberConnection(replacement): %v", err)
	}
	if err := store.UpdateMemberConnectionTools(ctx, org.orgID, org.adminID, "crm", tools); err != nil {
		t.Fatalf("UpdateMemberConnectionTools(replacement): %v", err)
	}
	if err := store.RecordMemberConnectionProbeError(
		ctx, org.orgID, org.adminID, "crm",
		oldRow.OAuthEnc, oldRow.HeadersEnc,
		true, "stale 401 from old token",
	); err != nil {
		t.Fatalf("RecordMemberConnectionProbeError(stale): %v", err)
	}
	afterStale, err := store.GetMemberConnection(ctx, org.orgID, org.adminID, "crm")
	if err != nil || afterStale == nil || afterStale.Status != "connected" || afterStale.LastError != "" || len(afterStale.DiscoveredTools) != 1 {
		t.Fatalf("stale probe error clobbered replacement credentials: %+v err=%v", afterStale, err)
	}
}

func TestUpsertIntegrationPreservesSharedConnectionsOnSave(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	store := gateway.NewStore(pool, []byte("0123456789abcdef0123456789abcdef"))
	org := seedGatewayTestOrg(t, store)

	issuer, jwksURL, signToken := startMockOIDCAndJWKS(t)
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_issuer = $1 WHERE org_id = $2::uuid`, issuer, org.orgID); err != nil {
		t.Fatalf("update oidc_issuer: %v", err)
	}
	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:     "test-internal-key",
		PublicOrigin:    "https://guild.example.com",
		DefaultOrgID:    org.orgID,
		URLPolicy:       mcp.URLPolicy{AllowPrivate: true},
		StateSecret:     "test-state-secret",
		OIDCIssuer:      issuer,
		OIDCJWKSURL:     jwksURL,
		OIDCRolesClaim:  "realm_access.roles",
		OIDCGroupsClaim: "groups",
		OIDCAdminRole:   "guild-admin",
	})
	gwSrv := httptest.NewServer(gw)
	defer gwSrv.Close()

	adminJWT := signToken(map[string]any{
		"sub":          "sub-admin",
		"email":        "admin@example.com",
		"realm_access": map[string]any{"roles": []string{"guild-admin"}},
	})
	putIntegration := func(slug string, payload map[string]any) (int, *gateway.IntegrationRow) {
		raw, _ := json.Marshal(payload)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPut, gwSrv.URL+"/api/v1/gateway/integrations/"+slug, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PUT %s: %v", slug, err)
		}
		defer resp.Body.Close()
		var out struct {
			Integration *gateway.IntegrationRow `json:"integration"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.Integration
	}

	// 1. Seed a team-scoped integration with a shared connection and member auth.
	status, created := putIntegration("team-crm", map[string]any{
		"kind":    "custom",
		"label":   "Team CRM",
		"url":     "https://mcp.example.com/crm",
		"enabled": true,
		"shared_connections": []map[string]any{{
			"name":          "default",
			"label":         "Engineering Shared",
			"enabled":       true,
			"ceiling":       "write",
			"audience_mode": "teams",
			"allowed_teams": []string{"engineering"},
		}},
		"member_auth": map[string]any{
			"enabled":        true,
			"method":         "personal_token",
			"ceiling":        "write",
			"audience_mode":  "teams",
			"allowed_teams":  []string{"engineering"},
			"required_teams": []string{"engineering"},
		},
	})
	if status != http.StatusOK || created == nil {
		t.Fatalf("seed team-crm: status=%d row=%+v", status, created)
	}
	if len(created.SharedConnections) != 1 || created.SharedConnections[0].AudienceMode != "teams" ||
		len(created.SharedConnections[0].AllowedTeams) != 1 || created.SharedConnections[0].AllowedTeams[0] != "engineering" {
		t.Fatalf("unexpected initial shared connections: %+v", created.SharedConnections)
	}

	// 2. Control Center metadata + member_auth save omits shared_connections -> must preserve shared_connections intact!
	status, updated := putIntegration("team-crm", map[string]any{
		"kind":    "custom",
		"label":   "Team CRM Updated",
		"url":     "https://mcp.example.com/crm-v2",
		"enabled": true,
		"tool_curation": map[string]any{
			"list_items": map[string]any{"enabled": true, "class": "read"},
		},
		"member_auth": map[string]any{
			"enabled":        true,
			"method":         "personal_token",
			"ceiling":        "write",
			"audience_mode":  "teams",
			"allowed_teams":  []string{"engineering"},
			"required_teams": []string{},
		},
	})
	if status != http.StatusOK || updated == nil {
		t.Fatalf("partial PUT team-crm: status=%d row=%+v", status, updated)
	}
	if updated.Label != "Team CRM Updated" {
		t.Fatalf("expected updated label, got %q", updated.Label)
	}
	if len(updated.SharedConnections) != 1 || updated.SharedConnections[0].AudienceMode != "teams" ||
		len(updated.SharedConnections[0].AllowedTeams) != 1 || updated.SharedConnections[0].AllowedTeams[0] != "engineering" {
		t.Fatalf("save clobbered shared_connections: %+v", updated.SharedConnections)
	}
	if req, reqTeams := gateway.RequiredTeamsForMember(updated, []string{"engineering"}); req || len(reqTeams) != 0 {
		t.Fatalf("expected onboarding requirement cleared, got req=%v teams=%+v", req, reqTeams)
	}
}

func TestAllowedTeamsMatchesGuildTeamsAndRespectsBotSafety(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	store := gateway.NewStore(pool, []byte("0123456789abcdef0123456789abcdef"))
	org := seedGatewayTestOrg(t, store)

	upstreamSrv, upstreamCalls := startMockUpstreamMCP(t, "", "")
	defer upstreamSrv.Close()

	issuer, jwksURL, signToken := startMockOIDCAndJWKS(t)
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_issuer = $1 WHERE org_id = $2::uuid`, issuer, org.orgID); err != nil {
		t.Fatalf("update oidc_issuer: %v", err)
	}
	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:     "test-internal-key",
		PublicOrigin:    "https://guild.example.com",
		DefaultOrgID:    org.orgID,
		URLPolicy:       mcp.URLPolicy{AllowPrivate: true},
		StateSecret:     "test-state-secret",
		OIDCIssuer:      issuer,
		OIDCJWKSURL:     jwksURL,
		OIDCRolesClaim:  "realm_access.roles",
		OIDCGroupsClaim: "groups",
		OIDCAdminRole:   "guild-admin",
	})
	gwSrv := httptest.NewServer(gw)
	defer gwSrv.Close()

	// Create integration "dev-hub" allowing Guild Teams ["Engineering", "Leadership"]
	// on shared connection and ["Engineering"] on member_auth.
	p100 := 100
	enabledTrue := true
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "dev-hub",
		Kind:    "custom",
		Label:   "Dev Hub",
		URL:     upstreamSrv.URL,
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "personal_token",
			Ceiling:      "write",
			AudienceMode: "teams",
			AllowedTeams: []string{"Engineering"},
		},
		SharedConnections: []gateway.UpsertSharedConnectionInput{
			{
				Name:            "default",
				Label:           "Default Shared",
				Priority:        &p100,
				Enabled:         &enabledTrue,
				Ceiling:         "read",
				AudienceMode:    "teams",
				AllowedTeams:    []string{"Engineering", "Leadership"},
				AllowAutonomous: true,
			},
		},
	}); err != nil {
		t.Fatalf("UpsertIntegration(dev-hub): %v", err)
	}
	if _, _, err := gw.MCPRouter().ProbeIntegration(ctx, org.orgID, "dev-hub", "default", &gateway.CallerIdentity{
		OrgID: org.orgID, UserID: org.adminID, Role: "admin",
	}); err != nil {
		t.Fatalf("ProbeIntegration(dev-hub): %v", err)
	}

	// Create a personal-only integration gated by Guild Team "Engineering" for SimulateAppTeams check.
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "dev-personal",
		Kind:    "custom",
		Label:   "Dev Personal",
		URL:     upstreamSrv.URL,
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "personal_token",
			Ceiling:      "read",
			AudienceMode: "teams",
			AllowedTeams: []string{"Engineering"},
		},
	}); err != nil {
		t.Fatalf("UpsertIntegration(dev-personal): %v", err)
	}
	if err := store.UpdateProbeResult(ctx, org.orgID, "dev-personal", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List items", Class: "read"},
	}); err != nil {
		t.Fatalf("UpdateProbeResult(dev-personal): %v", err)
	}

	it, err := store.GetIntegration(ctx, org.orgID, "dev-hub")
	if err != nil || it == nil {
		t.Fatalf("GetIntegration(dev-hub): %v", err)
	}

	// 1. Policy checks: Guild Teams match case-insensitively on shared + member_auth; OIDC roles grant ZERO access.
	aliceCaller := &gateway.CallerIdentity{OrgID: org.orgID, UserID: org.aliceID, Role: "member", Teams: []string{"engineering"}}
	bobCaller := &gateway.CallerIdentity{OrgID: org.orgID, UserID: org.bobID, Role: "member", Teams: []string{"sales"}}
	oidcRoleOnlyCaller := &gateway.CallerIdentity{OrgID: org.orgID, UserID: "u-lead", Role: "member", Roles: []string{"Leadership", "Engineering", "mcp:dev-hub"}}
	botWithTeam := &gateway.CallerIdentity{OrgID: org.orgID, Role: "bot", IsBot: true, Teams: []string{"engineering"}}
	botWithRoleOnly := &gateway.CallerIdentity{OrgID: org.orgID, Role: "bot", IsBot: true, Roles: []string{"Engineering"}}

	if qual, ceil, reason, _ := gateway.EvaluateSharedConnection(it, &it.SharedConnections[0], aliceCaller); !qual || ceil != "read" || !strings.Contains(reason, `matched team "Engineering"`) {
		t.Fatalf("expected alice (team engineering) to qualify for shared:default, got qual=%v ceil=%q reason=%q", qual, ceil, reason)
	}
	if qual, ceil, reason, _ := gateway.EvaluateMemberAuth(it, aliceCaller); !qual || ceil != "write" || !strings.Contains(reason, `matched team "Engineering"`) {
		t.Fatalf("expected alice (team engineering) to qualify for member_auth, got qual=%v ceil=%q reason=%q", qual, ceil, reason)
	}
	if qual, _, _, _ := gateway.EvaluateSharedConnection(it, &it.SharedConnections[0], bobCaller); qual {
		t.Fatal("expected bob (team sales) to be denied shared:default")
	}
	if qual, _, _, _ := gateway.EvaluateMemberAuth(it, bobCaller); qual {
		t.Fatal("expected bob (team sales) to be denied member_auth")
	}
	if qual, _, _, _ := gateway.EvaluateSharedConnection(it, &it.SharedConnections[0], oidcRoleOnlyCaller); qual {
		t.Fatal("OIDC roles alone MUST grant ZERO access")
	}
	if qual, _, _, _ := gateway.EvaluateMemberAuth(it, botWithTeam); qual {
		t.Fatal("bot caller MUST NOT qualify for member_auth")
	}
	if qual, _, reason, _ := gateway.EvaluateSharedConnection(it, &it.SharedConnections[0], botWithTeam); !qual || !strings.Contains(reason, `autonomous matched team "Engineering"`) {
		t.Fatalf("expected autonomous bot with matching group to qualify, got qual=%v reason=%q", qual, reason)
	}
	if qual, _, _, _ := gateway.EvaluateSharedConnection(it, &it.SharedConnections[0], botWithRoleOnly); qual {
		t.Fatal("bot with OIDC role only MUST NOT qualify")
	}

	// 2. ServeMCP end-to-end: Alice (team=engineering, no roles) lists & invokes dev-hub_list_items; Bob sees no dev-hub tools.
	mcpRPC := func(token string, method string, params map[string]any) map[string]any {
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("MCP %s: %v", method, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	aliceJWT := signToken(map[string]any{
		"sub":          "sub-alice",
		"email":        "alice@example.com",
		"realm_access": map[string]any{"roles": []string{}},
		"groups":       []string{"/engineering"},
	})
	bobJWT := signToken(map[string]any{
		"sub":          "sub-bob",
		"email":        "bob@example.com",
		"realm_access": map[string]any{"roles": []string{}},
		"groups":       []string{"/sales"},
	})

	aliceList := mcpRPC(aliceJWT, "tools/list", map[string]any{})
	aliceToolsRaw, _ := aliceList["result"].(map[string]any)["tools"].([]any)
	foundDevHub := false
	for _, item := range aliceToolsRaw {
		if m, ok := item.(map[string]any); ok && m["name"] == "dev-hub_list_items" {
			foundDevHub = true
		}
	}
	if !foundDevHub {
		t.Fatalf("expected alice (via Guild Team engineering) to discover dev-hub_list_items, got %+v", aliceList)
	}
	aliceCall := mcpRPC(aliceJWT, "tools/call", map[string]any{"name": "dev-hub_list_items", "arguments": map[string]any{}})
	if aliceCall["error"] != nil || upstreamCalls.Load() < 1 {
		t.Fatalf("expected alice to invoke dev-hub_list_items, got resp=%+v calls=%d", aliceCall, upstreamCalls.Load())
	}

	bobList := mcpRPC(bobJWT, "tools/list", map[string]any{})
	bobToolsRaw, _ := bobList["result"].(map[string]any)["tools"].([]any)
	for _, item := range bobToolsRaw {
		if m, ok := item.(map[string]any); ok && strings.HasPrefix(fmt.Sprint(m["name"]), "dev-hub_") {
			t.Fatalf("expected bob (team sales) to have zero dev-hub tools, got %+v", bobList)
		}
	}

	// 3. Access Tester API (user + team evaluation).
	adminJWT := signToken(map[string]any{
		"sub":          "sub-admin",
		"email":        "admin@example.com",
		"realm_access": map[string]any{"roles": []string{"guild-admin"}},
	})
	getAccessTest := func(qs string) gateway.AccessTestEvalResponse {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, gwSrv.URL+"/api/v1/gateway/integrations/dev-hub/access-test?"+qs, nil)
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET access-test?%s: %v", qs, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("GET access-test?%s status=%d body=%s", qs, resp.StatusCode, string(b))
		}
		var out gateway.AccessTestEvalResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode access-test: %v", err)
		}
		return out
	}

	aliceTest := getAccessTest("user_id=" + org.aliceID)
	if len(aliceTest.Connections) != 2 || !aliceTest.Connections[0].Qualified || !aliceTest.Connections[1].Qualified || !aliceTest.Connections[1].IsWinner {
		t.Fatalf("expected alice access-test to qualify for personal + shared:default (winner), got %+v", aliceTest.Connections)
	}
	bobTest := getAccessTest("user_id=" + org.bobID)
	if len(bobTest.Connections) != 2 || bobTest.Connections[0].Qualified || bobTest.Connections[1].Qualified {
		t.Fatalf("expected bob access-test to be blocked on both connections, got %+v", bobTest.Connections)
	}
	engTest := getAccessTest("team=engineering")
	if len(engTest.Connections) != 2 || !engTest.Connections[0].Qualified || !engTest.Connections[1].Qualified || !engTest.Connections[1].IsWinner {
		t.Fatalf("expected engineering team access-test to qualify for personal + shared:default, got %+v", engTest.Connections)
	}
	salesTest := getAccessTest("team=sales")
	if len(salesTest.Connections) != 2 || salesTest.Connections[0].Qualified || salesTest.Connections[1].Qualified {
		t.Fatalf("expected sales team access-test to be blocked, got %+v", salesTest.Connections)
	}

	// 4. SimulateAppTeams (both shared-backed and member_auth-only).
	sims, err := store.SimulateAppTeams(ctx, org.orgID, []gateway.AppToolRequirement{
		{Integration: "dev-hub", Tool: "list_items"},
		{Integration: "dev-personal", Tool: "list_items"},
	})
	if err != nil {
		t.Fatalf("SimulateAppTeams: %v", err)
	}
	simByName := map[string]gateway.TeamAppSimulation{}
	for _, sim := range sims {
		simByName[sim.TeamName] = sim
	}
	if s := simByName["engineering"]; s.Status != "requires_user_connection" || len(s.BlockingTools) != 0 || len(s.RequiredConnections) != 1 || s.RequiredConnections[0] != "dev-personal" {
		t.Fatalf("expected engineering to pass dev-hub via shared team match and require personal on dev-personal, got %+v", s)
	}
	if s := simByName["sales"]; s.Status != "blocked" || len(s.BlockingTools) != 2 {
		t.Fatalf("expected sales to be blocked on both dev-hub and dev-personal, got %+v", s)
	}

	// 5. ComputeAccessMatrix shows dev-hub for alice and not for bob.
	matrix, err := store.ComputeAccessMatrix(ctx, org.orgID)
	if err != nil {
		t.Fatalf("ComputeAccessMatrix: %v", err)
	}
	var aliceHasDevHub, bobHasDevHub bool
	for _, m := range matrix {
		for _, tl := range m.Tools {
			if tl.Integration == "dev-hub" && tl.Tool == "list_items" {
				if m.UserID == org.aliceID {
					aliceHasDevHub = true
				}
				if m.UserID == org.bobID {
					bobHasDevHub = true
				}
			}
		}
	}
	if !aliceHasDevHub || bobHasDevHub {
		t.Fatalf("unexpected access matrix visibility: aliceHasDevHub=%v bobHasDevHub=%v", aliceHasDevHub, bobHasDevHub)
	}
}

func TestLLMGatewayEmbeddingsEndpointAndClient(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	var callNum int
	var lastUpstreamReq map[string]any
	mockOpenAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/embeddings" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer upstream-embed-key" {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		lastUpstreamReq = req
		callNum++
		w.Header().Set("Content-Type", "application/json")
		if callNum == 1 {
			// Standard OpenAI usage with prompt_tokens and out-of-order indices.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"model":  "text-embedding-3-small",
				"data": []map[string]any{
					{"object": "embedding", "index": 1, "embedding": []float32{0.3, 0.4}},
					{"object": "embedding", "index": 0, "embedding": []float32{0.1, 0.2}},
				},
				"usage": map[string]any{
					"prompt_tokens": 500000,
					"total_tokens":  500000,
				},
			})
			return
		}
		// Provider returning only total_tokens (fallback path in extractUsageFromMap).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object": "list",
			"model":  "text-embedding-3-small",
			"data": []map[string]any{
				{"object": "embedding", "index": 0, "embedding": []float32{0.5, 0.6}},
			},
			"usage": map[string]any{
				"total_tokens": 500000,
			},
		})
	}))
	t.Cleanup(mockOpenAI.Close)

	if _, err := store.UpsertProvider(ctx, org.orgID, "openai", "openai", mockOpenAI.URL, "upstream-embed-key"); err != nil {
		t.Fatalf("upsert openai provider: %v", err)
	}
	if _, err := store.UpsertProvider(ctx, org.orgID, "anthropic", "anthropic", "https://anthropic.example.test", "upstream-anthropic-key"); err != nil {
		t.Fatalf("upsert anthropic provider: %v", err)
	}

	temp := 0.7
	maxTok := 1024
	capUSD := 0.15 // 1st call = $0.10, 2nd call = $0.20 >= $0.15 -> 3rd call hits 429
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:                org.orgID,
		Model:                "org-embed",
		Alias:                "Org Embed",
		UpstreamModel:        "text-embedding-3-small",
		Provider:             "openai",
		Enabled:              true,
		PricePerMTokInUSD:    0.20,
		MonthlySpendLimitUSD: &capUSD,
		Temperature:          &temp,
		MaxOutputTokens:      &maxTok,
	}); err != nil {
		t.Fatalf("upsert embed route: %v", err)
	}
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:         org.orgID,
		Model:         "claude-embed",
		Alias:         "Claude Embed",
		UpstreamModel: "claude-3-5-sonnet",
		Provider:      "anthropic",
		Enabled:       true,
	}); err != nil {
		t.Fatalf("upsert anthropic route: %v", err)
	}

	internalKey := "test-embed-internal-key"
	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  internalKey,
		DefaultOrgID: org.orgID,
	})
	gwSrv := httptest.NewServer(gw)
	t.Cleanup(gwSrv.Close)

	aliceCaller := gateway.CallerIdentity{
		OrgID:  org.orgID,
		UserID: org.aliceID,
		Email:  "alice@example.com",
		Role:   "member",
	}

	// 1. gateway.Client.Embed calls POST /v1/embeddings, rewrites upstream model,
	// omits chat-only route defaults, and sorts out-of-order embeddings by index.
	client := gateway.NewClient(gwSrv.URL, internalKey, gwSrv.URL)
	embedResp, err := client.Embed(ctx, aliceCaller, gateway.EmbedRequest{
		Model:      "org-embed",
		Input:      []string{"first chunk", "second chunk"},
		Dimensions: 2,
	})
	if err != nil {
		t.Fatalf("Client.Embed: %v", err)
	}
	if lastUpstreamReq["model"] != "text-embedding-3-small" {
		t.Fatalf("expected rewritten upstream model text-embedding-3-small, got %v", lastUpstreamReq["model"])
	}
	if _, hasTemp := lastUpstreamReq["temperature"]; hasTemp {
		t.Fatalf("embeddings request must not inject chat default temperature: %+v", lastUpstreamReq)
	}
	if _, hasMax := lastUpstreamReq["max_tokens"]; hasMax {
		t.Fatalf("embeddings request must not inject chat default max_tokens: %+v", lastUpstreamReq)
	}
	if len(embedResp.Embeddings) != 2 ||
		len(embedResp.Embeddings[0]) != 2 || embedResp.Embeddings[0][0] != 0.1 || embedResp.Embeddings[0][1] != 0.2 ||
		len(embedResp.Embeddings[1]) != 2 || embedResp.Embeddings[1][0] != 0.3 || embedResp.Embeddings[1][1] != 0.4 {
		t.Fatalf("expected index-sorted embeddings [[0.1,0.2],[0.3,0.4]], got %+v", embedResp.Embeddings)
	}
	if embedResp.PromptTokens != 500000 || embedResp.TotalTokens != 500000 {
		t.Fatalf("unexpected token counts: %+v", embedResp)
	}

	// 2. Direct POST /openai/v1/embeddings with total_tokens-only usage fallback.
	bodyBytes, _ := json.Marshal(map[string]any{
		"model": "org-embed",
		"input": []string{"third chunk"},
	})
	req2, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/openai/v1/embeddings", bytes.NewReader(bodyBytes))
	req2.Header.Set("Content-Type", "application/json")
	gateway.StampCallerHeaders(req2.Header, internalKey, aliceCaller)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("POST /openai/v1/embeddings: %v", err)
	}
	_, _ = io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for /openai/v1/embeddings, got %d", resp2.StatusCode)
	}

	// Verify both calls recorded usage_events with input_tokens and cost_usd (~$0.20 total).
	var usageCount int
	var totalInput int64
	var totalCost float64
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(cost_usd), 0)
		FROM usage_events
		WHERE org_id = $1 AND model = 'org-embed' AND source = 'gateway'
	`, org.orgID).Scan(&usageCount, &totalInput, &totalCost); err != nil {
		t.Fatalf("query usage_events: %v", err)
	}
	if usageCount != 2 || totalInput != 1000000 || totalCost < 0.199 || totalCost > 0.201 {
		t.Fatalf("expected 2 embedding usage rows with 1000000 input tokens and ~$0.20 cost, got count=%d in=%d cost=%.6f",
			usageCount, totalInput, totalCost)
	}

	// 3. Monthly spend limit ($0.15) is now exceeded -> 429 spend_limit_exceeded.
	req3, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/v1/embeddings", bytes.NewReader(bodyBytes))
	req3.Header.Set("Content-Type", "application/json")
	gateway.StampCallerHeaders(req3.Header, internalKey, aliceCaller)
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("POST /v1/embeddings (spend limit): %v", err)
	}
	raw3, _ := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(raw3), "spend_limit_exceeded") {
		t.Fatalf("expected 429 spend_limit_exceeded, got status=%d body=%s", resp3.StatusCode, string(raw3))
	}

	// 4. Anthropic protocol route is rejected with 400 unsupported_protocol.
	anthBody, _ := json.Marshal(map[string]any{
		"model": "claude-embed",
		"input": []string{"hello"},
	})
	req4, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/v1/embeddings", bytes.NewReader(anthBody))
	req4.Header.Set("Content-Type", "application/json")
	gateway.StampCallerHeaders(req4.Header, internalKey, aliceCaller)
	resp4, err := http.DefaultClient.Do(req4)
	if err != nil {
		t.Fatalf("POST /v1/embeddings (anthropic): %v", err)
	}
	raw4, _ := io.ReadAll(resp4.Body)
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw4), "unsupported_protocol") {
		t.Fatalf("expected 400 unsupported_protocol for anthropic provider, got status=%d body=%s", resp4.StatusCode, string(raw4))
	}
}

func TestLLMGatewayRerankAndCompleteText(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	var rerankCallNum int
	var lastRerankReq map[string]any
	var lastChatReq map[string]any
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer upstream-rerank-key" {
			http.Error(w, "bad key", http.StatusUnauthorized)
			return
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/rerank":
			lastRerankReq = req
			rerankCallNum++
			if rerankCallNum == 1 {
				// Standard relevance_score response returned out of order with usage.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"results": []map[string]any{
						{"index": 0, "relevance_score": 0.25},
						{"index": 2, "relevance_score": 0.92},
						{"index": 1, "relevance_score": 0.61},
					},
					"usage": map[string]any{
						"total_tokens": 500000,
					},
				})
				return
			}
			// Alternate provider using "score" fallback field.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"index": 1, "score": 0.88},
					{"index": 0, "score": 0.12},
				},
				"usage": map[string]any{
					"prompt_tokens": 500000,
				},
			})
		case "/chat/completions":
			lastChatReq = req
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "chatcmpl-complete-text",
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role":    "assistant",
							"content": "  Concise context prefix for this chunk.  \n",
						},
					},
				},
				"usage": map[string]any{
					"prompt_tokens":     120,
					"completion_tokens": 15,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(mockUpstream.Close)

	if _, err := store.UpsertProvider(ctx, org.orgID, "rerank-prov", "openai", mockUpstream.URL, "upstream-rerank-key"); err != nil {
		t.Fatalf("upsert openai provider: %v", err)
	}
	if _, err := store.UpsertProvider(ctx, org.orgID, "anthropic", "anthropic", "https://anthropic.example.test", "upstream-anthropic-key"); err != nil {
		t.Fatalf("upsert anthropic provider: %v", err)
	}

	temp := 0.8
	maxTok := 2048
	capUSD := 0.15 // 1st rerank = $0.10, 2nd rerank = $0.20 >= $0.15 -> 3rd rerank hits 429
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:                org.orgID,
		Model:                "org-rerank",
		Alias:                "Org Rerank",
		UpstreamModel:        "bge-reranker-v2-m3",
		Provider:             "rerank-prov",
		Enabled:              true,
		PricePerMTokInUSD:    0.20,
		MonthlySpendLimitUSD: &capUSD,
		Temperature:          &temp,
		MaxOutputTokens:      &maxTok,
	}); err != nil {
		t.Fatalf("upsert rerank route: %v", err)
	}
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:         org.orgID,
		Model:         "org-helper",
		Alias:         "Org Helper",
		UpstreamModel: "helper-fast",
		Provider:      "rerank-prov",
		Enabled:       true,
	}); err != nil {
		t.Fatalf("upsert helper route: %v", err)
	}
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:         org.orgID,
		Model:         "claude-rerank",
		Alias:         "Claude Rerank",
		UpstreamModel: "claude-3-5-sonnet",
		Provider:      "anthropic",
		Enabled:       true,
	}); err != nil {
		t.Fatalf("upsert anthropic route: %v", err)
	}

	internalKey := "test-rerank-internal-key"
	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  internalKey,
		DefaultOrgID: org.orgID,
	})
	gwSrv := httptest.NewServer(gw)
	t.Cleanup(gwSrv.Close)

	aliceCaller := gateway.CallerIdentity{
		OrgID:  org.orgID,
		UserID: org.aliceID,
		Email:  "alice@example.com",
		Role:   "member",
	}

	client := gateway.NewClient(gwSrv.URL, internalKey, gwSrv.URL)

	// 1. Client.Rerank calls POST /v1/rerank, rewrites upstream model, omits chat defaults,
	// and returns results sorted by relevance_score descending.
	res1, err := client.Rerank(ctx, aliceCaller, gateway.RerankRequest{
		Model:     "org-rerank",
		Query:     "quarterly revenue forecast",
		Documents: []string{"doc a", "doc b", "doc c"},
		TopN:      3,
	})
	if err != nil {
		t.Fatalf("Client.Rerank (relevance_score): %v", err)
	}
	if lastRerankReq["model"] != "bge-reranker-v2-m3" {
		t.Fatalf("expected rewritten upstream model bge-reranker-v2-m3, got %v", lastRerankReq["model"])
	}
	if _, hasTemp := lastRerankReq["temperature"]; hasTemp {
		t.Fatalf("rerank request must not inject chat default temperature: %+v", lastRerankReq)
	}
	if _, hasMax := lastRerankReq["max_tokens"]; hasMax {
		t.Fatalf("rerank request must not inject chat default max_tokens: %+v", lastRerankReq)
	}
	if len(res1) != 3 ||
		res1[0].Index != 2 || res1[0].RelevanceScore != 0.92 ||
		res1[1].Index != 1 || res1[1].RelevanceScore != 0.61 ||
		res1[2].Index != 0 || res1[2].RelevanceScore != 0.25 {
		t.Fatalf("unexpected sorted rerank results: %+v", res1)
	}

	// 2. Client.Rerank accepts "score" fallback field when "relevance_score" is absent.
	res2, err := client.Rerank(ctx, aliceCaller, gateway.RerankRequest{
		Model:     "org-rerank",
		Query:     "incident response policy",
		Documents: []string{"doc x", "doc y"},
		TopN:      2,
	})
	if err != nil {
		t.Fatalf("Client.Rerank (score fallback): %v", err)
	}
	if len(res2) != 2 ||
		res2[0].Index != 1 || res2[0].RelevanceScore != 0.88 ||
		res2[1].Index != 0 || res2[1].RelevanceScore != 0.12 {
		t.Fatalf("unexpected score-fallback rerank results: %+v", res2)
	}

	// Verify both rerank calls recorded usage_events (~$0.20 total).
	var usageCount int
	var totalInput int64
	var totalCost float64
	if err := pool.QueryRow(ctx, `
		SELECT COUNT(*), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(cost_usd), 0)
		FROM usage_events
		WHERE org_id = $1 AND model = 'org-rerank' AND source = 'gateway'
	`, org.orgID).Scan(&usageCount, &totalInput, &totalCost); err != nil {
		t.Fatalf("query usage_events: %v", err)
	}
	if usageCount != 2 || totalInput != 1000000 || totalCost < 0.199 || totalCost > 0.201 {
		t.Fatalf("expected 2 rerank usage rows with 1000000 input tokens and ~$0.20 cost, got count=%d in=%d cost=%.6f",
			usageCount, totalInput, totalCost)
	}

	// 3. Monthly spend limit ($0.15) is now exceeded -> 429 spend_limit_exceeded on /openai/v1/rerank too.
	spendBody, _ := json.Marshal(map[string]any{
		"model":     "org-rerank",
		"query":     "budget check",
		"documents": []string{"doc"},
	})
	req3, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/openai/v1/rerank", bytes.NewReader(spendBody))
	req3.Header.Set("Content-Type", "application/json")
	gateway.StampCallerHeaders(req3.Header, internalKey, aliceCaller)
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("POST /openai/v1/rerank (spend limit): %v", err)
	}
	raw3, _ := io.ReadAll(resp3.Body)
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(raw3), "spend_limit_exceeded") {
		t.Fatalf("expected 429 spend_limit_exceeded, got status=%d body=%s", resp3.StatusCode, string(raw3))
	}

	// 4. Anthropic protocol route is rejected with 400 unsupported_protocol.
	anthBody, _ := json.Marshal(map[string]any{
		"model":     "claude-rerank",
		"query":     "hello",
		"documents": []string{"world"},
	})
	req4, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+"/v1/rerank", bytes.NewReader(anthBody))
	req4.Header.Set("Content-Type", "application/json")
	gateway.StampCallerHeaders(req4.Header, internalKey, aliceCaller)
	resp4, err := http.DefaultClient.Do(req4)
	if err != nil {
		t.Fatalf("POST /v1/rerank (anthropic): %v", err)
	}
	raw4, _ := io.ReadAll(resp4.Body)
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw4), "unsupported_protocol") {
		t.Fatalf("expected 400 unsupported_protocol for anthropic provider, got status=%d body=%s", resp4.StatusCode, string(raw4))
	}

	// 5. Client.CompleteText calls POST /v1/chat/completions with temperature=0, stream=false,
	// max_tokens, system+user messages, and returns trimmed assistant text.
	text, err := client.CompleteText(ctx, aliceCaller, "org-helper", "Summarize context.", "Chunk body.", 128)
	if err != nil {
		t.Fatalf("Client.CompleteText: %v", err)
	}
	if text != "Concise context prefix for this chunk." {
		t.Fatalf("expected trimmed text, got %q", text)
	}
	if lastChatReq["model"] != "helper-fast" {
		t.Fatalf("expected upstream model helper-fast, got %v", lastChatReq["model"])
	}
	if tempVal, ok := lastChatReq["temperature"].(float64); !ok || tempVal != 0 {
		t.Fatalf("expected temperature=0, got %+v", lastChatReq["temperature"])
	}
	if streamVal, ok := lastChatReq["stream"].(bool); !ok || streamVal {
		t.Fatalf("expected stream=false, got %+v", lastChatReq["stream"])
	}
	if maxVal, ok := lastChatReq["max_tokens"].(float64); !ok || maxVal != 128 {
		t.Fatalf("expected max_tokens=128, got %+v", lastChatReq["max_tokens"])
	}
	msgs, ok := lastChatReq["messages"].([]any)
	if !ok || len(msgs) != 2 {
		t.Fatalf("expected 2 messages (system + user), got %+v", lastChatReq["messages"])
	}
}
