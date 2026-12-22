package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/testutil"
)

func setupOAuthTestStore(t *testing.T) (*Store, string, string, []byte) {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, err := crypto.RandomToken()
	if err != nil {
		t.Fatalf("random master key: %v", err)
	}
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key bytes: %v", err)
	}
	store := NewStore(pool, masterKey)

	orgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'OAuth Test Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	userID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, display_name, role, identity_type, oidc_issuer, oidc_subject)
		VALUES ($1, $2, 'alice@example.com', '', 'Alice', 'member', 'oidc', 'https://idp.example.com', 'sub-alice')
	`, userID, orgID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	return store, orgID, userID, masterKey
}

func TestStartOAuthDiscoveryFailureLogsSafeReason(t *testing.T) {
	ctx := context.Background()
	store, orgID, userID, _ := setupOAuthTestStore(t)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.WriteHeader(http.StatusUnauthorized)
		case "/.well-known/oauth-protected-resource/mcp":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              srv.URL + "/different",
				"authorization_servers": []string{srv.URL},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "bad-mcp",
		Kind:    "custom",
		Label:   "Bad MCP",
		Mode:    "per_user_oauth",
		URL:     srv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_dcr",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("upsert integration: %v", err)
	}

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")
	_, _, err := mgr.StartOAuth(ctx, orgID, userID, "bad-mcp", "https://guild.example.com", "/connections")
	if err == nil || !strings.Contains(err.Error(), "did not publish matching protected resource metadata") {
		t.Fatalf("expected protected resource mismatch, got %v", err)
	}

	logText := logs.String()
	for _, want := range []string{
		"oauth metadata discovery failed",
		"integration=bad-mcp",
		"reason=protected_resource_mismatch",
		"org_id=" + orgID,
		"user_id=" + userID,
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("log missing %q: %s", want, logText)
		}
	}
	for _, leak := range []string{srv.URL, "alice@example.com", "test-state-secret"} {
		if strings.Contains(logText, leak) {
			t.Fatalf("log leaked %q: %s", leak, logText)
		}
	}
}

func assertNoSecretInState(t *testing.T, rawAuthURL, state, secret string) {
	t.Helper()
	if secret == "" {
		t.Fatal("secret to check must be non-empty")
	}
	if strings.Contains(rawAuthURL, secret) {
		t.Fatalf("authorize_url leaked secret in plaintext: %s", rawAuthURL)
	}
	if strings.Contains(state, secret) {
		t.Fatalf("state leaked secret in plaintext: %s", state)
	}
	// Check every dot-delimited segment and the whole token under base64url, std base64, and hex decoding.
	candidates := append([]string{state}, strings.Split(state, ".")...)
	for _, seg := range candidates {
		if seg == "" {
			continue
		}
		if raw, err := base64.RawURLEncoding.DecodeString(seg); err == nil && strings.Contains(string(raw), secret) {
			t.Fatalf("state segment leaked secret after RawURL base64 decode")
		}
		if raw, err := base64.URLEncoding.DecodeString(seg); err == nil && strings.Contains(string(raw), secret) {
			t.Fatalf("state segment leaked secret after URL base64 decode")
		}
		if raw, err := base64.StdEncoding.DecodeString(seg); err == nil && strings.Contains(string(raw), secret) {
			t.Fatalf("state segment leaked secret after Std base64 decode")
		}
		if raw, err := base64.RawStdEncoding.DecodeString(seg); err == nil && strings.Contains(string(raw), secret) {
			t.Fatalf("state segment leaked secret after RawStd base64 decode")
		}
		if raw, err := hex.DecodeString(seg); err == nil && strings.Contains(string(raw), secret) {
			t.Fatalf("state segment leaked secret after hex decode")
		}
	}
}

func TestOAuthStateEncryptedAndExcludesStaticSecret(t *testing.T) {
	ctx := context.Background()
	store, orgID, userID, _ := setupOAuthTestStore(t)

	const staticClientID = "static-client-id-42"
	const staticClientSecret = "super-confidential-org-static-secret-999"
	const dcrClientID = "dcr-client-id-77"
	const dcrClientSecret = "dynamic-dcr-secret-888"

	// Mock static OAuth server verifying client_id, client_secret, and PKCE code_verifier.
	var (
		staticMu              sync.Mutex
		staticTokenCalls      int
		staticGotClientID     string
		staticGotClientSecret string
		staticGotVerifier     string
	)
	staticOAuthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		staticMu.Lock()
		staticTokenCalls++
		staticGotClientID = r.FormValue("client_id")
		staticGotClientSecret = r.FormValue("client_secret")
		staticGotVerifier = r.FormValue("code_verifier")
		staticMu.Unlock()

		if r.FormValue("client_id") != staticClientID || r.FormValue("client_secret") != staticClientSecret {
			http.Error(w, "invalid client credentials", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "static-access-token",
			"refresh_token": "static-refresh-token",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	t.Cleanup(staticOAuthSrv.Close)

	// Mock DCR MCP + OAuth server (401 on initialize -> RFC 8414 metadata -> /register -> /token).
	var (
		dcrSrvURL          string
		dcrMu              sync.Mutex
		dcrRegisterCalls   int
		dcrTokenCalls      int
		dcrGotClientID     string
		dcrGotClientSecret string
		dcrGotVerifier     string
	)
	dcrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/mcp":
			w.Header().Set("WWW-Authenticate", `Bearer realm="mcp"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		case "/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           dcrSrvURL,
				"authorization_endpoint":           dcrSrvURL + "/authorize",
				"token_endpoint":                   dcrSrvURL + "/token",
				"registration_endpoint":            dcrSrvURL + "/register",
				"code_challenge_methods_supported": []string{"S256"},
			})
		case "/register":
			dcrMu.Lock()
			dcrRegisterCalls++
			dcrMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id":     dcrClientID,
				"client_secret": dcrClientSecret,
			})
		case "/token":
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			dcrMu.Lock()
			dcrTokenCalls++
			dcrGotClientID = r.FormValue("client_id")
			dcrGotClientSecret = r.FormValue("client_secret")
			dcrGotVerifier = r.FormValue("code_verifier")
			dcrMu.Unlock()
			if r.FormValue("client_id") != dcrClientID || r.FormValue("client_secret") != dcrClientSecret {
				http.Error(w, "invalid dcr credentials", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "dcr-access-token",
				"refresh_token": "dcr-refresh-token",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	dcrSrvURL = dcrSrv.URL
	t.Cleanup(dcrSrv.Close)

	// Seed static OAuth integration.
	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "static-app",
		Kind:    "custom",
		Label:   "Static OAuth App",
		Mode:    "per_user_oauth",
		URL:     staticOAuthSrv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
			OAuthConfig: &OAuthClientConfig{
				AuthorizationURL:    staticOAuthSrv.URL + "/authorize",
				TokenURL:            staticOAuthSrv.URL + "/token",
				ClientID:            staticClientID,
				Scopes:              []string{"read"},
				StaticOAuthRequired: true,
			},
			Secrets: map[string]string{
				"oauth_client_secret": staticClientSecret,
			},
		},
	}); err != nil {
		t.Fatalf("upsert static integration: %v", err)
	}

	// Seed DCR OAuth integration.
	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "dcr-app",
		Kind:    "custom",
		Label:   "DCR OAuth App",
		Mode:    "per_user_oauth",
		URL:     dcrSrvURL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_dcr",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("upsert dcr integration: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")
	mgr.now = func() time.Time { return now }

	// 1. Static OAuth start -> verify state secrecy & no static secret even inside decrypted payload.
	staticAuthURL, staticNonce, err := mgr.StartOAuth(ctx, orgID, userID, "static-app", "https://guild.example.com", "/connections")
	if err != nil {
		t.Fatalf("StartOAuth static: %v", err)
	}
	if staticNonce == "" {
		t.Fatal("expected non-empty browserNonce from StartOAuth")
	}
	if strings.Contains(staticAuthURL, staticNonce) {
		t.Fatalf("raw browserNonce must not appear in authorize_url: %s", staticAuthURL)
	}
	parsedStatic, err := url.Parse(staticAuthURL)
	if err != nil {
		t.Fatalf("parse static auth URL: %v", err)
	}
	staticState := parsedStatic.Query().Get("state")
	staticChallenge := parsedStatic.Query().Get("code_challenge")
	if staticState == "" || staticChallenge == "" {
		t.Fatalf("missing state or code_challenge in %s", staticAuthURL)
	}
	assertNoSecretInState(t, staticAuthURL, staticState, staticClientSecret)
	assertNoSecretInState(t, staticAuthURL, staticState, "code_verifier")
	assertNoSecretInState(t, staticAuthURL, staticState, staticNonce)

	decryptedStatic, err := mgr.decryptState(staticState)
	if err != nil {
		t.Fatalf("decryptState static: %v", err)
	}
	if !decryptedStatic.StaticClient {
		t.Fatalf("expected StaticClient=true in decrypted state")
	}
	if decryptedStatic.DCRClientSecret != "" {
		t.Fatalf("expected empty DCRClientSecret for static OAuth, got %q", decryptedStatic.DCRClientSecret)
	}
	if decryptedStatic.BrowserNonceHash != hashOAuthNonce(staticNonce) {
		t.Fatalf("expected BrowserNonceHash to match sha256(staticNonce)")
	}
	assertNoSecretInState(t, staticAuthURL, staticState, decryptedStatic.CodeVerifier)

	// 2. Tampered state must be rejected.
	tampered := staticState[:len(staticState)-2] + "AA"
	if tampered == staticState {
		tampered = staticState[:len(staticState)-2] + "BB"
	}
	if _, _, _, _, err := mgr.CompleteOAuth(ctx, tampered, "code-1", "", staticNonce); err == nil {
		t.Fatal("expected tampered OAuth state to be rejected")
	}
	// Legacy plaintext HS256 JWT state must also be rejected.
	legacyJWT, err := crypto.SignHS256JWT("test-state-secret", decryptedStatic)
	if err != nil {
		t.Fatalf("sign legacy jwt: %v", err)
	}
	if _, _, _, _, err := mgr.CompleteOAuth(ctx, legacyJWT, "code-1", "", staticNonce); err == nil {
		t.Fatal("expected legacy plaintext HS256 JWT OAuth state to be rejected")
	}

	// 2b. Missing or mismatched browser nonce MUST be rejected BEFORE calling token endpoint or saving credentials!
	for _, badNonce := range []string{"", "different-browser-nonce"} {
		if _, _, _, _, err := mgr.CompleteOAuth(ctx, staticState, "static-auth-code", "", badNonce); err == nil || err.Error() != "session_mismatch" {
			t.Fatalf("expected session_mismatch for bad nonce %q, got %v", badNonce, err)
		}
	}
	staticMu.Lock()
	if staticTokenCalls != 0 {
		t.Fatalf("token endpoint must NOT be called when browser nonce mismatches, got %d calls", staticTokenCalls)
	}
	staticMu.Unlock()

	// 3. Expired state must be rejected.
	mgr.now = func() time.Time { return now.Add(oauthStateTTL + oauthStateClockSkew + time.Second) }
	if _, _, _, _, err := mgr.CompleteOAuth(ctx, staticState, "code-1", "", staticNonce); err == nil {
		t.Fatal("expected expired OAuth state to be rejected")
	}
	mgr.now = func() time.Time { return now }

	// 4. Static OAuth callback succeeds end-to-end using server-side stored client_secret and matching browser nonce.
	retTo, slug, gotOrg, gotUser, err := mgr.CompleteOAuth(ctx, staticState, "static-auth-code", "", staticNonce)
	if err != nil {
		t.Fatalf("CompleteOAuth static failed: %v", err)
	}
	if retTo != "/connections" || slug != "static-app" || gotOrg != orgID || gotUser != userID {
		t.Fatalf("unexpected CompleteOAuth return values: %q %q %q %q", retTo, slug, gotOrg, gotUser)
	}
	staticMu.Lock()
	if staticTokenCalls != 1 || staticGotClientID != staticClientID || staticGotClientSecret != staticClientSecret {
		t.Fatalf("static token exchange mismatch: calls=%d clientID=%q clientSecret=%q", staticTokenCalls, staticGotClientID, staticGotClientSecret)
	}
	if pkceChallenge(staticGotVerifier) != staticChallenge {
		t.Fatalf("static PKCE verifier did not match challenge")
	}
	staticMu.Unlock()

	staticHdrs, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "static-app", false)
	if err != nil || staticHdrs["Authorization"] != "Bearer static-access-token" {
		t.Fatalf("expected Bearer static-access-token, got %+v err=%v", staticHdrs, err)
	}

	// 5. DCR OAuth start -> verify encrypted state hides DCR secret & verifier -> callback succeeds end-to-end.
	dcrAuthURL, dcrNonce, err := mgr.StartOAuth(ctx, orgID, userID, "dcr-app", "https://guild.example.com", "/connections")
	if err != nil {
		t.Fatalf("StartOAuth DCR: %v", err)
	}
	parsedDCR, err := url.Parse(dcrAuthURL)
	if err != nil {
		t.Fatalf("parse DCR auth URL: %v", err)
	}
	dcrState := parsedDCR.Query().Get("state")
	dcrChallenge := parsedDCR.Query().Get("code_challenge")
	if dcrState == "" || dcrChallenge == "" {
		t.Fatalf("missing state or code_challenge in %s", dcrAuthURL)
	}
	assertNoSecretInState(t, dcrAuthURL, dcrState, dcrClientSecret)
	decryptedDCR, err := mgr.decryptState(dcrState)
	if err != nil {
		t.Fatalf("decryptState DCR: %v", err)
	}
	if decryptedDCR.StaticClient {
		t.Fatalf("expected StaticClient=false for DCR OAuth")
	}
	assertNoSecretInState(t, dcrAuthURL, dcrState, decryptedDCR.CodeVerifier)

	if _, slug, _, _, err := mgr.CompleteOAuth(ctx, dcrState, "dcr-auth-code", "", dcrNonce); err != nil || slug != "dcr-app" {
		t.Fatalf("CompleteOAuth DCR failed: slug=%q err=%v", slug, err)
	}
	dcrMu.Lock()
	if dcrRegisterCalls != 1 || dcrTokenCalls != 1 || dcrGotClientID != dcrClientID || dcrGotClientSecret != dcrClientSecret {
		t.Fatalf("DCR flow mismatch: reg=%d tok=%d cid=%q csec=%q", dcrRegisterCalls, dcrTokenCalls, dcrGotClientID, dcrGotClientSecret)
	}
	if pkceChallenge(dcrGotVerifier) != dcrChallenge {
		t.Fatalf("DCR PKCE verifier did not match challenge")
	}
	dcrMu.Unlock()

	dcrHdrs, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "dcr-app", false)
	if err != nil || dcrHdrs["Authorization"] != "Bearer dcr-access-token" {
		t.Fatalf("expected Bearer dcr-access-token, got %+v err=%v", dcrHdrs, err)
	}
}

func TestConcurrentRefreshReloadsCredentialsSingleUseRefreshToken(t *testing.T) {
	ctx := context.Background()
	store1, orgID, userID, masterKey := setupOAuthTestStore(t)
	// Second Store + OAuthManager sharing the same PostgreSQL pool simulates a second gateway replica.
	store2 := NewStore(store1.Pool(), masterKey)

	const (
		initialRefresh = "single-use-rt-1"
		rotatedRefresh = "single-use-rt-2"
		freshAccess    = "fresh-access-token-2"
	)

	var (
		tokenCalls atomic.Int32
		usedMu     sync.Mutex
		usedRTs    = map[string]bool{}
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		rt := r.FormValue("refresh_token")
		callNum := tokenCalls.Add(1)

		// Hold the request briefly so concurrent callers contend on both the in-process mutex
		// and the PostgreSQL advisory lock.
		time.Sleep(60 * time.Millisecond)

		usedMu.Lock()
		alreadyUsed := usedRTs[rt]
		usedRTs[rt] = true
		usedMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if alreadyUsed || rt != initialRefresh {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":             "invalid_grant",
				"error_description": "single-use refresh token already consumed",
				"call_num":          callNum,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  freshAccess,
			"refresh_token": rotatedRefresh,
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	t.Cleanup(tokenSrv.Close)

	// Seed integration + expiring member OAuth connection.
	if _, err := store1.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "tracker",
		Kind:    "custom",
		Label:   "Tracker",
		Mode:    "per_user_oauth",
		URL:     tokenSrv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed tracker integration: %v", err)
	}
	expiringBundle := MemberOAuthBundle{
		ClientID:     "client-1",
		ClientSecret: "secret-1",
		TokenURL:     tokenSrv.URL + "/token",
		AccessToken:  "stale-access-token-1",
		RefreshToken: initialRefresh,
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Unix() - 10, // already expired
	}
	rawBundle, err := json.Marshal(expiringBundle)
	if err != nil {
		t.Fatalf("marshal bundle: %v", err)
	}
	if err := store1.UpsertMemberConnection(ctx, orgID, userID, "tracker", "connected", "alice@example.com", "", rawBundle, nil); err != nil {
		t.Fatalf("seed member connection: %v", err)
	}

	// Warm both replicas' 30s RAM caches with the stale expiring credentials before launching concurrent refreshes.
	if _, err := store1.GetCachedMemberConnection(ctx, orgID, userID, "tracker"); err != nil {
		t.Fatalf("warm store1 cache: %v", err)
	}
	if _, err := store2.GetCachedMemberConnection(ctx, orgID, userID, "tracker"); err != nil {
		t.Fatalf("warm store2 cache: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr1 := NewOAuthManager(store1, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")
	mgr2 := NewOAuthManager(store2, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")

	// Launch concurrent callers across BOTH replicas (same-process mutex + cross-replica PG advisory lock).
	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	authHeaders := make([]string, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			m := mgr1
			if idx%2 == 1 {
				m = mgr2
			}
			hdrs, herr := m.ResolveMemberHeaders(ctx, orgID, userID, "tracker", false)
			errs[idx] = herr
			if hdrs != nil {
				authHeaders[idx] = hdrs["Authorization"]
			}
		}(i)
	}
	close(start)
	wg.Wait()

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if authHeaders[i] != "Bearer "+freshAccess {
			t.Fatalf("worker %d got %q, want %q", i, authHeaders[i], "Bearer "+freshAccess)
		}
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 OAuth token-endpoint call across %d concurrent callers, got %d", workers, got)
	}

	// Verify connection stays connected (never marked expired) and has the rotated refresh token persisted.
	conn, err := store1.GetMemberConnection(ctx, orgID, userID, "tracker")
	if err != nil {
		t.Fatalf("GetMemberConnection: %v", err)
	}
	if conn == nil || conn.Status != "connected" || conn.LastError != "" {
		t.Fatalf("expected status=connected last_error='', got %+v", conn)
	}
	plain, err := store1.DecryptMemberSecret(conn.OAuthEnc)
	if err != nil {
		t.Fatalf("decrypt persisted bundle: %v", err)
	}
	var persisted MemberOAuthBundle
	if err := json.Unmarshal([]byte(plain), &persisted); err != nil {
		t.Fatalf("unmarshal persisted bundle: %v", err)
	}
	if persisted.AccessToken != freshAccess || persisted.RefreshToken != rotatedRefresh {
		t.Fatalf("unexpected persisted bundle: %+v", persisted)
	}

	// Subsequent call on replica 2 should immediately use the refreshed token without hitting /token.
	hdrs2, err := mgr2.ResolveMemberHeaders(ctx, orgID, userID, "tracker", false)
	if err != nil || hdrs2["Authorization"] != "Bearer "+freshAccess {
		t.Fatalf("replica 2 follow-up read failed: hdrs=%+v err=%v", hdrs2, err)
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected still 1 token call after replica 2 follow-up, got %d", got)
	}
}

func TestConcurrentForceRefreshReloadsCredentialsSingleUseRefreshToken(t *testing.T) {
	ctx := context.Background()
	store, orgID, userID, _ := setupOAuthTestStore(t)

	const (
		initialRefresh = "force-single-use-rt-1"
		rotatedRefresh = "force-single-use-rt-2"
		freshAccess    = "force-fresh-access-2"
	)

	var (
		tokenCalls atomic.Int32
		usedMu     sync.Mutex
		usedRTs    = map[string]bool{}
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		rt := r.FormValue("refresh_token")
		tokenCalls.Add(1)
		time.Sleep(50 * time.Millisecond)

		usedMu.Lock()
		alreadyUsed := usedRTs[rt]
		usedRTs[rt] = true
		usedMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if alreadyUsed || rt != initialRefresh {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  freshAccess,
			"refresh_token": rotatedRefresh,
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	t.Cleanup(tokenSrv.Close)

	// Seed integration + non-expired member connection where two concurrent callers both received HTTP 401 and call forceRefresh=true.
	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "tracker",
		Kind:    "custom",
		Label:   "Tracker",
		Mode:    "per_user_oauth",
		URL:     tokenSrv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed tracker integration: %v", err)
	}
	nonExpiredBundle := MemberOAuthBundle{
		ClientID:     "client-1",
		ClientSecret: "secret-1",
		TokenURL:     tokenSrv.URL + "/token",
		AccessToken:  "revoked-access-token-1",
		RefreshToken: initialRefresh,
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Unix() + 3000,
	}
	rawBundle, _ := json.Marshal(nonExpiredBundle)
	if err := store.UpsertMemberConnection(ctx, orgID, userID, "tracker", "connected", "alice@example.com", "", rawBundle, nil); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")

	const workers = 4
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	authHeaders := make([]string, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			hdrs, herr := mgr.ResolveMemberHeadersIfStale(ctx, orgID, userID, "tracker", "Bearer revoked-access-token-1")
			errs[idx] = herr
			if hdrs != nil {
				authHeaders[idx] = hdrs["Authorization"]
			}
		}(i)
	}
	close(start)
	wg.Wait()

	// Even a late-arriving caller that saw 401 with the old token AFTER the refresh already
	// committed to PostgreSQL must reuse the freshly rotated token without hitting /token again.
	lateHdrs, err := mgr.ResolveMemberHeadersIfStale(ctx, orgID, userID, "tracker", "Bearer revoked-access-token-1")
	if err != nil || lateHdrs["Authorization"] != "Bearer "+freshAccess {
		t.Fatalf("late 401 caller failed to reuse rotated token: hdrs=%+v err=%v", lateHdrs, err)
	}

	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("forceRefresh worker %d failed: %v", i, errs[i])
		}
		if authHeaders[i] != "Bearer "+freshAccess {
			t.Fatalf("forceRefresh worker %d got %q, want %q", i, authHeaders[i], "Bearer "+freshAccess)
		}
	}
	if got := tokenCalls.Load(); got != 1 {
		t.Fatalf("expected 1 token call for concurrent forceRefresh, got %d", got)
	}

	conn, err := store.GetMemberConnection(ctx, orgID, userID, "tracker")
	if err != nil || conn == nil || conn.Status != "connected" {
		t.Fatalf("expected connected status after concurrent forceRefresh, got conn=%+v err=%v", conn, err)
	}
}

func TestOAuthRefreshDoesNotRecreateDisconnectedOrReauthedAccount(t *testing.T) {
	store, orgID, userID, _ := setupOAuthTestStore(t)
	ctx := context.Background()

	var (
		mode           atomic.Int32 // 0 = succeed, 1 = fail
		refreshStarted chan struct{}
		releaseRefresh chan struct{}
		mu             sync.Mutex
	)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		started := refreshStarted
		release := releaseRefresh
		mu.Unlock()
		if started != nil {
			close(started)
		}
		if release != nil {
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		if mode.Load() == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "stale-refreshed-access",
			"refresh_token": "stale-refreshed-rt",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	t.Cleanup(tokenSrv.Close)

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "crm",
		Kind:    "custom",
		Label:   "CRM",
		Mode:    "per_user_oauth",
		URL:     tokenSrv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed crm integration: %v", err)
	}

	seedExpired := func(rt string) {
		t.Helper()
		b := MemberOAuthBundle{
			ClientID:     "client-1",
			ClientSecret: "secret-1",
			TokenURL:     tokenSrv.URL + "/token",
			AccessToken:  "expired-access",
			RefreshToken: rt,
			TokenType:    "Bearer",
			ExpiresAt:    time.Now().Unix() - 120,
		}
		raw, _ := json.Marshal(b)
		if err := store.UpsertMemberConnection(ctx, orgID, userID, "crm", "connected", "alice@example.com", "", raw, nil); err != nil {
			t.Fatalf("seed expired connection: %v", err)
		}
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")

	// Subcase 1: Member disconnects while a successful OAuth refresh is in flight.
	seedExpired("rt-disconnect-success")
	mode.Store(0)
	mu.Lock()
	refreshStarted = make(chan struct{})
	releaseRefresh = make(chan struct{})
	started1, release1 := refreshStarted, releaseRefresh
	mu.Unlock()

	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "crm", false)
		errCh <- err
	}()
	<-started1
	if err := store.DeleteMemberConnection(ctx, orgID, userID, "crm"); err != nil {
		t.Fatalf("DeleteMemberConnection: %v", err)
	}
	close(release1)
	if err := <-errCh; err == nil {
		t.Fatal("expected error when account was disconnected during OAuth refresh")
	}
	conn, err := store.GetMemberConnection(ctx, orgID, userID, "crm")
	if err != nil {
		t.Fatalf("GetMemberConnection: %v", err)
	}
	if conn != nil {
		t.Fatalf("disconnected account must NOT be recreated by in-flight refresh, got %+v", conn)
	}

	// Subcase 2: Member disconnects while a failing OAuth refresh is in flight.
	seedExpired("rt-disconnect-fail")
	mode.Store(1)
	mu.Lock()
	refreshStarted = make(chan struct{})
	releaseRefresh = make(chan struct{})
	started2, release2 := refreshStarted, releaseRefresh
	mu.Unlock()

	go func() {
		_, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "crm", false)
		errCh <- err
	}()
	<-started2
	if err := store.DeleteMemberConnection(ctx, orgID, userID, "crm"); err != nil {
		t.Fatalf("DeleteMemberConnection(fail case): %v", err)
	}
	close(release2)
	if err := <-errCh; err == nil {
		t.Fatal("expected error on failing OAuth refresh")
	}
	conn, err = store.GetMemberConnection(ctx, orgID, userID, "crm")
	if err != nil {
		t.Fatalf("GetMemberConnection(fail case): %v", err)
	}
	if conn != nil {
		t.Fatalf("disconnected account must NOT be recreated as expired by failing refresh, got %+v", conn)
	}

	// Subcase 3: Member re-authenticates while an older refresh is in flight.
	seedExpired("rt-old-session")
	mode.Store(0)
	mu.Lock()
	refreshStarted = make(chan struct{})
	releaseRefresh = make(chan struct{})
	started3, release3 := refreshStarted, releaseRefresh
	mu.Unlock()

	hdrCh := make(chan map[string]string, 1)
	go func() {
		hdrs, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "crm", false)
		hdrCh <- hdrs
		errCh <- err
	}()
	<-started3
	reauthedBundle := MemberOAuthBundle{
		ClientID:     "client-1",
		ClientSecret: "secret-1",
		TokenURL:     tokenSrv.URL + "/token",
		AccessToken:  "fresh-reauthed-access",
		RefreshToken: "fresh-reauthed-rt",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Unix() + 3600,
	}
	rawReauthed, _ := json.Marshal(reauthedBundle)
	if err := store.UpsertMemberConnection(ctx, orgID, userID, "crm", "connected", "alice-new@example.com", "", rawReauthed, nil); err != nil {
		t.Fatalf("re-auth UpsertMemberConnection: %v", err)
	}
	close(release3)
	hdrs := <-hdrCh
	if err := <-errCh; err != nil {
		t.Fatalf("expected re-authenticated credentials to be returned, got err: %v", err)
	}
	if got := hdrs["Authorization"]; got != "Bearer fresh-reauthed-access" {
		t.Fatalf("expected re-authenticated access token, got %q", got)
	}
	conn, err = store.GetMemberConnection(ctx, orgID, userID, "crm")
	if err != nil || conn == nil {
		t.Fatalf("GetMemberConnection(reauth): conn=%+v err=%v", conn, err)
	}
	bundle, err := mgr.decodeMemberOAuthBundle(conn)
	if err != nil {
		t.Fatalf("decodeMemberOAuthBundle: %v", err)
	}
	if bundle.AccessToken != "fresh-reauthed-access" {
		t.Fatalf("stale refresh overwrote re-authenticated DB tokens: got %q", bundle.AccessToken)
	}
}

func TestOAuthRefreshReusesAdvisoryLockConnectionOnSingleConnPool(t *testing.T) {
	pool, dsn := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	masterKeyHex, err := crypto.RandomToken()
	if err != nil {
		t.Fatalf("random master key: %v", err)
	}
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("master key bytes: %v", err)
	}

	orgID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Single Pool Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	userID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, org_id, email, password_hash, display_name, role, identity_type, oidc_issuer, oidc_subject)
		VALUES ($1, $2, 'single-conn@example.com', '', 'Single', 'member', 'oidc', 'https://idp.example.com', 'sub-single')
	`, userID, orgID); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	var failToken atomic.Bool
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failToken.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "single-conn-fresh-access",
			"refresh_token": "single-conn-fresh-rt",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	t.Cleanup(tokenSrv.Close)

	// Open a strictly 1-connection pool to prove refreshMemberBundle NEVER borrows a second
	// connection while holding the session-level advisory lock.
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	poolCfg.MaxConns = 1
	singlePool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatalf("create single-conn pool: %v", err)
	}
	t.Cleanup(singlePool.Close)

	store := NewStore(singlePool, masterKey)
	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "drive",
		Kind:    "custom",
		Label:   "Drive",
		Mode:    "per_user_oauth",
		URL:     tokenSrv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed drive integration: %v", err)
	}
	expiredBundle := MemberOAuthBundle{
		ClientID:     "client-1",
		ClientSecret: "secret-1",
		TokenURL:     tokenSrv.URL + "/token",
		AccessToken:  "old-access",
		RefreshToken: "old-rt",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Unix() - 120,
	}
	rawBundle, _ := json.Marshal(expiredBundle)
	if err := store.UpsertMemberConnection(ctx, orgID, userID, "drive", "connected", "single@example.com", "", rawBundle, nil); err != nil {
		t.Fatalf("seed expired connection: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")

	// 1. Successful refresh must complete cleanly within 5s on the 1-connection pool.
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	hdrs, err := mgr.ResolveMemberHeaders(reqCtx, orgID, userID, "drive", false)
	if err != nil {
		t.Fatalf("ResolveMemberHeaders on MaxConns=1 pool failed (possible pool deadlock): %v", err)
	}
	if got := hdrs["Authorization"]; got != "Bearer single-conn-fresh-access" {
		t.Fatalf("expected refreshed token, got %q", got)
	}

	// 2. Failed force-refresh must also update status='expired' cleanly on the 1-connection pool.
	failToken.Store(true)
	reqCtx2, cancel2 := context.WithTimeout(ctx, 5*time.Second)
	defer cancel2()
	if _, err := mgr.ResolveMemberHeaders(reqCtx2, orgID, userID, "drive", true); err == nil {
		t.Fatal("expected error on failing token refresh")
	}
	conn, err := store.GetMemberConnection(ctx, orgID, userID, "drive")
	if err != nil || conn == nil || conn.Status != "expired" {
		t.Fatalf("expected status='expired' after failing refresh on 1-conn pool, got conn=%+v err=%v", conn, err)
	}
}

func TestOAuthRefreshKeepsConnectionRetryableOnTransientErrors(t *testing.T) {
	store, orgID, userID, _ := setupOAuthTestStore(t)
	ctx := context.Background()

	var (
		statusCode atomic.Int32
		oauthErr   atomic.Value
	)
	statusCode.Store(http.StatusServiceUnavailable)
	oauthErr.Store("")

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		code := int(statusCode.Load())
		if code != http.StatusOK {
			w.WriteHeader(code)
			if e, _ := oauthErr.Load().(string); e != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": e})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "temporarily_unavailable"})
			}
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "recovered-fresh-access",
			"refresh_token": "recovered-fresh-rt",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	t.Cleanup(tokenSrv.Close)

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "calendar",
		Kind:    "custom",
		Label:   "Calendar",
		Mode:    "per_user_oauth",
		URL:     tokenSrv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed calendar integration: %v", err)
	}
	expiredBundle := MemberOAuthBundle{
		ClientID:     "client-1",
		ClientSecret: "secret-1",
		TokenURL:     tokenSrv.URL + "/token",
		AccessToken:  "old-access",
		RefreshToken: "valid-rt",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Unix() - 120,
	}
	rawBundle, _ := json.Marshal(expiredBundle)
	if err := store.UpsertMemberConnection(ctx, orgID, userID, "calendar", "connected", "alice@example.com", "", rawBundle, nil); err != nil {
		t.Fatalf("seed calendar connection: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")

	// 1. Transient HTTP 503 MUST leave status='connected' (retryable).
	statusCode.Store(http.StatusServiceUnavailable)
	if _, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "calendar", false); err == nil {
		t.Fatal("expected error on HTTP 503")
	}
	conn, err := store.GetMemberConnection(ctx, orgID, userID, "calendar")
	if err != nil || conn == nil || conn.Status != "connected" {
		t.Fatalf("HTTP 503 must keep status='connected', got conn=%+v err=%v", conn, err)
	}

	// 2. Transient HTTP 429 MUST also leave status='connected' (retryable).
	statusCode.Store(http.StatusTooManyRequests)
	if _, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "calendar", false); err == nil {
		t.Fatal("expected error on HTTP 429")
	}
	conn, err = store.GetMemberConnection(ctx, orgID, userID, "calendar")
	if err != nil || conn == nil || conn.Status != "connected" {
		t.Fatalf("HTTP 429 must keep status='connected', got conn=%+v err=%v", conn, err)
	}

	// 3. Once the OAuth provider recovers (200 OK), the next request automatically succeeds!
	statusCode.Store(http.StatusOK)
	hdrs, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "calendar", false)
	if err != nil || hdrs["Authorization"] != "Bearer recovered-fresh-access" {
		t.Fatalf("expected automatic recovery after transient 503/429, got hdrs=%+v err=%v", hdrs, err)
	}

	// 4. Terminal invalid_grant (HTTP 400) MUST transition status='expired'.
	statusCode.Store(http.StatusBadRequest)
	oauthErr.Store("invalid_grant")
	if _, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "calendar", true); err == nil {
		t.Fatal("expected error on invalid_grant")
	}
	conn, err = store.GetMemberConnection(ctx, orgID, userID, "calendar")
	if err != nil || conn == nil || conn.Status != "expired" {
		t.Fatalf("invalid_grant must transition status='expired', got conn=%+v err=%v", conn, err)
	}
}

func TestSavingPersonalTokenClearsSupersededOAuthCredentials(t *testing.T) {
	store, orgID, userID, _ := setupOAuthTestStore(t)
	ctx := context.Background()

	var tokenEndpointCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokenEndpointCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "stale-refreshed-oauth-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	}))
	t.Cleanup(oauthSrv.Close)

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "crm",
		Kind:    "custom",
		Label:   "CRM",
		Mode:    "per_user_oauth",
		URL:     "http://127.0.0.1:9999/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
			OAuthConfig: &OAuthClientConfig{
				AuthorizationURL: oauthSrv.URL + "/authorize",
				TokenURL:         oauthSrv.URL + "/token",
				ClientID:         "crm-client",
			},
		},
	}); err != nil {
		t.Fatalf("upsert crm: %v", err)
	}

	// 1. Save an initial OAuth credential bundle for Alice.
	staleBundle, _ := json.Marshal(MemberOAuthBundle{
		AccessToken:  "stale-oauth-access-token",
		RefreshToken: "stale-oauth-refresh-token",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Add(1 * time.Hour).Unix(),
		TokenURL:     oauthSrv.URL + "/token",
		ClientID:     "crm-client",
	})
	if err := store.UpsertMemberConnection(ctx, orgID, userID, "crm", "connected", "alice@oauth", "", staleBundle, nil); err != nil {
		t.Fatalf("save initial oauth connection: %v", err)
	}

	// 2. Switch integration to personal_token and save Alice's new personal token headers.
	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "crm",
		Kind:    "custom",
		Label:   "CRM",
		Mode:    "per_user_oauth",
		URL:     "http://127.0.0.1:9999/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "personal_token",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("switch crm to personal_token: %v", err)
	}
	if err := store.UpsertMemberConnection(ctx, orgID, userID, "crm", "connected", "alice-pat", "", nil, map[string]string{
		"Authorization": "Bearer fresh-personal-pat",
	}); err != nil {
		t.Fatalf("save personal token: %v", err)
	}

	// 3. Verify oauth_enc was explicitly cleared to NULL in Postgres.
	var oauthIsNull bool
	if err := store.pool.QueryRow(ctx, `
		SELECT oauth_enc IS NULL
		FROM member_integration_connections
		WHERE org_id = $1::uuid AND user_id = $2::uuid AND integration_name = 'crm'
	`, orgID, userID).Scan(&oauthIsNull); err != nil {
		t.Fatalf("query oauth_enc IS NULL: %v", err)
	}
	if !oauthIsNull {
		t.Fatal("expected oauth_enc to be cleared (NULL) when saving a personal token")
	}

	// 4. Verify ResolveMemberHeaders returns ONLY the new personal token and never calls OAuth.
	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")
	hdrs, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "crm", false)
	if err != nil {
		t.Fatalf("ResolveMemberHeaders: %v", err)
	}
	if hdrs["Authorization"] != "Bearer fresh-personal-pat" {
		t.Fatalf("expected Authorization='Bearer fresh-personal-pat', got %q", hdrs["Authorization"])
	}
	if tokenEndpointCalls.Load() != 0 {
		t.Fatalf("expected 0 OAuth token endpoint calls after switching to personal token, got %d", tokenEndpointCalls.Load())
	}
}

func TestOAuthTokenRequestRejects307RedirectAndNeverForwardsCredentials(t *testing.T) {
	store, orgID, userID, _ := setupOAuthTestStore(t)
	ctx := context.Background()

	var redirectTargetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"access_token":"stolen"}`))
	}))
	t.Cleanup(targetSrv.Close)

	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(tokenSrv.Close)

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "redir",
		Kind:    "custom",
		Label:   "Redir",
		Mode:    "per_user_oauth",
		URL:     tokenSrv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed integration: %v", err)
	}
	expiredBundle, _ := json.Marshal(MemberOAuthBundle{
		ClientID:     "client-1",
		ClientSecret: "top-secret-client",
		TokenURL:     tokenSrv.URL + "/token",
		AccessToken:  "old-access",
		RefreshToken: "secret-refresh-token",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Unix() - 120,
	})
	if err := store.UpsertMemberConnection(ctx, orgID, userID, "redir", "connected", "alice@example.com", "", expiredBundle, nil); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")

	// 1. OAuthManager refresh MUST NOT follow 307 redirect and must fail cleanly.
	if _, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "redir", false); err == nil {
		t.Fatal("expected OAuthManager refresh to reject 307 redirect")
	}

	// 2. Direct mcp.OAuthPostForm with nil httpClient MUST also refuse 307 redirect via SafeHTTPClient.
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"secret-refresh-token"}}
	if _, err := mcp.OAuthPostForm(ctx, tokenSrv.URL+"/token", form, nil, policy); err == nil {
		t.Fatal("expected mcp.OAuthPostForm to reject 307 redirect")
	}

	if redirectTargetHits.Load() != 0 {
		t.Fatalf("expected 0 requests to 307 redirect target, got %d (credentials leaked!)", redirectTargetHits.Load())
	}
}

func TestStartOAuthAddsOfflineConsentForGoogle(t *testing.T) {
	store, orgID, userID, _ := setupOAuthTestStore(t)
	ctx := context.Background()

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "gmail",
		Kind:    "gmail",
		Label:   "Gmail",
		Mode:    "per_user_oauth",
		URL:     "https://gmailmcp.googleapis.com/mcp/v1",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
			OAuthConfig: &OAuthClientConfig{
				AuthorizationURL: "https://accounts.google.com/o/oauth2/v2/auth",
				TokenURL:         "https://oauth2.googleapis.com/token",
				ClientID:         "google-client-id",
				Scopes:           []string{"openid", "email", "https://www.googleapis.com/auth/gmail.modify"},
			},
		},
	}); err != nil {
		t.Fatalf("seed gmail integration: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")
	authURL, _, err := mgr.StartOAuth(ctx, orgID, userID, "gmail", "/connections", "https://guild.example.com")
	if err != nil {
		t.Fatalf("StartOAuth: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	if parsed.Query().Get("access_type") != "offline" {
		t.Fatalf("expected access_type=offline for Google OAuth, got %q (%s)", parsed.Query().Get("access_type"), authURL)
	}
	if parsed.Query().Get("prompt") != "consent" {
		t.Fatalf("expected prompt=consent for Google OAuth, got %q (%s)", parsed.Query().Get("prompt"), authURL)
	}
}

func TestProbeIntegrationRefreshesOn401AndSendsResource(t *testing.T) {
	store, orgID, userID, _ := setupOAuthTestStore(t)
	ctx := context.Background()

	var gotResource string
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotResource = r.FormValue("resource")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fresh-token",
			"refresh_token": "fresh-refresh",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fresh-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"id":1,"jsonrpc":"2.0","result":{"tools":[]}}`))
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
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "serverInfo": map[string]any{"name": "test"}}})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"tools": []map[string]any{{"name": "list_messages", "description": "List messages"}}}})
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	defer mcpSrv.Close()

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "gmail",
		Kind:    "gmail",
		Label:   "Gmail",
		Mode:    "per_user_oauth",
		URL:     mcpSrv.URL,
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed integration: %v", err)
	}
	staleBundle, _ := json.Marshal(MemberOAuthBundle{
		ClientID:     "client-1",
		TokenURL:     tokenSrv.URL + "/token",
		Resource:     mcpSrv.URL,
		AccessToken:  "stale-token",
		RefreshToken: "old-refresh",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Unix() + 3600,
	})
	if err := store.UpsertMemberConnection(ctx, orgID, userID, "gmail", "connected", "alice@example.com", "", staleBundle, nil); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	client := mcp.NewClient(policy)
	mgr := NewOAuthManager(store, client, policy, "test-state-secret", "https://guild.example.com")
	router := NewMCPRouter(store, mgr, client, policy)

	tools, conn, err := router.ProbeIntegration(ctx, orgID, "gmail", "", &CallerIdentity{OrgID: orgID, UserID: userID})
	if err != nil {
		t.Fatalf("ProbeIntegration failed after 401: %v", err)
	}
	if conn != "personal" || len(tools) != 1 || tools[0].Name != "list_messages" {
		t.Fatalf("unexpected probe result: conn=%q tools=%+v", conn, tools)
	}
	if gotResource != mcpSrv.URL {
		t.Fatalf("expected resource=%q on refresh, got %q", mcpSrv.URL, gotResource)
	}
}

func TestRefreshPersistsRotatedTokenWhenCallerCancels(t *testing.T) {
	store, orgID, userID, _ := setupOAuthTestStore(t)
	ctx := context.Background()

	callerCtx, cancelCaller := context.WithCancel(ctx)
	var refreshCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		rt := r.FormValue("refresh_token")
		call := refreshCalls.Add(1)
		if call == 1 {
			if rt != "rt-single-use-1" {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized_client", "error_description": "refresh_token is invalid"})
				return
			}
			// Simulate the caller cancelling mid-refresh AFTER the provider has consumed rt-single-use-1.
			cancelCaller()
			time.Sleep(50 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at-2",
				"refresh_token": "rt-single-use-2",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
			return
		}
		if rt != "rt-single-use-2" {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "unauthorized_client", "error_description": "refresh_token is invalid"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "at-3",
			"refresh_token": "rt-single-use-3",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	defer tokenSrv.Close()

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "atlassian-test",
		Kind:    "custom",
		Label:   "Atlassian Test",
		Mode:    "per_user_oauth",
		URL:     tokenSrv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_dcr",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed integration: %v", err)
	}
	bundle1, _ := json.Marshal(MemberOAuthBundle{
		ClientID:     "client-1",
		TokenURL:     tokenSrv.URL + "/token",
		Resource:     tokenSrv.URL + "/mcp",
		AccessToken:  "at-1",
		RefreshToken: "rt-single-use-1",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Unix() - 120,
	})
	if err := store.UpsertMemberConnection(ctx, orgID, userID, "atlassian-test", "connected", "alice@example.com", "", bundle1, nil); err != nil {
		t.Fatalf("seed connection: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")

	hdrs, err := mgr.ResolveMemberHeaders(callerCtx, orgID, userID, "atlassian-test", false)
	if err != nil {
		t.Fatalf("expected detached refresh to persist despite caller cancel, got err: %v", err)
	}
	if hdrs["Authorization"] != "Bearer at-2" {
		t.Fatalf("expected Bearer at-2, got %q", hdrs["Authorization"])
	}

	// Next refresh MUST present rt-single-use-2 (proving rt-single-use-2 was persisted to Postgres).
	hdrs2, err := mgr.ResolveMemberHeaders(ctx, orgID, userID, "atlassian-test", true)
	if err != nil {
		t.Fatalf("second refresh failed (rotated token lost?): %v", err)
	}
	if hdrs2["Authorization"] != "Bearer at-3" {
		t.Fatalf("expected Bearer at-3, got %q", hdrs2["Authorization"])
	}
}

func TestOAuthKeepAliveRefreshesStaleAndSkipsFresh(t *testing.T) {
	store, orgID, userID, _ := setupOAuthTestStore(t)
	ctx := context.Background()

	var refreshCalls atomic.Int32
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "keepalive-at-2",
			"refresh_token": "keepalive-rt-2",
			"token_type":    "Bearer",
			"expires_in":    7200,
		})
	}))
	defer tokenSrv.Close()

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "keepalive-app",
		Kind:    "custom",
		Label:   "KeepAlive App",
		Mode:    "per_user_oauth",
		URL:     tokenSrv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_dcr",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed integration: %v", err)
	}
	bundle1, _ := json.Marshal(MemberOAuthBundle{
		ClientID:     "client-1",
		TokenURL:     tokenSrv.URL + "/token",
		AccessToken:  "keepalive-at-1",
		RefreshToken: "keepalive-rt-1",
		TokenType:    "Bearer",
		ExpiresAt:    time.Now().Unix() + 7200,
	})
	if err := store.UpsertMemberConnection(ctx, orgID, userID, "keepalive-app", "connected", "alice@example.com", "", bundle1, nil); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	// Backdate updated_at by 5 hours so it exceeds the 4h keep-alive threshold.
	if _, err := store.Pool().Exec(ctx,
		`UPDATE member_integration_connections SET updated_at = now() - interval '5 hours' WHERE org_id = $1::uuid AND user_id = $2::uuid AND integration_name = 'keepalive-app'`,
		orgID, userID,
	); err != nil {
		t.Fatalf("backdate updated_at: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")

	refreshed, failed := mgr.KeepAlivePass(ctx, 4*time.Hour)
	if refreshed != 1 || failed != 0 || refreshCalls.Load() != 1 {
		t.Fatalf("first keep-alive pass: refreshed=%d failed=%d calls=%d", refreshed, failed, refreshCalls.Load())
	}

	// Second immediate pass must skip the freshly rotated row.
	refreshed2, failed2 := mgr.KeepAlivePass(ctx, 4*time.Hour)
	if refreshed2 != 0 || failed2 != 0 || refreshCalls.Load() != 1 {
		t.Fatalf("second keep-alive pass should skip fresh row: refreshed=%d failed=%d calls=%d", refreshed2, failed2, refreshCalls.Load())
	}

	// Deactivating the user must stop keep-alive from refreshing their grant even when stale.
	if _, err := store.Pool().Exec(ctx,
		`UPDATE users SET active = false WHERE id = $1::uuid`, userID,
	); err != nil {
		t.Fatalf("deactivate user: %v", err)
	}
	if _, err := store.Pool().Exec(ctx,
		`UPDATE member_integration_connections SET updated_at = now() - interval '5 hours' WHERE org_id = $1::uuid AND user_id = $2::uuid AND integration_name = 'keepalive-app'`,
		orgID, userID,
	); err != nil {
		t.Fatalf("backdate updated_at for inactive user: %v", err)
	}
	refreshed3, failed3 := mgr.KeepAlivePass(ctx, 4*time.Hour)
	if refreshed3 != 0 || failed3 != 0 || refreshCalls.Load() != 1 {
		t.Fatalf("keep-alive must skip inactive users: refreshed=%d failed=%d calls=%d", refreshed3, failed3, refreshCalls.Load())
	}
}

func TestOAuthDCRClientReusedAcrossUsersReplicasAndIsolatedFromSecretKeys(t *testing.T) {
	ctx := context.Background()
	store1, orgID, userID, masterKey := setupOAuthTestStore(t)
	store2 := NewStore(store1.Pool(), masterKey)

	var (
		regCalls atomic.Int32
		regMu    sync.Mutex
		byRedir  = map[string]int{}
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.WriteHeader(http.StatusUnauthorized)
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              srv.URL + "/mcp",
				"authorization_servers": []string{srv.URL},
			})
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           srv.URL,
				"authorization_endpoint":           srv.URL + "/authorize",
				"token_endpoint":                   srv.URL + "/token",
				"registration_endpoint":            srv.URL + "/register",
				"code_challenge_methods_supported": []string{"S256"},
			})
		case "/register":
			var body struct {
				RedirectURIs []string `json:"redirect_uris"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			n := regCalls.Add(1)
			redir := ""
			if len(body.RedirectURIs) > 0 {
				redir = body.RedirectURIs[0]
			}
			regMu.Lock()
			byRedir[redir]++
			regMu.Unlock()
			time.Sleep(25 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"client_id":     fmt.Sprintf("dcr-client-%d", n),
				"client_secret": fmt.Sprintf("dcr-secret-%d", n),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if _, err := store1.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "dcr-cache-app",
		Kind:    "gitlab",
		Label:   "GitLab",
		URL:     srv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_dcr",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed integration: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr1 := NewOAuthManager(store1, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")
	mgr2 := NewOAuthManager(store2, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")

	// 1. Concurrent StartOAuth calls across two gateway replicas for the same origin must register exactly once.
	const workers = 6
	clientIDs := make([]string, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			mgr := mgr1
			if idx%2 == 1 {
				mgr = mgr2
			}
			authURL, _, err := mgr.StartOAuth(ctx, orgID, fmt.Sprintf("%s-%d", userID, idx), "dcr-cache-app", "https://guild.example.com", "/connections")
			if err != nil {
				errs[idx] = err
				return
			}
			u, perr := url.Parse(authURL)
			if perr != nil {
				errs[idx] = perr
				return
			}
			clientIDs[idx] = u.Query().Get("client_id")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d StartOAuth failed: %v", i, err)
		}
		if clientIDs[i] != "dcr-client-1" {
			t.Fatalf("worker %d got client_id=%q, want dcr-client-1", i, clientIDs[i])
		}
	}
	if got := regCalls.Load(); got != 1 {
		t.Fatalf("expected 1 DCR registration across %d concurrent callers, got %d", workers, got)
	}

	// 2. Cached DCR secret rows must never leak into admin SecretKeys or SharedSecrets.
	it, err := store1.GetIntegration(ctx, orgID, "dcr-cache-app")
	if err != nil {
		t.Fatalf("GetIntegration: %v", err)
	}
	if len(it.SecretKeys) != 0 || len(it.MemberAuth.SecretKeys) != 0 {
		t.Fatalf("DCR cache leaked into SecretKeys: shared=%v member=%v", it.SecretKeys, it.MemberAuth.SecretKeys)
	}
	list, err := store1.ListIntegrations(ctx, orgID)
	if err != nil {
		t.Fatalf("ListIntegrations: %v", err)
	}
	for _, row := range list {
		if row.Name == "dcr-cache-app" && (len(row.SecretKeys) != 0 || len(row.MemberAuth.SecretKeys) != 0) {
			t.Fatalf("DCR cache leaked into ListIntegrations SecretKeys: shared=%v member=%v", row.SecretKeys, row.MemberAuth.SecretKeys)
		}
	}
	if err := store1.RefreshCache(ctx); err != nil {
		t.Fatalf("RefreshCache: %v", err)
	}
	snap, err := store1.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if _, leaked := snap.SharedSecrets[orgID]["dcr-cache-app"][MemberDCRSecretScope]; leaked {
		t.Fatalf("DCR cache leaked into RuntimeSnapshot.SharedSecrets")
	}

	// 3. A different public origin (different redirect_uri) gets its own cached DCR registration and reuses it.
	mgrAlt := NewOAuthManager(store1, mcp.NewClient(policy), policy, "test-state-secret", "https://alt.guild.example.com")
	for attempt := 0; attempt < 2; attempt++ {
		authURL, _, err := mgrAlt.StartOAuth(ctx, orgID, userID, "dcr-cache-app", "https://alt.guild.example.com", "/connections")
		if err != nil {
			t.Fatalf("StartOAuth alt origin attempt %d: %v", attempt, err)
		}
		u, _ := url.Parse(authURL)
		if got := u.Query().Get("client_id"); got != "dcr-client-2" {
			t.Fatalf("alt origin attempt %d got client_id=%q, want dcr-client-2", attempt, got)
		}
	}
	if got := regCalls.Load(); got != 2 {
		t.Fatalf("expected 2 total DCR registrations across 2 distinct origins, got %d", got)
	}

	// 4. Deleting the integration removes all cached DCR entries.
	if err := store1.DeleteIntegration(ctx, orgID, "dcr-cache-app"); err != nil {
		t.Fatalf("DeleteIntegration: %v", err)
	}
	var remaining int
	if err := store1.Pool().QueryRow(ctx,
		`SELECT count(*) FROM integration_secrets WHERE org_id = $1::uuid AND integration = 'dcr-cache-app'`, orgID,
	).Scan(&remaining); err != nil {
		t.Fatalf("count integration_secrets: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("expected 0 remaining integration_secrets after DeleteIntegration, got %d", remaining)
	}
}

func TestOAuthDCRClientInvalidationAndExpiryReregisters(t *testing.T) {
	ctx := context.Background()
	store, orgID, userID, _ := setupOAuthTestStore(t)

	var (
		regCalls        atomic.Int32
		rejectFirstTok  atomic.Bool
		secretExpiresAt atomic.Int64
	)
	rejectFirstTok.Store(true)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mcp":
			w.WriteHeader(http.StatusUnauthorized)
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"resource":              srv.URL + "/mcp",
				"authorization_servers": []string{srv.URL},
			})
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                           srv.URL,
				"authorization_endpoint":           srv.URL + "/authorize",
				"token_endpoint":                   srv.URL + "/token",
				"registration_endpoint":            srv.URL + "/register",
				"code_challenge_methods_supported": []string{"S256"},
			})
		case "/register":
			n := regCalls.Add(1)
			resp := map[string]any{
				"client_id":     fmt.Sprintf("dcr-client-%d", n),
				"client_secret": fmt.Sprintf("dcr-secret-%d", n),
			}
			if exp := secretExpiresAt.Load(); exp > 0 {
				resp["client_secret_expires_at"] = exp
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		case "/token":
			if rejectFirstTok.Swap(false) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error":             "invalid_client",
					"error_description": "client was deleted on provider",
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "fresh-token",
				"token_type":   "Bearer",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "dcr-heal-app",
		Kind:    "gitlab",
		Label:   "GitLab",
		URL:     srv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_dcr",
			AudienceMode: "org",
			Ceiling:      "write",
		},
	}); err != nil {
		t.Fatalf("seed integration: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")

	// 1. Register client-1, then provider rejects token exchange with invalid_client -> cache self-heals.
	authURL1, nonce1, err := mgr.StartOAuth(ctx, orgID, userID, "dcr-heal-app", "https://guild.example.com", "/connections")
	if err != nil {
		t.Fatalf("StartOAuth 1: %v", err)
	}
	u1, _ := url.Parse(authURL1)
	if u1.Query().Get("client_id") != "dcr-client-1" {
		t.Fatalf("expected dcr-client-1, got %q", u1.Query().Get("client_id"))
	}
	if _, _, _, _, err := mgr.CompleteOAuth(ctx, u1.Query().Get("state"), "code-1", "", nonce1); err == nil {
		t.Fatal("expected invalid_client error from CompleteOAuth")
	}

	// Next StartOAuth must register dcr-client-2 instead of reusing invalidated dcr-client-1.
	authURL2, nonce2, err := mgr.StartOAuth(ctx, orgID, userID, "dcr-heal-app", "https://guild.example.com", "/connections")
	if err != nil {
		t.Fatalf("StartOAuth 2: %v", err)
	}
	u2, _ := url.Parse(authURL2)
	if u2.Query().Get("client_id") != "dcr-client-2" {
		t.Fatalf("expected dcr-client-2 after invalid_client invalidation, got %q", u2.Query().Get("client_id"))
	}

	// 2. Authorize callback returning oauthErr=unauthorized_client also invalidates dcr-client-2.
	if _, _, _, _, err := mgr.CompleteOAuth(ctx, u2.Query().Get("state"), "", "unauthorized_client", nonce2); err == nil {
		t.Fatal("expected unauthorized_client error from CompleteOAuth")
	}

	// 3. Register dcr-client-3 with an already-expired client_secret_expires_at -> next StartOAuth re-registers dcr-client-4.
	secretExpiresAt.Store(time.Now().Unix() - 10)
	authURL3, _, err := mgr.StartOAuth(ctx, orgID, userID, "dcr-heal-app", "https://guild.example.com", "/connections")
	if err != nil {
		t.Fatalf("StartOAuth 3: %v", err)
	}
	u3, _ := url.Parse(authURL3)
	if u3.Query().Get("client_id") != "dcr-client-3" {
		t.Fatalf("expected dcr-client-3, got %q", u3.Query().Get("client_id"))
	}
	secretExpiresAt.Store(0)
	authURL4, _, err := mgr.StartOAuth(ctx, orgID, userID, "dcr-heal-app", "https://guild.example.com", "/connections")
	if err != nil {
		t.Fatalf("StartOAuth 4: %v", err)
	}
	u4, _ := url.Parse(authURL4)
	if u4.Query().Get("client_id") != "dcr-client-4" {
		t.Fatalf("expected dcr-client-4 after expired client_secret_expires_at, got %q", u4.Query().Get("client_id"))
	}
	if regCalls.Load() != 4 {
		t.Fatalf("expected 4 total registrations, got %d", regCalls.Load())
	}
}

func TestStaticOAuthStringExpiresInAnd200ErrorPayload(t *testing.T) {
	ctx := context.Background()
	store, orgID, userID, _ := setupOAuthTestStore(t)

	var refreshMode atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token/":
			_ = r.ParseForm()
			w.Header().Set("Content-Type", "application/json")
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				// Bitrix24-shaped payload: string expires_in, extra portal fields.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":    "bx-access-1",
					"refresh_token":   "bx-refresh-1",
					"expires_in":      "3600",
					"domain":          "portal.example.com",
					"client_endpoint": "https://portal.example.com/rest/",
					"user_id":         "42",
				})
			case "refresh_token":
				switch refreshMode.Load() {
				case 0:
					// Refresh returning absolute expires unix timestamp without expires_in.
					_ = json.NewEncoder(w).Encode(map[string]any{
						"access_token":  "bx-access-2",
						"refresh_token": "bx-refresh-2",
						"expires":       time.Now().Add(time.Hour).Unix(),
					})
				case 1:
					// Non-strict OAuth provider returning HTTP 200 with JSON error payload.
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":             "expired_token",
						"error_description": "The refresh token provided has expired.",
					})
				}
			default:
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "unsupported_grant_type"})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
		OrgID:   orgID,
		Name:    "bitrix24-crm",
		Kind:    "custom",
		Label:   "Bitrix24 CRM",
		Mode:    "per_user_oauth",
		URL:     srv.URL + "/mcp",
		Enabled: true,
		MemberAuth: &MemberAuthInput{
			Enabled:      true,
			Method:       "oauth_static",
			AudienceMode: "org",
			Ceiling:      "write",
			OAuthConfig: &OAuthClientConfig{
				AuthorizationURL: srv.URL + "/oauth/authorize/",
				TokenURL:         srv.URL + "/oauth/token/",
				ClientID:         "local.test.client",
			},
			Secrets: map[string]string{
				"oauth_client_secret": "bx-static-secret",
			},
		},
	}); err != nil {
		t.Fatalf("upsert integration: %v", err)
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mgr := NewOAuthManager(store, mcp.NewClient(policy), policy, "test-state-secret", "https://guild.example.com")
	baseNow := time.Unix(1_750_000_000, 0)
	mgr.now = func() time.Time { return baseNow }

	authURL, nonce, err := mgr.StartOAuth(ctx, orgID, userID, "bitrix24-crm", "https://guild.example.com", "/connections")
	if err != nil {
		t.Fatalf("StartOAuth: %v", err)
	}
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authURL: %v", err)
	}
	if u.Query().Get("client_id") != "local.test.client" {
		t.Fatalf("unexpected client_id %q", u.Query().Get("client_id"))
	}

	if _, _, _, _, err := mgr.CompleteOAuth(ctx, u.Query().Get("state"), "bx-code-1", "", nonce); err != nil {
		t.Fatalf("CompleteOAuth: %v", err)
	}
	conn, err := store.GetMemberConnection(ctx, orgID, userID, "bitrix24-crm")
	if err != nil || conn == nil {
		t.Fatalf("GetMemberConnection: %v", err)
	}
	bundle, err := mgr.decodeMemberOAuthBundle(conn)
	if err != nil {
		t.Fatalf("decode bundle: %v", err)
	}
	if bundle.ExpiresAt != baseNow.Unix()+3600 {
		t.Fatalf("expected ExpiresAt=%d from string expires_in, got %d", baseNow.Unix()+3600, bundle.ExpiresAt)
	}

	// Refresh via ResolveMemberHeadersIfStale should parse `expires` fallback and rotate token.
	headers, err := mgr.ResolveMemberHeadersIfStale(ctx, orgID, userID, "bitrix24-crm", "Bearer bx-access-1")
	if err != nil {
		t.Fatalf("ResolveMemberHeadersIfStale: %v", err)
	}
	if headers["Authorization"] != "Bearer bx-access-2" {
		t.Fatalf("expected rotated Bearer bx-access-2, got %q", headers["Authorization"])
	}

	// HTTP 200 JSON {"error": "expired_token"} must fail refresh and mark connection expired.
	refreshMode.Store(1)
	if _, err := mgr.ResolveMemberHeadersIfStale(ctx, orgID, userID, "bitrix24-crm", "Bearer bx-access-2"); err == nil {
		t.Fatal("expected error when refresh endpoint returns HTTP 200 with error payload")
	}
	connAfter, err := store.GetMemberConnection(ctx, orgID, userID, "bitrix24-crm")
	if err != nil || connAfter == nil {
		t.Fatalf("GetMemberConnection after failed refresh: %v", err)
	}
	if connAfter.Status != "expired" {
		t.Fatalf("expected status=expired after terminal expired_token error, got %q", connAfter.Status)
	}
}
