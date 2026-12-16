package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/tests/harness"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func TestAppCallFunctionHITLFlow(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-app-hitl-alice",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-member"},
		Groups:        []string{"/sales"},
	})
	defer oidcSrv.Close()

	// Mock Gateway MCP server exposing read, write, and alwaysAsk CRM tools.
	var mcpMu sync.Mutex
	mcpCallCounts := map[string]int{}
	gatewayMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      any             `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-03-26",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]string{"name": "mock-crm-gateway", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "crm_list_deals",
							"description": "List CRM deals",
							"inputSchema": map[string]any{"type": "object"},
							"annotations": map[string]any{"readOnlyHint": true},
						},
						{
							"name":        "crm_move_deal",
							"description": "Move a CRM deal to a new stage",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"deal_id": map[string]any{"type": "string"},
									"stage":   map[string]any{"type": "string"},
								},
							},
							"annotations": map[string]any{"guildClass": "write"},
						},
						{
							"name":        "crm_purge_deal",
							"description": "Permanently purge a CRM deal",
							"inputSchema": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"deal_id": map[string]any{"type": "string"},
								},
							},
							"annotations": map[string]any{
								"guildClass": "write",
								"alwaysAsk":  true,
							},
						},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			mcpMu.Lock()
			mcpCallCounts[p.Name]++
			count := mcpCallCounts[p.Name]
			mcpMu.Unlock()
			out, _ := json.Marshal(map[string]any{
				"tool":       p.Name,
				"arguments":  p.Arguments,
				"call_count": count,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": string(out)}},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
		}
	}))
	defer gatewayMCP.Close()

	subEnv := newMockSubstrateEnv(t)
	defer subEnv.Close()

	var appTarget atomic.Value
	model := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct {
				Role string `json:"role"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid model request", 400)
			return
		}
		if len(request.Messages) != 0 && request.Messages[len(request.Messages)-1].Role == "tool" {
			harness.WriteModelReply(w, "CRM lookup completed.")
			return
		}
		id, _ := appTarget.Load().(string)
		args, _ := json.Marshal(map[string]string{"app_id": id, "function": "list_deals"})
		harness.WriteModelToolCall(w, "call-read-1", "app_call_function", args)
	})

	t.Cleanup(db.BindBus(pool, subEnv.Bus))
	notifyHub := db.NewNotifyHub(ctx, subEnv.Bus, nil)
	defer notifyHub.Close()

	masterKey, err := crypto.MasterKeyBytes(testMasterKeyHex)
	if err != nil {
		t.Fatalf("MasterKeyBytes: %v", err)
	}
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
	cfg.MCPGatewayURL = gatewayMCP.URL
	cfg.MCPAllowPrivate = true

	srv := httptest.NewUnstartedServer(nil)
	subEnv.StartRestate(t, cfg, pool, srv.Listener, model, restateexec.Config{})
	appOpts := append(subEnv.AppOptions(), httpapi.WithNotifyHub(notifyHub))
	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.9.0-test", Commit: "0123456"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		appOpts...,
	)
	if _, err := app.Auth.Store().EnsureDefaultOrg(ctx, cfg.OrgName); err != nil {
		t.Fatalf("EnsureDefaultOrg: %v", err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatalf("app.Start: %v", err)
	}
	defer app.Close(context.Background())

	srv.Config.Handler = app
	srv.Start()
	defer srv.Close()
	cfg.APIURL = srv.URL
	cfg.SelfBaseURL = srv.URL

	token, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusFound || token == "" {
		t.Fatalf("OIDC login failed: status=%d body=%s", resp.StatusCode, body)
	}
	st, me := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /auth/me: %d %v", st, me)
	}
	orgID := me["org_id"].(string)
	userID := me["id"].(string)

	// Create a bootstrap Thread to publish our CRM App through guild-tools.
	st, seedChat := doJSON(t, http.MethodPost, srv.URL+"/api/v1/threads", token, map[string]any{"title": "CRM App Seed"})
	if st != http.StatusOK {
		t.Fatalf("create seed thread: %d %v", st, seedChat)
	}
	seedChatID := seedChat["id"].(string)
	seedActorUID := crypto.UUIDv7()
	const seedActorName = "seed-app-actor"
	if _, err := pool.Exec(ctx,
		`INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, chat_id)
		 VALUES ($1, 'guild', $2, $3::uuid, $4::uuid, 'human', 'alice@example.com', 'member', $5::uuid)`,
		seedActorUID, seedActorName, orgID, userID, seedChatID,
	); err != nil {
		t.Fatalf("insert seed actor_bindings: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE chats SET active_actor_uid = $2, active_actor_name = $3 WHERE id = $1::uuid`,
		seedChatID, seedActorUID, seedActorName,
	); err != nil {
		t.Fatalf("bind seed chat actor: %v", err)
	}

	seedJWT := subEnv.MintActorJWT(t, "guild", seedActorName, seedActorUID)
	// 0. Publishing write or always_ask tools into an App MUST be rejected (safe-tools-only invariant).
	unsafePubRes := callMCPJSONRPC(t, srv.URL+"/api/v1/internal/guild-tools", seedJWT, "tools/call", map[string]any{
		"name": "app_publish",
		"arguments": map[string]any{
			"name":        "Unsafe CRM Deals",
			"description": "Includes write and always_ask tools",
			"html":        "<!doctype html><html><body><h1>CRM Deals</h1></body></html>",
			"functions": []map[string]any{
				{
					"name":        "move_deal",
					"description": "Move deal stage",
					"integration": "crm",
					"tool":        "move_deal",
					"args":        map[string]any{"deal_id": "deal-1", "stage": "closed_won"},
				},
				{
					"name":        "purge_deal",
					"description": "Permanently purge a deal",
					"integration": "crm",
					"tool":        "purge_deal",
					"args":        map[string]any{"deal_id": "deal-1"},
				},
			},
		},
	})
	unsafePubContent := unsafePubRes["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(unsafePubContent, "safe read-only tools") {
		t.Fatalf("expected app_publish with write/always_ask tools to be rejected, got: %s", unsafePubContent)
	}

	// Publish a safe read-only App.
	pubRes := callMCPJSONRPC(t, srv.URL+"/api/v1/internal/guild-tools", seedJWT, "tools/call", map[string]any{
		"name": "app_publish",
		"arguments": map[string]any{
			"name":        "CRM Deals",
			"description": "View CRM deals",
			"html":        "<!doctype html><html><body><h1>CRM Deals</h1></body></html>",
			"functions": []map[string]any{
				{
					"name":        "list_deals",
					"description": "List active deals",
					"integration": "crm",
					"tool":        "list_deals",
					"args":        map[string]any{},
				},
			},
		},
	})
	pubContent := pubRes["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var pubData map[string]any
	if err := json.Unmarshal([]byte(pubContent), &pubData); err != nil || pubData["app_id"] == "" {
		t.Fatalf("app_publish failed: %s", pubContent)
	}
	appID := pubData["app_id"].(string)

	createThreadWithMode := func(title, mode string) string {
		t.Helper()
		st, ch := doJSON(t, http.MethodPost, srv.URL+"/api/v1/threads", token, map[string]any{"title": title})
		if st != http.StatusOK {
			t.Fatalf("create thread %q: %d %v", title, st, ch)
		}
		chatID := ch["id"].(string)
		st, setResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/threads/"+chatID+"/approval", token, map[string]any{"default": mode})
		if st != http.StatusOK {
			t.Fatalf("set approval mode %q on %s: %d %v", mode, chatID, st, setResp)
		}
		return chatID
	}

	submitTurn := func(chatID, content string) string {
		t.Helper()
		msgID := crypto.UUIDv7()
		st, turnResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/threads/"+chatID+"/turns", token, map[string]any{
			"message_id": msgID,
			"content":    content,
		})
		if st != http.StatusOK && st != http.StatusAccepted {
			t.Fatalf("submit turn on %s: %d %v", chatID, st, turnResp)
		}
		return msgID
	}

	waitCommandStatus := func(msgID, want string) {
		t.Helper()
		waitForCondition(t, 10*time.Second, fmt.Sprintf("turn %s status=%s", msgID, want), func() bool {
			var status string
			err := pool.QueryRow(ctx, `SELECT status FROM turn_commands WHERE id = $1::uuid`, msgID).Scan(&status)
			return err == nil && status == want
		})
	}

	// 1. ask Thread + read-only list_deals: auto-approved immediately without Member click.
	chatAskRead := createThreadWithMode("Ask Read Deals", "ask")
	appTarget.Store(appID)
	msgRead := submitTurn(chatAskRead, "List active deals")
	waitCommandStatus(msgRead, "completed")
	var toolSucceeded bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM thread_events WHERE chat_id=$1 AND type='tool_result' AND payload->>'call_id'='call-read-1' AND payload->>'is_error'='false')`, chatAskRead).Scan(&toolSucceeded); err != nil || !toolSucceeded {
		t.Fatalf("expected the read-only app function to execute successfully: %v", err)
	}
	mcpMu.Lock()
	if mcpCallCounts["crm_list_deals"] != 1 || mcpCallCounts["crm_move_deal"] != 0 || mcpCallCounts["crm_purge_deal"] != 0 {
		mcpMu.Unlock()
		t.Fatalf("unexpected MCP call counts: %+v", mcpCallCounts)
	}
	mcpMu.Unlock()
}
