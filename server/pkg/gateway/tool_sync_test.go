package gateway_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/testutil"
)

func newDynamicMockMCPServer(t *testing.T, toolsFn func() []map[string]any, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					"serverInfo":      map[string]any{"name": "mock-mcp", "version": "1.0.0"},
					"capabilities":    map[string]any{"tools": map[string]any{}},
				},
			})
		case "tools/list":
			if calls != nil {
				calls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"tools": toolsFn()},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestProbeIntegrationIfStaleRespectsEnabledFreshnessAndDiffBeforeNotify(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	waitCtx, cancelWait := context.WithTimeout(ctx, 5*time.Second)
	defer cancelWait()
	if err := notifyHub.WaitReady(waitCtx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}

	var notifyCount atomic.Int32
	unsub := notifyHub.Subscribe(gateway.NotifyChannelAdminIntegrations, func(_, _ string) {
		notifyCount.Add(1)
	})
	defer unsub()

	store := gateway.NewStore(pool, []byte("0123456789abcdef0123456789abcdef"))
	org := seedGatewayTestOrg(t, store)

	var currentTools atomic.Value
	currentTools.Store([]map[string]any{
		{"name": "list_deals", "description": "List deals", "inputSchema": map[string]any{"type": "object"}},
		{"name": "get_deal", "description": "Get deal", "inputSchema": map[string]any{"type": "object"}},
	})
	var upstreamCalls atomic.Int32
	mockMCP := newDynamicMockMCPServer(t, func() []map[string]any {
		return currentTools.Load().([]map[string]any)
	}, &upstreamCalls)

	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey: "test-key",
		URLPolicy:   mcp.URLPolicy{AllowPrivate: true},
	})
	router := gw.MCPRouter()
	admin := &gateway.CallerIdentity{OrgID: org.orgID, UserID: org.adminID, Email: "admin@example.com", Role: "admin"}

	// 1. Disabled integration must be skipped without hitting upstream MCP.
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "crm-disabled",
		Kind:    "custom",
		Label:   "CRM Disabled",
		Mode:    "shared",
		URL:     mockMCP.URL,
		Enabled: false,
	}); err != nil {
		t.Fatalf("UpsertIntegration(disabled): %v", err)
	}
	resDisabled, err := router.ProbeIntegrationIfStale(ctx, org.orgID, "crm-disabled", "", 5*time.Minute, admin)
	if err != nil {
		t.Fatalf("ProbeIntegrationIfStale(disabled): %v", err)
	}
	if !resDisabled.Skipped || resDisabled.Reason != "disabled" {
		t.Fatalf("expected disabled integration to be skipped, got %+v", resDisabled)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream calls for disabled integration, got %d", upstreamCalls.Load())
	}

	// 2. Enabled integration probes once when stale/empty and emits admin_integrations notify.
	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "crm-live",
		Kind:    "custom",
		Label:   "CRM Live",
		Mode:    "shared",
		URL:     mockMCP.URL,
		Enabled: true,
	}); err != nil {
		t.Fatalf("UpsertIntegration(live): %v", err)
	}
	if err := notifyHub.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}
	notifyCount.Store(0)

	resFirst, err := router.ProbeIntegrationIfStale(ctx, org.orgID, "crm-live", "", 5*time.Minute, admin)
	if err != nil {
		t.Fatalf("ProbeIntegrationIfStale(first): %v", err)
	}
	if resFirst.Fresh || resFirst.Skipped || len(resFirst.Tools) != 2 {
		t.Fatalf("expected initial live probe with 2 tools, got %+v", resFirst)
	}
	if err := notifyHub.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}
	if got := notifyCount.Load(); got != 1 {
		t.Fatalf("expected 1 admin_integrations notify after initial tool discovery, got %d", got)
	}

	// 3. Re-calling within the freshness window returns Fresh=true without touching upstream.
	resFresh, err := router.ProbeIntegrationIfStale(ctx, org.orgID, "crm-live", "", 5*time.Minute, admin)
	if err != nil {
		t.Fatalf("ProbeIntegrationIfStale(fresh): %v", err)
	}
	if !resFresh.Fresh || upstreamCalls.Load() != 1 {
		t.Fatalf("expected fresh cache hit with 1 total upstream call, got fresh=%v calls=%d", resFresh.Fresh, upstreamCalls.Load())
	}

	// 4. Forcing a probe when upstream tools are unchanged must NOT emit a redundant notify.
	notifyCount.Store(0)
	if _, _, err := router.ProbeIntegration(ctx, org.orgID, "crm-live", "", admin); err != nil {
		t.Fatalf("ProbeIntegration(unchanged): %v", err)
	}
	if err := notifyHub.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}
	if got := notifyCount.Load(); got != 0 {
		t.Fatalf("expected 0 admin_integrations notifies when tool catalog is unchanged, got %d", got)
	}

	// 5. When upstream deploys a new tool, probing persists it and emits admin_integrations notify.
	currentTools.Store([]map[string]any{
		{"name": "list_deals", "description": "List deals", "inputSchema": map[string]any{"type": "object"}},
		{"name": "get_deal", "description": "Get deal", "inputSchema": map[string]any{"type": "object"}},
		{"name": "create_deal", "description": "Create deal", "inputSchema": map[string]any{"type": "object"}},
	})
	if _, _, err := router.ProbeIntegration(ctx, org.orgID, "crm-live", "", admin); err != nil {
		t.Fatalf("ProbeIntegration(changed): %v", err)
	}
	if err := notifyHub.Barrier(ctx); err != nil {
		t.Fatalf("Barrier: %v", err)
	}
	if got := notifyCount.Load(); got != 1 {
		t.Fatalf("expected 1 admin_integrations notify when tool catalog grew, got %d", got)
	}
	it, err := store.GetIntegration(ctx, org.orgID, "crm-live")
	if err != nil || it == nil || len(it.DiscoveredTools) != 3 {
		t.Fatalf("expected 3 persisted discovered tools, got %+v err=%v", it, err)
	}

	// 6. When upstream removes its last tool, a stale-while-revalidate shared refresh
	// must persist the successful empty catalog and emit admin_integrations notify.
	currentTools.Store([]map[string]any{})
	if _, err := pool.Exec(ctx, `
		UPDATE integration_connections
		SET last_probed_at = now() - interval '2 hours'
		WHERE org_id = $1::uuid AND integration_name = 'crm-live' AND name = 'default'
	`, org.orgID); err != nil {
		t.Fatalf("backdate shared connection last_probed_at: %v", err)
	}
	store.RefreshCache(ctx)
	notifyCount.Store(0)
	mcpReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpRec := httptest.NewRecorder()
	router.ServeMCP(mcpRec, mcpReq, admin, "", "mcp")
	if mcpRec.Code != http.StatusOK {
		t.Fatalf("ServeMCP(tools/list) status=%d body=%s", mcpRec.Code, mcpRec.Body.String())
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		it, _ = store.GetIntegration(ctx, org.orgID, "crm-live")
		if it != nil && len(it.DiscoveredTools) == 0 && len(it.SharedConnections) == 1 && len(it.SharedConnections[0].DiscoveredTools) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	it, _ = store.GetIntegration(ctx, org.orgID, "crm-live")
	if it == nil || len(it.DiscoveredTools) != 0 || len(it.SharedConnections) != 1 || len(it.SharedConnections[0].DiscoveredTools) != 0 {
		t.Fatalf("expected empty catalog persisted after shared refresh, got %+v", it)
	}
	if err := notifyHub.Barrier(ctx); err != nil {
		t.Fatalf("Barrier(empty): %v", err)
	}
	if got := notifyCount.Load(); got != 1 {
		t.Fatalf("expected 1 admin_integrations notify after empty catalog persisted, got %d", got)
	}
}

func TestProbeMemberConnectionUpdatesOrgCatalogOnToolChangeAndSyncPass(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, slog.Default()); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	store := gateway.NewStore(pool, []byte("0123456789abcdef0123456789abcdef"))
	org := seedGatewayTestOrg(t, store)

	var currentTools atomic.Value
	currentTools.Store([]map[string]any{
		{"name": "account_info", "description": "Account info", "inputSchema": map[string]any{"type": "object"}},
	})
	var upstreamCalls atomic.Int32
	mockMCP := newDynamicMockMCPServer(t, func() []map[string]any {
		return currentTools.Load().([]map[string]any)
	}, &upstreamCalls)

	gw := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey: "test-key",
		URLPolicy:   mcp.URLPolicy{AllowPrivate: true},
	})
	router := gw.MCPRouter()

	if _, err := store.UpsertIntegration(ctx, gateway.UpsertIntegrationInput{
		OrgID:   org.orgID,
		Name:    "crm-personal",
		Kind:    "custom",
		Label:   "CRM Personal",
		Mode:    "per_user_oauth",
		URL:     mockMCP.URL,
		Enabled: true,
		MemberAuth: &gateway.MemberAuthInput{
			Enabled:      true,
			Method:       "personal_token",
			AudienceMode: "org",
		},
	}); err != nil {
		t.Fatalf("UpsertIntegration(personal): %v", err)
	}
	if err := store.UpsertMemberConnection(ctx, org.orgID, org.aliceID, "crm-personal", "connected", "alice", "", nil, map[string]string{
		"Authorization": "Bearer alice-token",
	}); err != nil {
		t.Fatalf("UpsertMemberConnection: %v", err)
	}

	// Initial sync seeds 1 tool on both member connection and org integration.
	it, err := store.GetIntegration(ctx, org.orgID, "crm-personal")
	if err != nil || it == nil {
		t.Fatalf("GetIntegration: %v", err)
	}
	alice := &gateway.CallerIdentity{OrgID: org.orgID, UserID: org.aliceID, Email: "alice@example.com", Role: "member"}
	if _, err := router.ProbeMemberConnection(ctx, it, alice); err != nil {
		t.Fatalf("ProbeMemberConnection(1): %v", err)
	}
	it, _ = store.GetIntegration(ctx, org.orgID, "crm-personal")
	if len(it.DiscoveredTools) != 1 {
		t.Fatalf("expected 1 org tool initially, got %d", len(it.DiscoveredTools))
	}

	// Upstream expands to 3 tools; periodic sync pass picks up the change automatically via Alice's connection.
	currentTools.Store([]map[string]any{
		{"name": "account_info", "description": "Account info", "inputSchema": map[string]any{"type": "object"}},
		{"name": "list_leads", "description": "List leads", "inputSchema": map[string]any{"type": "object"}},
		{"name": "list_deals", "description": "List deals", "inputSchema": map[string]any{"type": "object"}},
	})
	// Backdate last_probed_at so SyncStaleToolsPass treats the integration as stale.
	if _, err := pool.Exec(ctx, `UPDATE integrations SET last_probed_at = now() - interval '2 hours' WHERE org_id = $1::uuid AND name = 'crm-personal'`, org.orgID); err != nil {
		t.Fatalf("backdate last_probed_at: %v", err)
	}

	router.SyncStaleToolsPass(ctx, 30*time.Minute, slog.Default())

	it, _ = store.GetIntegration(ctx, org.orgID, "crm-personal")
	if len(it.DiscoveredTools) != 3 {
		t.Fatalf("expected org catalog to auto-update from 1 -> 3 tools after SyncStaleToolsPass, got %d", len(it.DiscoveredTools))
	}

	// Unconnected admin triggering ProbeIntegrationIfStale (e.g. opening settings or saving config)
	// must probe via Alice's healthy connection rather than failing or overwriting with static previews.
	currentTools.Store([]map[string]any{
		{"name": "account_info", "description": "Account info", "inputSchema": map[string]any{"type": "object"}},
		{"name": "list_leads", "description": "List leads", "inputSchema": map[string]any{"type": "object"}},
		{"name": "list_deals", "description": "List deals", "inputSchema": map[string]any{"type": "object"}},
		{"name": "list_contacts", "description": "List contacts", "inputSchema": map[string]any{"type": "object"}},
	})
	if _, err := pool.Exec(ctx, `UPDATE integrations SET last_probed_at = now() - interval '2 hours' WHERE org_id = $1::uuid AND name = 'crm-personal'`, org.orgID); err != nil {
		t.Fatalf("backdate last_probed_at(2): %v", err)
	}
	unconnectedAdmin := &gateway.CallerIdentity{OrgID: org.orgID, UserID: org.adminID, Email: "admin@example.com", Role: "admin"}
	res, err := router.ProbeIntegrationIfStale(ctx, org.orgID, "crm-personal", "", 5*time.Minute, unconnectedAdmin)
	if err != nil {
		t.Fatalf("ProbeIntegrationIfStale(unconnected admin with connected member): %v", err)
	}
	if len(res.Tools) != 4 {
		t.Fatalf("expected 4 tools synced via connected member, got %+v", res)
	}
	it, _ = store.GetIntegration(ctx, org.orgID, "crm-personal")
	if it.LastProbeStatus != "ok" || len(it.DiscoveredTools) != 4 {
		t.Fatalf("expected org catalog ok with 4 tools, got status=%q count=%d", it.LastProbeStatus, len(it.DiscoveredTools))
	}

	// When NO member is connected, ProbeIntegrationIfStale skips cleanly and preserves the live catalog.
	if err := store.DeleteMemberConnection(ctx, org.orgID, org.aliceID, "crm-personal"); err != nil {
		t.Fatalf("DeleteMemberConnection: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE integrations SET last_probed_at = now() - interval '2 hours' WHERE org_id = $1::uuid AND name = 'crm-personal'`, org.orgID); err != nil {
		t.Fatalf("backdate last_probed_at(3): %v", err)
	}
	res, err = router.ProbeIntegrationIfStale(ctx, org.orgID, "crm-personal", "", 0, unconnectedAdmin)
	if err != nil {
		t.Fatalf("ProbeIntegrationIfStale(no connected members): %v", err)
	}
	if !res.Skipped || res.Reason != "no_connected_member" {
		t.Fatalf("expected skipped no_connected_member, got %+v", res)
	}
	it, _ = store.GetIntegration(ctx, org.orgID, "crm-personal")
	if it.LastProbeStatus != "ok" || len(it.DiscoveredTools) != 4 {
		t.Fatalf("expected existing live catalog preserved, got status=%q count=%d", it.LastProbeStatus, len(it.DiscoveredTools))
	}
}
