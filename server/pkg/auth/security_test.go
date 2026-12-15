package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/config"
	guildcrypto "guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

// Finding #1: Prevent account takeover via external_id rebinding or managed account auto-linking.
func TestFederatedLinkingRejectsExternalIDHijackAndManagedAccountTakeover(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	store := NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, "Security Org")
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	// 1. Existing already-linked OIDC user with external_id="ext-oidc-victim".
	extOIDC := "ext-oidc-victim"
	victim, err := store.UpsertFederatedUser(ctx, FederatedLoginSyncInput{
		OrgID:        orgID,
		IdentityType: ProtocolOIDC,
		Issuer:       "https://idp-a.example.com",
		Subject:      "sub-victim",
		ExternalID:   &extOIDC,
		Email:        "victim@example.com",
		Role:         "admin",
	})
	if err != nil {
		t.Fatalf("seed victim: %v", err)
	}

	// Attacker from different (issuer, subject) presenting victim's external_id MUST be rejected with 409 external_id_taken.
	_, err = store.UpsertFederatedUser(ctx, FederatedLoginSyncInput{
		OrgID:        orgID,
		IdentityType: ProtocolSAML,
		Issuer:       "https://idp-evil.example.com",
		Subject:      "sub-attacker",
		ExternalID:   &extOIDC,
		Email:        "attacker@example.com",
		Role:         "member",
	})
	if apiErr, ok := err.(*APIError); !ok || apiErr.Status != http.StatusConflict || apiErr.Code != "external_id_taken" {
		t.Fatalf("expected 409 external_id_taken when rebinding linked OIDC account, got %T %+v", err, err)
	}

	// Verify victim's binding was NOT modified.
	victimAfter, err := store.GetUser(ctx, victim.ID)
	if err != nil {
		t.Fatalf("GetUser victim: %v", err)
	}
	if victimAfter.IdentityType != ProtocolOIDC || victimAfter.OIDCSubject == nil || *victimAfter.OIDCSubject != "sub-victim" {
		t.Fatalf("victim account was hijacked! got %+v", victimAfter)
	}

	// 2. Pre-existing 'managed' account (oidc_subject IS NULL) with external_id & email.
	managedID := guildcrypto.UUIDv7()
	extManaged := "ext-managed-1"
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, external_id, active)
		VALUES ($1, $2, 'managed@example.com', 'bcrypt-hash', 'admin', 'managed', $3, true)`,
		managedID, orgID, extManaged)

	// Attempting to link onto managed account via external_id MUST fail with 409 external_id_taken.
	_, err = store.UpsertFederatedUser(ctx, FederatedLoginSyncInput{
		OrgID:        orgID,
		IdentityType: ProtocolOIDC,
		Issuer:       "https://idp-a.example.com",
		Subject:      "sub-managed-hijack-ext",
		ExternalID:   &extManaged,
		Email:        "other@example.com",
		Role:         "member",
	})
	if apiErr, ok := err.(*APIError); !ok || apiErr.Status != http.StatusConflict || apiErr.Code != "external_id_taken" {
		t.Fatalf("expected 409 external_id_taken for managed account external_id collision, got %T %+v", err, err)
	}

	// Attempting to auto-link onto managed account via matching email MUST fail with 409 email_taken.
	_, err = store.UpsertFederatedUser(ctx, FederatedLoginSyncInput{
		OrgID:        orgID,
		IdentityType: ProtocolOIDC,
		Issuer:       "https://idp-a.example.com",
		Subject:      "sub-managed-hijack-email",
		Email:        "MANAGED@example.com",
		Role:         "member",
	})
	if apiErr, ok := err.(*APIError); !ok || apiErr.Status != http.StatusConflict || apiErr.Code != "email_taken" {
		t.Fatalf("expected 409 email_taken for managed account email collision, got %T %+v", err, err)
	}

	// 3. Unlinked SCIM account STILL links cleanly via external_id (and rejects second attacker afterward).
	scimID := guildcrypto.UUIDv7()
	extSCIM := "ext-scim-1"
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, external_id, scim_managed, active)
		VALUES ($1, $2, 'scim-user@example.com', '', 'member', 'scim', $3, true, true)`,
		scimID, orgID, extSCIM)

	linked, err := store.UpsertFederatedUser(ctx, FederatedLoginSyncInput{
		OrgID:        orgID,
		IdentityType: ProtocolOIDC,
		Issuer:       "https://idp-a.example.com",
		Subject:      "sub-scim-owner",
		ExternalID:   &extSCIM,
		Email:        "scim-user@example.com",
		Role:         "member",
	})
	if err != nil || linked.ID != scimID {
		t.Fatalf("expected unlinked SCIM account %s to link cleanly, got linked=%+v err=%v", scimID, linked, err)
	}

	// Once linked, a second subject with the same external_id MUST be rejected.
	_, err = store.UpsertFederatedUser(ctx, FederatedLoginSyncInput{
		OrgID:        orgID,
		IdentityType: ProtocolOIDC,
		Issuer:       "https://idp-a.example.com",
		Subject:      "sub-scim-hijacker",
		ExternalID:   &extSCIM,
		Email:        "scim-hijacker@example.com",
		Role:         "member",
	})
	if apiErr, ok := err.(*APIError); !ok || apiErr.Status != http.StatusConflict || apiErr.Code != "external_id_taken" {
		t.Fatalf("expected 409 external_id_taken after SCIM account was already linked, got %T %+v", err, err)
	}
}

// Finding #2: OIDC email_verified enforcement (case-insensitive "email", same-source check,
// no false->true fallthrough, and no silent bypass when linking pre-provisioned SCIM accounts).
func TestOIDCEmailVerifiedEnforcementAndSameSource(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	var (
		mu             sync.Mutex
		idTokenClaims  map[string]any
		userinfoClaims map[string]any
		idpURL         string
	)
	idpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		idC := idTokenClaims
		uiC := userinfoClaims
		mu.Unlock()
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 idpURL,
				"authorization_endpoint": idpURL + "/authorize",
				"token_endpoint":         idpURL + "/token",
				"userinfo_endpoint":      idpURL + "/userinfo",
			})
		case "/token":
			tokClaims := map[string]any{
				"iss": idpURL,
				"aud": "client-1",
				"exp": time.Now().Add(time.Hour).Unix(),
			}
			for k, v := range idC {
				tokClaims[k] = v
			}
			idTok, _ := guildcrypto.SignHS256JWT("k", tokClaims)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "tok-1",
				"id_token":     idTok,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(uiC)
		default:
			http.NotFound(w, r)
		}
	}))
	defer idpSrv.Close()
	idpURL = idpSrv.URL

	masterKeyHex := strings.Repeat("33", 32)
	masterKey, _ := guildcrypto.MasterKeyBytes(masterKeyHex)
	cfg := &config.Config{
		APIURL:       "http://127.0.0.1:8080",
		OrgName:      "Email Verify Org",
		JWTSecret:    "jwt-secret-email-verify",
		MasterKeyHex: masterKeyHex,
	}
	store := NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	h := NewHandler(store, nil, cfg, masterKey, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	runOIDCLogin := func(t *testing.T, slug string, idC, uiC map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		mu.Lock()
		idTokenClaims = idC
		userinfoClaims = uiC
		mu.Unlock()

		nonce, _ := guildcrypto.RandomToken()
		loginRec := httptest.NewRecorder()
		mux.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?provider="+slug+"&nonce="+nonce, nil))
		if loginRec.Code != http.StatusFound {
			t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
		}
		loc, _ := url.Parse(loginRec.Header().Get("Location"))
		state := loc.Query().Get("state")
		nonceCookie := loginRec.Result().Cookies()[0]

		cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=c1&state="+url.QueryEscape(state), nil)
		cbReq.AddCookie(nonceCookie)
		cbRec := httptest.NewRecorder()
		mux.ServeHTTP(cbRec, cbReq)
		return cbRec
	}

	// Create 3 providers: default email, uppercase "EMAIL", and custom "corp.mail".
	for _, spec := range []struct {
		slug       string
		emailClaim string
	}{
		{"std-oidc", ""},
		{"upper-email-oidc", "EMAIL"},
		{"custom-mail-oidc", "corp.mail"},
	} {
		if _, err := store.CreateAuthProvider(ctx, orgID, masterKey, AuthProviderInput{
			Slug:     spec.slug,
			Name:     spec.slug,
			Protocol: ProtocolOIDC,
			Config: AuthProviderConfig{OIDC: &OIDCProviderConfig{
				Issuer:     idpURL,
				ClientID:   "client-1",
				EmailClaim: spec.emailClaim,
			}},
		}); err != nil {
			t.Fatalf("CreateAuthProvider %s: %v", spec.slug, err)
		}
	}

	// 2a. userinfo has email_verified=false while id_token has email_verified=true -> MUST reject!
	rec := runOIDCLogin(t, "std-oidc",
		map[string]any{"sub": "s1", "email": "s1@example.com", "email_verified": true},
		map[string]any{"sub": "s1", "email": "s1@example.com", "email_verified": false},
	)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when userinfo email_verified=false even if id_token=true, got %d %s", rec.Code, rec.Body.String())
	}

	// 2b. Same-source check: userinfo supplies email WITHOUT email_verified while id_token has email_verified=true -> MUST reject!
	rec = runOIDCLogin(t, "std-oidc",
		map[string]any{"sub": "s2", "email": "other@example.com", "email_verified": true},
		map[string]any{"sub": "s2", "email": "victim@example.com"},
	)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when email source omits email_verified, got %d %s", rec.Code, rec.Body.String())
	}

	// 2c. Uppercase EmailClaim="EMAIL" MUST still require verified email!
	rec = runOIDCLogin(t, "upper-email-oidc",
		map[string]any{"sub": "s3"},
		map[string]any{"sub": "s3", "EMAIL": "s3@example.com"},
	)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for uppercase EMAIL claim without email_verified=true, got %d %s", rec.Code, rec.Body.String())
	}

	// 2d. Custom email_claim with explicit email_verified=false in same source -> MUST reject!
	rec = runOIDCLogin(t, "custom-mail-oidc",
		map[string]any{"sub": "s4"},
		map[string]any{"sub": "s4", "corp": map[string]any{"mail": "s4@example.com"}, "email_verified": false},
	)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for custom email_claim when email_verified=false, got %d %s", rec.Code, rec.Body.String())
	}

	// 2e. Custom email_claim without email_verified MUST NOT auto-link onto a pre-provisioned SCIM account!
	scimID := guildcrypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, scim_managed, active)
		 VALUES ($1, $2, 'scim-target@example.com', '', 'admin', 'scim', true, true)`,
		scimID, orgID,
	); err != nil {
		t.Fatalf("insert scim user: %v", err)
	}
	rec = runOIDCLogin(t, "custom-mail-oidc",
		map[string]any{"sub": "s5-unverified"},
		map[string]any{"sub": "s5-unverified", "corp": map[string]any{"mail": "scim-target@example.com"}},
	)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when unverified custom email_claim tries to link SCIM account, got %d %s", rec.Code, rec.Body.String())
	}

	// 2f. Custom email_claim WITH email_verified=true in same source DOES link the SCIM account!
	rec = runOIDCLogin(t, "custom-mail-oidc",
		map[string]any{"sub": "s5-verified"},
		map[string]any{"sub": "s5-verified", "corp": map[string]any{"mail": "scim-target@example.com"}, "email_verified": true},
	)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 when verified custom email_claim links SCIM account, got %d %s", rec.Code, rec.Body.String())
	}
	u, err := store.FindByOIDCSubject(ctx, orgID, idpURL, "s5-verified")
	if err != nil || u == nil || u.ID != scimID {
		t.Fatalf("expected linked SCIM user %s, got u=%+v err=%v", scimID, u, err)
	}
}

// Finding #6: OIDC SSRF protection against link-local & cloud metadata IPs/hostnames.
func TestOIDCSSRFMetadataProtection(t *testing.T) {
	blockedHosts := []string{
		"169.254.169.254",
		"169.254.0.1",
		"::ffff:169.254.169.254",
		"fe80::1",
		"fe80::1%eth0",
		"fd00:ec2::254",
		"metadata.google.internal",
		"metadata.google.internal.",
		"foo.metadata.google.internal",
		"metadata.goog",
		"METADATA.GOOG",
	}
	for _, host := range blockedHosts {
		if !isBlockedMetadataHost(host) {
			t.Fatalf("expected %q to be blocked as metadata/link-local", host)
		}
	}

	allowedHosts := []string{
		"127.0.0.1",
		"::1",
		"localhost",
		"10.96.0.10",
		"172.16.0.5",
		"192.168.1.50",
		"keycloak.identity.svc.cluster.local",
		"accounts.google.com",
	}
	for _, host := range allowedHosts {
		if isBlockedMetadataHost(host) {
			t.Fatalf("expected %q to be allowed", host)
		}
	}

	// validateProviderURL and validateIdentityEndpoint must reject metadata endpoints.
	for _, raw := range []string{
		"https://169.254.169.254/latest/meta-data",
		"https://[fe80::1]/oidc",
		"https://[fd00:ec2::254]/latest",
		"https://metadata.google.internal/computeMetadata/v1",
		"https://metadata.goog/computeMetadata/v1",
	} {
		if _, err := validateProviderURL(raw, "config.issuer", false); err == nil {
			t.Fatalf("validateProviderURL should reject %q", raw)
		}
		if _, err := validateIdentityEndpoint(raw); err == nil {
			t.Fatalf("validateIdentityEndpoint should reject %q", raw)
		}
	}

	// DialContext guard directly blocks metadata IPs & hostnames while allowing loopback!
	dialFn := oidcSafeDialContext(nil)
	ctx := context.Background()
	for _, addr := range []string{
		"169.254.169.254:80",
		"[fe80::1]:443",
		"[fd00:ec2::254]:80",
		"metadata.google.internal:80",
		"metadata.goog:443",
	} {
		if conn, err := dialFn(ctx, "tcp", addr); err == nil {
			_ = conn.Close()
			t.Fatalf("oidcSafeDialContext should have blocked %q", addr)
		}
	}

	// Loopback httptest server MUST still succeed through newOIDCHTTPClient.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	client := newOIDCHTTPClient(5 * time.Second)
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("expected loopback request via newOIDCHTTPClient to succeed, got %v", err)
	}
	_ = resp.Body.Close()
}

// Finding #7: Validate avatar_url scheme on OIDC, SAML, and upsertFederatedUserTx.
func TestSanitizeAvatarURLAndPersistence(t *testing.T) {
	validCases := map[string]string{
		"https://cdn.example.com/a.png":         "https://cdn.example.com/a.png",
		"  http://avatars.example.org/u/1.jpg ": "http://avatars.example.org/u/1.jpg",
		"HTTPS://CDN.EXAMPLE.COM/pic":           "HTTPS://CDN.EXAMPLE.COM/pic",
	}
	for in, want := range validCases {
		if got := sanitizeAvatarURL(in); got != want {
			t.Fatalf("sanitizeAvatarURL(%q) = %q, want %q", in, got, want)
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"javascript:alert(1)",
		"JAVASCRIPT:alert(1)",
		"data:image/svg+xml,<svg onload=alert(1)>",
		"file:///etc/passwd",
		"ftp://example.com/a.png",
		"//evil.example.com/a.png",
		"https://",
		"https://:8080/a.png",
		"https://example.com/" + strings.Repeat("a", 2048),
	}
	for _, in := range invalidCases {
		if got := sanitizeAvatarURL(in); got != "" {
			t.Fatalf("sanitizeAvatarURL(%q) = %q, want empty string", in, got)
		}
	}

	// Also verify upsertFederatedUserTx strips malicious avatar_url even when called directly.
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	store := NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, "Avatar Org")
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	evilAvatar := "javascript:alert(1)"
	u, err := store.UpsertFederatedUser(ctx, FederatedLoginSyncInput{
		OrgID:        orgID,
		IdentityType: ProtocolOIDC,
		Issuer:       "https://idp.example.com",
		Subject:      "avatar-sub",
		Email:        "avatar@example.com",
		AvatarURL:    &evilAvatar,
		Role:         "member",
	})
	if err != nil {
		t.Fatalf("UpsertFederatedUser: %v", err)
	}
	if u.AvatarURL != nil {
		t.Fatalf("expected javascript: avatar_url to be stripped to nil, got %q", *u.AvatarURL)
	}
}

// Finding #8: Trailing-slash OIDC issuer (e.g. Auth0) normalized consistently on login, lookup, and refresh.
func TestOIDCTrailingSlashIssuerNormalizationAndRecheck(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	var idpURL string
	idpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		issWithSlash := idpURL + "/"
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 issWithSlash,
				"authorization_endpoint": idpURL + "/authorize",
				"token_endpoint":         idpURL + "/token",
				"userinfo_endpoint":      idpURL + "/userinfo",
			})
		case "/token":
			idTok, _ := guildcrypto.SignHS256JWT("auth0-key", map[string]any{
				"iss":            issWithSlash,
				"sub":            "auth0|user-1",
				"aud":            "auth0-client",
				"exp":            time.Now().Add(time.Hour).Unix(),
				"email":          "ada@auth0.example.com",
				"email_verified": true,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "access-1",
				"refresh_token": "refresh-1",
				"id_token":      idTok,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            "auth0|user-1",
				"email":          "ada@auth0.example.com",
				"email_verified": true,
				"picture":        "javascript:alert(1)",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idpSrv.Close()
	idpURL = idpSrv.URL

	masterKeyHex := strings.Repeat("55", 32)
	masterKey, _ := guildcrypto.MasterKeyBytes(masterKeyHex)
	cfg := &config.Config{
		APIURL:       "http://127.0.0.1:8080",
		OrgName:      "Auth0 Org",
		JWTSecret:    "jwt-secret-auth0",
		MasterKeyHex: masterKeyHex,
	}
	store := NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	if _, err := store.CreateAuthProvider(ctx, orgID, masterKey, AuthProviderInput{
		Slug:         "auth0",
		Name:         "Auth0",
		Protocol:     ProtocolOIDC,
		ClientSecret: "auth0-secret",
		Config: AuthProviderConfig{OIDC: &OIDCProviderConfig{
			Issuer:   idpURL + "/",
			ClientID: "auth0-client",
		}},
	}); err != nil {
		t.Fatalf("CreateAuthProvider: %v", err)
	}

	recheck := NewIDPRecheck(store, cfg, masterKey, nil)
	h := NewHandler(store, recheck, cfg, masterKey, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	nonce, _ := guildcrypto.RandomToken()
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?provider=auth0&nonce="+nonce, nil))
	loc, _ := url.Parse(loginRec.Header().Get("Location"))
	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=c&state="+url.QueryEscape(loc.Query().Get("state")), nil)
	cbReq.AddCookie(loginRec.Result().Cookies()[0])
	cbRec := httptest.NewRecorder()
	mux.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound {
		t.Fatalf("callback failed: %d %s", cbRec.Code, cbRec.Body.String())
	}

	// Stored oidc_issuer must be normalized (no trailing slash), and avatar_url javascript: stripped!
	u, err := store.FindByOIDCSubject(ctx, orgID, idpURL, "auth0|user-1")
	if err != nil || u == nil {
		t.Fatalf("FindByOIDCSubject (no slash): u=%+v err=%v", u, err)
	}
	if u.OIDCIssuer == nil || *u.OIDCIssuer != idpURL {
		t.Fatalf("expected normalized oidc_issuer=%q, got %v", idpURL, u.OIDCIssuer)
	}
	if u.AvatarURL != nil {
		t.Fatalf("expected javascript: picture stripped on OIDC login, got %q", *u.AvatarURL)
	}
	// Lookup with trailing slash MUST also match!
	if u2, err := store.FindByOIDCSubject(ctx, orgID, idpURL+"/", "auth0|user-1"); err != nil || u2 == nil || u2.ID != u.ID {
		t.Fatalf("FindByOIDCSubject (with slash): u=%+v err=%v", u2, err)
	}
	// GetAuthProviderByIssuer with trailing slash MUST match!
	if prov, err := store.GetAuthProviderByIssuer(ctx, orgID, idpURL+"/"); err != nil || prov == nil {
		t.Fatalf("GetAuthProviderByIssuer (with slash): prov=%+v err=%v", prov, err)
	}

	// RefreshAndSync MUST succeed!
	if _, err := recheck.RefreshAndSync(ctx, u); err != nil {
		t.Fatalf("RefreshAndSync failed for trailing-slash Auth0 issuer: %v", err)
	}

	// Even if a pre-existing legacy DB row had a trailing slash in users.oidc_issuer, RefreshAndSync MUST still succeed!
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_issuer = $2 WHERE id = $1`, u.ID, idpURL+"/"); err != nil {
		t.Fatalf("set legacy trailing slash: %v", err)
	}
	legacyUser, err := store.GetUser(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetUser legacy: %v", err)
	}
	if _, err := recheck.RefreshAndSync(ctx, legacyUser); err != nil {
		t.Fatalf("RefreshAndSync failed for legacy trailing-slash users.oidc_issuer row: %v", err)
	}
}

// Finding #9: handleRefresh must not fail with 401 for DB OIDC providers without refresh tokens
// simply because env h.cfg.OIDC is also configured.
func TestHandleRefreshDBOIDCWithoutRefreshTokenWhenEnvOIDCSet(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	// Mock DB OIDC provider that does NOT return a refresh_token (like Google Workspace without offline_access).
	var dbIDPURL string
	dbIDPSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 dbIDPURL,
				"authorization_endpoint": dbIDPURL + "/authorize",
				"token_endpoint":         dbIDPURL + "/token",
				"userinfo_endpoint":      dbIDPURL + "/userinfo",
			})
		case "/token":
			idTok, _ := guildcrypto.SignHS256JWT("google-key", map[string]any{
				"iss":            dbIDPURL,
				"sub":            "google-sub-1",
				"aud":            "google-client",
				"exp":            time.Now().Add(time.Hour).Unix(),
				"email":          "grace@workspace.example.com",
				"email_verified": true,
			})
			// Deliberately omit refresh_token!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "google-access",
				"id_token":     idTok,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub":            "google-sub-1",
				"email":          "grace@workspace.example.com",
				"email_verified": true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer dbIDPSrv.Close()
	dbIDPURL = dbIDPSrv.URL

	// Mock env OIDC provider (issues refresh token and can refuse grant).
	envOIDC := testutil.NewMockOIDCServer("env-client", "env-secret", testutil.MockOIDCProfile{
		Subject:       "env-sub-1",
		Email:         "env-user@example.com",
		EmailVerified: true,
	})
	defer envOIDC.Close()

	masterKeyHex := strings.Repeat("77", 32)
	masterKey, _ := guildcrypto.MasterKeyBytes(masterKeyHex)
	cfg := &config.Config{
		APIURL:       "http://127.0.0.1:8080",
		OrgName:      "Refresh Org",
		JWTSecret:    "jwt-secret-refresh",
		MasterKeyHex: masterKeyHex,
		OIDC: &config.OIDCConfig{
			Issuer:       envOIDC.Issuer(),
			ClientID:     "env-client",
			ClientSecret: "env-secret",
			RolesClaim:   config.DefaultOIDCRolesClaim,
			AdminRole:    config.DefaultOIDCAdminRole,
			GroupsClaim:  config.DefaultOIDCGroupsClaim,
		},
	}

	store := NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	if _, err := store.CreateAuthProvider(ctx, orgID, masterKey, AuthProviderInput{
		Slug:         "google-ws",
		Name:         "Google Workspace",
		Protocol:     ProtocolOIDC,
		ClientSecret: "google-secret",
		Config: AuthProviderConfig{OIDC: &OIDCProviderConfig{
			Issuer:   dbIDPURL,
			ClientID: "google-client",
			Scopes:   "openid email profile",
		}},
	}); err != nil {
		t.Fatalf("CreateAuthProvider: %v", err)
	}

	recheck := NewIDPRecheck(store, cfg, masterKey, nil)
	h := NewHandler(store, recheck, cfg, masterKey, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	loginVia := func(providerSlug string) string {
		t.Helper()
		nonce, _ := guildcrypto.RandomToken()
		lRec := httptest.NewRecorder()
		mux.ServeHTTP(lRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?provider="+providerSlug+"&nonce="+nonce, nil))
		if lRec.Code != http.StatusFound {
			t.Fatalf("login %s failed: %d %s", providerSlug, lRec.Code, lRec.Body.String())
		}
		loc, _ := url.Parse(lRec.Header().Get("Location"))
		cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=c&state="+url.QueryEscape(loc.Query().Get("state")), nil)
		cbReq.AddCookie(lRec.Result().Cookies()[0])
		cbRec := httptest.NewRecorder()
		mux.ServeHTTP(cbRec, cbReq)
		if cbRec.Code != http.StatusFound {
			t.Fatalf("callback %s failed: %d %s", providerSlug, cbRec.Code, cbRec.Body.String())
		}
		redir, _ := url.Parse(cbRec.Header().Get("Location"))
		frag, _ := url.ParseQuery(redir.Fragment)
		return frag.Get("oidc_token")
	}

	// 1. User logs in via DB OIDC provider without refresh token -> POST /api/v1/auth/refresh MUST succeed (200)!
	googleTok := loginVia("google-ws")
	refReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	refReq.Header.Set("Authorization", "Bearer "+googleTok)
	refRec := httptest.NewRecorder()
	mux.ServeHTTP(refRec, refReq)
	if refRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/v1/auth/refresh for DB OIDC without refresh token, got %d %s", refRec.Code, refRec.Body.String())
	}

	// 2. Deactivating that user MUST still cause /api/v1/auth/refresh to fail with 403!
	googleUser, err := store.FindByOIDCSubject(ctx, orgID, dbIDPURL, "google-sub-1")
	if err != nil || googleUser == nil {
		t.Fatalf("FindByOIDCSubject google: %+v err=%v", googleUser, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET active = false WHERE id = $1`, googleUser.ID); err != nil {
		t.Fatalf("deactivate google user: %v", err)
	}
	refReq2 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	refReq2.Header.Set("Authorization", "Bearer "+googleTok)
	refRec2 := httptest.NewRecorder()
	mux.ServeHTTP(refRec2, refReq2)
	if refRec2.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on /api/v1/auth/refresh for deactivated user, got %d %s", refRec2.Code, refRec2.Body.String())
	}

	// 3. User with stored oidc_identities row (env OIDC) STILL runs RefreshAndSync and fails with 401 on invalid_grant!
	envTok := loginVia(EnvDefaultProviderSlug)
	envOIDC.SetRefuseRefreshGrant(true)
	envRefReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
	envRefReq.Header.Set("Authorization", "Bearer "+envTok)
	envRefRec := httptest.NewRecorder()
	mux.ServeHTTP(envRefRec, envRefReq)
	if envRefRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when oidc_identities refresh grant is refused, got %d %s", envRefRec.Code, envRefRec.Body.String())
	}
}
