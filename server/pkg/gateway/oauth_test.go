package gateway

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
			hdrs, herr := mgr.ResolveMemberHeaders(ctx, orgID, userID, "tracker", true)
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
