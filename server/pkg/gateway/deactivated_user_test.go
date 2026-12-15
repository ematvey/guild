package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/testutil"
)

func TestGatewayRejectsDeactivatedUsers(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	masterKeyHex, _ := crypto.RandomToken()
	masterKey, _ := crypto.MasterKeyBytes(masterKeyHex)
	store := gateway.NewStore(pool, masterKey)
	org := seedGatewayTestOrg(t, store)

	iss, jwksURL, signJWT := startMockOIDCAndJWKS(t)
	const internalKey = "test-internal-gateway-key"

	srv := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:  internalKey,
		OIDCIssuer:   iss,
		OIDCJWKSURL:  jwksURL,
		DefaultOrgID: org.orgID,
		URLPolicy:    mcp.URLPolicy{AllowPrivate: true},
	})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)

	// Seed personal API keys for Alice with gk_, gw_, and gld_ prefixes.
	insertKey := func(raw string) {
		t.Helper()
		hash := crypto.SHA256HexString(raw)
		prefix := raw[:8]
		if _, err := pool.Exec(ctx, `
			INSERT INTO api_keys (id, org_id, created_by, user_id, name, prefix, key_hash, auth_generation)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $3::uuid, $4, $5, $6, 0)
		`, crypto.UUIDv7(), org.orgID, org.aliceID, "key-"+prefix, prefix, hash); err != nil {
			t.Fatalf("insert api key %s: %v", prefix, err)
		}
	}
	gkKey := "gk_test_active_check_0001"
	gwKey := "gw_test_active_check_0002"
	gldKey := "gld_test_active_check_0003"
	insertKey(gkKey)
	insertKey(gwKey)
	insertKey(gldKey)

	// Seed an active human Substrate actor binding for Alice.
	const actorUID = "actor-alice-deact-test"
	if _, err := pool.Exec(ctx, `
		INSERT INTO actor_bindings (actor_uid, org_id, user_id, principal_kind, email, role, atespace, actor_name)
		VALUES ($1, $2::uuid, $3::uuid, 'human', 'alice@example.com', 'member', 'guild', 'actor-alice')
	`, actorUID, org.orgID, org.aliceID); err != nil {
		t.Fatalf("insert actor_binding: %v", err)
	}

	aliceJWT := signJWT(map[string]any{
		"sub":   "sub-alice",
		"email": "alice@example.com",
	})

	callModels := func(headers map[string]string) int {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/models", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET /v1/models: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// While Alice is active, all auth mechanisms succeed (HTTP 200).
	for _, key := range []string{gkKey, gwKey, gldKey} {
		if st := callModels(map[string]string{"Authorization": "Bearer " + key}); st != http.StatusOK {
			t.Fatalf("expected active key %s to succeed (200), got %d", key[:4], st)
		}
	}
	if st := callModels(map[string]string{"Authorization": "Bearer " + aliceJWT}); st != http.StatusOK {
		t.Fatalf("expected active OIDC JWT to succeed (200), got %d", st)
	}
	if st := callModels(map[string]string{
		"X-Guild-Gateway-Key": internalKey,
		"X-Guild-Org-ID":      org.orgID,
		"X-Guild-User-ID":     org.aliceID,
		"X-Guild-User-Email":  "alice@example.com",
		"X-Guild-User-Role":   "member",
	}); st != http.StatusOK {
		t.Fatalf("expected active internal impersonation to succeed (200), got %d", st)
	}
	// Populate the in-RAM actor binding cache while Alice is active.
	cachedCaller, err := store.ResolveActorBinding(ctx, actorUID)
	if err != nil || cachedCaller == nil || cachedCaller.UserID != org.aliceID {
		t.Fatalf("expected active ResolveActorBinding to succeed and warm cache, got caller=%+v err=%v", cachedCaller, err)
	}

	// Deactivate Alice directly in PostgreSQL (without revoking api_keys rows, proving users.active is enforced).
	if _, err := pool.Exec(ctx, `UPDATE users SET active = false WHERE id = $1::uuid`, org.aliceID); err != nil {
		t.Fatalf("deactivate alice: %v", err)
	}

	// 1. All API key prefixes must now be rejected with 401/403.
	for _, key := range []string{gkKey, gwKey, gldKey} {
		st := callModels(map[string]string{"Authorization": "Bearer " + key})
		if st != http.StatusUnauthorized && st != http.StatusForbidden {
			t.Fatalf("expected deactivated API key %s rejected (401/403), got %d", key[:4], st)
		}
	}

	// 2. Direct OIDC JWT lookup must be rejected with 401/403.
	if st := callModels(map[string]string{"Authorization": "Bearer " + aliceJWT}); st != http.StatusUnauthorized && st != http.StatusForbidden {
		t.Fatalf("expected deactivated OIDC JWT rejected (401/403), got %d", st)
	}

	// 3. Internal user-impersonation requests must be rejected with 401/403.
	if st := callModels(map[string]string{
		"X-Guild-Gateway-Key": internalKey,
		"X-Guild-Org-ID":      org.orgID,
		"X-Guild-User-ID":     org.aliceID,
		"X-Guild-User-Email":  "alice@example.com",
		"X-Guild-User-Role":   "member",
	}); st != http.StatusUnauthorized && st != http.StatusForbidden {
		t.Fatalf("expected deactivated internal impersonation rejected (401/403), got %d", st)
	}

	// 4. Internal /internal/app-tool-check & /internal/app-tool-call impersonating Alice must be rejected (403).
	for _, endpoint := range []string{"/internal/app-tool-check", "/internal/app-tool-call"} {
		body, _ := json.Marshal(map[string]any{
			"org_id":      org.orgID,
			"user_id":     org.aliceID,
			"email":       "alice@example.com",
			"role":        "member",
			"integration": "github",
			"tool":        "list_issues",
		})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+endpoint, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Guild-Gateway-Key", internalKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", endpoint, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected deactivated user on %s rejected (401/403), got %d", endpoint, resp.StatusCode)
		}
	}

	// 5. Verified actor header impersonation for deactivated Alice on /internal/actor-mcp must be rejected (401/403).
	mcpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/internal/actor-mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("X-Guild-Gateway-Key", internalKey)
	mcpReq.Header.Set("X-Verified-Principal-Kind", "human")
	mcpReq.Header.Set("X-Verified-Subject", "sub-alice")
	mcpReq.Header.Set("X-Verified-Email", "alice@example.com")
	mcpResp, err := http.DefaultClient.Do(mcpReq)
	if err != nil {
		t.Fatalf("POST /internal/actor-mcp: %v", err)
	}
	_ = mcpResp.Body.Close()
	if mcpResp.StatusCode != http.StatusForbidden && mcpResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected deactivated verified actor rejected (401/403), got %d", mcpResp.StatusCode)
	}

	// 6. Substrate ResolveActorBinding for deactivated Alice must fail IMMEDIATELY
	// even when the actor binding was cached (without calling InvalidateActorBinding).
	if _, err := store.ResolveActorBinding(ctx, actorUID); err == nil {
		t.Fatalf("expected cached ResolveActorBinding to fail immediately for deactivated user")
	}
}
