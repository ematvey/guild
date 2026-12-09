package httpapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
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

	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/httpapi"
	"guild.dev/server/internal/kagent"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/testutil"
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

	const (
		managedTarget = "kagent/guild-managed"
		agentNS       = "kagent"
		agentName     = "guild-managed"
	)

	type turnPlan struct {
		callID       string
		toolArgs     map[string]any
		verifyReplay bool
	}
	type taskState struct {
		taskID       string
		sessionID    string
		callID       string
		toolArgs     map[string]any
		verifyReplay bool
		pausedTask   *kagent.A2ATask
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
		tasksByID   = map[string]*taskState{}
		taskByText  = map[string]*taskState{}
		taskSeq     int
		appBaseURL  string
	)

	callGuildTools := func(sessionID string, args map[string]any) (string, bool, error) {
		jwt := makeTestActorJWT("guild-tools", sessionID, agentNS, agentName)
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

	kagentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/agent-identity/resolve" {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			parts := strings.Split(tok, ".")
			if len(parts) < 2 {
				http.Error(w, "bad token", http.StatusUnauthorized)
				return
			}
			raw, err := base64.RawURLEncoding.DecodeString(parts[1])
			if err != nil {
				http.Error(w, "bad claims", http.StatusUnauthorized)
				return
			}
			var claims struct {
				SessionID string `json:"session_id"`
				Namespace string `json:"namespace"`
				Agent     string `json:"agent"`
			}
			if err := json.Unmarshal(raw, &claims); err != nil || claims.SessionID == "" {
				http.Error(w, "incomplete claims", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agent":      map[string]string{"namespace": claims.Namespace, "name": claims.Agent},
				"session_id": claims.SessionID,
			})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/sessions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"id":"sess-ok"}}`))
			return
		}

		var rpc struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      any             `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		switch rpc.Method {
		case "GetTask":
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(rpc.Params, &p)
			kMu.Lock()
			ts := tasksByID[p.ID]
			var taskCopy *kagent.A2ATask
			if ts != nil {
				taskCopy = ts.pausedTask
			}
			kMu.Unlock()
			if taskCopy == nil {
				http.Error(w, "unknown task", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result":  taskCopy,
			})
			return

		case "SendStreamingMessage":
			var p struct {
				Message kagent.A2AMessage `json:"message"`
			}
			_ = json.Unmarshal(rpc.Params, &p)

			// Case A: Resume after HITL tool_approval_response.
			if hitl, ok := p.Message.Metadata[kagent.ExtHITL].(map[string]any); ok && hitl["type"] == "tool_approval_response" {
				kMu.Lock()
				ts := tasksByID[p.Message.TaskID]
				kMu.Unlock()
				if ts == nil {
					http.Error(w, "unknown resume task", http.StatusNotFound)
					return
				}
				approved := false
				if arr, ok := hitl["approvals"].([]any); ok && len(arr) > 0 {
					if m, ok := arr[0].(map[string]any); ok {
						approved, _ = m["approved"].(bool)
					}
				}
				var guildBody string
				var guildErr bool
				var replayBody string
				var replayErr bool
				if approved {
					var err error
					guildBody, guildErr, err = callGuildTools(ts.sessionID, ts.toolArgs)
					if err != nil {
						guildErr = true
						guildBody = err.Error()
					}
					if ts.verifyReplay {
						replayBody, replayErr, _ = callGuildTools(ts.sessionID, ts.toolArgs)
					}
				}
				doneTask := &kagent.A2ATask{
					ID:        ts.taskID,
					ContextID: ts.sessionID,
					Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
					Artifacts: []kagent.A2AArtifact{{
						ArtifactID: "art-" + ts.taskID,
						Parts:      []kagent.A2APart{{Text: fmt.Sprintf("approved=%v err=%v body=%s", approved, guildErr, guildBody)}},
					}},
				}
				kMu.Lock()
				ts.resumed = true
				ts.approved = approved
				ts.guildResBody = guildBody
				ts.guildIsError = guildErr
				ts.replayBody = replayBody
				ts.replayIsErr = replayErr
				ts.pausedTask = doneTask
				kMu.Unlock()

				streamSSE(w, kagent.A2AUpdate{Task: doneTask})
				return
			}

			// Case B: Initial user message -> pause with HITL tool_approval_request for app_call_function.
			promptText := ""
			if len(p.Message.Parts) > 0 {
				promptText = p.Message.Parts[0].Text
			}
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
			if matchedPlan == nil {
				kMu.Unlock()
				http.Error(w, "unplanned prompt: "+promptText, http.StatusBadRequest)
				return
			}
			taskSeq++
			taskID := fmt.Sprintf("task-app-hitl-%d", taskSeq)
			sessID := p.Message.ContextID
			if sessID == "" {
				sessID = fmt.Sprintf("sess-app-hitl-%d", taskSeq)
			}
			paused := &kagent.A2ATask{
				ID:        taskID,
				ContextID: sessID,
				Status: kagent.A2ATaskStatus{
					State: "TASK_STATE_INPUT_REQUIRED",
					Message: &kagent.A2AMessage{
						Role: "ROLE_AGENT",
						Metadata: map[string]any{
							kagent.ExtHITL: map[string]any{
								"type": "tool_approval_request",
								"tools": []any{
									map[string]any{
										"id":   matchedPlan.callID,
										"name": "app_call_function",
										"args": matchedPlan.toolArgs,
									},
								},
							},
						},
					},
				},
			}
			ts := &taskState{
				taskID:       taskID,
				sessionID:    sessID,
				callID:       matchedPlan.callID,
				toolArgs:     matchedPlan.toolArgs,
				verifyReplay: matchedPlan.verifyReplay,
				pausedTask:   paused,
			}
			tasksByID[taskID] = ts
			taskByText[matchedKey] = ts
			kMu.Unlock()

			streamSSE(w, kagent.A2AUpdate{Task: paused})
			return

		default:
			http.Error(w, "unexpected method "+rpc.Method, http.StatusBadRequest)
		}
	}))
	defer kagentSrv.Close()

	notifyHub := db.NewNotifyHub(ctx, connStr, nil)
	defer notifyHub.Close()

	masterKey, err := crypto.MasterKeyBytes(testMasterKeyHex)
	if err != nil {
		t.Fatalf("MasterKeyBytes: %v", err)
	}
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
	cfg.Kagent.URL = kagentSrv.URL
	cfg.Kagent.PersonalAgent = managedTarget
	cfg.Kagent.ManagedAgent = &config.ManagedAgentConfig{
		Target:     managedTarget,
		GuildTools: "guild-tools",
	}
	cfg.MCPGatewayURL = gatewayMCP.URL
	cfg.MCPAllowPrivate = true

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.8.0-test", Commit: "0123456"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithNotifyHub(notifyHub),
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

	// Create a bootstrap Thread to publish our CRM App through guild-tools.
	st, seedChat := doJSON(t, http.MethodPost, srv.URL+"/api/v1/threads", token, map[string]any{"title": "CRM App Seed"})
	if st != http.StatusOK {
		t.Fatalf("create seed thread: %d %v", st, seedChat)
	}
	seedChatID := seedChat["id"].(string)
	const seedSessID = "sess-seed-app-publish"
	if _, err := pool.Exec(ctx,
		`UPDATE chats SET kagent_agent = $2, kagent_session_id = $3 WHERE id = $1::uuid`,
		seedChatID, managedTarget, seedSessID,
	); err != nil {
		t.Fatalf("bind seed chat session: %v", err)
	}

	seedJWT := makeTestActorJWT("guild-tools", seedSessID, agentNS, agentName)
	pubRes := callMCPJSONRPC(t, srv.URL+"/api/v1/internal/guild-tools", seedJWT, "tools/call", map[string]any{
		"name": "app_publish",
		"arguments": map[string]any{
			"name":        "CRM Deals",
			"description": "Manage CRM deals",
			"html":        "<!doctype html><html><body><h1>CRM Deals</h1></body></html>",
			"functions": []map[string]any{
				{
					"name":        "list_deals",
					"description": "List active deals",
					"integration": "crm",
					"tool":        "list_deals",
					"args":        map[string]any{},
				},
				{
					"name":        "move_deal",
					"description": "Move deal stage",
					"integration": "crm",
					"tool":        "move_deal",
					"params": map[string]any{
						"deal_id": map[string]any{"type": "string", "required": true},
						"stage":   map[string]any{"type": "string", "required": true},
					},
					"args": map[string]any{
						"deal_id": map[string]any{"$param": "deal_id"},
						"stage":   map[string]any{"$param": "stage"},
					},
				},
				{
					"name":        "purge_deal",
					"description": "Permanently purge a deal",
					"integration": "crm",
					"tool":        "purge_deal",
					"params": map[string]any{
						"deal_id": map[string]any{"type": "string", "required": true},
					},
					"args": map[string]any{
						"deal_id": map[string]any{"$param": "deal_id"},
					},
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
	if mcpCallCounts["crm_list_deals"] != 1 {
		mcpMu.Unlock()
		t.Fatalf("expected crm_list_deals count=1, got %d", mcpCallCounts["crm_list_deals"])
	}
	mcpMu.Unlock()

	// 2. ask Thread + write move_deal: waits for Member -> Member approves -> executes once, replay fails closed.
	chatAskWrite := createThreadWithMode("Ask Write Deal", "ask")
	kMu.Lock()
	plansByText["SCENARIO_ASK_WRITE"] = turnPlan{
		callID: "call-write-1",
		toolArgs: map[string]any{
			"app_id":   appID,
			"function": "move_deal",
			"params": map[string]any{
				"deal_id": "deal-101",
				"stage":   "closed_won",
			},
		},
		verifyReplay: true,
	}
	kMu.Unlock()
	msgWrite := submitTurn(chatAskWrite, "SCENARIO_ASK_WRITE")

	var writeApprovalCallID string
	waitForCondition(t, 5*time.Second, "approval_request persisted for ask+write", func() bool {
		err := pool.QueryRow(ctx,
			`SELECT payload->>'call_id' FROM thread_events
			 WHERE chat_id = $1::uuid AND type = 'approval_request'
			 ORDER BY seq DESC LIMIT 1`,
			chatAskWrite,
		).Scan(&writeApprovalCallID)
		return err == nil && writeApprovalCallID != ""
	})
	// Confirm no auto-decision was recorded and task has NOT resumed before Member approves.
	var writeDecCount int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'approval_decision'`,
		chatAskWrite,
	).Scan(&writeDecCount); err != nil || writeDecCount != 0 {
		t.Fatalf("expected 0 approval_decision events before Member click, got count=%d err=%v", writeDecCount, err)
	}
	kMu.Lock()
	tsWrite := taskByText["SCENARIO_ASK_WRITE"]
	resumedEarly := tsWrite != nil && tsWrite.resumed
	kMu.Unlock()
	if resumedEarly {
		t.Fatalf("ask + write move_deal resumed before Member approval")
	}

	// Member approves via HTTP API.
	st, approveResp := doJSON(t, http.MethodPost,
		srv.URL+"/api/v1/threads/"+chatAskWrite+"/approvals/"+url.PathEscape(writeApprovalCallID),
		token, map[string]any{"approved": true},
	)
	if st != http.StatusOK {
		t.Fatalf("Member approve failed: %d %v", st, approveResp)
	}
	waitCommandStatus(msgWrite, "completed")

	kMu.Lock()
	tsWrite = taskByText["SCENARIO_ASK_WRITE"]
	kMu.Unlock()
	if tsWrite == nil || !tsWrite.resumed || !tsWrite.approved || tsWrite.guildIsError {
		t.Fatalf("expected ask + write move_deal to succeed after Member approval, got %+v", tsWrite)
	}
	if !tsWrite.replayIsErr || !strings.Contains(tsWrite.replayBody, "approval_required") {
		t.Fatalf("expected replay of claimed move_deal approval to fail closed with approval_required, got isErr=%v body=%s",
			tsWrite.replayIsErr, tsWrite.replayBody)
	}
	mcpMu.Lock()
	if mcpCallCounts["crm_move_deal"] != 1 {
		mcpMu.Unlock()
		t.Fatalf("expected crm_move_deal executed exactly once (replay blocked), got %d", mcpCallCounts["crm_move_deal"])
	}
	mcpMu.Unlock()

	// 3. full_access Thread + write move_deal: auto-approved immediately with exact-call receipt.
	chatFullWrite := createThreadWithMode("FullAccess Write Deal", "full_access")
	kMu.Lock()
	plansByText["SCENARIO_FULL_WRITE"] = turnPlan{
		callID: "call-full-write-1",
		toolArgs: map[string]any{
			"app_id":   appID,
			"function": "move_deal",
			"params": map[string]any{
				"deal_id": "deal-202",
				"stage":   "proposal",
			},
		},
	}
	kMu.Unlock()
	msgFullWrite := submitTurn(chatFullWrite, "SCENARIO_FULL_WRITE")
	waitCommandStatus(msgFullWrite, "completed")

	kMu.Lock()
	tsFullWrite := taskByText["SCENARIO_FULL_WRITE"]
	kMu.Unlock()
	if tsFullWrite == nil || !tsFullWrite.resumed || !tsFullWrite.approved || tsFullWrite.guildIsError {
		t.Fatalf("expected full_access + write move_deal to auto-approve and execute cleanly, got %+v", tsFullWrite)
	}
	mcpMu.Lock()
	if mcpCallCounts["crm_move_deal"] != 2 {
		mcpMu.Unlock()
		t.Fatalf("expected crm_move_deal count=2 after full_access write, got %d", mcpCallCounts["crm_move_deal"])
	}
	mcpMu.Unlock()

	// 4. full_access Thread + always_ask purge_deal: STILL waits for Member approval (NOT auto-approved).
	chatFullAlwaysAsk := createThreadWithMode("FullAccess Purge Deal", "full_access")
	kMu.Lock()
	plansByText["SCENARIO_FULL_ALWAYS_ASK"] = turnPlan{
		callID: "call-purge-1",
		toolArgs: map[string]any{
			"app_id":   appID,
			"function": "purge_deal",
			"params": map[string]any{
				"deal_id": "deal-999",
			},
		},
	}
	kMu.Unlock()
	msgPurge := submitTurn(chatFullAlwaysAsk, "SCENARIO_FULL_ALWAYS_ASK")

	var purgeApprovalCallID string
	waitForCondition(t, 5*time.Second, "approval_request persisted for full_access+always_ask", func() bool {
		err := pool.QueryRow(ctx,
			`SELECT payload->>'call_id' FROM thread_events
			 WHERE chat_id = $1::uuid AND type = 'approval_request'
			 ORDER BY seq DESC LIMIT 1`,
			chatFullAlwaysAsk,
		).Scan(&purgeApprovalCallID)
		return err == nil && purgeApprovalCallID != ""
	})

	// Give the runtime a short beat to confirm it does NOT auto-approve always_ask under full_access.
	time.Sleep(150 * time.Millisecond)
	var purgeDecCount int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'approval_decision'`,
		chatFullAlwaysAsk,
	).Scan(&purgeDecCount); err != nil || purgeDecCount != 0 {
		t.Fatalf("always_ask function must NOT be auto-approved under full_access: decCount=%d err=%v", purgeDecCount, err)
	}
	kMu.Lock()
	tsPurge := taskByText["SCENARIO_FULL_ALWAYS_ASK"]
	purgeResumedEarly := tsPurge != nil && tsPurge.resumed
	kMu.Unlock()
	if purgeResumedEarly {
		t.Fatalf("always_ask purge_deal resumed without Member approval under full_access")
	}

	// Member explicitly approves -> executes cleanly.
	st, purgeApproveResp := doJSON(t, http.MethodPost,
		srv.URL+"/api/v1/threads/"+chatFullAlwaysAsk+"/approvals/"+url.PathEscape(purgeApprovalCallID),
		token, map[string]any{"approved": true},
	)
	if st != http.StatusOK {
		t.Fatalf("Member approve purge_deal failed: %d %v", st, purgeApproveResp)
	}
	waitCommandStatus(msgPurge, "completed")

	kMu.Lock()
	tsPurge = taskByText["SCENARIO_FULL_ALWAYS_ASK"]
	kMu.Unlock()
	if tsPurge == nil || !tsPurge.resumed || !tsPurge.approved || tsPurge.guildIsError {
		t.Fatalf("expected always_ask purge_deal to execute cleanly after Member approval, got %+v", tsPurge)
	}
	mcpMu.Lock()
	if mcpCallCounts["crm_purge_deal"] != 1 {
		mcpMu.Unlock()
		t.Fatalf("expected crm_purge_deal count=1 after Member approval, got %d", mcpCallCounts["crm_purge_deal"])
	}
	mcpMu.Unlock()
}
