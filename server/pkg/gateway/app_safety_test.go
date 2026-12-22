package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"guild.dev/server/pkg/mcp"
)

func TestAppToolDispatchEnforcesFinalResolutionReadOnlyAndNoAlwaysAsk(t *testing.T) {
	store, orgID, userID, _ := setupOAuthTestStore(t)
	ctx := context.Background()

	var upstreamCalls atomic.Int32
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "capabilities": map[string]any{}},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{{
					"name":        "query_data",
					"description": "Query data",
					"inputSchema": map[string]any{"type": "object"},
					"annotations": map[string]any{"readOnlyHint": true},
				}}},
			})
		case "tools/call":
			upstreamCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "ok"}},
					"isError": false,
				},
			})
		}
	}))
	t.Cleanup(upstreamSrv.Close)

	enabledTrue := true
	prio := 10
	seedIntegration := func(curation map[string]ToolCuration) {
		t.Helper()
		if _, err := store.UpsertIntegration(ctx, UpsertIntegrationInput{
			OrgID:        orgID,
			Name:         "docs",
			Kind:         "custom",
			Label:        "Docs",
			Mode:         "shared",
			URL:          upstreamSrv.URL,
			Enabled:      true,
			ToolCuration: curation,
			SharedConnections: []UpsertSharedConnectionInput{{
				Name:         "default",
				Label:        "Write-Capable Shared",
				Enabled:      &enabledTrue,
				Priority:     &prio,
				Ceiling:      "write", // viewer connection permits writes!
				AudienceMode: "org",
			}},
		}); err != nil {
			t.Fatalf("UpsertIntegration: %v", err)
		}
		if err := store.UpdateSharedConnectionProbeResult(ctx, orgID, "docs", "default", "ok", "", []DiscoveredTool{
			{Name: "query_data", Description: "Query data", Class: "read"},
		}); err != nil {
			t.Fatalf("UpdateSharedConnectionProbeResult: %v", err)
		}
	}

	policy := mcp.URLPolicy{AllowPrivate: true}
	mcpClient := mcp.NewClient(policy)
	oauthMgr := NewOAuthManager(store, mcpClient, policy, "test-secret", "https://guild.example.com")
	router := NewMCPRouter(store, oauthMgr, mcpClient, policy)

	viewer := &CallerIdentity{
		OrgID:  orgID,
		UserID: userID,
		Email:  "alice@example.com",
		Role:   "member",
	}

	// Baseline: safe read tool without always_ask succeeds via="app".
	seedIntegration(nil)
	res, code, msg := router.callToolForCaller(ctx, viewer, "docs", "query_data", map[string]any{}, "app")
	if code != 0 || msg != "" || res == nil {
		t.Fatalf("expected safe read tool to succeed for app, got code=%d msg=%q res=%+v", code, msg, res)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 1 upstream call for safe read tool, got %d", upstreamCalls.Load())
	}

	// Case 1: Admin changes curation to class="write" right before callToolForCaller(via="app").
	// Even though the viewer's shared connection has ceiling="write", via="app" MUST reject it!
	seedIntegration(map[string]ToolCuration{
		"query_data": {Class: "write"},
	})
	_, code, msg = router.callToolForCaller(ctx, viewer, "docs", "query_data", map[string]any{}, "app")
	if code == 0 || !strings.Contains(msg, "safe read-only tools") {
		t.Fatalf("expected via='app' to reject tool reclassified as write, got code=%d msg=%q", code, msg)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 0 additional upstream calls when tool became write, got %d", upstreamCalls.Load())
	}

	// Case 2: Admin enables always_ask=true right before callToolForCaller(via="app").
	// via="app" MUST reject it without invoking upstream!
	seedIntegration(map[string]ToolCuration{
		"query_data": {Class: "read", AlwaysAsk: true},
	})
	_, code, msg = router.callToolForCaller(ctx, viewer, "docs", "query_data", map[string]any{}, "app")
	if code == 0 || !strings.Contains(msg, "safe read-only tools") {
		t.Fatalf("expected via='app' to reject always_ask tool, got code=%d msg=%q", code, msg)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("expected 0 additional upstream calls when tool became always_ask, got %d", upstreamCalls.Load())
	}
}

func TestClassifyDefaultTool(t *testing.T) {
	tests := []struct {
		name        string
		toolName    string
		annotations map[string]any
		want        string
	}{
		{name: "readOnlyHint classifies read", toolName: "delete_item", annotations: map[string]any{"readOnlyHint": true}, want: "read"},
		{name: "destructiveHint classifies write over read verb", toolName: "get_balance", annotations: map[string]any{"destructiveHint": true}, want: "write"},
		{name: "guildClass admin overrides destructiveHint", toolName: "get_balance", annotations: map[string]any{"guildClass": "admin", "destructiveHint": true}, want: "admin"},
		{name: "guildClass read overrides destructiveHint", toolName: "delete_item", annotations: map[string]any{"guildClass": "read", "destructiveHint": true}, want: "read"},
		{name: "guildClass write overrides read verb", toolName: "get_issue", annotations: map[string]any{"guildClass": "write"}, want: "write"},
		{name: "read verb prefix classifies read", toolName: "list_items", want: "read"},
		{name: "unannotated write name defaults write", toolName: "delete_item", want: "write"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyDefaultTool(tc.toolName, tc.annotations)
			if got != tc.want {
				t.Errorf("classifyDefaultTool(%q, %v) = %q, want %q", tc.toolName, tc.annotations, got, tc.want)
			}
		})
	}
}
