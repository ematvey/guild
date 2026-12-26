package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
	yaml "go.yaml.in/yaml/v3"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/testutil"
)

type mcpOAuthTestEnv struct {
	app     *App
	pool    *pgxpool.Pool
	srv     *httptest.Server
	orgID   string
	userID  string
	session string
	cfg     *config.Config
	client  *http.Client
}

func newMCPOAuthTestEnv(t *testing.T) *mcpOAuthTestEnv {
	t.Helper()
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := db.ApplyAllMigrations(ctx, pool, logger); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}
	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, display_name, password_hash, role)
		 VALUES ($1, $2, 'alice@example.com', 'Alice Example', '', 'member')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	cfg := &config.Config{
		DevMode:     true,
		OrgName:     "Example Org",
		APIURL:      "https://guild.example.test",
		JWTSecret:   "mcp-oauth-test-jwt-secret-0123456789abcdef",
		InternalKey: "test-internal-key",
		Substrate:   config.SubstrateConfig{DefaultModelRoute: "default-model"},
	}
	app := NewApp(cfg, BuildInfo{}, pool, s3.NewMemoryStore(), make([]byte, 32), logger)
	authStore := auth.NewStore(pool)
	u, err := authStore.GetUser(ctx, userID)
	if err != nil {
		app.Close(ctx)
		t.Fatalf("get user: %v", err)
	}
	session, err := authStore.CreateSessionForCredential(ctx, userID, u.AuthGeneration)
	if err != nil {
		app.Close(ctx)
		t.Fatalf("create session: %v", err)
	}
	srv := httptest.NewServer(app)
	env := &mcpOAuthTestEnv{
		app: app, pool: pool, srv: srv, orgID: orgID, userID: userID, session: session, cfg: cfg,
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	t.Cleanup(func() {
		srv.Close()
		app.Close(context.Background())
	})
	return env
}

func (e *mcpOAuthTestEnv) do(t *testing.T, method, path string, body io.Reader, contentType string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, body)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

func (e *mcpOAuthTestEnv) registerClient(t *testing.T, body map[string]any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	resp, out := e.do(t, http.MethodPost, "/oauth/register", bytes.NewReader(raw), "application/json", nil)
	var decoded map[string]any
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("decode DCR response %q: %v", string(out), err)
	}
	return resp.StatusCode, decoded
}

func (e *mcpOAuthTestEnv) registerPublicClient(t *testing.T, name, redirectURI string) string {
	t.Helper()
	status, out := e.registerClient(t, map[string]any{
		"client_name":                name,
		"redirect_uris":              []string{redirectURI},
		"token_endpoint_auth_method": "none",
	})
	if status != http.StatusCreated {
		t.Fatalf("register client status = %d body = %v", status, out)
	}
	id, _ := out["client_id"].(string)
	if id == "" {
		t.Fatalf("missing client_id in %v", out)
	}
	return id
}

func pkceValues(t *testing.T) (string, string) {
	t.Helper()
	verifier, err := crypto.RandomToken()
	if err != nil {
		t.Fatalf("random verifier: %v", err)
	}
	sum := sha256.Sum256([]byte(verifier))
	return verifier, crypto.Base64URLEncode(sum[:])
}

func (e *mcpOAuthTestEnv) authorizeDecision(t *testing.T, clientID, redirectURI, challenge, state, session string, approve bool) string {
	t.Helper()
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"scope":                 {"guild"},
		"resource":              {e.cfg.APIURL + "/mcp"},
	}
	resp, body := e.do(t, http.MethodGet, "/api/v1/oauth/authorize/context?"+q.Encode(), nil, "", map[string]string{
		"Authorization": "Bearer " + session,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize context status = %d body = %s", resp.StatusCode, string(body))
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("context Cache-Control = %q", resp.Header.Get("Cache-Control"))
	}
	var ctxResp struct {
		ClientName  string `json:"client_name"`
		Scope       string `json:"scope"`
		RedirectURI string `json:"redirect_uri"`
	}
	if err := json.Unmarshal(body, &ctxResp); err != nil {
		t.Fatalf("decode context %q: %v", string(body), err)
	}
	if ctxResp.ClientName == "" || ctxResp.Scope != "guild" || ctxResp.RedirectURI != redirectURI {
		t.Fatalf("authorize context = %+v", ctxResp)
	}
	payload, _ := json.Marshal(map[string]any{
		"client_id":             clientID,
		"redirect_uri":          redirectURI,
		"response_type":         "code",
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
		"scope":                 "guild",
		"state":                 state,
		"resource":              e.cfg.APIURL + "/mcp",
		"approve":               approve,
	})
	resp, body = e.do(t, http.MethodPost, "/api/v1/oauth/authorize/decision", bytes.NewReader(payload), "application/json", map[string]string{
		"Authorization": "Bearer " + session,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize decision status = %d body = %s", resp.StatusCode, string(body))
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("decision Cache-Control = %q", resp.Header.Get("Cache-Control"))
	}
	var decResp struct {
		RedirectURL string `json:"redirect_url"`
	}
	if err := json.Unmarshal(body, &decResp); err != nil {
		t.Fatalf("decode decision %q: %v", string(body), err)
	}
	if decResp.RedirectURL == "" {
		t.Fatalf("decision missing redirect_url: %s", string(body))
	}
	return decResp.RedirectURL
}

func (e *mcpOAuthTestEnv) authorizeViaSPA(t *testing.T, clientID, redirectURI, challenge, state, session string) string {
	t.Helper()
	redirect := e.authorizeDecision(t, clientID, redirectURI, challenge, state, session, true)
	loc, err := url.Parse(redirect)
	if err != nil {
		t.Fatalf("parse redirect_url: %v", err)
	}
	if loc.Query().Get("state") != state {
		t.Fatalf("state mismatch in redirect: %s", redirect)
	}
	if loc.Query().Get("iss") != e.cfg.APIURL {
		t.Fatalf("iss = %q, want %q", loc.Query().Get("iss"), e.cfg.APIURL)
	}
	code := loc.Query().Get("code")
	if !strings.HasPrefix(code, mcpOAuthCodePrefix) {
		t.Fatalf("code = %q, want %s prefix; redirect=%s", code, mcpOAuthCodePrefix, redirect)
	}
	return code
}

func (e *mcpOAuthTestEnv) issueOAuthGrant(t *testing.T, clientID, redirectURI, verifier, challenge, state string) (accessToken, refreshToken, familyID string) {
	t.Helper()
	code := e.authorizeViaSPA(t, clientID, redirectURI, challenge, state, e.session)
	status, tok := e.tokenRequest(t, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"code_verifier": {verifier},
	})
	if status != http.StatusOK {
		t.Fatalf("issue grant status = %d body = %v", status, tok)
	}
	accessToken, _ = tok["access_token"].(string)
	refreshToken, _ = tok["refresh_token"].(string)
	if accessToken == "" || refreshToken == "" {
		t.Fatalf("issue grant missing tokens: %v", tok)
	}
	if err := e.pool.QueryRow(context.Background(),
		`SELECT family_id::text FROM oauth_mcp_tokens WHERE token_hash = $1`,
		crypto.SHA256HexString(refreshToken),
	).Scan(&familyID); err != nil {
		t.Fatalf("grant family lookup: %v", err)
	}
	return accessToken, refreshToken, familyID
}

func (e *mcpOAuthTestEnv) tokenRequest(t *testing.T, form url.Values) (int, map[string]any) {
	t.Helper()
	resp, raw := e.do(t, http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", nil)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode token response %q: %v", string(raw), err)
	}
	return resp.StatusCode, out
}

func TestMCPOAuthMetadataAndDCRValidation(t *testing.T) {
	env := newMCPOAuthTestEnv(t)

	resp, raw := env.do(t, http.MethodGet, "/.well-known/oauth-authorization-server", nil, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metadata status = %d", resp.StatusCode)
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	for _, key := range []string{"authorization_endpoint", "token_endpoint", "registration_endpoint", "revocation_endpoint"} {
		v, _ := meta[key].(string)
		if !strings.HasPrefix(v, env.cfg.APIURL+"/") {
			t.Errorf("%s = %q, want APIURL prefix", key, v)
		}
	}
	grants, _ := meta["grant_types_supported"].([]any)
	if len(grants) != 2 {
		t.Errorf("grant_types_supported = %v, want authorization_code and refresh_token", grants)
	}
	for _, g := range grants {
		if g == "client_credentials" {
			t.Errorf("client_credentials must not be supported")
		}
	}
	resp, raw = env.do(t, http.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil, "", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("protected resource metadata status = %d", resp.StatusCode)
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("decode protected resource metadata: %v", err)
	}
	if meta["resource"] != env.cfg.APIURL+"/mcp" {
		t.Errorf("resource = %v", meta["resource"])
	}

	cases := []struct {
		name       string
		body       map[string]any
		wantStatus int
		wantError  string
		wantMethod string
	}{
		{"missing redirect", map[string]any{"client_name": "x"}, http.StatusBadRequest, "invalid_redirect_uri", ""},
		{"empty redirects", map[string]any{"redirect_uris": []string{}}, http.StatusBadRequest, "invalid_redirect_uri", ""},
		{"http remote", map[string]any{"redirect_uris": []string{"http://client.example/cb"}}, http.StatusBadRequest, "invalid_redirect_uri", ""},
		{"fragment", map[string]any{"redirect_uris": []string{"https://client.example/cb#frag"}}, http.StatusBadRequest, "invalid_redirect_uri", ""},
		{"relative", map[string]any{"redirect_uris": []string{"/callback"}}, http.StatusBadRequest, "invalid_redirect_uri", ""},
		{"ftp scheme", map[string]any{"redirect_uris": []string{"ftp://client.example/cb"}}, http.StatusBadRequest, "invalid_redirect_uri", ""},
		{"userinfo", map[string]any{"redirect_uris": []string{"https://alice@client.example.com/cb"}}, http.StatusBadRequest, "invalid_redirect_uri", ""},
		{"bad auth method", map[string]any{"redirect_uris": []string{"https://client.example/cb"}, "token_endpoint_auth_method": "private_key_jwt"}, http.StatusBadRequest, "invalid_client_metadata", ""},
		{"valid https default basic", map[string]any{"client_name": "Example Client", "redirect_uris": []string{"https://client.example/cb"}}, http.StatusCreated, "", "client_secret_basic"},
		{"valid public none", map[string]any{"client_name": "Public Client", "redirect_uris": []string{"https://client.example/cb"}, "token_endpoint_auth_method": "none"}, http.StatusCreated, "", "none"},
		{"valid post", map[string]any{"client_name": "Post Client", "redirect_uris": []string{"http://localhost:4000/cb"}, "token_endpoint_auth_method": "client_secret_post"}, http.StatusCreated, "", "client_secret_post"},
		{"valid loopback ipv4", map[string]any{"client_name": "Loopback v4", "redirect_uris": []string{"http://127.0.0.1:4000/cb"}, "token_endpoint_auth_method": "none"}, http.StatusCreated, "", "none"},
		{"valid loopback ipv6", map[string]any{"client_name": "Loopback v6", "redirect_uris": []string{"http://[::1]:4000/cb"}, "token_endpoint_auth_method": "none"}, http.StatusCreated, "", "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, out := env.registerClient(t, tc.body)
			if status != tc.wantStatus {
				t.Fatalf("status = %d want %d body = %v", status, tc.wantStatus, out)
			}
			if tc.wantError != "" {
				if out["error"] != tc.wantError {
					t.Errorf("error = %v, want %s", out["error"], tc.wantError)
				}
				return
			}
			if out["client_id"] == "" {
				t.Errorf("missing client_id")
			}
			if out["token_endpoint_auth_method"] != tc.wantMethod {
				t.Errorf("auth method = %v, want %s", out["token_endpoint_auth_method"], tc.wantMethod)
			}
			if tc.wantMethod == "none" {
				if _, ok := out["client_secret"]; ok {
					t.Errorf("public client must not receive client_secret")
				}
			} else if out["client_secret"] == "" {
				t.Errorf("confidential client must receive client_secret")
			}
		})
	}
}

func TestMCPOAuthRegisterRateLimit(t *testing.T) {
	env := newMCPOAuthTestEnv(t)
	for i := 0; i < 30; i++ {
		resp, _ := env.do(t, http.MethodPost, "/oauth/register", strings.NewReader(`{}`), "application/json", nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("request %d status = %d", i, resp.StatusCode)
		}
	}
	resp, raw := env.do(t, http.MethodPost, "/oauth/register", strings.NewReader(`{}`), "application/json", nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("31st status = %d body = %s", resp.StatusCode, string(raw))
	}
}

func TestMCPOAuthFlowRefreshRotateRevokeAndSettings(t *testing.T) {
	env := newMCPOAuthTestEnv(t)
	ctx := context.Background()
	redirectURI := "https://client.example/callback"
	clientID := env.registerPublicClient(t, "Example MCP Client", redirectURI)
	verifier, challenge := pkceValues(t)

	// Bad PKCE method is rejected by the SPA authorization context endpoint.
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirectURI},
		"state": {"err-state"}, "code_challenge": {challenge}, "code_challenge_method": {"plain"},
	}
	resp, body := env.do(t, http.MethodGet, "/api/v1/oauth/authorize/context?"+q.Encode(), nil, "", map[string]string{
		"Authorization": "Bearer " + env.session,
	})
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), `"error":"invalid_request"`) || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("bad PKCE context = %d cc=%q body=%s", resp.StatusCode, resp.Header.Get("Cache-Control"), string(body))
	}

	// Anonymous context and decision requests are rejected.
	resp, _ = env.do(t, http.MethodGet, "/api/v1/oauth/authorize/context?"+q.Encode(), nil, "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous context status = %d", resp.StatusCode)
	}
	resp, _ = env.do(t, http.MethodPost, "/api/v1/oauth/authorize/decision", strings.NewReader(`{}`), "application/json", nil)
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("anonymous decision status = %d cc=%q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}

	// The server does not render a consent page; the SPA fallback owns GET /oauth/authorize.
	resp, _ = env.do(t, http.MethodGet, "/oauth/authorize?"+q.Encode(), nil, "", map[string]string{
		"Authorization": "Bearer " + env.session,
	})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("SPA fallback authorize status = %d, want %d", resp.StatusCode, http.StatusServiceUnavailable)
	}
	for _, c := range resp.Cookies() {
		if c.Name == "guild_oauth_csrf" {
			t.Fatalf("old consent CSRF cookie still set")
		}
	}

	code := env.authorizeViaSPA(t, clientID, redirectURI, challenge, "state-1", env.session)
	wrongVerifier, _ := pkceValues(t)
	status, out := env.tokenRequest(t, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"code_verifier": {wrongVerifier},
	})
	if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("wrong code_verifier = %d %v", status, out)
	}
	status, tok := env.tokenRequest(t, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"code_verifier": {verifier},
	})
	if status != http.StatusOK {
		t.Fatalf("token status = %d body = %v", status, tok)
	}
	access1, _ := tok["access_token"].(string)
	refresh1, _ := tok["refresh_token"].(string)
	if !strings.HasPrefix(access1, mcpOAuthAccessPrefix) || !strings.HasPrefix(refresh1, mcpOAuthRefreshPrefix) {
		t.Fatalf("token prefixes wrong: access=%q refresh=%q", access1, refresh1)
	}
	if tok["token_type"] != "Bearer" || tok["expires_in"].(float64) != 3600 || tok["scope"] != "guild" {
		t.Fatalf("token response = %v", tok)
	}
	var hashed int
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM oauth_mcp_tokens WHERE token_hash = $1`, crypto.SHA256HexString(access1)).Scan(&hashed); err != nil || hashed != 1 {
		t.Fatalf("access token not stored hashed: count=%d err=%v", hashed, err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM oauth_mcp_tokens WHERE token_hash = $1`, access1).Scan(&hashed); err != nil || hashed != 0 {
		t.Fatalf("raw access token must not be stored: count=%d err=%v", hashed, err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT count(*) FROM oauth_mcp_codes WHERE code_hash = $1`, crypto.SHA256HexString(code)).Scan(&hashed); err != nil || hashed != 1 {
		t.Fatalf("auth code not stored hashed: count=%d err=%v", hashed, err)
	}

	// Reusing the same authorization code fails.
	status, out = env.tokenRequest(t, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI},
		"client_id": {clientID}, "code_verifier": {verifier},
	})
	if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("code reuse = %d %v", status, out)
	}

	// Refresh rotates both tokens in the same family.
	status, tok2 := env.tokenRequest(t, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {refresh1}, "client_id": {clientID},
	})
	if status != http.StatusOK {
		t.Fatalf("refresh status = %d body = %v", status, tok2)
	}
	access2, _ := tok2["access_token"].(string)
	refresh2, _ := tok2["refresh_token"].(string)
	if access2 == access1 || refresh2 == refresh1 {
		t.Fatalf("refresh token rotation did not produce fresh tokens")
	}
	var family1, family2 string
	if err := env.pool.QueryRow(ctx, `SELECT family_id::text FROM oauth_mcp_tokens WHERE token_hash = $1`, crypto.SHA256HexString(refresh1)).Scan(&family1); err != nil {
		t.Fatalf("family1: %v", err)
	}
	if err := env.pool.QueryRow(ctx, `SELECT family_id::text FROM oauth_mcp_tokens WHERE token_hash = $1`, crypto.SHA256HexString(refresh2)).Scan(&family2); err != nil {
		t.Fatalf("family2: %v", err)
	}
	if family1 != family2 {
		t.Fatalf("refresh rotated into a different family: %s vs %s", family1, family2)
	}
	// Settings API lists active clients and connection details.
	resp, raw := env.do(t, http.MethodGet, "/api/v1/mcp/server", nil, "", map[string]string{"Authorization": "Bearer " + env.session})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("settings GET status = %d body = %s", resp.StatusCode, string(raw))
	}
	var info struct {
		EndpointURL string `json:"endpoint_url"`
		OAuthIssuer string `json:"oauth_issuer"`
		Scope       string `json:"scope"`
		Clients     []struct {
			ID         string `json:"id"`
			ClientName string `json:"client_name"`
			CreatedAt  string `json:"created_at"`
			LastUsedAt string `json:"last_used_at"`
		} `json:"clients"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("decode settings: %v", err)
	}
	if info.EndpointURL != env.cfg.APIURL+"/mcp" || info.OAuthIssuer != env.cfg.APIURL || info.Scope != "guild" {
		t.Fatalf("settings metadata = %+v", info)
	}
	if len(info.Clients) != 1 || info.Clients[0].ID != clientID || info.Clients[0].ClientName != "Example MCP Client" || info.Clients[0].LastUsedAt == "" {
		t.Fatalf("settings clients = %+v", info.Clients)
	}

	// Revoking an access token revokes every token in the family.
	resp, raw = env.do(t, http.MethodPost, "/oauth/revoke", strings.NewReader(url.Values{
		"token": {access2}, "client_id": {clientID},
	}.Encode()), "application/x-www-form-urlencoded", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status = %d body = %s", resp.StatusCode, string(raw))
	}
	var activeTokens int
	if err := env.pool.QueryRow(ctx,
		`SELECT count(*) FROM oauth_mcp_tokens WHERE family_id = $1::uuid AND revoked_at IS NULL`, family1,
	).Scan(&activeTokens); err != nil || activeTokens != 0 {
		t.Fatalf("active tokens after family revoke = %d err=%v", activeTokens, err)
	}
	status, out = env.tokenRequest(t, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {refresh2}, "client_id": {clientID},
	})
	if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("refresh after revoke = %d %v", status, out)
	}
	resp, raw = env.do(t, http.MethodGet, "/api/v1/mcp/server", nil, "", map[string]string{"Authorization": "Bearer " + env.session})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("settings GET after revoke status = %d body = %s", resp.StatusCode, string(raw))
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		t.Fatalf("decode settings after revoke: %v", err)
	}
	if len(info.Clients) != 0 {
		t.Fatalf("revoked client still listed: %+v", info.Clients)
	}

	// A new grant is deleted from settings with 204 and stops refreshing.
	code = env.authorizeViaSPA(t, clientID, redirectURI, challenge, "state-2", env.session)
	status, tok = env.tokenRequest(t, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI},
		"client_id": {clientID}, "code_verifier": {verifier},
	})
	if status != http.StatusOK {
		t.Fatalf("second token status = %d body = %v", status, tok)
	}
	refresh3 := tok["refresh_token"].(string)
	resp, _ = env.do(t, http.MethodDelete, "/api/v1/mcp/server/clients/"+url.PathEscape(clientID), nil, "", map[string]string{
		"Authorization": "Bearer " + env.session,
	})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete client status = %d", resp.StatusCode)
	}
	status, out = env.tokenRequest(t, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {refresh3}, "client_id": {clientID},
	})
	if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("refresh after client delete = %d %v", status, out)
	}
}

func TestMCPOAuthConfidentialClientAuth(t *testing.T) {
	env := newMCPOAuthTestEnv(t)
	redirectURI := "https://client.example/callback"
	verifier, challenge := pkceValues(t)
	for _, method := range []string{"client_secret_basic", "client_secret_post"} {
		t.Run(method, func(t *testing.T) {
			status, reg := env.registerClient(t, map[string]any{
				"client_name":                "Confidential " + method,
				"redirect_uris":              []string{redirectURI},
				"token_endpoint_auth_method": method,
			})
			if status != http.StatusCreated {
				t.Fatalf("register status = %d body = %v", status, reg)
			}
			clientID := reg["client_id"].(string)
			clientSecret := reg["client_secret"].(string)
			code := env.authorizeViaSPA(t, clientID, redirectURI, challenge, "state-"+method, env.session)
			form := url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"redirect_uri":  {redirectURI},
				"code_verifier": {verifier},
			}
			headers := map[string]string{}
			if method == "client_secret_basic" {
				headers["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(clientID+":"+clientSecret))
			} else {
				form.Set("client_id", clientID)
				form.Set("client_secret", clientSecret)
			}
			resp, raw := env.do(t, http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()), "application/x-www-form-urlencoded", headers)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("token status = %d body = %s", resp.StatusCode, string(raw))
			}
			var out map[string]any
			if err := json.Unmarshal(raw, &out); err != nil || out["refresh_token"] == "" {
				t.Fatalf("token response = %s err=%v", string(raw), err)
			}

			// Wrong secret is rejected.
			refresh := out["refresh_token"].(string)
			badForm := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}
			badHeaders := map[string]string{}
			if method == "client_secret_basic" {
				badHeaders["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(clientID+":wrong-secret"))
			} else {
				badForm.Set("client_id", clientID)
				badForm.Set("client_secret", "wrong-secret")
			}
			resp, raw = env.do(t, http.MethodPost, "/oauth/token", strings.NewReader(badForm.Encode()), "application/x-www-form-urlencoded", badHeaders)
			var errOut map[string]any
			if err := json.Unmarshal(raw, &errOut); err != nil || resp.StatusCode != http.StatusUnauthorized || errOut["error"] != "invalid_client" {
				t.Fatalf("bad secret response = %d %s", resp.StatusCode, string(raw))
			}
		})
	}
}

func mustRead(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return raw
}

func TestMCPOAuthRejectsBumpedAuthGeneration(t *testing.T) {
	env := newMCPOAuthTestEnv(t)
	ctx := context.Background()
	redirectURI := "https://client.example/callback"
	clientID := env.registerPublicClient(t, "Generation Client", redirectURI)
	verifier, challenge := pkceValues(t)

	// Bumping the generation between code issue and exchange rejects the code.
	code := env.authorizeViaSPA(t, clientID, redirectURI, challenge, "state-code", env.session)
	if _, err := env.pool.Exec(ctx, `UPDATE users SET auth_generation = auth_generation + 1 WHERE id = $1::uuid`, env.userID); err != nil {
		t.Fatalf("bump generation: %v", err)
	}
	status, out := env.tokenRequest(t, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI},
		"client_id": {clientID}, "code_verifier": {verifier},
	})
	if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("code exchange after auth_generation bump = %d %v", status, out)
	}

	// New session at the new generation can grant, then a second bump rejects refresh.
	authStore := auth.NewStore(env.pool)
	u, err := authStore.GetUser(ctx, env.userID)
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	session2, err := authStore.CreateSessionForCredential(ctx, env.userID, u.AuthGeneration)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	code = env.authorizeViaSPA(t, clientID, redirectURI, challenge, "state-refresh", session2)
	status, tok := env.tokenRequest(t, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirectURI},
		"client_id": {clientID}, "code_verifier": {verifier},
	})
	if status != http.StatusOK {
		t.Fatalf("code exchange status = %d body = %v", status, tok)
	}
	refresh := tok["refresh_token"].(string)
	if _, err := env.pool.Exec(ctx, `UPDATE users SET auth_generation = auth_generation + 1 WHERE id = $1::uuid`, env.userID); err != nil {
		t.Fatalf("bump generation again: %v", err)
	}
	status, out = env.tokenRequest(t, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID},
	})
	if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Fatalf("refresh after auth_generation bump = %d %v", status, out)
	}
}

func parseServedSkillFile(t *testing.T, raw []byte) (map[string]any, string) {
	t.Helper()
	text := string(raw)
	if !strings.HasPrefix(text, "---\n") {
		t.Fatalf("served SKILL.md missing frontmatter opener: %q", text)
	}
	rest := text[len("---\n"):]
	idx := strings.Index(rest, "\n---\n")
	if idx < 0 {
		t.Fatalf("served SKILL.md missing frontmatter closer: %q", text)
	}
	var fm map[string]any
	if err := yaml.Unmarshal([]byte(rest[:idx]), &fm); err != nil {
		t.Fatalf("parse served SKILL.md frontmatter: %v", err)
	}
	return fm, rest[idx+len("\n---\n"):]
}

func TestMCPOAuthAuthorizeContextAndDecision(t *testing.T) {
	env := newMCPOAuthTestEnv(t)
	ctx := context.Background()
	redirectURI := "https://client.example/callback?existing=1"
	clientID := env.registerPublicClient(t, "Consent Client", redirectURI)
	verifier, challenge := pkceValues(t)
	valid := url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"consent-state"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"scope":                 {"guild"},
	}
	authHeaders := map[string]string{"Authorization": "Bearer " + env.session}

	resp, _ := env.do(t, http.MethodGet, "/api/v1/oauth/authorize/context?"+valid.Encode(), nil, "", nil)
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("anonymous context = %d cc=%q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	resp, _ = env.do(t, http.MethodPost, "/api/v1/oauth/authorize/decision", strings.NewReader(`{}`), "application/json", nil)
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("anonymous decision = %d cc=%q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}

	invalidCases := []struct {
		name      string
		wantError string
		mutate    func(url.Values)
	}{
		{"unknown client", "", func(q url.Values) { q.Set("client_id", "mcp_missing") }},
		{"wrong redirect", "", func(q url.Values) { q.Set("redirect_uri", "https://client.example/other") }},
		{"wrong response type", "", func(q url.Values) { q.Set("response_type", "token") }},
		{"wrong challenge method", "", func(q url.Values) { q.Set("code_challenge_method", "plain") }},
		{"missing challenge", "", func(q url.Values) { q.Del("code_challenge") }},
		{"malformed challenge", "", func(q url.Values) { q.Set("code_challenge", "not-base64!") }},
		{"short challenge digest", "", func(q url.Values) { q.Set("code_challenge", crypto.Base64URLEncode([]byte("short"))) }},
		{"wrong scope", "", func(q url.Values) { q.Set("scope", "other") }},
		{"wrong resource", "invalid_target", func(q url.Values) { q.Set("resource", env.cfg.APIURL+"/other") }},
		{"empty resource", "invalid_target", func(q url.Values) { q.Set("resource", "") }},
		{"space resource", "invalid_target", func(q url.Values) { q.Set("resource", " ") }},
		{"padded resource", "invalid_target", func(q url.Values) { q.Set("resource", " "+env.cfg.APIURL+"/mcp") }},
		{"trailing slash resource", "invalid_target", func(q url.Values) { q.Set("resource", env.cfg.APIURL+"/mcp/") }},
	}
	for _, tc := range invalidCases {
		t.Run("context/"+tc.name, func(t *testing.T) {
			q := url.Values{}
			for k, vals := range valid {
				q[k] = append([]string(nil), vals...)
			}
			tc.mutate(q)
			resp, body := env.do(t, http.MethodGet, "/api/v1/oauth/authorize/context?"+q.Encode(), nil, "", authHeaders)
			if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d cc=%q body=%s", resp.StatusCode, resp.Header.Get("Cache-Control"), string(body))
			}
			var out map[string]string
			if err := json.Unmarshal(body, &out); err != nil || out["error"] == "" || out["error_description"] == "" {
				t.Fatalf("error body = %s err=%v", string(body), err)
			}
			if tc.wantError != "" && out["error"] != tc.wantError {
				t.Fatalf("error = %q, want %q", out["error"], tc.wantError)
			}
		})
	}

	// Valid context accepts absent or matching resource and empty scope defaults to guild.
	for _, tc := range []struct {
		name   string
		mutate func(url.Values)
	}{
		{"resource match", func(q url.Values) { q.Set("resource", env.cfg.APIURL+"/mcp") }},
		{"scope default", func(q url.Values) { q.Del("scope") }},
	} {
		t.Run("context/"+tc.name, func(t *testing.T) {
			q := url.Values{}
			for k, vals := range valid {
				q[k] = append([]string(nil), vals...)
			}
			tc.mutate(q)
			resp, body := env.do(t, http.MethodGet, "/api/v1/oauth/authorize/context?"+q.Encode(), nil, "", authHeaders)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, string(body))
			}
			var out struct {
				ClientName  string `json:"client_name"`
				Scope       string `json:"scope"`
				RedirectURI string `json:"redirect_uri"`
			}
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatalf("decode context: %v", err)
			}
			if out.ClientName != "Consent Client" || out.Scope != "guild" || out.RedirectURI != redirectURI {
				t.Fatalf("context = %+v", out)
			}
		})
	}

	// Decision validates the same request fields.
	badPayload, _ := json.Marshal(map[string]any{
		"client_id": clientID, "redirect_uri": "https://client.example/other", "response_type": "code",
		"code_challenge": challenge, "code_challenge_method": "S256", "scope": "guild", "state": "bad", "approve": true,
	})
	resp, body := env.do(t, http.MethodPost, "/api/v1/oauth/authorize/decision", bytes.NewReader(badPayload), "application/json", authHeaders)
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("invalid decision = %d cc=%q body=%s", resp.StatusCode, resp.Header.Get("Cache-Control"), string(body))
	}
	badResourcePayload, _ := json.Marshal(map[string]any{
		"client_id": clientID, "redirect_uri": redirectURI, "response_type": "code",
		"code_challenge": challenge, "code_challenge_method": "S256", "scope": "guild",
		"state": "bad-resource", "resource": env.cfg.APIURL + "/other", "approve": true,
	})
	resp, body = env.do(t, http.MethodPost, "/api/v1/oauth/authorize/decision", bytes.NewReader(badResourcePayload), "application/json", authHeaders)
	var badResourceOut map[string]string
	if err := json.Unmarshal(body, &badResourceOut); err != nil || resp.StatusCode != http.StatusBadRequest ||
		badResourceOut["error"] != "invalid_target" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("invalid decision resource = %d cc=%q body=%s err=%v", resp.StatusCode, resp.Header.Get("Cache-Control"), string(body), err)
	}
	// A decision without resource is also valid.
	absentResourcePayload, _ := json.Marshal(map[string]any{
		"client_id": clientID, "redirect_uri": redirectURI, "response_type": "code",
		"code_challenge": challenge, "code_challenge_method": "S256", "scope": "guild",
		"state": "absent-resource", "approve": false,
	})
	resp, body = env.do(t, http.MethodPost, "/api/v1/oauth/authorize/decision", bytes.NewReader(absentResourcePayload), "application/json", authHeaders)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("absent resource decision = %d cc=%q body=%s", resp.StatusCode, resp.Header.Get("Cache-Control"), string(body))
	}
	var absentOut struct {
		RedirectURL string `json:"redirect_url"`
	}
	if err := json.Unmarshal(body, &absentOut); err != nil {
		t.Fatalf("decode absent resource decision: %v", err)
	}
	absentLoc, err := url.Parse(absentOut.RedirectURL)
	if err != nil || absentLoc.Query().Get("error") != "access_denied" || absentLoc.Query().Get("state") != "absent-resource" {
		t.Fatalf("absent resource redirect = %q err=%v", absentOut.RedirectURL, err)
	}

	// Denying returns an access_denied redirect with state and iss.
	denyURL := env.authorizeDecision(t, clientID, redirectURI, challenge, "deny-state", env.session, false)
	denyLoc, err := url.Parse(denyURL)
	if err != nil {
		t.Fatalf("parse deny redirect: %v", err)
	}
	if denyLoc.Query().Get("error") != "access_denied" || denyLoc.Query().Get("state") != "deny-state" ||
		denyLoc.Query().Get("iss") != env.cfg.APIURL || denyLoc.Query().Get("existing") != "1" || denyLoc.Query().Get("code") != "" {
		t.Fatalf("deny redirect = %s", denyURL)
	}

	// Approval by a signed-in Member stores the code for that Member.
	bobID := crypto.UUIDv7()
	if _, err := env.pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, display_name, password_hash, role)
		 VALUES ($1, $2, 'bob@example.com', 'Bob Example', '', 'member')`,
		bobID, env.orgID,
	); err != nil {
		t.Fatalf("insert bob: %v", err)
	}
	authStore := auth.NewStore(env.pool)
	bob, err := authStore.GetUser(ctx, bobID)
	if err != nil {
		t.Fatalf("get bob: %v", err)
	}
	bobSession, err := authStore.CreateSessionForCredential(ctx, bobID, bob.AuthGeneration)
	if err != nil {
		t.Fatalf("create bob session: %v", err)
	}
	redirectURL := env.authorizeDecision(t, clientID, redirectURI, challenge, "bob-state", bobSession, true)
	loc, err := url.Parse(redirectURL)
	if err != nil {
		t.Fatalf("parse approve redirect: %v", err)
	}
	if loc.Query().Get("state") != "bob-state" || loc.Query().Get("iss") != env.cfg.APIURL || loc.Query().Get("existing") != "1" {
		t.Fatalf("approve redirect = %s", redirectURL)
	}
	code := loc.Query().Get("code")
	if !strings.HasPrefix(code, mcpOAuthCodePrefix) {
		t.Fatalf("code = %q", code)
	}
	var dbClientID, dbOrgID, dbUserID, dbRedirect, dbChallenge string
	var dbAuthGen int
	if err := env.pool.QueryRow(ctx,
		`SELECT client_id, org_id::text, user_id::text, redirect_uri, code_challenge, auth_generation
		 FROM oauth_mcp_codes WHERE code_hash = $1`,
		crypto.SHA256HexString(code),
	).Scan(&dbClientID, &dbOrgID, &dbUserID, &dbRedirect, &dbChallenge, &dbAuthGen); err != nil {
		t.Fatalf("code row: %v", err)
	}
	if dbClientID != clientID || dbOrgID != env.orgID || dbUserID != bobID ||
		dbRedirect != redirectURI || dbChallenge != challenge || dbAuthGen != int(bob.AuthGeneration) {
		t.Fatalf("code row mismatch client=%s org=%s user=%s redirect=%s challenge=%s gen=%d",
			dbClientID, dbOrgID, dbUserID, dbRedirect, dbChallenge, dbAuthGen)
	}
	status, tok := env.tokenRequest(t, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"code_verifier": {verifier},
	})
	if status != http.StatusOK {
		t.Fatalf("bob token exchange = %d %v", status, tok)
	}
	var tokenUserID string
	if err := env.pool.QueryRow(ctx,
		`SELECT user_id::text FROM oauth_mcp_tokens WHERE token_hash = $1`,
		crypto.SHA256HexString(tok["access_token"].(string)),
	).Scan(&tokenUserID); err != nil || tokenUserID != bobID {
		t.Fatalf("token user = %q err=%v, want bob %q", tokenUserID, err, bobID)
	}
	// The grant belongs to Bob, not Alice.
	resp, body = env.do(t, http.MethodGet, "/api/v1/mcp/server", nil, "", authHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("alice settings = %d %s", resp.StatusCode, string(body))
	}
	var aliceInfo struct {
		Clients []map[string]any `json:"clients"`
	}
	_ = json.Unmarshal(body, &aliceInfo)
	if len(aliceInfo.Clients) != 0 {
		t.Fatalf("bob grant listed for alice: %+v", aliceInfo.Clients)
	}
	resp, body = env.do(t, http.MethodGet, "/api/v1/mcp/server", nil, "", map[string]string{"Authorization": "Bearer " + bobSession})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bob settings = %d %s", resp.StatusCode, string(body))
	}
	var bobInfo struct {
		Clients []struct {
			ID string `json:"id"`
		} `json:"clients"`
	}
	_ = json.Unmarshal(body, &bobInfo)
	if len(bobInfo.Clients) != 1 || bobInfo.Clients[0].ID != clientID {
		t.Fatalf("bob settings clients = %+v", bobInfo.Clients)
	}
}

func TestMCPOAuthClientNameTruncatesOnRuneBoundary(t *testing.T) {
	env := newMCPOAuthTestEnv(t)
	redirectURI := "https://client.example/callback"
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"two-byte rune boundary", strings.Repeat("é", 150), strings.Repeat("é", 100)},
		{"three-byte rune boundary", strings.Repeat("界", 70), strings.Repeat("界", 66)},
		{"ascii boundary", strings.Repeat("a", 250), strings.Repeat("a", 200)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, out := env.registerClient(t, map[string]any{
				"client_name":                tc.input,
				"redirect_uris":              []string{redirectURI},
				"token_endpoint_auth_method": "none",
			})
			if status != http.StatusCreated {
				t.Fatalf("register status = %d body = %v", status, out)
			}
			got, _ := out["client_name"].(string)
			if !utf8.ValidString(got) || len(got) > 200 || got != tc.want {
				t.Fatalf("client_name = %q (len=%d valid=%v), want %q", got, len(got), utf8.ValidString(got), tc.want)
			}
		})
	}
}

func TestMCPOAuthRefreshReplayRevokesFamily(t *testing.T) {
	env := newMCPOAuthTestEnv(t)
	ctx := context.Background()
	redirectURI := "https://client.example/callback"
	clientID := env.registerPublicClient(t, "Replay Client", redirectURI)
	verifier, challenge := pkceValues(t)
	activeInFamily := func(familyID string) int {
		t.Helper()
		var n int
		if err := env.pool.QueryRow(ctx,
			`SELECT count(*) FROM oauth_mcp_tokens WHERE family_id = $1::uuid AND revoked_at IS NULL`, familyID,
		).Scan(&n); err != nil {
			t.Fatalf("count active tokens: %v", err)
		}
		return n
	}
	refreshRequest := func(refresh string) (int, map[string]any) {
		t.Helper()
		return env.tokenRequest(t, url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID},
		})
	}

	t.Run("rotated refresh replay", func(t *testing.T) {
		_, refresh1, familyID := env.issueOAuthGrant(t, clientID, redirectURI, verifier, challenge, "replay-rotated-1")
		status, tok2 := refreshRequest(refresh1)
		if status != http.StatusOK {
			t.Fatalf("initial refresh = %d %v", status, tok2)
		}
		if activeInFamily(familyID) == 0 {
			t.Fatalf("family has no active tokens before replay")
		}
		status, out := refreshRequest(refresh1)
		if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("rotated replay = %d %v", status, out)
		}
		if n := activeInFamily(familyID); n != 0 {
			t.Fatalf("active tokens after replay = %d, want 0", n)
		}
		status, out = refreshRequest(tok2["refresh_token"].(string))
		if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("rotated successor after replay = %d %v", status, out)
		}
	})

	t.Run("revoked refresh replay", func(t *testing.T) {
		_, refresh, familyID := env.issueOAuthGrant(t, clientID, redirectURI, verifier, challenge, "replay-revoked")
		resp, body := env.do(t, http.MethodPost, "/oauth/revoke", strings.NewReader(url.Values{
			"token": {refresh}, "client_id": {clientID},
		}.Encode()), "application/x-www-form-urlencoded", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("revoke = %d %s", resp.StatusCode, string(body))
		}
		status, out := refreshRequest(refresh)
		if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("revoked replay = %d %v", status, out)
		}
		if n := activeInFamily(familyID); n != 0 {
			t.Fatalf("active tokens after revoked replay = %d, want 0", n)
		}
	})

	t.Run("expired refresh replay", func(t *testing.T) {
		_, refresh, familyID := env.issueOAuthGrant(t, clientID, redirectURI, verifier, challenge, "replay-expired")
		if activeInFamily(familyID) == 0 {
			t.Fatalf("family has no active tokens before expiry")
		}
		if _, err := env.pool.Exec(ctx,
			`UPDATE oauth_mcp_tokens SET expires_at = now() - interval '1 minute' WHERE token_hash = $1`,
			crypto.SHA256HexString(refresh),
		); err != nil {
			t.Fatalf("expire refresh token: %v", err)
		}
		status, out := refreshRequest(refresh)
		if status != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Fatalf("expired replay = %d %v", status, out)
		}
		if n := activeInFamily(familyID); n != 0 {
			t.Fatalf("active tokens after expired replay = %d, want 0", n)
		}
	})
}

func TestMCPOAuthSettingsLastUsedAndAuthGeneration(t *testing.T) {
	env := newMCPOAuthTestEnv(t)
	ctx := context.Background()
	redirectURI := "https://client.example/callback"
	clientID := env.registerPublicClient(t, "Settings Client", redirectURI)
	verifier, challenge := pkceValues(t)
	_, _, familyID := env.issueOAuthGrant(t, clientID, redirectURI, verifier, challenge, "settings-state")
	settings := func(session string) []struct {
		ID         string `json:"id"`
		ClientName string `json:"client_name"`
		CreatedAt  string `json:"created_at"`
		LastUsedAt string `json:"last_used_at"`
	} {
		t.Helper()
		resp, body := env.do(t, http.MethodGet, "/api/v1/mcp/server", nil, "", map[string]string{"Authorization": "Bearer " + session})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("settings status = %d body = %s", resp.StatusCode, string(body))
		}
		var out struct {
			Clients []struct {
				ID         string `json:"id"`
				ClientName string `json:"client_name"`
				CreatedAt  string `json:"created_at"`
				LastUsedAt string `json:"last_used_at"`
			} `json:"clients"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode settings: %v", err)
		}
		return out.Clients
	}

	if _, err := env.pool.Exec(ctx,
		`UPDATE oauth_mcp_tokens SET created_at = '2029-05-06 07:08:09.123+00', last_used_at = NULL WHERE family_id = $1::uuid`,
		familyID,
	); err != nil {
		t.Fatalf("set token timestamps: %v", err)
	}
	clients := settings(env.session)
	if len(clients) != 1 || clients[0].LastUsedAt != "2029-05-06T07:08:09.123Z" {
		t.Fatalf("settings fallback last_used_at = %+v", clients)
	}
	if _, err := env.pool.Exec(ctx,
		`UPDATE oauth_mcp_tokens SET last_used_at = '2029-12-31 23:59:59.000+00' WHERE family_id = $1::uuid AND kind = 'access'`,
		familyID,
	); err != nil {
		t.Fatalf("set access last_used_at: %v", err)
	}
	if _, err := env.pool.Exec(ctx,
		`UPDATE oauth_mcp_tokens SET last_used_at = '2030-01-02 03:04:05.123+00' WHERE family_id = $1::uuid AND kind = 'refresh'`,
		familyID,
	); err != nil {
		t.Fatalf("set refresh last_used_at: %v", err)
	}
	clients = settings(env.session)
	if len(clients) != 1 || clients[0].LastUsedAt != "2030-01-02T03:04:05.123Z" {
		t.Fatalf("settings max last_used_at = %+v", clients)
	}

	if _, err := env.pool.Exec(ctx,
		`UPDATE oauth_mcp_tokens SET expires_at = now() - interval '1 minute' WHERE family_id = $1::uuid`,
		familyID,
	); err != nil {
		t.Fatalf("expire tokens: %v", err)
	}
	if clients := settings(env.session); len(clients) != 0 {
		t.Fatalf("expired grants still listed: %+v", clients)
	}
	if _, err := env.pool.Exec(ctx,
		`UPDATE oauth_mcp_tokens SET expires_at = now() + interval '1 hour' WHERE family_id = $1::uuid`,
		familyID,
	); err != nil {
		t.Fatalf("restore tokens: %v", err)
	}
	clients = settings(env.session)
	if len(clients) != 1 || clients[0].LastUsedAt != "2030-01-02T03:04:05.123Z" {
		t.Fatalf("restored grant = %+v", clients)
	}

	if _, err := env.pool.Exec(ctx, `UPDATE users SET auth_generation = auth_generation + 1 WHERE id = $1::uuid`, env.userID); err != nil {
		t.Fatalf("bump generation: %v", err)
	}
	authStore := auth.NewStore(env.pool)
	u, err := authStore.GetUser(ctx, env.userID)
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	session, err := authStore.CreateSessionForCredential(ctx, env.userID, u.AuthGeneration)
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if clients := settings(session); len(clients) != 0 {
		t.Fatalf("old generation grants still listed: %+v", clients)
	}
}

func TestOAuthIPLimiterEvictsExpiredEntries(t *testing.T) {
	l := newOAuthIPLimiter()
	now := time.Now()
	l.hits["expired"] = oauthLimitEntry{count: 1, reset: now.Add(-time.Second)}
	l.hits["live"] = oauthLimitEntry{count: 1, reset: now.Add(time.Minute)}
	if !l.allow("new", now) {
		t.Fatalf("new key should be allowed")
	}
	if _, ok := l.hits["expired"]; ok {
		t.Fatalf("expired entry was not evicted below cleanup threshold")
	}
	if _, ok := l.hits["live"]; !ok {
		t.Fatalf("live entry was evicted")
	}
}

func TestOAuthIPLimiterBoundsMap(t *testing.T) {
	l := newOAuthIPLimiter()
	l.maxEntries = 3
	now := time.Now()
	for i := 0; i < 10; i++ {
		if !l.allow(fmt.Sprintf("ip-%d", i), now.Add(time.Duration(i)*time.Millisecond)) {
			t.Fatalf("allow ip-%d failed", i)
		}
	}
	if len(l.hits) != 3 {
		t.Fatalf("limiter map size = %d, want 3", len(l.hits))
	}
	for i := 7; i <= 9; i++ {
		if _, ok := l.hits[fmt.Sprintf("ip-%d", i)]; !ok {
			t.Fatalf("expected newest key ip-%d to remain", i)
		}
	}
	if _, ok := l.hits["ip-6"]; ok {
		t.Fatalf("oldest key ip-6 was not evicted")
	}
}

func TestOAuthClientIPUsesTrustedProxyHeaders(t *testing.T) {
	h := &mcpOAuthHandler{}
	cases := []struct {
		name, remote, xff, xri, want string
	}{
		{"trusted proxy xff", "10.0.0.2:1234", "203.0.113.5, 10.0.0.1", "", "203.0.113.5"},
		{"trusted proxy ignores spoofed prefix", "10.0.0.2:1234", "198.51.100.9, 203.0.113.5", "", "203.0.113.5"},
		{"trusted proxy skips private hops", "10.0.0.2:1234", "198.51.100.9, 203.0.113.5, 10.0.0.1, 172.16.0.2", "", "203.0.113.5"},
		{"trusted proxy x-real-ip", "127.0.0.1:1234", "", "198.51.100.7", "198.51.100.7"},
		{"public remote ignores spoofed headers", "203.0.113.5:1234", "198.51.100.9", "198.51.100.10", "203.0.113.5"},
		{"malformed xff falls back", "10.0.0.2:1234", "unknown", "", "10.0.0.2"},
		{"ipv6 proxy", "[fd00::1]:443", "2001:db8::9, fd00::2", "", "2001:db8::9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://guild.example.test/oauth/register", nil)
			req.RemoteAddr = tc.remote
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			if tc.xri != "" {
				req.Header.Set("X-Real-IP", tc.xri)
			}
			if got := h.clientIP(req); got != tc.want {
				t.Fatalf("clientIP = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolvePublicAPIKeyCallerPassesGuildMCPTokens(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{"bearer", map[string]string{"Authorization": "Bearer gmo_example-token"}},
		{"x-api-key", map[string]string{"x-api-key": "gmo_example-token"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://guild.example.test/mcp", nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			caller, handled := resolvePublicAPIKeyCaller(rec, req, nil)
			if handled || caller != nil {
				t.Fatalf("handled=%v caller=%+v, want gateway passthrough", handled, caller)
			}
			for k, v := range tc.headers {
				if req.Header.Get(k) != v {
					t.Fatalf("header %s changed to %q", k, req.Header.Get(k))
				}
			}
			if rec.Body.Len() != 0 || rec.Code != http.StatusOK {
				t.Fatalf("unexpected response write: code=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
	// A non-gmo x-api-key still goes through API key validation.
	req := httptest.NewRequest(http.MethodPost, "http://guild.example.test/mcp", nil)
	req.Header.Set("x-api-key", "gk_missing")
	rec := httptest.NewRecorder()
	caller, handled := resolvePublicAPIKeyCaller(rec, req, nil)
	if !handled || caller != nil || rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-gmo x-api-key handled=%v caller=%+v code=%d", handled, caller, rec.Code)
	}
}

type fakeMCPSkillsSource struct {
	items []skills.PublishedSkill
	files map[string][]byte
}

func (f *fakeMCPSkillsSource) ListPublishedSkills(context.Context, string, string) ([]skills.PublishedSkill, error) {
	return f.items, nil
}

func (f *fakeMCPSkillsSource) ReadPublishedSkillFile(_ context.Context, _, _, slug, path string) ([]byte, string, error) {
	data, ok := f.files[slug+"/"+path]
	if !ok {
		return nil, "", &skills.APIError{Status: http.StatusNotFound, Code: "not_found", Message: "no such skill file"}
	}
	return data, "text/markdown", nil
}

func TestInternalMCPSkillsWithFakeStore(t *testing.T) {
	fake := &fakeMCPSkillsSource{
		items: []skills.PublishedSkill{{
			Slug: "fake-skill", Name: "fake-skill", Description: "Fake skill",
			Frontmatter: map[string]any{"name": "fake-skill", "description": "Fake skill"},
			Files:       []skills.PublishedSkillFile{{Path: "SKILL.md", Digest: "sha256:abc", Size: 4}},
		}},
		files: map[string][]byte{"fake-skill/SKILL.md": []byte("# Fake")},
	}
	h := newMCPInternalHandler("secret-key", nil, fake, func(r *http.Request) (*mcptools.ActorIdentity, bool) {
		if r.Header.Get("X-Guild-User-ID") == "user-1" {
			return &mcptools.ActorIdentity{OrgID: "org-1", UserID: "user-1", External: true}, true
		}
		return nil, false
	}, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/internal/mcp/skills", nil)
	req.Header.Set("X-Guild-Internal-Key", "secret-key")
	req.Header.Set("X-Guild-User-ID", "user-1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("skills request: %v", err)
	}
	raw := mustRead(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"slug":"fake-skill"`) {
		t.Fatalf("skills response = %d %s", resp.StatusCode, string(raw))
	}

	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/internal/mcp/skills/file?slug=fake-skill&path=SKILL.md", nil)
	req.Header.Set("X-Guild-Internal-Key", "secret-key")
	req.Header.Set("X-Guild-User-ID", "user-1")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("file request: %v", err)
	}
	raw = mustRead(t, resp)
	if resp.StatusCode != http.StatusOK || string(raw) != "# Fake" || resp.Header.Get("Content-Type") != "text/markdown" {
		t.Fatalf("file response = %d %q ct=%s", resp.StatusCode, string(raw), resp.Header.Get("Content-Type"))
	}

	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/internal/mcp/skills", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("unauthorized request: %v", err)
	}
	_ = mustRead(t, resp)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing key status = %d", resp.StatusCode)
	}
}

func TestInternalMCPRoutesIdentityToolsAndSkills(t *testing.T) {
	env := newMCPOAuthTestEnv(t)
	ctx := context.Background()
	base := env.srv.URL
	key := env.cfg.InternalKey

	postRPC := func(body string, headers map[string]string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodPost, base+"/internal/mcp/guild-tools", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("guild-tools request: %v", err)
		}
		return resp, mustRead(t, resp)
	}
	identityHeaders := map[string]string{
		"X-Guild-Internal-Key": key,
		"X-Guild-Org-ID":       env.orgID,
		"X-Guild-User-ID":      env.userID,
		"X-Guild-User-Email":   "alice@example.com",
		"X-Guild-User-Role":    "member",
	}

	resp, _ := postRPC(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, identityHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid tools/list status = %d", resp.StatusCode)
	}

	// Auth and identity failures.
	for _, tc := range []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"missing key", map[string]string{"X-Guild-Org-ID": env.orgID, "X-Guild-User-ID": env.userID}, http.StatusUnauthorized},
		{"wrong key", map[string]string{"X-Guild-Internal-Key": "wrong", "X-Guild-Org-ID": env.orgID, "X-Guild-User-ID": env.userID}, http.StatusUnauthorized},
		{"missing identity", map[string]string{"X-Guild-Internal-Key": key}, http.StatusUnauthorized},
		{"unknown user", map[string]string{"X-Guild-Internal-Key": key, "X-Guild-Org-ID": env.orgID, "X-Guild-User-ID": crypto.UUIDv7()}, http.StatusUnauthorized},
		{"wrong org", map[string]string{"X-Guild-Internal-Key": key, "X-Guild-Org-ID": crypto.UUIDv7(), "X-Guild-User-ID": env.userID}, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, _ := postRPC(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, tc.headers)
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d want %d", resp.StatusCode, tc.want)
			}
		})
	}

	// External tool list is the fixed read-only set.
	resp, raw := postRPC(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, identityHeaders)
	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	names := map[string]bool{}
	for _, tool := range listResp.Result.Tools {
		names[tool.Name] = true
	}
	for _, want := range []string{
		"thread_history", "thread_search", "recent_threads", "spaces_list", "spaces_search",
		"space_list_documents", "space_read_document", "app_list", "app_get", "app_call_function",
		"skill_search", "skill_read", "list_routines",
	} {
		if !names[want] {
			t.Errorf("external tools/list missing %s", want)
		}
	}
	for _, forbidden := range []string{"app_publish", "skill_publish", "create_routine", "space_create_document"} {
		if names[forbidden] {
			t.Errorf("external tools/list includes %s", forbidden)
		}
	}

	// Excluded tool call is refused; allowed call runs.
	resp, raw = postRPC(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"app_publish","arguments":{}}}`, identityHeaders)
	var errResp struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &errResp); err != nil || errResp.Error == nil || errResp.Error.Code != -32602 {
		t.Fatalf("excluded tool call = %s err=%v", string(raw), err)
	}
	resp, raw = postRPC(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_routines","arguments":{}}}`, identityHeaders)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), `"error"`) {
		t.Fatalf("allowed list_routines call = %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = postRPC(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"thread_search","arguments":{"query":"deploy"}}}`, identityHeaders)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(raw), `"error"`) {
		t.Fatalf("allowed thread_search call = %d %s", resp.StatusCode, string(raw))
	}
	resp, raw = postRPC(`{"jsonrpc":"2.0","id":5,"method":"initialize"}`, identityHeaders)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `-32601`) {
		t.Fatalf("initialize on internal route = %d %s", resp.StatusCode, string(raw))
	}

	// Publish a Skill and verify the internal skills list/file endpoints and read stats.
	bodyMD := "---\nname: incident-runbook\ndescription: Runbook for incidents\nowner: platform\n---\n# Incident runbook\n\nFollow these steps.\n"
	if _, err := env.app.SkillsService.PublishSkill(ctx, skills.Actor{
		OrgID: env.orgID, UserID: env.userID, Role: "member", Label: "Alice Example",
	}, "incident-runbook", "Runbook for incidents", bodyMD, map[string]string{"notes/guide.txt": "Follow the checklist."}, nil); err != nil {
		t.Fatalf("publish skill: %v", err)
	}

	doGet := func(path string, headers map[string]string) (*http.Response, []byte) {
		req, _ := http.NewRequest(http.MethodGet, base+path, nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		return resp, mustRead(t, resp)
	}
	resp, raw = doGet("/internal/mcp/skills", identityHeaders)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("skills status = %d body = %s", resp.StatusCode, string(raw))
	}
	var skillsResp struct {
		Skills []skills.PublishedSkill `json:"skills"`
	}
	if err := json.Unmarshal(raw, &skillsResp); err != nil {
		t.Fatalf("decode skills: %v", err)
	}
	if len(skillsResp.Skills) != 1 {
		t.Fatalf("skills count = %d body = %s", len(skillsResp.Skills), string(raw))
	}
	sk := skillsResp.Skills[0]
	if sk.Slug != "incident-runbook" || sk.Name != "incident-runbook" || sk.Description != "Runbook for incidents" {
		t.Fatalf("skill = %+v", sk)
	}
	if sk.Frontmatter["name"] != "incident-runbook" || sk.Frontmatter["owner"] != "platform" {
		t.Fatalf("frontmatter = %+v", sk.Frontmatter)
	}
	fileByPath := map[string]skills.PublishedSkillFile{}
	for _, f := range sk.Files {
		fileByPath[f.Path] = f
	}
	for _, p := range []string{"SKILL.md", "notes/guide.txt"} {
		f, ok := fileByPath[p]
		if !ok {
			t.Fatalf("skill files missing %s: %+v", p, sk.Files)
		}
		if !strings.HasPrefix(f.Digest, "sha256:") || len(f.Digest) != len("sha256:")+64 || f.Size == 0 {
			t.Errorf("file metadata for %s = %+v", p, f)
		}
	}
	for _, p := range []string{"manifest.json"} {
		if _, ok := fileByPath[p]; ok {
			t.Errorf("manifest.json should not be exposed")
		}
	}

	resp, raw = doGet("/internal/mcp/skills/file?slug=incident-runbook&path=SKILL.md", identityHeaders)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/markdown" {
		t.Fatalf("SKILL.md file = %d ct=%s body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), string(raw))
	}
	parsedFM, servedBody := parseServedSkillFile(t, raw)
	if !reflect.DeepEqual(sk.Frontmatter, parsedFM) {
		t.Fatalf("entry frontmatter %#v != served SKILL.md frontmatter %#v", sk.Frontmatter, parsedFM)
	}
	if servedBody != "# Incident runbook\n\nFollow these steps.\n" {
		t.Fatalf("served SKILL.md body = %q", servedBody)
	}
	if fileByPath["SKILL.md"].Size != len(raw) || fileByPath["SKILL.md"].Digest != "sha256:"+crypto.SHA256Hex(raw) {
		t.Fatalf("SKILL.md metadata %+v does not match served bytes (%d bytes, sha256:%s)", fileByPath["SKILL.md"], len(raw), crypto.SHA256Hex(raw))
	}
	var readCount int
	if err := env.pool.QueryRow(ctx,
		`SELECT count(*) FROM skill_read_events WHERE org_id = $1::uuid AND user_id = $2::uuid`,
		env.orgID, env.userID,
	).Scan(&readCount); err != nil || readCount != 1 {
		t.Fatalf("skill read events after file read = %d err=%v", readCount, err)
	}
	resp, raw = doGet("/internal/mcp/skills/file?slug=incident-runbook&path=notes/guide.txt", identityHeaders)
	if resp.StatusCode != http.StatusOK || string(raw) != "Follow the checklist." {
		t.Fatalf("extra file = %d body=%q", resp.StatusCode, string(raw))
	}
	resp, _ = doGet("/internal/mcp/skills/file?slug=incident-runbook&path=missing.txt", identityHeaders)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing file status = %d", resp.StatusCode)
	}
	resp, _ = doGet("/internal/mcp/skills/file?slug=incident-runbook&path=../secret", identityHeaders)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("traversal path status = %d", resp.StatusCode)
	}
	resp, _ = doGet("/internal/mcp/skills/file?slug=no-such-skill&path=SKILL.md", identityHeaders)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing skill status = %d", resp.StatusCode)
	}
	resp, _ = doGet("/internal/mcp/skills", map[string]string{"X-Guild-Internal-Key": "wrong"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("skills wrong key status = %d", resp.StatusCode)
	}
}
