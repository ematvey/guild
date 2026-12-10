package e2e_test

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
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	"guild.dev/tests/harness"
)

func startE2EMockJWKS(t *testing.T) (string, string, func(claims map[string]any) string) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	const kid = "gw-e2e-kid-1"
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

	issuer := "https://idp.example.com/realms/guild-e2e"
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

func startE2EMockGitLabMCP(
	t *testing.T,
	expectedAuth string,
	tag string,
	oauthIssuerURL string,
) *httptest.Server {
	t.Helper()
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
	return srv
}

func startE2EMockOAuth21DCR(t *testing.T, issuedAccessToken string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var registrations atomic.Int32
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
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
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id":     "dcr-e2e-client",
				"client_secret": "dcr-e2e-secret",
			})
		case "/authorize":
			redir := r.URL.Query().Get("redirect_uri")
			state := r.URL.Query().Get("state")
			if redir == "" || state == "" {
				http.Error(w, "missing redirect_uri or state", http.StatusBadRequest)
				return
			}
			target := redir + "?code=e2e-dcr-auth-code&state=" + url.QueryEscape(state)
			http.Redirect(w, r, target, http.StatusFound)
		case "/token":
			_ = r.ParseForm()
			if r.FormValue("grant_type") == "authorization_code" && r.FormValue("code_verifier") == "" {
				http.Error(w, "missing code_verifier", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  issuedAccessToken,
				"refresh_token": "dcr-e2e-refresh-token",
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

func e2eDoJSON(t *testing.T, method, targetURL, token string, body any) (int, map[string]any, string) {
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

// TestBrowserControlCenterIntegrationsAndWorkConnections drives real Chromium
// across Control Center Integrations (catalog DCR install form, multi-connection
// overview, shared connection reordering, Member Auth, interactive Access Tester,
// tools, audit, and Team onboarding) and Work Connections (/connections).
func TestBrowserControlCenterIntegrationsAndWorkConnections(t *testing.T) {
	if os.Getenv("GUILD_BROWSER_SMOKE") != "1" && os.Getenv("GUILD_BROWSER_E2E") != "1" {
		t.Skip("set GUILD_BROWSER_E2E=1 (or GUILD_BROWSER_SMOKE=1) to run the Chromium browser E2E suite")
	}

	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	masterKey, err := crypto.MasterKeyBytes(harness.TestMasterKeyHex)
	if err != nil {
		t.Fatalf("MasterKeyBytes: %v", err)
	}

	const (
		basicToken    = "gitlab-e2e-basic-secret"
		extendedToken = "gitlab-e2e-extended-secret"
		personalToken = "gitlab-e2e-personal-dcr-token"
		internalKey   = "e2e-gateway-internal-hmac-key"
	)

	oauthSrv, dcrRegistrations := startE2EMockOAuth21DCR(t, personalToken)
	basicMCP := startE2EMockGitLabMCP(t, "Bearer "+basicToken, "basic", "")
	extendedMCP := startE2EMockGitLabMCP(t, "Bearer "+extendedToken, "extended", "")
	personalMCP := startE2EMockGitLabMCP(t, "Bearer "+personalToken, "personal", oauthSrv.URL)

	aliceProfile := testutil.MockOIDCProfile{
		Subject:       "kc-gw-browser-alice",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Admin",
		Roles:         []string{"guild-admin", "mcp:gitlab:extended"},
		Groups:        []string{"/engineering"},
	}
	bobProfile := testutil.MockOIDCProfile{
		Subject:       "kc-gw-browser-bob",
		Email:         "bob@example.com",
		EmailVerified: true,
		Name:          "Bob Engineer",
		Roles:         []string{},
		Groups:        []string{"/engineering"},
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", aliceProfile)
	defer oidcSrv.Close()

	jwksIssuer, jwksURL, signDirectJWT := startE2EMockJWKS(t)

	a2a := harness.NewMockA2AServer()
	defer a2a.Close()

	notifyHub := db.NewNotifyHub(ctx, connStr, nil)
	defer notifyHub.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	baseURL := fmt.Sprintf("http://localhost:%d", port)

	gwStore := gateway.NewStore(pool, masterKey)
	gw := gateway.NewServer(gwStore, gateway.ServerConfig{
		InternalKey:     internalKey,
		PublicOrigin:    baseURL,
		OIDCIssuer:      jwksIssuer,
		OIDCJWKSURL:     jwksURL,
		OIDCRolesClaim:  "realm_access.roles",
		OIDCAdminRole:   "guild-admin",
		OIDCGroupsClaim: "groups",
		RolePrefix:      "mcp:",
		URLPolicy:       mcp.URLPolicy{AllowPrivate: true},
		StateSecret:     "e2e-oauth-state-secret",
	})
	gwSrv := httptest.NewServer(gw)
	defer gwSrv.Close()

	repoRoot := harness.RepoRoot()
	k8sMock := harness.NewRichMockK8sRegistry()
	cfg := harness.NewTestConfig(connStr, baseURL, oidcSrv)
	cfg.Kagent.URL = a2a.Srv.URL
	cfg.Kagent.PersonalAgent = "kagent/guild-managed"
	cfg.GatewayURL = gwSrv.URL
	cfg.GatewayInternalKey = internalKey
	cfg.MCPAllowPrivate = true
	cfg.WebDistDir = filepath.Join(repoRoot, "client", "dist")
	cfg.ControlDistDir = filepath.Join(repoRoot, "controlcenter", "dist")

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.8.0-gw-e2e", Commit: "01234567"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithK8sManager(k8sMock),
		httpapi.WithMCPURLPolicy(mcp.URLPolicy{AllowPrivate: true}),
		httpapi.WithPushSender(&harness.NoopPushSender{}),
		httpapi.WithRoutinePollInterval(30*time.Second),
	)
	orgID, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatalf("app.Start: %v", err)
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		app.Close(shutCtx)
	}()

	var httpMu sync.Mutex
	var badResponses []string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &browserAuditRecorder{ResponseWriter: w, code: 200}
		app.ServeHTTP(rw, r)
		if strings.HasPrefix(r.URL.Path, "/api/") && rw.code >= 400 && r.Context().Err() == nil {
			httpMu.Lock()
			badResponses = append(badResponses, fmt.Sprintf("%s %s -> %d", r.Method, r.URL.RequestURI(), rw.code))
			httpMu.Unlock()
		}
	})
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	// Seed Alice (admin, mcp:gitlab:extended, /engineering) and Bob (member, no extra roles, /engineering).
	oidcSrv.SetProfile(aliceProfile)
	adminTok, resp, rawBody := harness.PerformOIDCLogin(t, baseURL, orgID)
	if resp.StatusCode != http.StatusFound || adminTok == "" {
		t.Fatalf("seed alice OIDC login failed: %d %s", resp.StatusCode, rawBody)
	}
	oidcSrv.SetProfile(bobProfile)
	bobTok, resp, rawBody := harness.PerformOIDCLogin(t, baseURL, orgID)
	if resp.StatusCode != http.StatusFound || bobTok == "" {
		t.Fatalf("seed bob OIDC login failed: %d %s", resp.StatusCode, rawBody)
	}
	onboardAll := func() {
		_, _ = pool.Exec(ctx, `UPDATE users SET onboarded_at = COALESCE(onboarded_at, now())`)
	}
	onboardAll()

	// Seed multi-connection `gitlab` integration (shared `extended` + `basic` + Member Auth `oauth_dcr`
	// required for `engineering`) and probe tools via Control Center API.
	st, _, raw := e2eDoJSON(t, http.MethodPut, baseURL+"/api/v1/control/gateway/integrations/gitlab", adminTok, map[string]any{
		"kind":    "gitlab",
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
		t.Fatalf("seed gitlab integration: status=%d body=%s", st, raw)
	}
	st, _, raw = e2eDoJSON(t, http.MethodPut, baseURL+"/api/v1/control/gateway/integrations/gitlab/connections/extended", adminTok, map[string]any{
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
		t.Fatalf("seed gitlab extended connection: status=%d body=%s", st, raw)
	}
	st, _, raw = e2eDoJSON(t, http.MethodPut, baseURL+"/api/v1/control/gateway/integrations/gitlab/connections/basic", adminTok, map[string]any{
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
		t.Fatalf("seed gitlab basic connection: status=%d body=%s", st, raw)
	}
	st, probeOut, raw := e2eDoJSON(t, http.MethodPost, baseURL+"/api/v1/control/gateway/integrations/gitlab/probe", adminTok, map[string]any{
		"connection": "extended",
	})
	if st != http.StatusOK || probeOut["ok"] != true {
		t.Fatalf("probe gitlab failed: status=%d body=%s", st, raw)
	}

	// Execute real MCP calls via /mcp so the Control Center Audit tab renders real Connection rows.
	bobJWT := signDirectJWT(map[string]any{
		"sub":          bobProfile.Subject,
		"email":        bobProfile.Email,
		"realm_access": map[string]any{"roles": []string{}},
		"groups":       []string{"/engineering"},
	})
	aliceJWT := signDirectJWT(map[string]any{
		"sub":          aliceProfile.Subject,
		"email":        aliceProfile.Email,
		"realm_access": map[string]any{"roles": []string{"guild-admin", "mcp:gitlab:extended"}},
		"groups":       []string{"/engineering"},
	})
	for _, call := range []struct {
		jwt  string
		tool string
	}{
		{bobJWT, "gitlab_list_projects"},
		{aliceJWT, "gitlab_create_issue"},
	} {
		st, _, raw = e2eDoJSON(t, http.MethodPost, baseURL+"/mcp", call.jwt, map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": call.tool, "arguments": map[string]any{}},
		})
		if st != http.StatusOK {
			t.Fatalf("seed audit call %s failed: status=%d body=%s", call.tool, st, raw)
		}
	}

	// -------------------------------------------------------------------------
	// Suite 1: Control Center Integrations, Catalog DCR Form, Connections,
	//          Access Tester, Tools, Audit & Team Onboarding
	// -------------------------------------------------------------------------
	t.Run("01_ControlCenterIntegrationsAndTeamOnboarding", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-cc-integrations", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(aliceProfile, "/control/", onboardAll)

		// 1a. Verify Configuration -> Integrations and Models & LLM appear in the sidebar.
		s.resetAudit()
		s.open("/control/")
		navText := s.waitForText("Configuration", 8*time.Second)
		for _, want := range []string{"Configuration", "Integrations", "Models & LLM"} {
			if !strings.Contains(navText, want) {
				t.Fatalf("Control Center sidebar missing %q:\n%s", want, navText)
			}
		}
		s.assertClean("cc sidebar configuration links")

		// 1b. Click Integrations -> verify two-pane layout loads (Installed / Catalog + Governance links).
		s.resetAudit()
		clicked := s.evalString(`(() => {
			const el = [...document.querySelectorAll('nav a, aside a')].find(a => (a.textContent || '').trim() === 'Integrations');
			if (!el) return 'missing';
			el.click();
			return 'clicked';
		})()`)
		if clicked != "clicked" {
			t.Fatalf("failed to click Integrations sidebar link: %s", clicked)
		}
		s.waitForURLContains("/control/settings/integrations", 8*time.Second)
		intBody := s.waitForText("GitLab MCP", 8*time.Second)
		for _, want := range []string{"Installed (1)", "Catalog (", "Governance", "Member access matrix", "Tool audit log"} {
			if !strings.Contains(intBody, want) {
				t.Fatalf("Integrations two-pane layout missing %q:\n%s", want, intBody)
			}
		}
		s.assertClean("cc integrations two-pane layout")

		// 1c. Switch to Catalog, search for a DCR entry (`linear`), open its landing page,
		// click Install, and verify the DCR install form shows the automatic OAuth 2.1 note
		// without upfront Client ID/Secret fields.
		s.resetAudit()
		clickedCatalog := s.evalString(`(() => {
			const btn = [...document.querySelectorAll('aside button')].find(b => (b.textContent || '').trim().startsWith('Catalog'));
			if (!btn) return 'missing';
			btn.click();
			return 'clicked';
		})()`)
		if clickedCatalog != "clicked" {
			t.Fatalf("failed to click Catalog toggle: %s", clickedCatalog)
		}
		s.waitForURLContains("/control/settings/integrations/catalog", 8*time.Second)
		filledSearch := s.evalString(`(() => {
			const input = [...document.querySelectorAll('aside input')].find(i => /search/i.test(i.placeholder || ''));
			if (!input) return 'missing';
			const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
			setter.call(input, 'linear');
			input.dispatchEvent(new Event('input', { bubbles: true }));
			input.dispatchEvent(new Event('change', { bubbles: true }));
			return 'filled';
		})()`)
		if filledSearch != "filled" {
			t.Fatalf("failed to search catalog for linear: %s", filledSearch)
		}
		time.Sleep(300 * time.Millisecond)
		clickedLinear := s.evalString(`(() => {
			const btn = [...document.querySelectorAll('aside button')].find(b => (b.textContent || '').includes('Linear'));
			if (!btn) return 'missing';
			btn.click();
			return 'clicked';
		})()`)
		if clickedLinear != "clicked" {
			t.Fatalf("failed to click Linear in catalog: %s", clickedLinear)
		}
		s.waitForURLContains("/control/settings/integrations/catalog/linear", 8*time.Second)
		landingText := s.waitForText("Install integration", 8*time.Second)
		if !strings.Contains(landingText, "Automatic OAuth 2.1 (Dynamic Client Registration)") {
			t.Fatalf("Linear catalog landing missing DCR authentication description:\n%s", landingText)
		}
		s.ab("find", "role", "button", "click", "--name", "Install integration")
		s.waitForURLContains("/control/settings/integrations/new/linear", 8*time.Second)
		dcrFormText := s.waitForText("Install Linear", 8*time.Second)
		if !strings.Contains(dcrFormText, "Automatic OAuth 2.1 discovery & Dynamic Client Registration") {
			t.Fatalf("Linear DCR install form missing clean DCR note:\n%s", dcrFormText)
		}
		if strings.Contains(dcrFormText, "OAuth Client ID") || strings.Contains(dcrFormText, "OAuth Client Secret") {
			t.Fatalf("Linear DCR install form must NOT show static Client ID/Secret fields upfront:\n%s", dcrFormText)
		}
		s.assertClean("cc catalog DCR install form")

		// 1d. Open `gitlab` Overview tab: verify priority-ordered connectors and tool count.
		s.resetAudit()
		s.open("/control/settings/integrations/gitlab/overview")
		ovText := s.waitForText("Connection priority order", 8*time.Second)
		for _, want := range []string{
			"GitLab MCP",
			"3 discovered",
			"Personal (Member Auth)",
			"Shared: Extended Write",
			"Shared: Basic Read",
		} {
			if !strings.Contains(ovText, want) {
				t.Fatalf("gitlab Overview tab missing %q:\n%s", want, ovText)
			}
		}
		// Verify visual priority order: Personal -> Extended Write -> Basic Read.
		idxPersonal := strings.Index(ovText, "Personal (Member Auth)")
		idxExtended := strings.Index(ovText, "Shared: Extended Write")
		idxBasic := strings.Index(ovText, "Shared: Basic Read")
		if !(idxPersonal < idxExtended && idxExtended < idxBasic) {
			t.Fatalf("unexpected priority order in Overview (personal=%d extended=%d basic=%d):\n%s",
				idxPersonal, idxExtended, idxBasic, ovText)
		}
		s.assertClean("cc gitlab overview tab")

		// 1e. Connections tab: verify Shared Connections list, Move Down / Move Up reordering,
		// Member Auth toggle + 3-way method selector + Teams required checklist + collapsed Advanced URL override.
		s.resetAudit()
		s.ab("find", "role", "tab", "click", "--name", "Connections")
		s.waitForURLContains("/control/settings/integrations/gitlab/connections", 8*time.Second)
		connText := s.waitForText("Shared connections (priority order", 8*time.Second)
		for _, want := range []string{
			"Extended Write",
			"Basic Read",
			"Members can connect their own account",
			"Automatic OAuth (DCR)",
			"OAuth App (Static)",
			"Personal API token",
			"Required for team onboarding",
			"engineering",
		} {
			if !strings.Contains(connText, want) {
				t.Fatalf("Connections tab missing %q:\n%s", want, connText)
			}
		}

		// Verify Member Auth switch is ON, engineering onboarding team is checked,
		// and Advanced URL override <details> is collapsed by default.
		maChecks := s.evalString(`(() => {
			const sw = document.querySelector('button[role="switch"][aria-label="Enable Member Auth"]');
			const swChecked = sw ? sw.getAttribute('aria-checked') : 'missing';
			const engLabel = [...document.querySelectorAll('label')].find(l => (l.textContent || '').includes('engineering'));
			const engCb = engLabel ? engLabel.querySelector('input[type="checkbox"]') : null;
			const details = [...document.querySelectorAll('details')].find(d => (d.textContent || '').includes('Member upstream URL override'));
			return JSON.stringify({
				swChecked,
				engChecked: engCb ? engCb.checked : null,
				advDetailsOpen: details ? details.open : null,
			});
		})()`)
		if !strings.Contains(maChecks, `"swChecked":"true"`) ||
			!strings.Contains(maChecks, `"engChecked":true`) ||
			!strings.Contains(maChecks, `"advDetailsOpen":false`) {
			t.Fatalf("unexpected Connections tab Member Auth state: %s", maChecks)
		}

		// Reorder shared connections: Move extended down -> Basic Read becomes #1; then Move extended up -> Extended Write back to #1.
		getSharedOrder := func() string {
			return s.evalString(`(() => {
				const moveBtns = [...document.querySelectorAll('button[aria-label^="Move "][aria-label$=" down"]')];
				return moveBtns.map(b => (b.getAttribute('aria-label') || '').replace(/^Move /, '').replace(/ down$/, '')).join(',');
			})()`)
		}
		if got := getSharedOrder(); got != "extended,basic" {
			t.Fatalf("expected initial shared connection order extended,basic, got %q", got)
		}
		s.ab("find", "role", "button", "click", "--name", "Move extended down")
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			if getSharedOrder() == "basic,extended" {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if got := getSharedOrder(); got != "basic,extended" {
			t.Fatalf("expected reordered shared connections basic,extended after Move down, got %q", got)
		}
		s.ab("find", "role", "button", "click", "--name", "Move extended up")
		deadline = time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			if getSharedOrder() == "extended,basic" {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if got := getSharedOrder(); got != "extended,basic" {
			t.Fatalf("expected restored shared connections extended,basic after Move up, got %q", got)
		}
		s.assertClean("cc gitlab connections tab & reorder")

		// 1f. Access tab (Interactive Access Tester):
		// - Alice: mcp:gitlab:extended role chip, Extended Write winner, list_projects & create_issue Allowed via shared:extended
		// - Bob: Basic Read winner, list_projects Allowed via shared:basic, create_issue Blocked
		// - Team `engineering`: team evaluation renders cleanly
		s.resetAudit()
		s.ab("find", "role", "tab", "click", "--name", "Access")
		s.waitForURLContains("/control/settings/integrations/gitlab/access", 8*time.Second)
		s.waitForText("Interactive Access Tester", 8*time.Second)

		// Filter user selector to Alice and verify evaluation.
		filterSubject := func(q string) {
			res := s.evalString(fmt.Sprintf(`(() => {
				const input = [...document.querySelectorAll('input')].find(i => /filter users|filter teams/i.test(i.placeholder || ''));
				if (!input) return 'missing';
				const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
				setter.call(input, %q);
				input.dispatchEvent(new Event('input', { bubbles: true }));
				input.dispatchEvent(new Event('change', { bubbles: true }));
				return 'filled';
			})()`, q))
			if res != "filled" {
				t.Fatalf("failed to fill Access Tester filter with %q: %s", q, res)
			}
		}

		filterSubject("alice@example.com")
		aliceAccess := s.waitForText("mcp:gitlab:extended", 8*time.Second)
		s.waitForText("Winner (2)", 8*time.Second)
		aliceAccess = s.bodyText()
		for _, want := range []string{"Alice Admin", "mcp:gitlab:extended", "shared:extended", "list_projects", "create_issue"} {
			if !strings.Contains(aliceAccess, want) {
				t.Fatalf("Access Tester for alice missing %q:\n%s", want, aliceAccess)
			}
		}

		// Switch to Bob: Basic Read wins for read tools; write tool create_issue is Blocked.
		filterSubject("bob@example.com")
		s.waitForText("Bob Engineer", 8*time.Second)
		s.waitForText("Winner (1)", 8*time.Second)
		bobToolCheck := s.evalString(`(() => {
			const rows = [...document.querySelectorAll('table tbody tr')];
			const out = {};
			for (const r of rows) {
				const cells = [...r.querySelectorAll('td')].map(td => (td.textContent || '').trim());
				if (cells.length >= 4 && ['list_projects', 'create_issue', 'delete_project'].includes(cells[0])) {
					out[cells[0]] = { access: cells[2], winner: cells[3] };
				}
			}
			return JSON.stringify(out);
		})()`)
		if !strings.Contains(bobToolCheck, `"list_projects":{"access":"Allowed","winner":"shared:basic"}`) ||
			!strings.Contains(bobToolCheck, `"create_issue":{"access":"Blocked"`) {
			t.Fatalf("unexpected Bob tool access evaluation: %s", bobToolCheck)
		}

		// Switch to Test team (`engineering`).
		s.ab("find", "role", "button", "click", "--name", "Test team")
		teamAccess := s.waitForText("Team roles", 8*time.Second)
		s.waitForText("0/2 connected · 2 missing", 8*time.Second)
		teamAccess = s.bodyText()
		for _, want := range []string{"engineering", "2 members", "0/2 connected · 2 missing", "Connection resolution", "Effective tools"} {
			if !strings.Contains(teamAccess, want) {
				t.Fatalf("Access Tester team evaluation missing %q:\n%s", want, teamAccess)
			}
		}
		s.assertClean("cc gitlab access tester tab")

		// 1g. Tools tab & Audit tab.
		s.resetAudit()
		s.ab("find", "role", "tab", "click", "--name", "Tools (3)")
		s.waitForURLContains("/control/settings/integrations/gitlab/tools", 8*time.Second)
		toolsText := s.waitForText("Save tool curation", 8*time.Second)
		for _, want := range []string{"list_projects", "create_issue", "delete_project"} {
			if !strings.Contains(toolsText, want) {
				t.Fatalf("Tools tab missing %q:\n%s", want, toolsText)
			}
		}

		s.ab("find", "role", "tab", "click", "--name", "Audit")
		s.waitForURLContains("/control/settings/integrations/gitlab/audit", 8*time.Second)
		auditText := s.waitForText("shared:basic", 8*time.Second)
		for _, want := range []string{"Connection", "shared:basic", "shared:extended", "gitlab/list_projects", "gitlab/create_issue"} {
			if !strings.Contains(auditText, want) {
				t.Fatalf("Audit tab missing %q:\n%s", want, auditText)
			}
		}
		s.assertClean("cc gitlab tools & audit tabs")

		// 1h. Organization -> Teams -> engineering: verify Required personal integrations (onboarding) panel lists gitlab.
		s.resetAudit()
		clickedTeams := s.evalString(`(() => {
			const el = [...document.querySelectorAll('nav a, aside a')].find(a => (a.textContent || '').trim() === 'Teams');
			if (!el) return 'missing';
			el.click();
			return 'clicked';
		})()`)
		if clickedTeams != "clicked" {
			t.Fatalf("failed to click Teams sidebar link: %s", clickedTeams)
		}
		s.waitForURLContains("/control/settings/teams", 8*time.Second)
		s.waitForText("engineering", 8*time.Second)
		clickedEng := s.evalString(`(() => {
			const row = [...document.querySelectorAll('tbody tr')].find(tr => (tr.textContent || '').includes('engineering'));
			if (!row) return 'missing';
			row.click();
			return 'clicked';
		})()`)
		if clickedEng != "clicked" {
			t.Fatalf("failed to open engineering team row: %s", clickedEng)
		}
		teamDetailText := s.waitForText("Required personal integrations (onboarding)", 8*time.Second)
		if !strings.Contains(teamDetailText, "GitLab MCP") || !strings.Contains(teamDetailText, "gitlab") {
			t.Fatalf("engineering Team onboarding panel missing gitlab:\n%s", teamDetailText)
		}
		onbChecked := s.evalString(`(() => {
			const li = [...document.querySelectorAll('li')].find(el => (el.textContent || '').includes('GitLab MCP'));
			const cb = li ? li.querySelector('input[type="checkbox"]') : null;
			return cb ? String(cb.checked) : 'missing';
		})()`)
		if onbChecked != "true" {
			t.Fatalf("expected gitlab onboarding checkbox checked on engineering team, got %q", onbChecked)
		}
		s.assertClean("cc organization teams engineering onboarding")
	})

	// -------------------------------------------------------------------------
	// Suite 2: Work Connections (/connections) — Required Onboarding, Refresh,
	//          Personal Token Save, and Full OAuth 2.1 DCR Connect Flow
	// -------------------------------------------------------------------------
	t.Run("02_WorkConnectionsOnboardingRefreshAndConnect", func(t *testing.T) {
		s := newBrowserE2ESession(t, ctx, "e2e-work-connections", baseURL, oidcSrv, &httpMu, &badResponses)
		s.signInOIDC(bobProfile, "/connections", onboardAll)

		// 2a. Verify gitlab appears under "Required for your teams" with missing onboarding banner.
		s.resetAudit()
		s.open("/connections")
		connBody := s.waitForText("Required for your teams", 8*time.Second)
		for _, want := range []string{
			"GitLab MCP",
			"Required",
			"1 required team integration needs your personal account.",
		} {
			if !strings.Contains(connBody, want) {
				t.Fatalf("Work /connections missing %q:\n%s", want, connBody)
			}
		}
		if strings.Contains(strings.ToLower(connBody), "no such route") {
			t.Fatalf("Work /connections showed 'no such route' error:\n%s", connBody)
		}
		s.assertClean("work connections initial load")

		// 2b. Click Refresh connections -> verify clean reload with NO "no such route" error.
		s.resetAudit()
		s.ab("find", "role", "button", "click", "--name", "Refresh connections")
		time.Sleep(800 * time.Millisecond)
		refreshedBody := s.bodyText()
		if strings.Contains(strings.ToLower(refreshedBody), "no such route") {
			t.Fatalf("Work /connections Refresh triggered 'no such route':\n%s", refreshedBody)
		}
		if !strings.Contains(refreshedBody, "GitLab MCP") {
			t.Fatalf("Work /connections lost GitLab MCP after refresh:\n%s", refreshedBody)
		}
		s.assertClean("work connections refresh")

		// 2c. Save a personal token -> verify status updates to Connected and clears missing onboarding state.
		s.resetAudit()
		s.ab("find", "role", "button", "click", "--name", "Token")
		s.waitForText("Save token", 8*time.Second)
		fillTok := s.evalString(`(() => {
			const setVal = (el, val) => {
				const setter = Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set;
				setter.call(el, val);
				el.dispatchEvent(new Event('input', { bubbles: true }));
				el.dispatchEvent(new Event('change', { bubbles: true }));
			};
			const tokIn = document.querySelector('input[placeholder="Personal access token"]');
			const lblIn = document.querySelector('input[placeholder="Account label (optional)"]');
			if (!tokIn || !lblIn) return 'missing-inputs';
			setVal(tokIn, 'bob-e2e-personal-pat');
			setVal(lblIn, 'bob-personal');
			return 'filled';
		})()`)
		if fillTok != "filled" {
			t.Fatalf("failed to fill personal token form: %s", fillTok)
		}
		time.Sleep(200 * time.Millisecond)
		s.ab("find", "role", "button", "click", "--name", "Save token")
		s.waitForText("Connected", 8*time.Second)
		s.waitForTextAbsent("required team integration needs", 8*time.Second)
		afterTokBody := s.bodyText()
		if !strings.Contains(afterTokBody, "bob-personal") {
			t.Fatalf("expected account label 'bob-personal' after saving personal token:\n%s", afterTokBody)
		}
		s.assertClean("work connections save personal token")

		// Reload /connections to confirm Connected persists cleanly.
		s.resetAudit()
		s.open("/connections")
		reloadedTok := s.waitForText("Connected", 8*time.Second)
		if strings.Contains(reloadedTok, "required team integration needs") {
			t.Fatalf("missing onboarding banner reappeared after reload:\n%s", reloadedTok)
		}
		s.assertClean("work connections reload connected token")

		// 2d. Disconnect and complete full browser OAuth 2.1 DCR flow via Connect button!
		s.resetAudit()
		s.ab("find", "role", "button", "click", "--name", "Disconnect")
		s.waitForText("1 required team integration needs your personal account.", 8*time.Second)
		s.assertClean("work connections disconnect")

		s.resetAudit()
		clickedConnect := s.evalString(`(() => {
			const btn = [...document.querySelectorAll('li button')].find(b => (b.textContent || '').trim() === 'Connect');
			if (!btn) return 'missing';
			btn.click();
			return 'clicked';
		})()`)
		if clickedConnect != "clicked" {
			t.Fatalf("failed to click Connect button on Work /connections: %s", clickedConnect)
		}
		s.waitForText("Connected", 12*time.Second)
		s.waitForURLContains("/connections", 10*time.Second)
		s.waitForTextAbsent("required team integration needs", 8*time.Second)
		if dcrRegistrations.Load() < 1 {
			t.Fatalf("expected OAuth 2.1 DCR /register to be called during browser Connect flow, got %d", dcrRegistrations.Load())
		}
		s.assertClean("work connections oauth dcr flow")
	})
}
