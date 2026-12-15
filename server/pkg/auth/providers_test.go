package auth_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

func generateTestCertPEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(42),
		Subject:      pkix.Name{CommonName: "Test Provider Cert"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestAuthProviderCRUDValidationAndSecretRedaction(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	store := auth.NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, "Providers Org")
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	masterKey, _ := crypto.MasterKeyBytes(strings.Repeat("cd", 32))
	boolPtr := func(b bool) *bool { return &b }

	// Validation rejections.
	badCases := []auth.AuthProviderInput{
		{Slug: "Bad_Slug!", Name: "Bad", Protocol: "oidc", Config: auth.AuthProviderConfig{OIDC: &auth.OIDCProviderConfig{Issuer: "https://idp.example.com", ClientID: "cid"}}},
		{Slug: "-leading", Name: "Bad", Protocol: "oidc", Config: auth.AuthProviderConfig{OIDC: &auth.OIDCProviderConfig{Issuer: "https://idp.example.com", ClientID: "cid"}}},
		{Slug: "non-https", Name: "Bad", Protocol: "oidc", Config: auth.AuthProviderConfig{OIDC: &auth.OIDCProviderConfig{Issuer: "http://idp.example.com", ClientID: "cid"}}},
		{Slug: "bad-proto", Name: "Bad", Protocol: "ldap"},
		{Slug: "bad-cert", Name: "Bad SAML", Protocol: "saml", Config: auth.AuthProviderConfig{SAML: &auth.SAMLProviderConfig{IDPEntityID: "https://idp.example.com", IDPSSOURL: "https://idp.example.com/sso", IDPCertificatePEM: "not-a-cert"}}},
	}
	for _, tc := range badCases {
		if _, err := store.CreateAuthProvider(ctx, orgID, masterKey, tc); err == nil {
			t.Fatalf("expected validation error for %+v", tc)
		}
	}

	// Create first OIDC provider (default=true) with secret.
	p1, err := store.CreateAuthProvider(ctx, orgID, masterKey, auth.AuthProviderInput{
		Slug:         "okta-oidc",
		Name:         "Okta OIDC",
		Protocol:     auth.ProtocolOIDC,
		IsDefault:    boolPtr(true),
		ClientSecret: "super-secret-value-123",
		Config: auth.AuthProviderConfig{OIDC: &auth.OIDCProviderConfig{
			Issuer:      "https://acme.okta.com/oauth2/default/",
			ClientID:    "okta-client-1",
			GroupsClaim: "okta_groups",
		}},
	})
	if err != nil {
		t.Fatalf("CreateAuthProvider p1: %v", err)
	}
	if !p1.HasSecret || !p1.IsDefault || p1.Source != auth.ProviderSourceDB {
		t.Fatalf("unexpected p1: %+v", p1)
	}
	if p1.Config.OIDC == nil || p1.Config.OIDC.Issuer != "https://acme.okta.com/oauth2/default" {
		t.Fatalf("expected trailing slash trimmed on issuer, got %+v", p1.Config.OIDC)
	}

	// Secret must NEVER appear in serialized JSON.
	rawJSON, err := json.Marshal(p1)
	if err != nil {
		t.Fatalf("marshal p1: %v", err)
	}
	if strings.Contains(string(rawJSON), "super-secret-value-123") || strings.Contains(string(rawJSON), "secret_enc") {
		t.Fatalf("provider JSON leaked secret material: %s", rawJSON)
	}

	// Decrypt secret via Store method.
	dec, err := store.DecryptProviderSecret(masterKey, p1.SecretEnc())
	if err != nil || dec != "super-secret-value-123" {
		t.Fatalf("DecryptProviderSecret: got %q err=%v", dec, err)
	}

	// Duplicate slug fails with 409.
	if _, err := store.CreateAuthProvider(ctx, orgID, masterKey, auth.AuthProviderInput{
		Slug:     "okta-oidc",
		Name:     "Dup",
		Protocol: auth.ProtocolOIDC,
		Config:   auth.AuthProviderConfig{OIDC: &auth.OIDCProviderConfig{Issuer: "https://other.example.com", ClientID: "c2"}},
	}); err == nil {
		t.Fatal("expected conflict for duplicate slug")
	} else if apiErr, ok := err.(*auth.APIError); !ok || apiErr.Status != http.StatusConflict {
		t.Fatalf("expected 409 APIError, got %T %v", err, err)
	}

	// Update p1 with empty ClientSecret -> preserves existing secret!
	p1Updated, err := store.UpdateAuthProvider(ctx, orgID, p1.ID, masterKey, auth.AuthProviderInput{
		Name:   "Okta OIDC Renamed",
		Config: p1.Config,
	})
	if err != nil {
		t.Fatalf("UpdateAuthProvider preserve secret: %v", err)
	}
	decAfter, err := store.DecryptProviderSecret(masterKey, p1Updated.SecretEnc())
	if err != nil || decAfter != "super-secret-value-123" {
		t.Fatalf("expected preserved secret, got %q err=%v", decAfter, err)
	}

	// Create second SAML provider with is_default=true -> atomically clears p1's is_default!
	p2, err := store.CreateAuthProvider(ctx, orgID, masterKey, auth.AuthProviderInput{
		Slug:      "entra-saml",
		Name:      "Entra SAML",
		Protocol:  auth.ProtocolSAML,
		IsDefault: boolPtr(true),
		Config: auth.AuthProviderConfig{SAML: &auth.SAMLProviderConfig{
			IDPEntityID:       "https://sts.windows.net/tenant-1/",
			IDPSSOURL:         "https://login.microsoftonline.com/tenant-1/saml2",
			IDPCertificatePEM: generateTestCertPEM(t),
		}},
	})
	if err != nil {
		t.Fatalf("CreateAuthProvider p2: %v", err)
	}
	if !p2.IsDefault || !p2.Config.SAML.WantSignedAssertions() {
		t.Fatalf("unexpected p2: %+v", p2)
	}

	p1Reloaded, err := store.GetAuthProviderByID(ctx, orgID, p1.ID)
	if err != nil {
		t.Fatalf("GetAuthProviderByID p1: %v", err)
	}
	if p1Reloaded.IsDefault {
		t.Fatal("expected p1.IsDefault to be cleared when p2 became default")
	}

	// Delete p1.
	if err := store.DeleteAuthProvider(ctx, orgID, p1.ID); err != nil {
		t.Fatalf("DeleteAuthProvider: %v", err)
	}
	if _, err := store.GetAuthProviderByID(ctx, orgID, p1.ID); err == nil {
		t.Fatal("expected 404 after delete")
	}
}

func TestEnvOIDCFallbackAndPublicDiscovery(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	masterKeyHex := strings.Repeat("ef", 32)
	masterKey, _ := crypto.MasterKeyBytes(masterKeyHex)
	cfg := &config.Config{
		APIURL:       "https://guild.example.com",
		OrgName:      "Env Fallback Org",
		JWTSecret:    "jwt-secret-env-fallback",
		MasterKeyHex: masterKeyHex,
		OIDC: &config.OIDCConfig{
			Issuer:       "https://keycloak.example.com/realms/guild",
			ClientID:     "guild-web",
			ClientSecret: "env-client-secret",
			RolesClaim:   config.DefaultOIDCRolesClaim,
			AdminRole:    config.DefaultOIDCAdminRole,
			GroupsClaim:  config.DefaultOIDCGroupsClaim,
		},
	}

	store := auth.NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}

	// Seed an admin user + session for admin routes.
	admin, adminTok, err := store.ResolveAndSyncOIDCLogin(ctx, auth.OIDCLoginSyncInput{
		OrgID:                 orgID,
		Issuer:                cfg.OIDC.Issuer,
		Subject:               "admin-sub",
		Email:                 "admin@example.com",
		Role:                  "admin",
		OIDCRoles:             []string{"guild-admin"},
		TokenEndpoint:         "https://keycloak.example.com/token",
		EncryptedRefreshToken: "enc-rt",
		ProviderKey:           cfg.OIDC.ProviderKey(),
		EncryptedIDToken:      "enc-id",
		IDTokenExpiresAt:      time.Now().Add(time.Hour),
	})
	if err != nil || admin == nil {
		t.Fatalf("seed admin: %v", err)
	}

	h := auth.NewHandler(store, nil, cfg, masterKey, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Public discovery shows env OIDC provider.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/providers", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /providers: %d %s", rec.Code, rec.Body.String())
	}
	var pubResp struct {
		Providers []auth.PublicAuthProvider `json:"providers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pubResp); err != nil {
		t.Fatalf("decode /providers: %v", err)
	}
	if len(pubResp.Providers) != 1 || pubResp.Providers[0].Slug != "default" || pubResp.Providers[0].LoginURL != "/api/v1/auth/oidc/login?provider=default" || !pubResp.Providers[0].AutoRedirect {
		t.Fatalf("unexpected public providers: %+v", pubResp.Providers)
	}

	// 2. Backward-compatible /api/v1/auth/oidc/status returns configured:true + providers array.
	statRec := httptest.NewRecorder()
	mux.ServeHTTP(statRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/status", nil))
	var statBody map[string]any
	_ = json.Unmarshal(statRec.Body.Bytes(), &statBody)
	if statBody["configured"] != true {
		t.Fatalf("expected configured=true, got %+v", statBody)
	}

	// 3. Env provider is read-only on PUT/DELETE.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v1/admin/auth/providers/env-default", nil)
	delReq.Header.Set("Authorization", "Bearer "+adminTok)
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 deleting env-default, got %d", delRec.Code)
	}

	// 4. Adding a DB OIDC provider with the same issuer shadows env-default without duplication.
	createBody := `{"slug":"kc-db","name":"Keycloak DB","protocol":"oidc","config":{"issuer":"https://keycloak.example.com/realms/guild","client_id":"guild-web-2"}}`
	cReq := httptest.NewRequest(http.MethodPost, "/api/v1/admin/auth/providers", bytes.NewBufferString(createBody))
	cReq.Header.Set("Authorization", "Bearer "+adminTok)
	cRec := httptest.NewRecorder()
	mux.ServeHTTP(cRec, cReq)
	if cRec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/auth/providers: %d %s", cRec.Code, cRec.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v1/admin/auth/providers", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminTok)
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	var adminList struct {
		Providers []auth.AuthProvider `json:"providers"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &adminList)
	if len(adminList.Providers) != 1 || adminList.Providers[0].Slug != "kc-db" || adminList.Providers[0].Source != auth.ProviderSourceDB {
		t.Fatalf("expected env provider to be shadowed by same-issuer DB provider, got %+v", adminList.Providers)
	}

	// 5. Single DB provider exposes auto_redirect=true on public discovery even when unset in config.
	singleRec := httptest.NewRecorder()
	mux.ServeHTTP(singleRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/providers", nil))
	var singlePub struct {
		Providers []auth.PublicAuthProvider `json:"providers"`
	}
	_ = json.Unmarshal(singleRec.Body.Bytes(), &singlePub)
	if len(singlePub.Providers) != 1 || !singlePub.Providers[0].AutoRedirect {
		t.Fatalf("expected single DB provider to expose auto_redirect=true, got %+v", singlePub.Providers)
	}

	// 6. With multiple enabled providers, auto_redirect reflects each provider's explicit config.
	createSecond := `{"slug":"okta-db","name":"Okta","protocol":"oidc","config":{"issuer":"https://okta.example.com","client_id":"okta-web","auto_redirect":true}}`
	c2Req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/auth/providers", bytes.NewBufferString(createSecond))
	c2Req.Header.Set("Authorization", "Bearer "+adminTok)
	c2Rec := httptest.NewRecorder()
	mux.ServeHTTP(c2Rec, c2Req)
	if c2Rec.Code != http.StatusCreated {
		t.Fatalf("POST second provider: %d %s", c2Rec.Code, c2Rec.Body.String())
	}

	multiRec := httptest.NewRecorder()
	mux.ServeHTTP(multiRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/providers", nil))
	var multiPub struct {
		Providers []auth.PublicAuthProvider `json:"providers"`
	}
	_ = json.Unmarshal(multiRec.Body.Bytes(), &multiPub)
	if len(multiPub.Providers) != 2 {
		t.Fatalf("expected 2 public providers, got %+v", multiPub.Providers)
	}
	bySlug := map[string]auth.PublicAuthProvider{}
	for _, p := range multiPub.Providers {
		bySlug[p.Slug] = p
	}
	if bySlug["kc-db"].AutoRedirect {
		t.Fatalf("expected kc-db auto_redirect=false in multi-provider config, got %+v", bySlug["kc-db"])
	}
	if !bySlug["okta-db"].AutoRedirect {
		t.Fatalf("expected okta-db auto_redirect=true in multi-provider config, got %+v", bySlug["okta-db"])
	}
}

func TestMultiProviderOIDCLoginCustomClaimsAndTestEndpoint(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	// Spin up a mock OIDC IdP on loopback.
	var idpURL string
	idpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 idpURL,
				"authorization_endpoint": idpURL + "/authorize",
				"token_endpoint":         idpURL + "/token",
				"userinfo_endpoint":      idpURL + "/userinfo",
				"jwks_uri":               idpURL + "/jwks",
			})
		case "/jwks":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []any{map[string]any{"kty": "RSA", "kid": "k1"}},
			})
		case "/token":
			idTok, _ := crypto.SignHS256JWT("idp-key", map[string]any{
				"iss": idpURL,
				"sub": "custom-sub-42",
				"aud": "corp-client-id",
				"exp": time.Now().Add(time.Hour).Unix(),
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "opaque-access",
				"refresh_token": "refresh-tok-42",
				"id_token":      idTok,
			})
		case "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sub": "custom-sub-42",
				"corp": map[string]any{
					"mail":      "dana@corp.example.com",
					"full_name": "Dana Custom",
					"avatar":    "https://cdn.corp.example.com/dana.png",
				},
				"corp_groups": []string{"/platform", "data"},
				"corp_roles":  []string{"super-admin", "mcp:linear"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idpSrv.Close()
	idpURL = idpSrv.URL

	masterKeyHex := strings.Repeat("12", 32)
	masterKey, _ := crypto.MasterKeyBytes(masterKeyHex)
	cfg := &config.Config{
		APIURL:       "http://127.0.0.1:8080",
		OrgName:      "Custom OIDC Org",
		JWTSecret:    "jwt-secret-custom-oidc",
		MasterKeyHex: masterKeyHex,
	}
	store := auth.NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}

	prov, err := store.CreateAuthProvider(ctx, orgID, masterKey, auth.AuthProviderInput{
		Slug:         "corp-oidc",
		Name:         "Corp Custom OIDC",
		Protocol:     auth.ProtocolOIDC,
		ClientSecret: "corp-secret",
		Config: auth.AuthProviderConfig{OIDC: &auth.OIDCProviderConfig{
			Issuer:       idpURL,
			ClientID:     "corp-client-id",
			Scopes:       "openid profile corp_claims",
			EmailClaim:   "corp.mail",
			NameClaim:    "corp.full_name",
			PictureClaim: "corp.avatar",
			GroupsClaim:  "corp_groups",
			RolesClaim:   "corp_roles",
			AdminRole:    "super-admin",
		}},
	})
	if err != nil {
		t.Fatalf("CreateAuthProvider: %v", err)
	}

	h := auth.NewHandler(store, nil, cfg, masterKey, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// TestAuthProvider verifies discovery + JWKS.
	testRes, err := h.TestAuthProvider(ctx, orgID, prov.ID)
	if err != nil || !testRes.OK {
		t.Fatalf("TestAuthProvider OIDC: res=%+v err=%v", testRes, err)
	}
	if testRes.Details["jwks_key_count"] != 1 {
		t.Fatalf("expected jwks_key_count=1, got %+v", testRes.Details)
	}

	// Run login -> callback flow with ?provider=corp-oidc.
	nonce, _ := crypto.RandomToken()
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?provider=corp-oidc&nonce="+nonce, nil))
	if loginRec.Code != http.StatusFound {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	loc, _ := url.Parse(loginRec.Header().Get("Location"))
	if loc.Query().Get("scope") != "openid profile corp_claims" {
		t.Fatalf("expected custom scopes, got %q", loc.Query().Get("scope"))
	}
	state := loc.Query().Get("state")
	nonceCookie := loginRec.Result().Cookies()[0]

	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/callback?code=abc&state="+url.QueryEscape(state), nil)
	cbReq.AddCookie(nonceCookie)
	cbRec := httptest.NewRecorder()
	mux.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound {
		t.Fatalf("callback failed: %d %s", cbRec.Code, cbRec.Body.String())
	}

	u, err := store.FindByOIDCSubject(ctx, orgID, idpURL, "custom-sub-42")
	if err != nil || u == nil {
		t.Fatalf("FindByOIDCSubject: u=%+v err=%v", u, err)
	}
	if u.Email != "dana@corp.example.com" || u.Role != "admin" ||
		u.DisplayName == nil || *u.DisplayName != "Dana Custom" ||
		u.AvatarURL == nil || *u.AvatarURL != "https://cdn.corp.example.com/dana.png" {
		t.Fatalf("custom OIDC claims not applied: %+v", u)
	}
}

func TestSCIMPreProvisionedLinkingGroupCoexistenceAndActiveEnforcement(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	store := auth.NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, "SCIM Coexist Org")
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	// Pre-provision Alice via SCIM (identity_type='scim', oidc_issuer/subject NULL, scim_managed=true).
	scimAliceID := crypto.UUIDv7()
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, display_name, given_name, family_name, title, department, external_id, scim_managed, active)
		VALUES ($1, $2, 'alice@acme.example.com', '', 'member', 'scim', 'Alice SCIM', 'Alice', 'Smith', 'Staff Engineer', 'Core', 'scim-ext-alice', true, true)`,
		scimAliceID, orgID)

	// Create one SCIM-managed team and one non-SCIM team, both with Alice as member.
	scimTeamID := crypto.UUIDv7()
	idpTeamID := crypto.UUIDv7()
	mustExec(`INSERT INTO teams (id, org_id, name, external_id, scim_managed) VALUES ($1, $2, 'SCIM-Eng', 'scim-grp-1', true)`, scimTeamID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name, scim_managed) VALUES ($1, $2, 'Old-IdP-Team', false)`, idpTeamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $3), ($2, $3)`, scimTeamID, idpTeamID, scimAliceID)

	// 1. Alice logs in via OIDC with matching email, omitting profile fields and reporting groups=['New-IdP-Team'].
	linkedAlice, aliceSess, err := store.ResolveAndSyncOIDCLogin(ctx, auth.OIDCLoginSyncInput{
		OrgID:     orgID,
		Issuer:    "https://idp.acme.example.com",
		Subject:   "oidc-sub-alice",
		Email:     "ALICE@acme.example.com",
		Role:      "admin",
		OIDCRoles: []string{"guild-admin"},
		Groups:    []string{"New-IdP-Team"},
		HasGroups: true,
	})
	if err != nil {
		t.Fatalf("OIDC link SCIM user: %v", err)
	}
	if linkedAlice.ID != scimAliceID {
		t.Fatalf("expected SCIM user ID %s to be linked, got new ID %s", scimAliceID, linkedAlice.ID)
	}
	if linkedAlice.IdentityType != auth.ProtocolOIDC || !linkedAlice.SCIMManaged ||
		linkedAlice.DisplayName == nil || *linkedAlice.DisplayName != "Alice SCIM" ||
		linkedAlice.Title == nil || *linkedAlice.Title != "Staff Engineer" ||
		linkedAlice.Department == nil || *linkedAlice.Department != "Core" {
		t.Fatalf("SCIM fields were not preserved on OIDC link: %+v", linkedAlice)
	}

	// Verify SCIM-managed team membership was PRESERVED, Old-IdP-Team was pruned, New-IdP-Team was added!
	users, err := store.ListUsers(ctx, orgID)
	if err != nil || len(users) != 1 {
		t.Fatalf("ListUsers: %+v err=%v", users, err)
	}
	if !slices.Equal(users[0].Teams, []string{"New-IdP-Team", "SCIM-Eng"}) {
		t.Fatalf("expected teams [New-IdP-Team SCIM-Eng], got %v", users[0].Teams)
	}

	// Also verify if IdP login mentions 'SCIM-Eng', teams.scim_managed stays true!
	if err := store.SyncRoleAndGroups(ctx, orgID, scimAliceID, "admin", []string{"SCIM-Eng", "New-IdP-Team"}, true, []string{"guild-admin"}); err != nil {
		t.Fatalf("SyncRoleAndGroups: %v", err)
	}
	teams, err := store.ListTeams(ctx, orgID)
	if err != nil {
		t.Fatalf("ListTeams: %v", err)
	}
	for _, tm := range teams {
		if tm.Name == "SCIM-Eng" && !tm.SCIMManaged {
			t.Fatal("SCIM-Eng team had scim_managed overwritten to false!")
		}
	}

	// 2. Pre-provision Bob via SCIM and link via SAML using external_id even when email changed!
	scimBobID := crypto.UUIDv7()
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, identity_type, display_name, external_id, scim_managed, active)
		VALUES ($1, $2, 'bob-old@acme.example.com', '', 'member', 'scim', 'Bob SCIM', 'scim-ext-bob', true, true)`,
		scimBobID, orgID)
	extBob := "scim-ext-bob"
	linkedBob, err := store.UpsertFederatedUser(ctx, auth.FederatedLoginSyncInput{
		OrgID:        orgID,
		IdentityType: auth.ProtocolSAML,
		Issuer:       "https://saml.acme.example.com",
		Subject:      "saml-nameid-bob",
		ExternalID:   &extBob,
		Email:        "bob-new@acme.example.com",
		Role:         "member",
	})
	if err != nil {
		t.Fatalf("SAML link SCIM user by external_id: %v", err)
	}
	if linkedBob.ID != scimBobID || linkedBob.IdentityType != auth.ProtocolSAML || !linkedBob.SCIMManaged || linkedBob.Email != "bob-new@acme.example.com" {
		t.Fatalf("unexpected linkedBob: %+v", linkedBob)
	}

	// 3. Different active federated user attempting to claim Alice's email gets 409 email_taken!
	_, err = store.UpsertFederatedUser(ctx, auth.FederatedLoginSyncInput{
		OrgID:        orgID,
		IdentityType: auth.ProtocolSAML,
		Issuer:       "https://saml.acme.example.com",
		Subject:      "different-subject-evil",
		Email:        "alice@acme.example.com",
		Role:         "member",
	})
	if err == nil {
		t.Fatal("expected 409 email_taken for conflicting federated email")
	} else if apiErr, ok := err.(*auth.APIError); !ok || apiErr.Status != http.StatusConflict || apiErr.Code != "email_taken" {
		t.Fatalf("expected 409 email_taken, got %T %+v", err, err)
	}

	// 4. Create personal API key for Alice while active, then deactivate Alice!
	_, aliceAPIKey, err := store.CreateAPIKey(ctx, orgID, scimAliceID, "alice-cli", &scimAliceID, nil)
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	mustExec(`UPDATE users SET active = false WHERE id = $1`, scimAliceID)

	// ValidateSession rejects deactivated user with 403 account_deactivated.
	if _, err := store.ValidateSession(ctx, aliceSess); err == nil {
		t.Fatal("expected ValidateSession to reject deactivated user")
	} else if apiErr, ok := err.(*auth.APIError); !ok || apiErr.Status != http.StatusForbidden || apiErr.Code != "account_deactivated" {
		t.Fatalf("expected 403 account_deactivated from ValidateSession, got %T %+v", err, err)
	}

	// ValidateAPIKey rejects deactivated user with 403 account_deactivated.
	if _, err := store.ValidateAPIKey(ctx, aliceAPIKey); err == nil {
		t.Fatal("expected ValidateAPIKey to reject deactivated user")
	} else if apiErr, ok := err.(*auth.APIError); !ok || apiErr.Status != http.StatusForbidden || apiErr.Code != "account_deactivated" {
		t.Fatalf("expected 403 account_deactivated from ValidateAPIKey, got %T %+v", err, err)
	}

	// RequireUser + /api/v1/auth/me rejects deactivated user with 403.
	masterKey, _ := crypto.MasterKeyBytes(strings.Repeat("99", 32))
	h := auth.NewHandler(store, nil, &config.Config{APIURL: "http://localhost:8080", JWTSecret: "s", OrgName: "SCIM Coexist Org"}, masterKey, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+aliceSess)
	meRec := httptest.NewRecorder()
	mux.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusForbidden || !strings.Contains(meRec.Body.String(), "account deactivated") {
		t.Fatalf("expected 403 account deactivated on /me, got %d %s", meRec.Code, meRec.Body.String())
	}

	// Federated re-login of deactivated user also rejects with 403 account_deactivated!
	if _, _, err := store.ResolveAndSyncOIDCLogin(ctx, auth.OIDCLoginSyncInput{
		OrgID:   orgID,
		Issuer:  "https://idp.acme.example.com",
		Subject: "oidc-sub-alice",
		Email:   "alice@acme.example.com",
		Role:    "admin",
	}); err == nil {
		t.Fatal("expected login of deactivated user to fail")
	} else if apiErr, ok := err.(*auth.APIError); !ok || apiErr.Status != http.StatusForbidden || apiErr.Code != "account_deactivated" {
		t.Fatalf("expected 403 account_deactivated on login, got %T %+v", err, err)
	}
}

func TestOIDCLogoutRPInitiatedAndPromptAllowlist(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	var idpURL string
	idpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 idpURL,
				"authorization_endpoint": idpURL + "/protocol/openid-connect/auth",
				"token_endpoint":         idpURL + "/protocol/openid-connect/token",
				"userinfo_endpoint":      idpURL + "/protocol/openid-connect/userinfo",
				"end_session_endpoint":   idpURL + "/protocol/openid-connect/logout",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idpSrv.Close()
	idpURL = idpSrv.URL

	masterKeyHex := strings.Repeat("5a", 32)
	masterKey, _ := crypto.MasterKeyBytes(masterKeyHex)
	cfg := &config.Config{
		APIURL:       "https://guild.example.com",
		OrgName:      "Logout Org",
		JWTSecret:    "jwt-secret-logout-test",
		MasterKeyHex: masterKeyHex,
		OIDC: &config.OIDCConfig{
			Issuer:       idpURL,
			ClientID:     "guild-web",
			ClientSecret: "secret",
			RolesClaim:   config.DefaultOIDCRolesClaim,
			AdminRole:    config.DefaultOIDCAdminRole,
			GroupsClaim:  config.DefaultOIDCGroupsClaim,
		},
	}

	store := auth.NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}

	h := auth.NewHandler(store, nil, cfg, masterKey, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	// 1. Verify GET /api/v1/auth/oidc/login prompt allowlist.
	for _, tc := range []struct {
		name       string
		queryParam string
		wantPrompt string
	}{
		{name: "no prompt", queryParam: "", wantPrompt: ""},
		{name: "select_account allowed", queryParam: "&prompt=select_account", wantPrompt: "select_account"},
		{name: "login allowed", queryParam: "&prompt=login", wantPrompt: "login"},
		{name: "evil ignored", queryParam: "&prompt=evil", wantPrompt: ""},
		{name: "none ignored", queryParam: "&prompt=none", wantPrompt: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nonce, _ := crypto.RandomToken()
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/oidc/login?nonce="+nonce+tc.queryParam, nil))
			if rec.Code != http.StatusFound {
				t.Fatalf("expected 302, got %d %s", rec.Code, rec.Body.String())
			}
			loc, err := url.Parse(rec.Header().Get("Location"))
			if err != nil {
				t.Fatalf("parse redirect Location: %v", err)
			}
			if got := loc.Query().Get("prompt"); got != tc.wantPrompt {
				t.Fatalf("prompt=%q, want %q (Location=%s)", got, tc.wantPrompt, loc.String())
			}
		})
	}

	// 2. Seed OIDC user with encrypted_id_token and active session, then POST /api/v1/auth/logout with untrusted Origin.
	rawIDToken := "test-id-token-hint-local-only"
	encRefresh, err := crypto.EncryptSecret(masterKey, "refresh-token-1")
	if err != nil {
		t.Fatalf("encrypt refresh: %v", err)
	}
	encIDToken, err := crypto.EncryptSecret(masterKey, rawIDToken)
	if err != nil {
		t.Fatalf("encrypt id token: %v", err)
	}
	_, sessTok, err := store.ResolveAndSyncOIDCLogin(ctx, auth.OIDCLoginSyncInput{
		OrgID:                 orgID,
		Issuer:                idpURL,
		Subject:               "logout-sub-1",
		Email:                 "logout-user@example.com",
		Role:                  "member",
		TokenEndpoint:         idpURL + "/protocol/openid-connect/token",
		EncryptedRefreshToken: encRefresh,
		ProviderKey:           cfg.OIDC.ProviderKey(),
		EncryptedIDToken:      encIDToken,
		IDTokenExpiresAt:      time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("ResolveAndSyncOIDCLogin: %v", err)
	}

	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	logoutReq.Header.Set("Authorization", "Bearer "+sessTok)
	logoutReq.Header.Set("Origin", "https://evil.attacker.example")
	logoutRec := httptest.NewRecorder()
	mux.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("POST /logout: %d %s", logoutRec.Code, logoutRec.Body.String())
	}

	var logoutBody struct {
		OK        bool   `json:"ok"`
		LogoutURL string `json:"logout_url"`
	}
	if err := json.Unmarshal(logoutRec.Body.Bytes(), &logoutBody); err != nil {
		t.Fatalf("decode logout body: %v", err)
	}
	if !logoutBody.OK {
		t.Fatalf("expected ok=true, got %+v", logoutBody)
	}
	if logoutBody.LogoutURL == "" {
		t.Fatalf("expected non-empty logout_url, got %s", logoutRec.Body.String())
	}

	parsedLogout, err := url.Parse(logoutBody.LogoutURL)
	if err != nil {
		t.Fatalf("parse logout_url: %v", err)
	}
	if parsedLogout.Scheme+"://"+parsedLogout.Host+parsedLogout.Path != idpURL+"/protocol/openid-connect/logout" {
		t.Fatalf("unexpected logout endpoint: %s", parsedLogout.String())
	}
	if got := parsedLogout.Query().Get("client_id"); got != "guild-web" {
		t.Fatalf("client_id=%q, want guild-web", got)
	}
	if got := parsedLogout.Query().Get("id_token_hint"); got != rawIDToken {
		t.Fatalf("id_token_hint=%q, want %q", got, rawIDToken)
	}
	if got := parsedLogout.Query().Get("post_logout_redirect_uri"); got != "https://guild.example.com/?signed_out=1" {
		t.Fatalf("post_logout_redirect_uri=%q, want https://guild.example.com/?signed_out=1 (untrusted Origin must be ignored)", got)
	}

	// Verify the Guild session was actually revoked.
	if _, err := store.ValidateSession(ctx, sessTok); err == nil {
		t.Fatal("expected session to be revoked after POST /api/v1/auth/logout")
	}

	// 3. If the IdP discovery endpoint is unreachable, POST /api/v1/auth/logout still revokes the session and returns 200 {"ok": true} without logout_url.
	idpSrv.Close()

	_, sessTok2, err := store.ResolveAndSyncOIDCLogin(ctx, auth.OIDCLoginSyncInput{
		OrgID:                 orgID,
		Issuer:                idpURL,
		Subject:               "logout-sub-1",
		Email:                 "logout-user@example.com",
		Role:                  "member",
		TokenEndpoint:         idpURL + "/protocol/openid-connect/token",
		EncryptedRefreshToken: encRefresh,
		ProviderKey:           cfg.OIDC.ProviderKey(),
		EncryptedIDToken:      encIDToken,
		IDTokenExpiresAt:      time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("second login: %v", err)
	}

	logoutReq2 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	logoutReq2.Header.Set("Authorization", "Bearer "+sessTok2)
	logoutRec2 := httptest.NewRecorder()
	mux.ServeHTTP(logoutRec2, logoutReq2)
	if logoutRec2.Code != http.StatusOK {
		t.Fatalf("POST /logout when IdP unreachable: expected 200, got %d %s", logoutRec2.Code, logoutRec2.Body.String())
	}
	var logoutBody2 map[string]any
	if err := json.Unmarshal(logoutRec2.Body.Bytes(), &logoutBody2); err != nil {
		t.Fatalf("decode logout2 body: %v", err)
	}
	if logoutBody2["ok"] != true {
		t.Fatalf("expected ok=true, got %+v", logoutBody2)
	}
	if _, hasURL := logoutBody2["logout_url"]; hasURL {
		t.Fatalf("expected no logout_url when IdP is unreachable, got %+v", logoutBody2)
	}
	if _, err := store.ValidateSession(ctx, sessTok2); err == nil {
		t.Fatal("expected second session to be revoked even when IdP is unreachable")
	}
}

func TestSSOSyncDoesNotReaddSCIMManagedTeamMembership(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	store := auth.NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, "SCIM Authoritative Org")
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}

	// Seed a SCIM-managed team and an SSO-managed user.
	scimTeamID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO teams (id, org_id, name, scim_managed) VALUES ($1, $2, 'Engineering', true)`,
		scimTeamID, orgID,
	); err != nil {
		t.Fatalf("seed scim team: %v", err)
	}

	user, _, err := store.ResolveAndSyncOIDCLogin(ctx, auth.OIDCLoginSyncInput{
		OrgID:     orgID,
		Issuer:    "https://idp.example.com",
		Subject:   "scim-team-user-1",
		Email:     "scim-team-user@example.com",
		Role:      "member",
		HasGroups: true,
		Groups:    []string{"Engineering", "SSO-Only"},
	})
	if err != nil {
		t.Fatalf("initial ResolveAndSyncOIDCLogin: %v", err)
	}

	memberTeams := func() []string {
		t.Helper()
		rows, err := pool.Query(ctx,
			`SELECT t.name FROM team_members tm JOIN teams t ON t.id = tm.team_id WHERE tm.user_id = $1 ORDER BY t.name`,
			user.ID,
		)
		if err != nil {
			t.Fatalf("query team_members: %v", err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatalf("scan team name: %v", err)
			}
			out = append(out, name)
		}
		return out
	}

	// On initial login, SSO MUST add the user to non-SCIM team "SSO-Only" and MUST NOT add to SCIM-managed "Engineering".
	if got := memberTeams(); !slices.Equal(got, []string{"SSO-Only"}) {
		t.Fatalf("after initial login teams=%v, want [SSO-Only]", got)
	}

	// Simulate SCIM adding then removing the user from "Engineering".
	if _, err := pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, scimTeamID, user.ID); err != nil {
		t.Fatalf("scim add member: %v", err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM team_members WHERE team_id = $1 AND user_id = $2`, scimTeamID, user.ID); err != nil {
		t.Fatalf("scim remove member: %v", err)
	}

	// Subsequent OIDC sign-in with stale claims still listing "Engineering" MUST NOT re-add the user.
	if _, _, err := store.ResolveAndSyncOIDCLogin(ctx, auth.OIDCLoginSyncInput{
		OrgID:     orgID,
		Issuer:    "https://idp.example.com",
		Subject:   "scim-team-user-1",
		Email:     "scim-team-user@example.com",
		Role:      "member",
		HasGroups: true,
		Groups:    []string{"Engineering", "SSO-Only"},
	}); err != nil {
		t.Fatalf("second ResolveAndSyncOIDCLogin: %v", err)
	}
	if got := memberTeams(); !slices.Equal(got, []string{"SSO-Only"}) {
		t.Fatalf("after re-login teams=%v, want [SSO-Only]", got)
	}

	// Subsequent OIDC refresh (SyncRoleAndGroups) still listing "Engineering" MUST NOT re-add the user either.
	if err := store.SyncRoleAndGroups(ctx, orgID, user.ID, "member", []string{"Engineering", "SSO-Only"}, true, nil); err != nil {
		t.Fatalf("SyncRoleAndGroups: %v", err)
	}
	if got := memberTeams(); !slices.Equal(got, []string{"SSO-Only"}) {
		t.Fatalf("after refresh teams=%v, want [SSO-Only]", got)
	}

	// Conversely, if SCIM adds the user to "Engineering" and SSO claims omit "Engineering", SSO MUST NOT remove them.
	if _, err := pool.Exec(ctx, `INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, scimTeamID, user.ID); err != nil {
		t.Fatalf("scim re-add member: %v", err)
	}
	if err := store.SyncRoleAndGroups(ctx, orgID, user.ID, "member", []string{}, true, nil); err != nil {
		t.Fatalf("SyncRoleAndGroups empty: %v", err)
	}
	if got := memberTeams(); !slices.Equal(got, []string{"Engineering"}) {
		t.Fatalf("after empty SSO claims teams=%v, want [Engineering] preserved", got)
	}
}

func TestOIDCRefreshAndLogoutResolveByProviderClientPair(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	type clientSpec struct {
		secret string
		sub    string
		email  string
	}
	clients := map[string]clientSpec{
		"client-alpha": {secret: "secret-alpha", sub: "sub-alpha", email: "alpha@example.com"},
		"client-beta":  {secret: "secret-beta", sub: "sub-beta", email: "beta@example.com"},
	}

	var idpURL string
	makeIDToken := func(clientID, sub, email string) string {
		hdr := crypto.Base64URLEncode([]byte(`{"alg":"RS256","typ":"JWT"}`))
		payloadBytes, _ := json.Marshal(map[string]any{
			"iss":            idpURL,
			"sub":            sub,
			"aud":            clientID,
			"email":          email,
			"email_verified": true,
			"exp":            time.Now().Add(time.Hour).Unix(),
		})
		return hdr + "." + crypto.Base64URLEncode(payloadBytes) + ".testsig"
	}

	idpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 idpURL,
				"authorization_endpoint": idpURL + "/auth",
				"token_endpoint":         idpURL + "/token",
				"end_session_endpoint":   idpURL + "/logout",
			})
		case "/token":
			_ = r.ParseForm()
			cid := r.FormValue("client_id")
			csec := r.FormValue("client_secret")
			rt := r.FormValue("refresh_token")
			spec, ok := clients[cid]
			if !ok || spec.secret != csec || rt != "rt-"+cid {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_client"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at-" + cid,
				"refresh_token": "rt-" + cid,
				"id_token":      makeIDToken(cid, spec.sub, spec.email),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer idpSrv.Close()
	idpURL = idpSrv.URL

	masterKeyHex := strings.Repeat("4c", 32)
	masterKey, _ := crypto.MasterKeyBytes(masterKeyHex)
	cfg := &config.Config{
		APIURL:       "https://guild.example.com",
		OrgName:      "Multi Client Org",
		JWTSecret:    "test-jwt-secret-local-only",
		MasterKeyHex: masterKeyHex,
	}

	store := auth.NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, cfg.OrgName)
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}

	// Create TWO enabled DB OIDC providers sharing the exact same issuer with different client_ids.
	for _, spec := range []struct {
		slug, name, clientID, secret string
	}{
		{"idp-alpha", "IdP Alpha", "client-alpha", "secret-alpha"},
		{"idp-beta", "IdP Beta", "client-beta", "secret-beta"},
	} {
		if _, err := store.CreateAuthProvider(ctx, orgID, masterKey, auth.AuthProviderInput{
			Slug:         spec.slug,
			Name:         spec.name,
			Protocol:     auth.ProtocolOIDC,
			ClientSecret: spec.secret,
			Config: auth.AuthProviderConfig{OIDC: &auth.OIDCProviderConfig{
				Issuer:   idpURL,
				ClientID: spec.clientID,
			}},
		}); err != nil {
			t.Fatalf("CreateAuthProvider %s: %v", spec.slug, err)
		}
	}

	recheck := auth.NewIDPRecheck(store, cfg, masterKey, nil)
	h := auth.NewHandler(store, recheck, cfg, masterKey, nil)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	for _, cid := range []string{"client-alpha", "client-beta"} {
		spec := clients[cid]
		encRT, err := crypto.EncryptSecret(masterKey, "rt-"+cid)
		if err != nil {
			t.Fatalf("encrypt refresh token: %v", err)
		}
		initialIDToken := makeIDToken(cid, spec.sub, spec.email)
		encID, err := crypto.EncryptSecret(masterKey, initialIDToken)
		if err != nil {
			t.Fatalf("encrypt id token: %v", err)
		}
		pk := (&config.OIDCConfig{Issuer: idpURL, ClientID: cid}).ProviderKey()
		user, sessTok, err := store.ResolveAndSyncOIDCLogin(ctx, auth.OIDCLoginSyncInput{
			OrgID:                 orgID,
			Issuer:                idpURL,
			Subject:               spec.sub,
			Email:                 spec.email,
			Role:                  "member",
			TokenEndpoint:         idpURL + "/token",
			EncryptedRefreshToken: encRT,
			ProviderKey:           pk,
			EncryptedIDToken:      encID,
			IDTokenExpiresAt:      time.Now().Add(time.Hour),
		})
		if err != nil {
			t.Fatalf("login %s: %v", cid, err)
		}

		// Force refresh via IDPRecheck — MUST match the user's stored (issuer, client_id) pair!
		adm, err := recheck.RefreshAndSync(ctx, user)
		if err != nil {
			t.Fatalf("RefreshAndSync for %s failed: %v", cid, err)
		}
		if adm == nil || adm.Principal != "human|"+idpURL+"|"+spec.sub {
			t.Fatalf("unexpected admission identity for %s: %+v", cid, adm)
		}

		// POST /api/v1/auth/refresh MUST succeed for both clients.
		refReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
		refReq.Header.Set("Authorization", "Bearer "+sessTok)
		refRec := httptest.NewRecorder()
		mux.ServeHTTP(refRec, refReq)
		if refRec.Code != http.StatusOK {
			t.Fatalf("POST /refresh for %s: got %d %s", cid, refRec.Code, refRec.Body.String())
		}

		// POST /api/v1/auth/logout MUST resolve the exact client_id and include id_token_hint!
		logoutReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
		logoutReq.Header.Set("Authorization", "Bearer "+sessTok)
		logoutRec := httptest.NewRecorder()
		mux.ServeHTTP(logoutRec, logoutReq)
		if logoutRec.Code != http.StatusOK {
			t.Fatalf("POST /logout for %s: got %d %s", cid, logoutRec.Code, logoutRec.Body.String())
		}
		var logoutBody struct {
			OK        bool   `json:"ok"`
			LogoutURL string `json:"logout_url"`
		}
		if err := json.Unmarshal(logoutRec.Body.Bytes(), &logoutBody); err != nil {
			t.Fatalf("decode logout body for %s: %v", cid, err)
		}
		parsedLogout, err := url.Parse(logoutBody.LogoutURL)
		if err != nil {
			t.Fatalf("parse logout URL for %s: %v", cid, err)
		}
		if got := parsedLogout.Query().Get("client_id"); got != cid {
			t.Fatalf("logout client_id for %s = %q, want %q", cid, got, cid)
		}
		if got := parsedLogout.Query().Get("id_token_hint"); got == "" {
			t.Fatalf("expected non-empty id_token_hint for %s", cid)
		}
	}
}

func TestNonRefreshLoginClearsStaleOIDCIdentityLink(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	store := auth.NewStore(pool)
	orgID, err := store.EnsureDefaultOrg(ctx, "Switch Client Org")
	if err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	masterKey := make([]byte, 32)
	for i := range masterKey {
		masterKey[i] = byte(i + 11)
	}

	// 1. First login via client A with a refresh token stores an oidc_identities row.
	encRT, err := crypto.EncryptSecret(masterKey, "refresh-from-client-a")
	if err != nil {
		t.Fatalf("encrypt refresh token: %v", err)
	}
	user, _, err := store.ResolveAndSyncOIDCLogin(ctx, auth.OIDCLoginSyncInput{
		OrgID:                 orgID,
		Issuer:                "https://idp.example.com",
		Subject:               "sub-switch-1",
		Email:                 "switch@example.com",
		Role:                  "member",
		TokenEndpoint:         "https://idp.example.com/token",
		ProviderKey:           "https://idp.example.com|client-a",
		EncryptedRefreshToken: encRT,
	})
	if err != nil {
		t.Fatalf("first OIDC login: %v", err)
	}
	var linkCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM oidc_identities WHERE user_id = $1`, user.ID).Scan(&linkCount); err != nil {
		t.Fatalf("count oidc_identities after first login: %v", err)
	}
	if linkCount != 1 {
		t.Fatalf("expected 1 oidc_identities row after refresh login, got %d", linkCount)
	}

	// 2. Subsequent login via client B WITHOUT a refresh token clears the stale client A link.
	_, _, err = store.ResolveAndSyncOIDCLogin(ctx, auth.OIDCLoginSyncInput{
		OrgID:       orgID,
		Issuer:      "https://idp.example.com",
		Subject:     "sub-switch-1",
		Email:       "switch@example.com",
		Role:        "member",
		ProviderKey: "https://idp.example.com|client-b",
	})
	if err != nil {
		t.Fatalf("second non-refresh OIDC login: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM oidc_identities WHERE user_id = $1`, user.ID).Scan(&linkCount); err != nil {
		t.Fatalf("count oidc_identities after non-refresh login: %v", err)
	}
	if linkCount != 0 {
		t.Fatalf("expected stale oidc_identities row to be cleared on non-refresh login, got %d", linkCount)
	}
}
