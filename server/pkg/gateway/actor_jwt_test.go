package gateway_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"guild.dev/server/migrations"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/testutil"
)

type mockAteIDP struct {
	issuer     string
	jwksURL    string
	kid        string
	priv       *ecdsa.PrivateKey
	jwksHits   *atomic.Int32
	server     *httptest.Server
	caCertFile string
}

func startMockAteIDP(t *testing.T, useTLS bool) *mockAteIDP {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ES256 key: %v", err)
	}
	const kid = "ate-es256-kid-1"
	var hits atomic.Int32
	var srvURL string

	pad32 := func(b []byte) []byte {
		if len(b) >= 32 {
			return b[len(b)-32:]
		}
		out := make([]byte, 32)
		copy(out[32-len(b):], b)
		return out
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":   srvURL,
				"jwks_uri": srvURL + "/openid/v1/jwks",
			})
		case "/openid/v1/jwks":
			hits.Add(1)
			x := base64.RawURLEncoding.EncodeToString(pad32(priv.PublicKey.X.Bytes()))
			y := base64.RawURLEncoding.EncodeToString(pad32(priv.PublicKey.Y.Bytes()))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []map[string]any{
					{
						"kty": "EC",
						"crv": "P-256",
						"alg": "ES256",
						"use": "sig",
						"kid": kid,
						"x":   x,
						"y":   y,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	})

	var srv *httptest.Server
	var caFile string
	if useTLS {
		srv = httptest.NewTLSServer(handler)
		cert := srv.Certificate()
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
		caFile = filepath.Join(t.TempDir(), "ate-ca.crt")
		if err := os.WriteFile(caFile, pemBytes, 0o600); err != nil {
			t.Fatalf("write CA file: %v", err)
		}
	} else {
		srv = httptest.NewServer(handler)
	}
	srvURL = srv.URL
	t.Cleanup(srv.Close)

	return &mockAteIDP{
		issuer:     srvURL,
		jwksURL:    srvURL + "/openid/v1/jwks",
		kid:        kid,
		priv:       priv,
		jwksHits:   &hits,
		server:     srv,
		caCertFile: caFile,
	}
}

func (m *mockAteIDP) signES256(t *testing.T, kidOverride string, claims map[string]any) string {
	t.Helper()
	kid := m.kid
	if kidOverride != "" {
		kid = kidOverride
	}
	hdr, _ := json.Marshal(map[string]any{"alg": "ES256", "typ": "JWT", "kid": kid})
	cp := make(map[string]any, len(claims)+2)
	for k, v := range claims {
		cp[k] = v
	}
	if _, ok := cp["iss"]; !ok {
		cp["iss"] = m.issuer
	}
	if _, ok := cp["exp"]; !ok {
		cp["exp"] = time.Now().Add(5 * time.Minute).Unix()
	}
	pl, _ := json.Marshal(cp)
	signingInput := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pl)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, m.priv, digest[:])
	if err != nil {
		t.Fatalf("sign ES256: %v", err)
	}
	sig := make([]byte, 64)
	rb := r.Bytes()
	sb := s.Bytes()
	copy(sig[32-len(rb):32], rb)
	copy(sig[64-len(sb):64], sb)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestMigration0164IdempotentAndSchema(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	// Re-run 0164 twice directly to verify strict idempotency.
	sqlBytes, err := migrations.FS.ReadFile("0164_v09_substrate_runtime.sql")
	if err != nil {
		t.Fatalf("read 0164 migration: %v", err)
	}
	for pass := 1; pass <= 2; pass++ {
		if _, err := pool.Exec(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("re-run 0164 pass %d: %v", pass, err)
		}
	}

	// Verify all v0.9 tables and additive columns exist and accept valid rows.
	masterKeyHex, _ := crypto.RandomToken()
	masterKey, _ := crypto.MasterKeyBytes(masterKeyHex)
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	harnessID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO harnesses (id, org_id, slug, label, image_ref, capabilities, default_cpu_millicores, default_memory_bytes, snapshot_fidelity, wakeup_probe_port, wakeup_probe_path, builtin)
		VALUES ($1, $2, 'general', 'General Harness', 'registry.example.com/guild/harness-general@sha256:0123456789abcdef', '{"supports_subagents":true}'::jsonb, 2000, 2147483648, 'volumes', 8081, '/readyz', true)
	`, harnessID, org.orgID); err != nil {
		t.Fatalf("insert harnesses: %v", err)
	}

	profileID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO profiles (id, org_id, slug, label, description, harness_id, model_route, system_prompt, mcp_policy, egress_profile, hooks_config, subagent_policy, available_in_work, is_default_thread, is_default_routine, revision)
		VALUES ($1, $2, 'assistant', 'Assistant', 'Default profile', $3, 'org-fast', 'Be helpful.', '{}'::jsonb, '{}'::jsonb, '[]'::jsonb, '{"enabled":true}'::jsonb, true, true, true, 1)
	`, profileID, org.orgID, harnessID); err != nil {
		t.Fatalf("insert profiles: %v", err)
	}

	chatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO chats (id, org_id, user_id, title, profile_id, active_actor_uid, active_actor_name)
		VALUES ($1, $2, $3, 'Test Thread', $4, 'actor-uid-schema-1', 'thread-schema-1')
	`, chatID, org.orgID, org.aliceID, profileID); err != nil {
		t.Fatalf("insert chats with v0.9 columns: %v", err)
	}

	turnID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, runtime_run_id, stop_requested)
		VALUES ($1, $2, $3, $4, '{}'::jsonb, '{}'::jsonb, 'run-1', false)
	`, turnID, org.orgID, org.aliceID, chatID); err != nil {
		t.Fatalf("insert turn_commands with v0.9 columns: %v", err)
	}

	subRunID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `
		INSERT INTO subagent_runs (id, org_id, parent_chat_id, parent_turn_id, profile_id, role, prompt, mode, depth, status, model_route, tool_allowlist)
		VALUES ($1, $2, $3, $4, $5, 'Researcher', 'Inspect logs', 'async', 1, 'running', 'org-fast', $6)
	`, subRunID, org.orgID, chatID, turnID, profileID, []string{"docs_list_items"}); err != nil {
		t.Fatalf("insert subagent_runs: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, oidc_roles, chat_id, subagent_run_id, profile_id, tool_allowlist)
		VALUES ('actor-uid-schema-1', 'guild', 'sub-schema-1', $1, $2, 'human', 'alice@example.com', 'member', $3, $4, $5, $6, $7)
	`, org.orgID, org.aliceID, []string{"mcp:docs"}, chatID, subRunID, profileID, []string{"docs_list_items"}); err != nil {
		t.Fatalf("insert actor_bindings: %v", err)
	}

	// Verify dispatch_approvals exists and legacy kagent_dispatch_approvals was dropped by migration 0165.
	var legacyExists, newExists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.kagent_dispatch_approvals') IS NOT NULL, to_regclass('public.dispatch_approvals') IS NOT NULL`).Scan(&legacyExists, &newExists); err != nil {
		t.Fatalf("check dispatch_approvals tables: %v", err)
	}
	if legacyExists || !newExists {
		t.Fatalf("expected kagent_dispatch_approvals dropped (%v) and dispatch_approvals present (%v)", legacyExists, newExists)
	}
}

func TestJWKSVerifierCAFileJWKSFileNbfAndRateLimit(t *testing.T) {
	ctx := context.Background()

	// 1. TLS JWKS server verified via CAFile (ClusterTrustBundle simulation).
	tlsIDP := startMockAteIDP(t, true)
	verifier, err := gateway.NewJWKSVerifierWithConfig(gateway.JWKSVerifierConfig{
		Issuer:             tlsIDP.issuer,
		JWKSURL:            tlsIDP.jwksURL,
		CAFile:             tlsIDP.caCertFile,
		Audience:           "guild-gateway",
		MinRefreshInterval: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewJWKSVerifierWithConfig(TLS+CAFile): %v", err)
	}

	// Valid token with nbf 30s in the future (within 60s clock skew leeway).
	tokValid := tlsIDP.signES256(t, "", map[string]any{
		"sub":           "actor/guild/thread-1",
		"aud":           []string{"guild-gateway"},
		"nbf":           time.Now().Add(30 * time.Second).Unix(),
		"actor.ate.dev": map[string]any{"actorUID": "uid-1", "atespace": "guild", "actorName": "thread-1"},
	})
	claims, err := verifier.VerifyActorJWT(ctx, tokValid, "guild-gateway")
	if err != nil {
		t.Fatalf("expected valid ActorJWT over TLS+CAFile with 30s nbf skew, got err: %v", err)
	}
	if claims.ActorUID != "uid-1" || claims.Atespace != "guild" || claims.ActorName != "thread-1" {
		t.Fatalf("unexpected ActorJWTClaims: %+v", claims)
	}

	// nbf 120s in the future -> rejected (> 60s skew leeway).
	tokFutureNbf := tlsIDP.signES256(t, "", map[string]any{
		"sub":           "actor/guild/thread-1",
		"aud":           "guild-gateway",
		"nbf":           time.Now().Add(120 * time.Second).Unix(),
		"actor.ate.dev": map[string]any{"actorUID": "uid-1"},
	})
	if _, err := verifier.VerifyActorJWT(ctx, tokFutureNbf, "guild-gateway"); err == nil {
		t.Fatalf("expected future nbf (+120s) token to be rejected")
	}

	// Unknown kid refresh rate-limiting: repeated unknown kids within 10s MUST NOT hammer JWKS endpoint.
	beforeHits := tlsIDP.jwksHits.Load()
	for i := 0; i < 5; i++ {
		badKidTok := tlsIDP.signES256(t, "unknown-kid-999", map[string]any{
			"sub":           "actor/guild/thread-1",
			"aud":           "guild-gateway",
			"actor.ate.dev": map[string]any{"actorUID": "uid-1"},
		})
		if _, err := verifier.VerifyActorJWT(ctx, badKidTok, "guild-gateway"); err == nil {
			t.Fatalf("expected unknown kid to fail verification")
		}
	}
	if afterHits := tlsIDP.jwksHits.Load(); afterHits != beforeHits {
		t.Fatalf("expected unknown-kid refreshes to be rate-limited (hits %d -> %d)", beforeHits, afterHits)
	}

	// 2. Static file-backed JWKS fallback (JWKSFile without JWKSURL).
	resp, err := tlsIDP.server.Client().Get(tlsIDP.jwksURL)
	if err != nil {
		t.Fatalf("fetch jwks for file test: %v", err)
	}
	jwksJSON, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	jwksPath := filepath.Join(t.TempDir(), "jwks.json")
	if err := os.WriteFile(jwksPath, jwksJSON, 0o600); err != nil {
		t.Fatalf("write jwks file: %v", err)
	}
	fileVerifier, err := gateway.NewJWKSVerifierWithConfig(gateway.JWKSVerifierConfig{
		Issuer:   tlsIDP.issuer,
		JWKSFile: jwksPath,
		Audience: "guild-gateway",
	})
	if err != nil {
		t.Fatalf("NewJWKSVerifierWithConfig(JWKSFile): %v", err)
	}
	if _, err := fileVerifier.VerifyActorJWT(ctx, tokValid, "guild-gateway"); err != nil {
		t.Fatalf("expected JWKSFile verifier to verify ES256 ActorJWT, got %v", err)
	}
}

func TestActorJWTWorkloadRBACAndSubagentToolAllowlist(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	masterKeyHex, _ := crypto.RandomToken()
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		t.Fatalf("MasterKeyBytes: %v", err)
	}
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	// Give Alice a DB role for personal auth + grafana read/write tests.
	if _, err := pool.Exec(ctx, `UPDATE users SET oidc_roles = $1 WHERE id = $2`,
		[]string{"mcp:grafana:personal", "mcp:docs"}, org.aliceID); err != nil {
		t.Fatalf("update alice oidc_roles: %v", err)
	}

	// Upstream MCP mocks:
	// - grafanaSharedMCP: role-gated autonomous shared connection (audience_mode: "roles", allowed_roles: ["mcp:grafana"], allow_autonomous: true)
	// - grafanaAdminOnlyMCP: admin-only connection (audience_mode: "admins", allow_autonomous: true -> bots still denied!)
	// - grafanaManualMCP: non-autonomous connection (audience_mode: "roles", allowed_roles: ["mcp:grafana"], allow_autonomous: false)
	// - grafanaPersonalMCP: personal connection (bots must NEVER access!)
	// - docsSharedMCP: org-wide autonomous connection (audience_mode: "org", allow_autonomous: true)
	grafanaSharedMCP, grafanaSharedCalls := startMockUpstreamMCP(t, "Authorization", "Bearer grafana-shared-tok")
	grafanaManualMCP, grafanaManualCalls := startMockUpstreamMCP(t, "Authorization", "Bearer grafana-manual-tok")
	grafanaPersonalMCP, grafanaPersonalCalls := startMockUpstreamMCP(t, "Authorization", "Bearer alice-grafana-pat")
	docsSharedMCP, docsSharedCalls := startMockUpstreamMCP(t, "Authorization", "Bearer docs-shared-tok")

	p100, p200, p300 := 100, 200, 300
	enabledTrue := true

	// Integration 1: "grafana"
	// - Priority 300 "admin_only": audience_mode="admins", allow_autonomous=true (bots MUST still be denied!)
	// - Priority 200 "manual_write": audience_mode="roles" (mcp:grafana), allow_autonomous=false, ceiling="write"
	// - Priority 100 "auto_role": audience_mode="roles" (mcp:grafana), allow_autonomous=true, ceiling="read"
	// - MemberAuth: personal_token, audience_mode="roles" (mcp:grafana:personal), ceiling="write"
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "grafana",
		Kind:    "custom",
		Label:   "Grafana MCP",
		URL:     grafanaSharedMCP.URL,
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "personal_token",
			URLOverride:  grafanaPersonalMCP.URL,
			Ceiling:      "write",
			AudienceMode: "roles",
			AllowedRoles: []string{"mcp:grafana:personal"},
		},
		ToolCuration: map[string]gateway.ToolCuration{
			"delete_item": {Class: "write"},
		},
		SharedConnections: []gateway.UpsertSharedConnectionInput{
			{
				Name:            "admin_only",
				Label:           "Admin Only",
				Priority:        &p300,
				Enabled:         &enabledTrue,
				URLOverride:     grafanaManualMCP.URL,
				Ceiling:         "admin",
				AudienceMode:    "admins",
				AllowAutonomous: true,
				Secrets:         map[string]string{"Authorization": "Bearer grafana-manual-tok"},
			},
			{
				Name:            "manual_write",
				Label:           "Manual Write",
				Priority:        &p200,
				Enabled:         &enabledTrue,
				URLOverride:     grafanaManualMCP.URL,
				Ceiling:         "write",
				AudienceMode:    "roles",
				AllowedRoles:    []string{"mcp:grafana"},
				AllowAutonomous: false,
				Secrets:         map[string]string{"Authorization": "Bearer grafana-manual-tok"},
			},
			{
				Name:            "auto_role",
				Label:           "Autonomous Role",
				Priority:        &p100,
				Enabled:         &enabledTrue,
				URLOverride:     grafanaSharedMCP.URL,
				Ceiling:         "read",
				AudienceMode:    "roles",
				AllowedRoles:    []string{"mcp:grafana"},
				AllowAutonomous: true,
				Secrets:         map[string]string{"Authorization": "Bearer grafana-shared-tok"},
			},
		},
	}); err != nil {
		t.Fatalf("upsert grafana: %v", err)
	}
	if err := store.UpdateProbeResult(ctx, org.orgID, "grafana", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List dashboards", Class: "read"},
		{Name: "delete_item", Description: "Delete dashboard", Class: "write"},
	}); err != nil {
		t.Fatalf("probe grafana: %v", err)
	}
	if err := store.UpsertMemberConnection(ctx, org.orgID, org.aliceID, "grafana", "connected", "alice@grafana", "", nil, map[string]string{
		"Authorization": "Bearer alice-grafana-pat",
	}); err != nil {
		t.Fatalf("connect alice grafana personal: %v", err)
	}

	// Integration 2: "docs" (org-wide read, allow_autonomous: true)
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "docs",
		Kind:    "custom",
		Label:   "Docs MCP",
		URL:     docsSharedMCP.URL,
		Enabled: true,
		SharedConnections: []gateway.UpsertSharedConnectionInput{
			{
				Name:            "default",
				Label:           "Org Docs",
				Priority:        &p100,
				Enabled:         &enabledTrue,
				Ceiling:         "read",
				AudienceMode:    "org",
				AllowAutonomous: true,
				Secrets:         map[string]string{"Authorization": "Bearer docs-shared-tok"},
			},
		},
	}); err != nil {
		t.Fatalf("upsert docs: %v", err)
	}
	if err := store.UpdateProbeResult(ctx, org.orgID, "docs", "ok", "", []gateway.DiscoveredTool{
		{Name: "list_items", Description: "List docs", Class: "read"},
		{Name: "delete_item", Description: "Delete doc", Class: "write"},
	}); err != nil {
		t.Fatalf("probe docs: %v", err)
	}

	// Seed an enabled LLM model route for GET /v1/models verification.
	if _, err := store.UpsertModelRoute(ctx, gateway.LLMModelRouteRow{
		OrgID:         org.orgID,
		Model:         "org-fast",
		Alias:         "org-fast",
		UpstreamModel: "gpt-test",
		Provider:      "openai",
		Enabled:       true,
		ContextWindow: 128000,
	}); err != nil {
		t.Fatalf("upsert model route: %v", err)
	}

	// Start both mock Keycloak RS256 JWKS and mock ate-idp-server ES256 JWKS.
	kcIssuer, kcJWKSURL, signKeycloakJWT := startMockOIDCAndJWKS(t)
	ateIDP := startMockAteIDP(t, false)

	// Verify /.well-known/openid-configuration on mock ate-idp-server.
	wkResp, err := http.Get(ateIDP.issuer + "/.well-known/openid-configuration")
	if err != nil || wkResp.StatusCode != http.StatusOK {
		t.Fatalf("expected /.well-known/openid-configuration 200, err=%v resp=%v", err, wkResp)
	}
	wkResp.Body.Close()

	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:      "test-internal-key",
		PublicOrigin:     "https://guild.example.com",
		DefaultOrgID:     org.orgID,
		OIDCIssuer:       kcIssuer,
		OIDCJWKSURL:      kcJWKSURL,
		OIDCRolesClaim:   "realm_access.roles",
		OIDCAdminRole:    "guild-admin",
		OIDCGroupsClaim:  "groups",
		ActorJWTIssuer:   ateIDP.issuer,
		ActorJWTJWKSURL:  ateIDP.jwksURL,
		ActorJWTAudience: "guild-gateway",
		RolePrefix:       "mcp:",
		URLPolicy:        mcp.URLPolicy{AllowPrivate: true},
		StateSecret:      "test-state-secret",
	})
	gwSrv := httptest.NewServer(gw)
	t.Cleanup(gwSrv.Close)

	// Seed actor_bindings rows:
	// 1. Human actor for Alice (active)
	const humanUID = "actor-uid-alice-1"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, oidc_roles)
		VALUES ($1, 'guild', 'thread-alice-1', $2, $3, 'human', 'alice@example.com', 'member', $4)
	`, humanUID, org.orgID, org.aliceID, []string{"mcp:grafana"}); err != nil {
		t.Fatalf("insert human actor_binding: %v", err)
	}

	// 2. Pre-revoked human actor
	const revokedUID = "actor-uid-revoked-1"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, oidc_roles, revoked_at)
		VALUES ($1, 'guild', 'thread-revoked-1', $2, $3, 'human', 'alice@example.com', 'member', '{}', now())
	`, revokedUID, org.orgID, org.aliceID); err != nil {
		t.Fatalf("insert revoked actor_binding: %v", err)
	}

	// 3. Autonomous bot actor WITH mcp:grafana (and even guild-admin, which must NOT grant admin_only!)
	const botWithRoleUID = "actor-uid-bot-grafana"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, principal_kind, role, oidc_roles)
		VALUES ($1, 'guild', 'routine-incident-1', $2, 'bot', 'bot', $3)
	`, botWithRoleUID, org.orgID, []string{"mcp:grafana", "guild-admin"}); err != nil {
		t.Fatalf("insert botWithRole actor_binding: %v", err)
	}

	// 4. Autonomous bot actor WITHOUT mcp:grafana
	const botNoRoleUID = "actor-uid-bot-norole"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, principal_kind, role, oidc_roles)
		VALUES ($1, 'guild', 'routine-empty-1', $2, 'bot', 'bot', '{}')
	`, botNoRoleUID, org.orgID); err != nil {
		t.Fatalf("insert botNoRole actor_binding: %v", err)
	}

	// 5. Subagent actor (human Alice, narrowed tool_allowlist)
	const subagentQualifiedUID = "actor-uid-subagent-1"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, oidc_roles, tool_allowlist)
		VALUES ($1, 'guild', 'sub-researcher-1', $2, $3, 'human', 'alice@example.com', 'member', $4, $5)
	`, subagentQualifiedUID, org.orgID, org.aliceID, []string{"mcp:grafana"}, []string{"grafana_list_items"}); err != nil {
		t.Fatalf("insert subagent qualified binding: %v", err)
	}

	// 6. Subagent actor with wildcard <slug>:* allowlist (only docs:*, NOT grafana)
	const subagentWildcardUID = "actor-uid-subagent-2"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, oidc_roles, tool_allowlist)
		VALUES ($1, 'guild', 'sub-docs-1', $2, $3, 'human', 'alice@example.com', 'member', $4, $5)
	`, subagentWildcardUID, org.orgID, org.aliceID, []string{"mcp:grafana"}, []string{"docs:*"}); err != nil {
		t.Fatalf("insert subagent wildcard binding: %v", err)
	}

	// 7. Subagent actor with raw tool name allowlist ("list_items")
	const subagentRawUID = "actor-uid-subagent-3"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, oidc_roles, tool_allowlist)
		VALUES ($1, 'guild', 'sub-raw-1', $2, $3, 'human', 'alice@example.com', 'member', $4, $5)
	`, subagentRawUID, org.orgID, org.aliceID, []string{"mcp:grafana"}, []string{"list_items"}); err != nil {
		t.Fatalf("insert subagent raw binding: %v", err)
	}

	postMCP := func(endpoint, bearer, method string, params any) (int, map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwSrv.URL+endpoint, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s %s: %v", endpoint, method, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	getModels := func(bearer string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, gwSrv.URL+"/v1/models", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /v1/models: %v", err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	toolNames := func(resp map[string]any) map[string]string {
		t.Helper()
		out := map[string]string{}
		res, ok := resp["result"].(map[string]any)
		if !ok {
			return out
		}
		list, _ := res["tools"].([]any)
		for _, raw := range list {
			m := raw.(map[string]any)
			ann, _ := m["annotations"].(map[string]any)
			conn, _ := ann["guildConnection"].(string)
			out[m["name"].(string)] = conn
		}
		return out
	}

	makeActorJWT := func(sub, uid string, aud any, exp time.Time) string {
		return ateIDP.signES256(t, "", map[string]any{
			"sub": sub,
			"aud": aud,
			"exp": exp.Unix(),
			"actor.ate.dev": map[string]any{
				"actorUID":  uid,
				"atespace":  "guild",
				"actorName": strings.TrimPrefix(sub, "actor/guild/"),
			},
		})
	}

	// =========================================================================
	// 1. Valid human ActorJWT succeeds on /mcp, /internal/actor-mcp, AND /v1/models
	// =========================================================================
	humanJWT := makeActorJWT("actor/guild/thread-alice-1", humanUID, []string{"guild-gateway"}, time.Now().Add(5*time.Minute))

	// /mcp tools/list -> Alice sees personal grafana (write) + org docs (read).
	st, mcpList := postMCP("/mcp", humanJWT, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("human ActorJWT /mcp tools/list expected 200, got %d: %+v", st, mcpList)
	}
	names := toolNames(mcpList)
	if names["grafana_list_items"] != "personal" || names["grafana_delete_item"] != "personal" || names["docs_list_items"] != "shared:default" {
		t.Fatalf("unexpected human ActorJWT /mcp tools: %+v", names)
	}

	// /internal/actor-mcp tools/call -> invokes Alice's personal grafana MCP.
	st, actorCall := postMCP("/internal/actor-mcp", humanJWT, "tools/call", map[string]any{
		"name":      "grafana_delete_item",
		"arguments": map[string]any{},
	})
	if st != http.StatusOK || actorCall["error"] != nil || grafanaPersonalCalls.Load() != 1 {
		t.Fatalf("human ActorJWT /internal/actor-mcp call failed: st=%d out=%+v personalCalls=%d", st, actorCall, grafanaPersonalCalls.Load())
	}

	// /v1/models -> returns org-fast.
	st, modOut := getModels(humanJWT)
	if st != http.StatusOK {
		t.Fatalf("human ActorJWT GET /v1/models expected 200, got %d: %+v", st, modOut)
	}
	data, _ := modOut["data"].([]any)
	if len(data) != 1 || data[0].(map[string]any)["id"] != "org-fast" {
		t.Fatalf("unexpected /v1/models data: %+v", modOut)
	}

	// =========================================================================
	// 2. Fail-closed rejections (ALL MUST return HTTP 401!)
	// =========================================================================

	// 2a. worker-for-actor/ token signed by the SAME ES256 key -> REJECTED 401!
	workerJWT := makeActorJWT("worker-for-actor/guild/thread-alice-1", humanUID, []string{"guild-gateway"}, time.Now().Add(5*time.Minute))
	for _, ep := range []string{"/mcp", "/internal/actor-mcp"} {
		st, _ = postMCP(ep, workerJWT, "tools/list", map[string]any{})
		if st != http.StatusUnauthorized {
			t.Fatalf("worker-for-actor/ token on %s MUST be rejected 401, got %d", ep, st)
		}
	}
	if st, _ = getModels(workerJWT); st != http.StatusUnauthorized {
		t.Fatalf("worker-for-actor/ token on /v1/models MUST be rejected 401, got %d", st)
	}

	// 2b. Wrong audience ("guild-control" instead of "guild-gateway") -> REJECTED 401!
	wrongAudJWT := makeActorJWT("actor/guild/thread-alice-1", humanUID, []string{"guild-control"}, time.Now().Add(5*time.Minute))
	if st, _ = postMCP("/mcp", wrongAudJWT, "tools/list", map[string]any{}); st != http.StatusUnauthorized {
		t.Fatalf("wrong aud token expected 401, got %d", st)
	}

	// 2c. Expired token -> REJECTED 401!
	expiredJWT := makeActorJWT("actor/guild/thread-alice-1", humanUID, []string{"guild-gateway"}, time.Now().Add(-1*time.Minute))
	if st, _ = postMCP("/mcp", expiredJWT, "tools/list", map[string]any{}); st != http.StatusUnauthorized {
		t.Fatalf("expired ActorJWT expected 401, got %d", st)
	}

	// 2d. Unknown actorUID -> REJECTED 401!
	unknownUIDJWT := makeActorJWT("actor/guild/thread-unknown", "actor-uid-does-not-exist", []string{"guild-gateway"}, time.Now().Add(5*time.Minute))
	if st, _ = postMCP("/mcp", unknownUIDJWT, "tools/list", map[string]any{}); st != http.StatusUnauthorized {
		t.Fatalf("unknown actorUID expected 401, got %d", st)
	}

	// 2e. Pre-revoked binding (revoked_at IS NOT NULL) -> REJECTED 401!
	revokedJWT := makeActorJWT("actor/guild/thread-revoked-1", revokedUID, []string{"guild-gateway"}, time.Now().Add(5*time.Minute))
	if st, _ = postMCP("/mcp", revokedJWT, "tools/list", map[string]any{}); st != http.StatusUnauthorized {
		t.Fatalf("pre-revoked binding expected 401, got %d", st)
	}

	// 2f. Live revocation after cache population immediately rejects with 401!
	if err := store.RevokeActorBinding(ctx, humanUID); err != nil {
		t.Fatalf("RevokeActorBinding: %v", err)
	}
	if st, _ = postMCP("/mcp", humanJWT, "tools/list", map[string]any{}); st != http.StatusUnauthorized {
		t.Fatalf("live-revoked binding expected 401 immediately, got %d", st)
	}

	// =========================================================================
	// 3. Autonomous ActorJWT (principal_kind='bot') + Keycloak client_credentials RBAC
	// =========================================================================

	// 3a. Bot ActorJWT WITH mcp:grafana role (and even guild-admin):
	//     - Wins shared:auto_role (allow_autonomous=true, audience_mode="roles", ceiling="read")
	//     - NEVER gets admin_only (audience_mode="admins"), manual_write (allow_autonomous=false), or personal!
	botWithRoleJWT := makeActorJWT("actor/guild/routine-incident-1", botWithRoleUID, []string{"guild-gateway"}, time.Now().Add(5*time.Minute))
	st, botList := postMCP("/mcp", botWithRoleJWT, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("botWithRole /mcp tools/list failed: %d %+v", st, botList)
	}
	botTools := toolNames(botList)
	if botTools["grafana_list_items"] != "shared:auto_role" || botTools["docs_list_items"] != "shared:default" {
		t.Fatalf("expected botWithRole to get grafana_list_items via shared:auto_role and docs_list_items via shared:default, got %+v", botTools)
	}
	if _, hasWrite := botTools["grafana_delete_item"]; hasWrite {
		t.Fatalf("botWithRole must NOT see write tool grafana_delete_item: %+v", botTools)
	}
	st, botCall := postMCP("/mcp", botWithRoleJWT, "tools/call", map[string]any{"name": "grafana_list_items"})
	if st != http.StatusOK || botCall["error"] != nil || grafanaSharedCalls.Load() != 1 {
		t.Fatalf("botWithRole call grafana_list_items failed: st=%d out=%+v calls=%d", st, botCall, grafanaSharedCalls.Load())
	}
	// Write call rejected (manual_write has allow_autonomous=false, admin_only is human-admins-only, personal is human-only).
	st, botWriteCall := postMCP("/mcp", botWithRoleJWT, "tools/call", map[string]any{"name": "grafana_delete_item"})
	if st != http.StatusOK || botWriteCall["error"] == nil {
		t.Fatalf("expected botWithRole write call denied, got st=%d out=%+v", st, botWriteCall)
	}
	if grafanaManualCalls.Load() != 0 || grafanaPersonalCalls.Load() != 1 {
		t.Fatalf("bot must never hit manual (%d) or personal (%d) upstreams", grafanaManualCalls.Load(), grafanaPersonalCalls.Load())
	}

	// 3b. Bot ActorJWT WITHOUT mcp:grafana role:
	//     - Denied on grafana (missing role mcp:grafana), still allowed on org-wide docs!
	botNoRoleJWT := makeActorJWT("actor/guild/routine-empty-1", botNoRoleUID, []string{"guild-gateway"}, time.Now().Add(5*time.Minute))
	st, botNoRoleList := postMCP("/mcp", botNoRoleJWT, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("botNoRole /mcp tools/list failed: %d %+v", st, botNoRoleList)
	}
	botNoRoleTools := toolNames(botNoRoleList)
	if _, hasGrafana := botNoRoleTools["grafana_list_items"]; hasGrafana {
		t.Fatalf("bot without mcp:grafana role must NOT see grafana tools, got %+v", botNoRoleTools)
	}
	if botNoRoleTools["docs_list_items"] != "shared:default" {
		t.Fatalf("expected botNoRole to still see org-wide docs_list_items, got %+v", botNoRoleTools)
	}
	st, botNoRoleCall := postMCP("/mcp", botNoRoleJWT, "tools/call", map[string]any{"name": "grafana_list_items"})
	if st != http.StatusOK || botNoRoleCall["error"] == nil || grafanaSharedCalls.Load() != 1 {
		t.Fatalf("expected botNoRole grafana call denied, got st=%d out=%+v calls=%d", st, botNoRoleCall, grafanaSharedCalls.Load())
	}

	// 3c. Keycloak client_credentials workload JWT (service-account-incident-bot, no email) WITH mcp:grafana role:
	kcWorkloadWithRole := signKeycloakJWT(map[string]any{
		"sub":                "sa-sub-incident-bot",
		"preferred_username": "service-account-incident-bot",
		"client_id":          "incident-bot",
		"realm_access":       map[string]any{"roles": []string{"mcp:grafana", "mcp:grafana:personal", "guild-admin"}},
	})
	st, kcBotList := postMCP("/mcp", kcWorkloadWithRole, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("Keycloak workload /mcp tools/list failed: %d %+v", st, kcBotList)
	}
	kcBotTools := toolNames(kcBotList)
	if kcBotTools["grafana_list_items"] != "shared:auto_role" {
		t.Fatalf("expected Keycloak workload with mcp:grafana to win shared:auto_role, got %+v", kcBotTools)
	}
	if _, hasWrite := kcBotTools["grafana_delete_item"]; hasWrite {
		t.Fatalf("Keycloak workload must NOT get manual_write, admin_only, or personal tools: %+v", kcBotTools)
	}
	st, kcBotCall := postMCP("/mcp", kcWorkloadWithRole, "tools/call", map[string]any{"name": "grafana_list_items"})
	if st != http.StatusOK || kcBotCall["error"] != nil || grafanaSharedCalls.Load() != 2 {
		t.Fatalf("Keycloak workload grafana_list_items call failed: st=%d out=%+v calls=%d", st, kcBotCall, grafanaSharedCalls.Load())
	}

	// 3d. Keycloak client_credentials workload JWT WITHOUT mcp:grafana role -> denied on grafana!
	kcWorkloadNoRole := signKeycloakJWT(map[string]any{
		"sub":                "sa-sub-idle-bot",
		"preferred_username": "service-account-idle-bot",
		"realm_access":       map[string]any{"roles": []string{}},
	})
	st, kcNoRoleList := postMCP("/mcp", kcWorkloadNoRole, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("Keycloak workload (no role) tools/list failed: %d %+v", st, kcNoRoleList)
	}
	if _, hasGrafana := toolNames(kcNoRoleList)["grafana_list_items"]; hasGrafana {
		t.Fatalf("Keycloak workload without mcp:grafana must NOT see grafana tools, got %+v", kcNoRoleList)
	}
	st, kcNoRoleCall := postMCP("/mcp", kcWorkloadNoRole, "tools/call", map[string]any{"name": "grafana_list_items"})
	if st != http.StatusOK || kcNoRoleCall["error"] == nil || grafanaSharedCalls.Load() != 2 {
		t.Fatalf("expected Keycloak workload without role denied on grafana, got st=%d out=%+v calls=%d", st, kcNoRoleCall, grafanaSharedCalls.Load())
	}

	// =========================================================================
	// 4. Subagent tool_allowlist narrowing (qualified, wildcard, and raw forms)
	// =========================================================================

	// 4a. Qualified allowlist ["grafana_list_items"]: sees ONLY grafana_list_items; grafana_delete_item & docs_list_items rejected!
	subQualJWT := makeActorJWT("actor/guild/sub-researcher-1", subagentQualifiedUID, []string{"guild-gateway"}, time.Now().Add(5*time.Minute))
	st, subQualList := postMCP("/mcp", subQualJWT, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("subagent qualified tools/list failed: %d %+v", st, subQualList)
	}
	subQualTools := toolNames(subQualList)
	if len(subQualTools) != 1 || subQualTools["grafana_list_items"] != "personal" {
		t.Fatalf("expected subagent qualified allowlist to expose ONLY [grafana_list_items], got %+v", subQualTools)
	}
	// Allowed tool succeeds.
	st, subQualCall := postMCP("/mcp", subQualJWT, "tools/call", map[string]any{"name": "grafana_list_items"})
	if st != http.StatusOK || subQualCall["error"] != nil || grafanaPersonalCalls.Load() != 2 {
		t.Fatalf("subagent allowed tool call failed: st=%d out=%+v personalCalls=%d", st, subQualCall, grafanaPersonalCalls.Load())
	}
	// Disallowed tools (both grafana_delete_item and docs_list_items) rejected without hitting upstream!
	for _, blocked := range []string{"grafana_delete_item", "docs_list_items"} {
		st, blockedRes := postMCP("/mcp", subQualJWT, "tools/call", map[string]any{"name": blocked})
		if st != http.StatusOK || blockedRes["error"] == nil {
			t.Fatalf("expected subagent call to %q rejected by tool_allowlist, got st=%d out=%+v", blocked, st, blockedRes)
		}
	}
	if grafanaPersonalCalls.Load() != 2 || docsSharedCalls.Load() != 0 {
		t.Fatalf("blocked subagent calls must not reach upstream: personal=%d docs=%d", grafanaPersonalCalls.Load(), docsSharedCalls.Load())
	}

	// 4b. Wildcard allowlist ["docs:*"]: exposes ONLY docs_list_items (cannot widen to docs_delete_item since ceiling=read!).
	subWildJWT := makeActorJWT("actor/guild/sub-docs-1", subagentWildcardUID, []string{"guild-gateway"}, time.Now().Add(5*time.Minute))
	st, subWildList := postMCP("/mcp", subWildJWT, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("subagent wildcard tools/list failed: %d %+v", st, subWildList)
	}
	subWildTools := toolNames(subWildList)
	if len(subWildTools) != 1 || subWildTools["docs_list_items"] != "shared:default" {
		t.Fatalf("expected subagent docs:* allowlist to expose ONLY [docs_list_items], got %+v", subWildTools)
	}
	st, subWildCall := postMCP("/mcp", subWildJWT, "tools/call", map[string]any{"name": "docs_list_items"})
	if st != http.StatusOK || subWildCall["error"] != nil || docsSharedCalls.Load() != 1 {
		t.Fatalf("subagent docs:* call failed: st=%d out=%+v docsCalls=%d", st, subWildCall, docsSharedCalls.Load())
	}
	st, subWildBlocked := postMCP("/mcp", subWildJWT, "tools/call", map[string]any{"name": "grafana_list_items"})
	if st != http.StatusOK || subWildBlocked["error"] == nil {
		t.Fatalf("expected subagent docs:* call to grafana_list_items rejected, got st=%d out=%+v", st, subWildBlocked)
	}

	// 4c. Raw tool name allowlist ["list_items"]: matches list_items on both grafana and docs, blocks delete_item.
	subRawJWT := makeActorJWT("actor/guild/sub-raw-1", subagentRawUID, []string{"guild-gateway"}, time.Now().Add(5*time.Minute))
	st, subRawList := postMCP("/mcp", subRawJWT, "tools/list", map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("subagent raw tools/list failed: %d %+v", st, subRawList)
	}
	subRawTools := toolNames(subRawList)
	if len(subRawTools) != 2 || subRawTools["grafana_list_items"] == "" || subRawTools["docs_list_items"] == "" {
		t.Fatalf("expected subagent raw allowlist [list_items] to expose grafana_list_items + docs_list_items only, got %+v", subRawTools)
	}
	if _, hasDel := subRawTools["grafana_delete_item"]; hasDel {
		t.Fatalf("subagent raw allowlist [list_items] must NOT expose grafana_delete_item: %+v", subRawTools)
	}
}
