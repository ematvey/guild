package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/httpapi"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/testutil"
)

const testMasterKeyHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func newTestConfig(connStr, apiURL string, oidc *testutil.MockOIDCServer) *config.Config {
	cfg := &config.Config{
		BindAddr:            "127.0.0.1:0",
		BindHost:            "127.0.0.1",
		BindPort:            8080,
		LogLevel:            "error",
		DevMode:             true,
		DatabaseURL:         connStr,
		PoolMax:             5,
		MasterKeyHex:        testMasterKeyHex,
		JWTSecret:           "integration-test-jwt-secret",
		APIURL:              apiURL,
		SelfBaseURL:         apiURL,
		OrgName:             "Guild Default",
		RemoteImages:        config.RemoteImagesAuto,
		IDPRecheckSeconds:   900,
		AgentMaxDepth:       3,
		AgentMaxChildren:    16,
		TracePayloads:       true,
		OTLPTraceUserEmail:  true,
		OIDCRolesClaim:      config.DefaultOIDCRolesClaim,
		OIDCAdminRole:       config.DefaultOIDCAdminRole,
		OIDCGroupsClaim:     config.DefaultOIDCGroupsClaim,
		Kagent: config.KagentConfig{
			URL:           "http://localhost:8083",
			PersonalAgent: "kagent/guild-assistant",
			Agents:        map[string]string{},
		},
	}
	if oidc != nil {
		cfg.OIDC = &config.OIDCConfig{
			Issuer:       oidc.Issuer(),
			ClientID:     oidc.ClientID,
			ClientSecret: oidc.ClientSecret,
			RolesClaim:   config.DefaultOIDCRolesClaim,
			AdminRole:    config.DefaultOIDCAdminRole,
			GroupsClaim:  config.DefaultOIDCGroupsClaim,
		}
	}
	return cfg
}

// performOIDCLogin drives GET /api/v1/auth/oidc/login -> /api/v1/auth/oidc/callback
// against app and returns the issued bearer token and callback HTTP response.
func performOIDCLogin(t *testing.T, srvURL string, orgID string) (string, *http.Response, string) {
	t.Helper()
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	nonce, err := crypto.RandomHex(32)
	if err != nil {
		t.Fatal(err)
	}
	loginURL := srvURL + "/api/v1/auth/oidc/login?nonce=" + nonce
	if orgID != "" {
		loginURL += "&org_id=" + orgID
	}
	resp, err := client.Get(loginURL)
	if err != nil {
		t.Fatalf("GET oidc/login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 302 from oidc/login, got %d: %s", resp.StatusCode, string(body))
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse login redirect: %v", err)
	}
	state := loc.Query().Get("state")
	if state == "" {
		t.Fatal("missing state in authorize redirect")
	}

	cbReq, err := http.NewRequest(http.MethodGet, srvURL+"/api/v1/auth/oidc/callback?code=mock-code&state="+url.QueryEscape(state), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range resp.Cookies() {
		cbReq.AddCookie(c)
	}
	cbResp, err := client.Do(cbReq)
	if err != nil {
		t.Fatalf("GET oidc/callback: %v", err)
	}
	bodyBytes, _ := io.ReadAll(cbResp.Body)
	cbResp.Body.Close()
	if cbResp.StatusCode != http.StatusFound {
		return "", cbResp, string(bodyBytes)
	}
	finalLoc, err := url.Parse(cbResp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse callback redirect: %v", err)
	}
	frag, err := url.ParseQuery(finalLoc.Fragment)
	if err != nil {
		t.Fatalf("parse callback fragment: %v", err)
	}
	return frag.Get("oidc_token"), cbResp, string(bodyBytes)
}

func doJSON(t *testing.T, method, targetURL, token string, body any) (int, map[string]any) {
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
	return resp.StatusCode, out
}

func TestFreshEmptyDBBootAndHealth(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	cfg := newTestConfig(connStr, "http://localhost:8080", nil)
	app := httpapi.NewApp(cfg, httpapi.BuildInfo{Version: "0.8.0-test", Commit: "abc1234"}, pool, s3.NewMemoryStore(), masterKey, nil)

	orgID, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil || !crypto.IsUUID(orgID) {
		t.Fatalf("EnsureDefaultOrg: id=%q err=%v", orgID, err)
	}

	srv := httptest.NewServer(app)
	defer srv.Close()

	status, body := doJSON(t, http.MethodGet, srv.URL+"/api/v1/health", "", nil)
	if status != http.StatusOK || body["status"] != "ok" || body["version"] != "0.8.0-test" || body["commit"] != "abc1234" {
		t.Fatalf("unexpected health response: status=%d body=%v", status, body)
	}

	status, oidcStatus := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/oidc/status", "", nil)
	if status != http.StatusOK || oidcStatus["org_id"] != orgID || oidcStatus["configured"] != false {
		t.Fatalf("unexpected oidc/status: status=%d body=%v", status, oidcStatus)
	}

	// Retired password bootstrap & login endpoints return 404.
	if st, _ := doJSON(t, http.MethodPost, srv.URL+"/api/v1/auth/bootstrap", "", map[string]string{"email": "admin@example.com", "password": "password123"}); st != http.StatusNotFound {
		t.Fatalf("expected 404 for retired /api/v1/auth/bootstrap, got %d", st)
	}
	if st, _ := doJSON(t, http.MethodPost, srv.URL+"/api/v1/auth/login", "", map[string]string{"email": "admin@example.com", "password": "password123"}); st != http.StatusNotFound {
		t.Fatalf("expected 404 for retired /api/v1/auth/login, got %d", st)
	}
}

func TestUpgradeFrom0715FixturePreservesAllDataAndSettings(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	objStore := s3.NewMemoryStore()
	fx := testutil.Seed0715Fixture(t, pool, objStore)
	ctx := context.Background()

	// Upgrade cleanly through 0146..0158.
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("upgrade 0146..0158 failed: %v", err)
	}

	// Verify all seeded IDs and data survive intact.
	var evCount int
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM thread_events WHERE chat_id = $1", fx.ChatID).Scan(&evCount); err != nil || evCount != fx.ThreadEventCount {
		t.Fatalf("thread_events mismatch: count=%d want=%d err=%v", evCount, fx.ThreadEventCount, err)
	}
	if attBytes, err := objStore.Get(ctx, fx.AttachmentKey); err != nil || len(attBytes) == 0 {
		t.Fatalf("attachment object missing after upgrade: err=%v", err)
	}
	if artBytes, err := objStore.Get(ctx, fx.ToolArtifactKey); err != nil || len(artBytes) == 0 {
		t.Fatalf("tool artifact object missing after upgrade: err=%v", err)
	}
	var stopAndSend bool
	if err := pool.QueryRow(ctx, "SELECT stop_and_send FROM turn_commands WHERE id = $1", fx.QueuedCommandID).Scan(&stopAndSend); err != nil || stopAndSend {
		t.Fatalf("queued turn_command check failed: stopAndSend=%v err=%v", stopAndSend, err)
	}
	var appAccessCount, appGrantCount int
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM app_access WHERE app_id = $1 AND user_id = $2", fx.AppID, fx.BobUserID).Scan(&appAccessCount)
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM app_grants WHERE app_id = $1 AND user_id = $2", fx.AppID, fx.BobUserID).Scan(&appGrantCount)
	if appAccessCount != 1 || appGrantCount != 1 {
		t.Fatalf("app grants not preserved: access=%d grants=%d", appAccessCount, appGrantCount)
	}

	// Routines preserve enabled state and backfill org_id & owner_user_id; agent_id is now nullable.
	var pausedEnabled bool
	var backfilledOrg, backfilledOwner string
	if err := pool.QueryRow(ctx,
		"SELECT enabled, org_id::text, owner_user_id::text FROM agent_routines WHERE id = $1", fx.PausedRoutineID,
	).Scan(&pausedEnabled, &backfilledOrg, &backfilledOwner); err != nil {
		t.Fatalf("read upgraded paused routine: %v", err)
	}
	if pausedEnabled || backfilledOrg != fx.OrgID || backfilledOwner != fx.AliceUserID {
		t.Fatalf("unexpected upgraded routine state: enabled=%v org=%s owner=%s", pausedEnabled, backfilledOrg, backfilledOwner)
	}

	// Member-owned Routine with NULL agent_id succeeds on upgraded schema.
	memberRoutineID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_routines (id, org_id, owner_user_id, agent_id, name, kind, schedule, timezone, prompt, enabled)
		 VALUES ($1, $2, $3, NULL, 'Standalone Routine', 'cron', '0 10 * * *', 'UTC', 'Check status', true)`,
		memberRoutineID, fx.OrgID, fx.AliceUserID,
	); err != nil {
		t.Fatalf("insert member-owned routine without agent_id: %v", err)
	}

	// Historical coordinator rows survive intact.
	var coordInputs, coordStates int
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM agent_coordination_inputs WHERE id = $1", fx.CoordinatorInputID).Scan(&coordInputs)
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM agent_coordination_state WHERE agent_id = $1", fx.LegacyAgentID).Scan(&coordStates)
	if coordInputs != 1 || coordStates != 1 {
		t.Fatalf("historical coordinator rows lost: inputs=%d states=%d", coordInputs, coordStates)
	}

	// Verify org identity honors saved remote_images='click' despite GUILD_REMOTE_IMAGES='auto'.
	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-admin-1",
		Email:         "admin@example.com",
		EmailVerified: true,
		Name:          "Admin Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/ops"},
	})
	defer oidcSrv.Close()

	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	var srv *httptest.Server
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
	app := httpapi.NewApp(cfg, httpapi.BuildInfo{Version: "0.8.0", Commit: "0000000"}, pool, objStore, masterKey, nil)
	srv = httptest.NewServer(app)
	defer srv.Close()
	cfg.APIURL = srv.URL

	// Legacy password admin signs in via Keycloak with verified email -> binds to existing user ID!
	token, cbResp, cbBody := performOIDCLogin(t, srv.URL, fx.OrgID)
	if cbResp.StatusCode != http.StatusFound || token == "" {
		t.Fatalf("expected upgraded admin OIDC login to succeed, got %d: %s", cbResp.StatusCode, cbBody)
	}
	st, me := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", token, nil)
	if st != http.StatusOK || me["id"] != fx.AdminUserID || me["role"] != "admin" {
		t.Fatalf("expected upgraded admin bound to existing ID %s, got status=%d body=%v", fx.AdminUserID, st, me)
	}

	// GET /api/v1/org preserves Acme Workspace and saved remote_images='click'.
	st, orgBody := doJSON(t, http.MethodGet, srv.URL+"/api/v1/org", token, nil)
	if st != http.StatusOK || orgBody["name"] != "Acme Workspace" || orgBody["remote_images"] != "click" || orgBody["telemetry_enabled"] != true {
		t.Fatalf("unexpected upgraded org identity: status=%d body=%v", st, orgBody)
	}

	// Upgraded OIDC member (alice@example.com) also binds to existing user ID cleanly.
	oidcSrv.SetProfile(testutil.MockOIDCProfile{
		Subject:       "kc-alice-1",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{},
		Groups:        []string{"/engineering"},
	})
	aliceTok, aliceResp, aliceBody := performOIDCLogin(t, srv.URL, fx.OrgID)
	if aliceResp.StatusCode != http.StatusFound || aliceTok == "" {
		t.Fatalf("alice upgrade OIDC login failed: %d %s", aliceResp.StatusCode, aliceBody)
	}
	st, aliceMe := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", aliceTok, nil)
	if st != http.StatusOK || aliceMe["id"] != fx.AliceUserID || aliceMe["role"] != "member" {
		t.Fatalf("expected alice bound to existing ID %s, got status=%d body=%v", fx.AliceUserID, st, aliceMe)
	}
}

func TestKeycloakOIDCRBACGroupSyncRefreshAndRevocation(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-user-42",
		Email:         "carol@example.com",
		EmailVerified: true,
		Name:          "Carol Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering", "/finance"},
	})
	defer oidcSrv.Close()

	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
	objStore := s3.NewMemoryStore()
	app := httpapi.NewApp(cfg, httpapi.BuildInfo{Version: "0.8.0", Commit: "deadbeef"}, pool, objStore, masterKey, nil)
	srv := httptest.NewServer(app)
	defer srv.Close()
	cfg.APIURL = srv.URL

	// 1. Strict G04 check: login without refresh_token fails with 401 and actionable message.
	oidcSrv.SetOmitRefreshToken(true)
	tok, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusUnauthorized || tok != "" || !strings.Contains(body, "refresh token") {
		t.Fatalf("expected 401 actionable error when refresh_token omitted, got status=%d body=%s", resp.StatusCode, body)
	}
	var userCount int
	_ = pool.QueryRow(ctx, "SELECT COUNT(*) FROM users").Scan(&userCount)
	if userCount != 0 {
		t.Fatalf("expected 0 users persisted after rejected login, got %d", userCount)
	}

	// 2. Valid login with guild-admin + ["/engineering", "/finance"] creates admin + synced teams.
	oidcSrv.SetOmitRefreshToken(false)
	token, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusFound || token == "" {
		t.Fatalf("expected OIDC login success, got status=%d body=%s", resp.StatusCode, body)
	}

	st, me := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", token, nil)
	if st != http.StatusOK || me["role"] != "admin" || me["email"] != "carol@example.com" {
		t.Fatalf("unexpected /auth/me: status=%d body=%v", st, me)
	}

	st, teamsResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/admin/teams", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /admin/teams failed: %d %v", st, teamsResp)
	}
	teams := teamsResp["teams"].([]any)
	if len(teams) != 2 {
		t.Fatalf("expected 2 synced teams, got %d: %v", len(teams), teams)
	}
	teamNames := map[string]string{}
	for _, raw := range teams {
		m := raw.(map[string]any)
		teamNames[m["name"].(string)] = m["id"].(string)
	}
	if teamNames["engineering"] == "" || teamNames["finance"] == "" {
		t.Fatalf("expected engineering & finance teams, got %v", teamNames)
	}

	// Verify read-only admin mutation endpoints reject with 405 explaining Keycloak owns membership.
	st, errBody := doJSON(t, http.MethodPost, srv.URL+"/api/v1/admin/users", token, map[string]string{"email": "x@example.com"})
	if st != http.StatusMethodNotAllowed || !strings.Contains(errBody["error"].(map[string]any)["message"].(string), "Keycloak") {
		t.Fatalf("expected 405 Keycloak message for POST /admin/users, got %d %v", st, errBody)
	}
	st, errBody = doJSON(t, http.MethodPost, srv.URL+"/api/v1/admin/teams", token, map[string]string{"name": "Manual"})
	if st != http.StatusMethodNotAllowed || !strings.Contains(errBody["error"].(map[string]any)["message"].(string), "Keycloak") {
		t.Fatalf("expected 405 Keycloak message for POST /admin/teams, got %d %v", st, errBody)
	}

	// Verify Work vs Control surface contracts.
	if st, _ := doJSON(t, http.MethodGet, srv.URL+"/api/v1/work/admin/users", token, nil); st != http.StatusNotFound {
		t.Fatalf("expected Work surface to block /admin/users with 404, got %d", st)
	}
	if st, _ := doJSON(t, http.MethodGet, srv.URL+"/api/v1/control/admin/users", token, nil); st != http.StatusOK {
		t.Fatalf("expected Control surface to allow /admin/users, got %d", st)
	}

	// Pairing token mint + redeem + personal API key lifecycle.
	st, pairCreate := doJSON(t, http.MethodPost, srv.URL+"/api/v1/auth/pairing-tokens", token, map[string]int{"ttl_minutes": 10})
	if st != http.StatusOK || pairCreate["secret"] == "" {
		t.Fatalf("create pairing token failed: %d %v", st, pairCreate)
	}
	code := "g1|" + srv.URL + "|" + pairCreate["secret"].(string)
	st, pairRedeem := doJSON(t, http.MethodPost, srv.URL+"/api/v1/auth/pair", "", map[string]string{"code": code})
	if st != http.StatusOK || pairRedeem["token"] == "" {
		t.Fatalf("redeem pairing token failed: %d %v", st, pairRedeem)
	}

	st, keyResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/api-keys", token, map[string]string{"name": "CLI key"})
	if st != http.StatusOK || !strings.HasPrefix(keyResp["plaintext"].(string), "gk_") {
		t.Fatalf("create api key failed: %d %v", st, keyResp)
	}

	// 3. Token refresh updates role demotion and group changes (engineering removed, platform added).
	oidcSrv.SetProfile(testutil.MockOIDCProfile{
		Subject:       "kc-user-42",
		Email:         "carol@example.com",
		EmailVerified: true,
		Name:          "Carol Example",
		Roles:         []string{}, // demoted from guild-admin
		Groups:        []string{"/finance", "/platform"},
	})
	st, refResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/auth/refresh", token, nil)
	if st != http.StatusOK || refResp["token"] != token {
		t.Fatalf("POST /auth/refresh failed: %d %v", st, refResp)
	}
	st, meAfter := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", token, nil)
	if st != http.StatusOK || meAfter["role"] != "member" {
		t.Fatalf("expected demoted role=member after refresh, got %d %v", st, meAfter)
	}

	// Verify team_members reflects finance + platform (and no longer engineering).
	rows, err := pool.Query(ctx,
		`SELECT t.name FROM team_members tm JOIN teams t ON t.id = tm.team_id WHERE tm.user_id = $1 ORDER BY t.name`,
		meAfter["id"].(string),
	)
	if err != nil {
		t.Fatal(err)
	}
	var memberTeams []string
	for rows.Next() {
		var name string
		_ = rows.Scan(&name)
		memberTeams = append(memberTeams, name)
	}
	rows.Close()
	if strings.Join(memberTeams, ",") != "finance,platform" {
		t.Fatalf("expected reconciled teams [finance,platform], got %v", memberTeams)
	}

	// 4. invalid_grant revokes sessions and bumps auth_generation.
	oidcSrv.SetRefuseRefreshGrant(true)
	st, _ = doJSON(t, http.MethodPost, srv.URL+"/api/v1/auth/refresh", token, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid_grant refresh, got %d", st)
	}
	// Session is now revoked -> /auth/me must return 401.
	st, _ = doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", token, nil)
	if st != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /auth/me after invalid_grant revocation, got %d", st)
	}
}

func TestOrgBrandingLogoSettingsAndAccessGrants(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-admin-branding",
		Email:         "owner@example.com",
		EmailVerified: true,
		Name:          "Owner Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/design"},
	})
	defer oidcSrv.Close()

	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
	objStore := s3.NewMemoryStore()
	app := httpapi.NewApp(cfg, httpapi.BuildInfo{Version: "0.8.0", Commit: "cafebabe"}, pool, objStore, masterKey, nil)
	srv := httptest.NewServer(app)
	defer srv.Close()
	cfg.APIURL = srv.URL

	token, _, _ := performOIDCLogin(t, srv.URL, "")
	_, me := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", token, nil)
	orgID := me["org_id"].(string)
	userID := me["id"].(string)

	// Update workspace name, remote_images, thread_kagent_agent, routine_kagent_agent.
	st, upd := doJSON(t, http.MethodPut, srv.URL+"/api/v1/org/settings", token, map[string]any{
		"name":                 "Northwind Labs",
		"remote_images":        "never",
		"thread_kagent_agent":  "kagent/thread-assistant",
		"routine_kagent_agent": "kagent/routine-runner",
	})
	if st != http.StatusOK || upd["name"] != "Northwind Labs" || upd["remote_images"] != "never" ||
		upd["thread_kagent_agent"] != "kagent/thread-assistant" || upd["routine_kagent_agent"] != "kagent/routine-runner" ||
		upd["telemetry_enabled"] != true {
		t.Fatalf("PUT /api/v1/org/settings failed: %d %v", st, upd)
	}

	st, gotOrg := doJSON(t, http.MethodGet, srv.URL+"/api/v1/org", token, nil)
	if st != http.StatusOK || gotOrg["name"] != "Northwind Labs" || gotOrg["remote_images"] != "never" ||
		gotOrg["thread_kagent_agent"] != "kagent/thread-assistant" || gotOrg["routine_kagent_agent"] != "kagent/routine-runner" {
		t.Fatalf("GET /api/v1/org mismatch: %d %v", st, gotOrg)
	}

	// Upload logo, fetch publicly via /api/v1/orgs/{orgId}/logo, then delete.
	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-payload")
	putReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/v1/org/logo?content_type=image/png", bytes.NewReader(pngBytes))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil || putResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/v1/org/logo failed: err=%v status=%v", err, putResp.StatusCode)
	}
	putResp.Body.Close()

	// Public logo fetch without Authorization header.
	pubResp, err := http.Get(srv.URL + "/api/v1/orgs/" + orgID + "/logo")
	if err != nil || pubResp.StatusCode != http.StatusOK {
		t.Fatalf("GET public logo failed: err=%v status=%v", err, pubResp.StatusCode)
	}
	gotLogo, _ := io.ReadAll(pubResp.Body)
	pubResp.Body.Close()
	if !bytes.Equal(gotLogo, pngBytes) || pubResp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("logo bytes/type mismatch: ct=%q len=%d", pubResp.Header.Get("Content-Type"), len(gotLogo))
	}

	st, _ = doJSON(t, http.MethodDelete, srv.URL+"/api/v1/org/logo", token, nil)
	if st != http.StatusOK {
		t.Fatalf("DELETE /api/v1/org/logo failed: %d", st)
	}
	pubResp2, _ := http.Get(srv.URL + "/api/v1/orgs/" + orgID + "/logo")
	pubResp2.Body.Close()
	if pubResp2.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after logo delete, got %d", pubResp2.StatusCode)
	}

	// Access grants round-trip for an App + Keycloak-synced team.
	appID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO apps (id, org_id, owner_user_id, name, visibility, version) VALUES ($1, $2, $3, 'KPI Board', 'private', 1)`,
		appID, orgID, userID,
	); err != nil {
		t.Fatalf("seed app: %v", err)
	}
	st, subjects := doJSON(t, http.MethodGet, srv.URL+"/api/v1/access/subjects", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /access/subjects failed: %d %v", st, subjects)
	}
	teamsList := subjects["teams"].([]any)
	if len(teamsList) != 1 {
		t.Fatalf("expected 1 synced team in subjects, got %v", teamsList)
	}
	designTeamID := teamsList[0].(map[string]any)["id"].(string)

	st, putAcc := doJSON(t, http.MethodPut, srv.URL+"/api/v1/access/app/"+appID, token, map[string]any{
		"entries": []map[string]any{
			{"subject_kind": "org", "subject_id": nil, "level": "read"},
			{"subject_kind": "team", "subject_id": designTeamID, "level": "edit"},
		},
	})
	if st != http.StatusOK || len(putAcc["entries"].([]any)) != 2 {
		t.Fatalf("PUT /access/app failed: %d %v", st, putAcc)
	}

	// Emit and read org events.
	if _, err := app.OrgStore.EmitEvent(ctx, orgID, "org.updated", map[string]string{"by": userID}); err != nil {
		t.Fatalf("EmitEvent: %v", err)
	}
	st, evResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/events", token, nil)
	if st != http.StatusOK || len(evResp["events"].([]any)) != 1 {
		t.Fatalf("GET /api/v1/events failed: %d %v", st, evResp)
	}
}
