package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/harnesspb"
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

	type turnPlan struct {
		callID       string
		toolArgs     map[string]any
		verifyReplay bool
	}
	type taskState struct {
		turnID       string
		callID       string
		toolArgs     map[string]any
		verifyReplay bool
		resumed      bool
		approved     bool
		guildResBody string
		guildIsError bool
		replayBody   string
		replayIsErr  bool
	}

	var (
		kMu         sync.Mutex
		plansByText = map[string]turnPlan{}
		taskByText  = map[string]*taskState{}
		appBaseURL  string
	)

	callGuildTools := func(atespace, actorName, actorUID string, args map[string]any) (string, bool, error) {
		jwt, err := subEnv.IDP.MintActorJWT(atespace, actorName, actorUID, []string{subEnv.ControlAudience}, 10*time.Minute)
		if err != nil {
			return "", true, err
		}
		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "app_call_function",
				"arguments": args,
			},
		})
		if err != nil {
			return "", true, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, appBaseURL+"/api/v1/internal/guild-tools", bytes.NewReader(body))
		if err != nil {
			return "", true, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+jwt)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return "", true, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return "", true, err
		}
		if resp.StatusCode != http.StatusOK {
			return string(raw), true, fmt.Errorf("guild-tools HTTP %d: %s", resp.StatusCode, string(raw))
		}
		var rpcResp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &rpcResp); err != nil {
			return string(raw), true, err
		}
		text := string(raw)
		if len(rpcResp.Result.Content) > 0 {
			text = rpcResp.Result.Content[0].Text
		}
		return text, rpcResp.Result.IsError, nil
	}

	subEnv.Harness.OnTurn = func(targetActor string, start *harnesspb.StartTurn, stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) error {
		promptText := start.GetUserText()
		kMu.Lock()
		var matchedPlan *turnPlan
		var matchedKey string
		for k, pl := range plansByText {
			if strings.Contains(promptText, k) {
				cp := pl
				matchedPlan = &cp
				matchedKey = k
				break
			}
		}
		kMu.Unlock()
		if matchedPlan == nil {
			return fmt.Errorf("unplanned prompt: %s", promptText)
		}

		argsRaw, _ := json.Marshal(matchedPlan.toolArgs)
		if err := stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: start.GetTurnId(),
			Event: &harnesspb.ServerFrame_ApprovalRequest{
				ApprovalRequest: &harnesspb.ApprovalRequest{
					ApprovalId:    "appr-" + start.GetTurnId(),
					CallId:        matchedPlan.callID,
					ToolName:      "app_call_function",
					ServerName:    "guild-tools",
					ArgumentsJson: string(argsRaw),
					Reason:        "app_function",
				},
			},
		}); err != nil {
			return err
		}

		var dec *harnesspb.ApprovalDecision
		for {
			cf, err := stream.Recv()
			if err != nil {
				return err
			}
			if d := cf.GetApprovalDecision(); d != nil {
				dec = d
				break
			}
		}

		atespace, actorName, _ := strings.Cut(targetActor, "/")
		var actorUID string
		_ = pool.QueryRow(ctx,
			`SELECT actor_uid FROM actor_bindings WHERE atespace = $1 AND actor_name = $2 AND revoked_at IS NULL LIMIT 1`,
			atespace, actorName,
		).Scan(&actorUID)

		var guildBody, replayBody string
		var guildErr, replayErr bool
		approved := dec.GetApproved()
		if approved {
			var err error
			guildBody, guildErr, err = callGuildTools(atespace, actorName, actorUID, matchedPlan.toolArgs)
			if err != nil {
				guildErr = true
				guildBody = err.Error()
			}
			if matchedPlan.verifyReplay {
				replayBody, replayErr, _ = callGuildTools(atespace, actorName, actorUID, matchedPlan.toolArgs)
			}
		}

		ts := &taskState{
			turnID:       start.GetTurnId(),
			callID:       matchedPlan.callID,
			toolArgs:     matchedPlan.toolArgs,
			verifyReplay: matchedPlan.verifyReplay,
			resumed:      true,
			approved:     approved,
			guildResBody: guildBody,
			guildIsError: guildErr,
			replayBody:   replayBody,
			replayIsErr:  replayErr,
		}
		kMu.Lock()
		taskByText[matchedKey] = ts
		kMu.Unlock()

		return stream.Send(&harnesspb.ServerFrame{
			Seq:    2,
			TurnId: start.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: fmt.Sprintf("approved=%v err=%v body=%s", approved, guildErr, guildBody),
				},
			},
		})
	}

	notifyHub := db.NewNotifyHub(ctx, connStr, nil)
	defer notifyHub.Close()

	masterKey, err := crypto.MasterKeyBytes(testMasterKeyHex)
	if err != nil {
		t.Fatalf("MasterKeyBytes: %v", err)
	}
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
	cfg.MCPGatewayURL = gatewayMCP.URL
	cfg.MCPAllowPrivate = true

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

	srv := httptest.NewServer(app)
	defer srv.Close()
	appBaseURL = srv.URL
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
	kMu.Lock()
	plansByText["SCENARIO_ASK_READ"] = turnPlan{
		callID: "call-read-1",
		toolArgs: map[string]any{
			"app_id":   appID,
			"function": "list_deals",
		},
	}
	kMu.Unlock()
	msgRead := submitTurn(chatAskRead, "SCENARIO_ASK_READ")
	waitCommandStatus(msgRead, "completed")

	kMu.Lock()
	tsRead := taskByText["SCENARIO_ASK_READ"]
	kMu.Unlock()
	if tsRead == nil || !tsRead.resumed || !tsRead.approved || tsRead.guildIsError {
		t.Fatalf("expected ask + read-only list_deals to auto-approve and execute cleanly, got %+v", tsRead)
	}
	mcpMu.Lock()
	if mcpCallCounts["crm_list_deals"] != 1 || mcpCallCounts["crm_move_deal"] != 0 || mcpCallCounts["crm_purge_deal"] != 0 {
		mcpMu.Unlock()
		t.Fatalf("unexpected MCP call counts: %+v", mcpCallCounts)
	}
	mcpMu.Unlock()
	_ = url.PathEscape
}
