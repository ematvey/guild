package integration_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func TestFullEndToEndWiring(t *testing.T) {
	for _, upgraded := range []bool{false, true} {
		name := "FreshDB"
		if upgraded {
			name = "Upgraded0715DB"
		}
		t.Run(name, func(t *testing.T) {
			runFullEndToEndWiring(t, upgraded)
		})
	}
}

func runFullEndToEndWiring(t *testing.T, upgraded0715 bool) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	objStore := s3.NewMemoryStore()
	if upgraded0715 {
		_ = testutil.Seed0715Fixture(t, pool, objStore)
	}
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-e2e-admin",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	subEnv := newMockSubstrateEnv(t)
	defer subEnv.Close()

	mcpUpstream, _ := newMockMCPServer()
	defer mcpUpstream.Close()

	notifyHub := db.NewNotifyHub(ctx, connStr, nil)
	defer notifyHub.Close()

	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)
	cfg.MCPGatewayURL = mcpUpstream.URL
	cfg.MCPAllowPrivate = true
	cfg.AllowShellTools = true

	pushSink := &noopPushSender{}

	appOpts := append(subEnv.AppOptions(),
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithMCPURLPolicy(mcp.URLPolicy{AllowPrivate: true}),
		httpapi.WithPushSender(pushSink),
		httpapi.WithPushGrace(10*time.Millisecond),
		httpapi.WithRoutinePollInterval(5*time.Second),
	)
	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.9.0-e2e", Commit: "0123456"},
		pool,
		objStore,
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
	cfg.APIURL = srv.URL
	cfg.SelfBaseURL = srv.URL

	// 1. Sign in via Keycloak OIDC (guild-admin + groups: ["/engineering"]).
	token, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusFound || token == "" {
		t.Fatalf("OIDC login failed: status=%d body=%s", resp.StatusCode, body)
	}
	st, me := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", token, nil)
	if st != http.StatusOK || me["role"] != "admin" {
		t.Fatalf("expected admin role from Keycloak login, got %d %v", st, me)
	}
	orgID := me["org_id"].(string)

	st, teamsResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/control/admin/teams", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /control/admin/teams failed: %d %v", st, teamsResp)
	}
	foundEng := false
	for _, raw := range teamsResp["teams"].([]any) {
		if raw.(map[string]any)["name"] == "engineering" {
			foundEng = true
		}
	}
	if !foundEng {
		t.Fatalf("expected synced 'engineering' team, got %v", teamsResp["teams"])
	}

	// 2. Configure Control Center Thread Agent & Routine Agent targets + workspace name/logo.
	st, orgUpd := doJSON(t, http.MethodPut, srv.URL+"/api/v1/control/org/settings", token, map[string]any{
		"name":                 "Northwind Labs",
		"remote_images":        "auto",
		"thread_kagent_agent":  "kagent/thread-assistant",
		"routine_kagent_agent": "kagent/routine-runner",
	})
	if st != http.StatusOK || orgUpd["thread_kagent_agent"] != "kagent/thread-assistant" ||
		orgUpd["routine_kagent_agent"] != "kagent/routine-runner" || orgUpd["telemetry_enabled"] != true {
		t.Fatalf("PUT /control/org/settings failed: %d %v", st, orgUpd)
	}
	logoBytes := []byte("\x89PNG\r\n\x1a\nworkspace-logo-e2e")
	logoReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/v1/control/org/logo?content_type=image/png", bytes.NewReader(logoBytes))
	logoReq.Header.Set("Authorization", "Bearer "+token)
	logoResp, err := http.DefaultClient.Do(logoReq)
	if err != nil || logoResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /control/org/logo failed: err=%v resp=%v", err, logoResp)
	}
	logoResp.Body.Close()

	// 3. Pair a Machine, connect its mock WebSocket, bind a Project, and install a Skill.
	machineID := "WORKSTATION-A"
	st, _ = doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/machines", token, map[string]any{
		"machine_id": machineID,
		"label":      "Alice Workstation",
	})
	if st != http.StatusOK {
		t.Fatalf("POST /work/machines failed: %d", st)
	}

	// Mint WS ticket and connect mock paired Machine socket.
	st, mTicket := doJSON(t, http.MethodPost, srv.URL+"/api/v1/ws/ticket", token, nil)
	if st != http.StatusOK {
		t.Fatalf("mint machine ws/ticket failed: %d %v", st, mTicket)
	}
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	machineWS, _, err := websocket.DefaultDialer.Dial(
		wsBase+"/api/v1/ws?ticket="+mTicket["ticket"].(string)+"&machine_id="+machineID+"&machine_name=Alice+Workstation",
		nil,
	)
	if err != nil {
		t.Fatalf("dial machine ws: %v", err)
	}
	defer machineWS.Close()

	var machineMu sync.Mutex
	var sawSkillSync bool
	var machineToolCalls []string
	agentsMDContent := "# Project Guidelines\nAlways verify migrations before deploying."
	machineFiles := map[string]string{
		"AGENTS.md":  agentsMDContent,
		"README.txt": "Hello from paired workstation project!",
	}
	go func() {
		for {
			_, raw, err := machineWS.ReadMessage()
			if err != nil {
				return
			}
			var f map[string]any
			if json.Unmarshal(raw, &f) != nil {
				continue
			}
			switch f["type"] {
			case "machine_request":
				reqID, _ := f["request_id"].(string)
				op, _ := f["op"].(string)
				if op == "skills.sync_v1" {
					machineMu.Lock()
					sawSkillSync = true
					machineMu.Unlock()
				}
				respFrame, _ := json.Marshal(map[string]any{
					"type":       "machine_response",
					"request_id": reqID,
					"ok":         true,
					"payload":    map[string]any{"synced": true},
				})
				_ = machineWS.WriteMessage(websocket.TextMessage, respFrame)
			case "tool_dispatch":
				callID, _ := f["call_id"].(string)
				chatID, _ := f["chat_id"].(string)
				toolName, _ := f["name"].(string)
				argsStr, _ := f["arguments"].(string)
				var args map[string]any
				_ = json.Unmarshal([]byte(argsStr), &args)
				machineMu.Lock()
				machineToolCalls = append(machineToolCalls, toolName)
				machineMu.Unlock()

				relPath, _ := args["path"].(string)
				content, found := machineFiles[relPath]
				isErr := !found
				outContent := ""
				if found {
					b, _ := json.Marshal(map[string]any{
						"data_b64": base64.StdEncoding.EncodeToString([]byte(content)),
					})
					outContent = string(b)
				} else {
					outContent = "file not found"
				}
				resFrame, _ := json.Marshal(map[string]any{
					"type":     "tool_result",
					"chat_id":  chatID,
					"call_id":  callID,
					"content":  outContent,
					"is_error": isErr,
				})
				_ = machineWS.WriteMessage(websocket.TextMessage, resFrame)
			}
		}
	}()
	waitForCondition(t, 3*time.Second, "machine online", func() bool {
		return app.LiveHub.MachineOnline(machineID)
	})

	// Create Project bound to paired Machine.
	st, proj := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/projects", token, map[string]any{
		"name":       "Checkout Service",
		"folder":     "/home/user/checkout",
		"machine_id": machineID,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /work/projects failed: %d %v", st, proj)
	}
	projectID := proj["id"].(string)

	// Publish & auto-install a Skill, verifying skills.sync_v1 fan-out to online paired Machine.
	st, sk := doJSON(t, http.MethodPost, srv.URL+"/api/v1/skills", token, map[string]any{
		"slug":        "deploy-checklist",
		"description": "Production deployment checklist and release verification",
		"body":        "# Deploy Checklist\n1. Run smoke tests.\n2. Verify rollback plan.",
	})
	if st != http.StatusOK || sk["slug"] != "deploy-checklist" {
		t.Fatalf("POST /skills failed: %d %v", st, sk)
	}
	waitForCondition(t, 3*time.Second, "skills.sync_v1 pushed to paired Machine", func() bool {
		machineMu.Lock()
		defer machineMu.Unlock()
		return sawSkillSync
	})

	// 4. Create Thread bound to Project, connect Member WebSocket, and verify sync_begin..sync_done + workspace_identity.
	st, thr := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/threads", token, map[string]any{
		"project_id": projectID,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /work/threads failed: %d %v", st, thr)
	}
	threadID := thr["id"].(string)

	st, wsTicket := doJSON(t, http.MethodPost, srv.URL+"/api/v1/ws/ticket", token, nil)
	if st != http.StatusOK || wsTicket["ticket"] == "" {
		t.Fatalf("POST /ws/ticket failed: %d %v", st, wsTicket)
	}
	memberWS, _, err := websocket.DefaultDialer.Dial(wsBase+"/api/v1/ws?ticket="+wsTicket["ticket"].(string), nil)
	if err != nil {
		t.Fatalf("dial member ws: %v", err)
	}
	defer memberWS.Close()

	var wsMu sync.Mutex
	var wsFrames []map[string]any
	go func() {
		for {
			_, raw, err := memberWS.ReadMessage()
			if err != nil {
				return
			}
			var f map[string]any
			if json.Unmarshal(raw, &f) == nil {
				wsMu.Lock()
				wsFrames = append(wsFrames, f)
				wsMu.Unlock()
			}
		}
	}()

	hasWSFrame := func(pred func(map[string]any) bool) bool {
		wsMu.Lock()
		defer wsMu.Unlock()
		for _, f := range wsFrames {
			if pred(f) {
				return true
			}
		}
		return false
	}

	syncReq, _ := json.Marshal(map[string]any{"type": "sync", "chat_id": threadID})
	if err := memberWS.WriteMessage(websocket.TextMessage, syncReq); err != nil {
		t.Fatalf("send sync frame: %v", err)
	}

	waitForCondition(t, 5*time.Second, "sync_begin..sync_done and workspace_identity with telemetry", func() bool {
		var sawIdent, sawBegin, sawDone bool
		wsMu.Lock()
		for _, f := range wsFrames {
			switch f["type"] {
			case "workspace_identity":
				if f["name"] == "Northwind Labs" && f["telemetry"] == true {
					sawIdent = true
				}
			case "sync_begin":
				if f["chat_id"] == threadID {
					sawBegin = true
				}
			case "sync_done":
				if f["chat_id"] == threadID {
					sawDone = true
				}
			}
		}
		wsMu.Unlock()
		return sawIdent && sawBegin && sawDone
	})

	// 5. Submit Turn -> verify A2A receives turn-instructions/v1 (OpenUI + Skills + AGENTS.md),
	//    streams live_frame deltas + context_usage over WS, persists PG usage_events once,
	//    and shows up in PG-only Control Center Activity & Usage!
	st, turnResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/threads/"+threadID+"/turns", token, map[string]any{
		"message_id": crypto.UUIDv7(),
		"content":    "Please run /deploy-checklist before shipping.",
	})
	if st != http.StatusOK && st != http.StatusAccepted {
		t.Fatalf("POST /work/threads/{id}/turns failed: %d %v", st, turnResp)
	}

	// Wait for live_frame delta, context_usage with context_limit, and turn settlement.
	var lastSawDelta, lastSawContext bool
	var lastCompleted int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		lastSawDelta = hasWSFrame(func(f map[string]any) bool {
			return f["type"] == "live_frame" && f["chat_id"] == threadID
		})
		lastSawContext = hasWSFrame(func(f map[string]any) bool {
			return f["type"] == "context_usage" && f["chat_id"] == threadID && f["context_limit"] != nil
		})
		_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM turn_commands WHERE chat_id = $1 AND status = 'completed'`, threadID).Scan(&lastCompleted)
		if lastSawDelta && lastSawContext && lastCompleted == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !lastSawDelta || !lastSawContext || lastCompleted != 1 {
		wsMu.Lock()
		framesCopy := append([]map[string]any(nil), wsFrames...)
		wsMu.Unlock()
		var statuses []string
		rows, _ := pool.Query(ctx, `SELECT status FROM turn_commands WHERE chat_id = $1`, threadID)
		for rows != nil && rows.Next() {
			var s string
			_ = rows.Scan(&s)
			statuses = append(statuses, s)
		}
		if rows != nil {
			rows.Close()
		}
		t.Fatalf("turn wait failed: sawDelta=%v sawContext=%v completed=%d statuses=%v wsFrames=%v",
			lastSawDelta, lastSawContext, lastCompleted, statuses, framesCopy)
	}

	// Verify Harness StartTurn received combined dynamic TurnInstructions!
	subEnv.Harness.Mu.Lock()
	var matchedCall *int
	for i := range subEnv.Harness.Calls {
		if strings.Contains(subEnv.Harness.Calls[i].UserText, "deploy-checklist") {
			idx := i
			matchedCall = &idx
			break
		}
	}
	if matchedCall == nil {
		subEnv.Harness.Mu.Unlock()
		t.Fatalf("expected Harness StartTurn call for deploy-checklist, got %d calls", len(subEnv.Harness.Calls))
	}
	firstCall := subEnv.Harness.Calls[*matchedCall]
	subEnv.Harness.Mu.Unlock()
	if !strings.Contains(firstCall.TurnInstructions, "openui-lang") {
		t.Fatalf("expected OpenUI prompt in TurnInstructions, got %q", firstCall.TurnInstructions[:min(200, len(firstCall.TurnInstructions))])
	}
	if !strings.Contains(firstCall.TurnInstructions, "Deploy Checklist") {
		t.Fatalf("expected matched Skill body in TurnInstructions")
	}
	if !strings.Contains(firstCall.TurnInstructions, "Always verify migrations before deploying.") {
		t.Fatalf("expected Project AGENTS.md in TurnInstructions")
	}

	// Verify PG usage_events recorded exactly once and reflected in Control Center Activity & Usage.
	var usageRows int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM usage_events WHERE chat_id = $1`, threadID).Scan(&usageRows); err != nil {
		t.Fatalf("query usage_events: %v", err)
	}
	if usageRows != 1 {
		t.Fatalf("expected exactly 1 usage_events row for thread, got %d", usageRows)
	}
	st, actResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/control/activity/conversations", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /control/activity/conversations failed: %d %v", st, actResp)
	}
	foundConv := false
	for _, raw := range actResp["conversations"].([]any) {
		m := raw.(map[string]any)
		if m["id"] == threadID {
			foundConv = true
			if m["tokens_in"].(float64) != 320 || m["tokens_out"].(float64) != 180 {
				t.Fatalf("unexpected PG activity token totals: %v", m)
			}
		}
	}
	if !foundConv {
		t.Fatalf("expected thread %s in PG activity conversations: %v", threadID, actResp)
	}

	// Read the bound Substrate Actor UID + name for ES256 ActorJWT MCP calls.
	var actorUID, actorName string
	if err := pool.QueryRow(ctx, `SELECT COALESCE(active_actor_uid, ''), COALESCE(active_actor_name, '') FROM chats WHERE id = $1`, threadID).Scan(&actorUID, &actorName); err != nil || actorUID == "" || actorName == "" {
		t.Fatalf("expected active_actor_uid/name on thread, err=%v uid=%q name=%q", err, actorUID, actorName)
	}

	// 6. Publish & call a live App function via /api/v1/internal/guild-tools + /api/v1/apps/{id}/functions/{name}!
	actorJWT := subEnv.MintActorJWT(t, "guild", actorName, actorUID)
	guildToolsJWT := actorJWT
	// First verify publishing a write tool into an App is rejected (safe-tools-only invariant).
	unsafePubRes := callMCPJSONRPC(t, srv.URL+"/api/v1/internal/guild-tools", guildToolsJWT, "tools/call", map[string]any{
		"name": "app_publish",
		"arguments": map[string]any{
			"name":        "Unsafe Deal Updater",
			"description": "Attempts to use write tool",
			"html":        "<!doctype html><html><head></head><body><h1>Unsafe</h1></body></html>",
			"functions": []map[string]any{{
				"name":        "update_deal",
				"description": "Update deal stage",
				"integration": "crm",
				"tool":        "update_deal",
				"params": map[string]any{
					"deal_id": map[string]any{"type": "string", "required": true},
					"stage":   map[string]any{"type": "string", "required": true},
				},
				"args": map[string]any{
					"deal_id": map[string]any{"$param": "deal_id"},
					"stage":   map[string]any{"$param": "stage"},
				},
			}},
		},
	})
	unsafeContent := unsafePubRes["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(unsafeContent, "safe read-only tools") {
		t.Fatalf("expected app_publish with write tool to fail safe-tools-only check, got: %s", unsafeContent)
	}

	// Publish a safe read-only App via /api/v1/internal/guild-tools.
	pubRes := callMCPJSONRPC(t, srv.URL+"/api/v1/internal/guild-tools", guildToolsJWT, "tools/call", map[string]any{
		"name": "app_publish",
		"arguments": map[string]any{
			"name":        "Deal Viewer",
			"description": "Live CRM deal viewer",
			"html":        "<!doctype html><html><head></head><body><h1>Deal Viewer</h1></body></html>",
			"functions": []map[string]any{{
				"name":        "list_deals",
				"description": "List deals by stage",
				"integration": "crm",
				"tool":        "list_deals",
				"params": map[string]any{
					"stage": map[string]any{"type": "string", "required": true},
				},
				"args": map[string]any{
					"stage": map[string]any{"$param": "stage"},
				},
			}},
		},
	})
	pubContent := pubRes["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var pubData map[string]any
	if err := json.Unmarshal([]byte(pubContent), &pubData); err != nil {
		t.Fatalf("app_publish unexpected output: %s", pubContent)
	}
	appID, _ := pubData["app_id"].(string)
	if appID == "" {
		t.Fatalf("app_publish missing app_id: %s", pubContent)
	}

	// Verify live app_list push over Member WebSocket!
	waitForCondition(t, 5*time.Second, "live app_list WS push after app_publish", func() bool {
		return hasWSFrame(func(f map[string]any) bool {
			if f["type"] != "app_list" {
				return false
			}
			rawApps, _ := f["apps"].([]any)
			for _, a := range rawApps {
				if a.(map[string]any)["id"] == appID {
					return true
				}
			}
			return false
		})
	})

	// Safe read-only App function executes immediately without any confirmation dialog!
	st, fnRes := doJSON(t, http.MethodPost, srv.URL+"/api/v1/apps/"+appID+"/functions/list_deals", token, map[string]any{
		"params": map[string]any{"stage": "won"},
	})
	if st != http.StatusOK || fnRes["ok"] != true || !strings.Contains(fnRes["content"].(string), "won") {
		t.Fatalf("safe App function call failed: %d %v", st, fnRes)
	}

	// Also verify thread_history and skill_read via /api/v1/internal/guild-tools!
	histRes := callMCPJSONRPC(t, srv.URL+"/api/v1/internal/guild-tools", guildToolsJWT, "tools/call", map[string]any{
		"name":      "thread_history",
		"arguments": map[string]any{"limit": 10},
	})
	if !strings.Contains(histRes["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "Hello from guild!") {
		t.Fatalf("expected thread_history to return assistant message: %v", histRes)
	}
	skillReadRes := callMCPJSONRPC(t, srv.URL+"/api/v1/internal/guild-tools", guildToolsJWT, "tools/call", map[string]any{
		"name":      "skill_read",
		"arguments": map[string]any{"slug": "deploy-checklist"},
	})
	if !strings.Contains(skillReadRes["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "Deploy Checklist") {
		t.Fatalf("expected skill_read to return SKILL.md: %v", skillReadRes)
	}

	// 7. Create Member-owned Routine -> trigger Run Now -> verify unattended HITL auto-deny & delivery Thread!
	st, rCreate := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/routines", token, map[string]any{
		"name":     "Nightly Cleanup",
		"kind":     "cron",
		"schedule": "0 2 * * *",
		"timezone": "UTC",
		"prompt":   "Clean staging tables and summarize.",
	})
	if st != http.StatusOK {
		t.Fatalf("POST /work/routines failed: %d %v", st, rCreate)
	}
	routineID := rCreate["routine"].(map[string]any)["id"].(string)

	st, runResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/routines/"+routineID+"/run", token, nil)
	if st != http.StatusOK {
		t.Fatalf("POST /work/routines/{id}/run failed: %d %v", st, runResp)
	}
	occ, _ := runResp["run"].(map[string]any)
	if occ == nil || (occ["status"] != "running" && occ["status"] != "succeeded") {
		t.Fatalf("expected routine run status=running|succeeded, got %v", runResp)
	}
	app.RoutinesScheduler.Wait()
	st, listRunsResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/work/routines/"+routineID+"/runs", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /work/routines/{id}/runs failed: %d %v", st, listRunsResp)
	}
	if runs, _ := listRunsResp["runs"].([]any); len(runs) == 0 || runs[0].(map[string]any)["status"] != "succeeded" {
		t.Fatalf("expected settled routine run status=succeeded, got %v", listRunsResp)
	}
	subEnv.Harness.Mu.Lock()
	sawUnattendedDeny := subEnv.Harness.UnattendedDeny
	subEnv.Harness.Mu.Unlock()
	if !sawUnattendedDeny {
		t.Fatal("expected runtime.Runtime to automatically deny HITL approval for unattended Routine run")
	}

	st, delivResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/work/routines/"+routineID+"/delivery-chat", token, nil)
	if st != http.StatusOK || delivResp["chat_id"] == "" {
		t.Fatalf("GET delivery-chat failed: %d %v", st, delivResp)
	}
	deliveryChatID := delivResp["chat_id"].(string)
	var deliveryEvents int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1 AND type = 'assistant_message'`, deliveryChatID).Scan(&deliveryEvents)
	if deliveryEvents < 1 {
		t.Fatalf("expected assistant_message in routine delivery thread %s", deliveryChatID)
	}

	// 8. Exercise /api/v1/internal/personal-mcp AND /api/v1/internal/machine-tools!
	st, mcpSrvResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/mcp/servers", token, map[string]any{
		"name": "notes",
		"url":  mcpUpstream.URL,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /work/mcp/servers failed: %d %v", st, mcpSrvResp)
	}
	personalJWT := actorJWT
	pmcpCall := callMCPJSONRPC(t, srv.URL+"/api/v1/internal/personal-mcp", personalJWT, "tools/call", map[string]any{
		"name":      "notes__echo_note",
		"arguments": map[string]any{"note": "hello-personal-mcp"},
	})
	if !strings.Contains(pmcpCall["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "hello-personal-mcp") {
		t.Fatalf("personal-mcp call failed: %v", pmcpCall)
	}

	machineJWT := actorJWT
	mtCall := callMCPJSONRPC(t, srv.URL+"/api/v1/internal/machine-tools", machineJWT, "tools/call", map[string]any{
		"name":      "project_read",
		"arguments": map[string]any{"path": "README.txt"},
	})
	if !strings.Contains(mtCall["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "Hello from paired workstation project!") {
		t.Fatalf("machine-tools project_read failed: %v", mtCall)
	}

	// 9. Exercise POST /api/v1/threads/{id}/compact (confirmed compaction + occupancy reset)!
	st, compResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/threads/"+threadID+"/compact", token, nil)
	if st != http.StatusOK || compResp["ok"] != true || compResp["compacted"] != true {
		t.Fatalf("POST /work/threads/{id}/compact failed: %d %v", st, compResp)
	}
	st, ctxResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/work/threads/"+threadID+"/context", token, nil)
	if st != http.StatusOK || ctxResp["tokens"].(float64) != 120 || ctxResp["context_limit"].(float64) != 200000 {
		t.Fatalf("expected reset context occupancy (120/200000) after compaction, got %d %v", st, ctxResp)
	}

	// 10. Exercise Stop-and-send + Remove!
	subEnv.Harness.Mu.Lock()
	subEnv.Harness.HoldBlock = make(chan struct{})
	subEnv.Harness.HoldStarted = make(chan struct{})
	holdStarted := subEnv.Harness.HoldStarted
	subEnv.Harness.Mu.Unlock()

	turnAID := crypto.UUIDv7()
	turnBID := crypto.UUIDv7()
	turnCID := crypto.UUIDv7()

	st, _ = doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/threads/"+threadID+"/turns", token, map[string]any{
		"message_id": turnAID,
		"content":    "HOLD_FOR_STOP_AND_SEND",
	})
	if st != http.StatusOK && st != http.StatusAccepted {
		t.Fatalf("submit turnA failed: %d", st)
	}
	select {
	case <-holdStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turnA to enter TASK_STATE_WORKING")
	}

	// Queue turnB and turnC behind turnA.
	st, _ = doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/threads/"+threadID+"/turns", token, map[string]any{
		"message_id": turnBID,
		"content":    "Second queued message to be removed",
	})
	if st != http.StatusOK && st != http.StatusAccepted {
		t.Fatalf("submit turnB failed: %d", st)
	}
	st, _ = doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/threads/"+threadID+"/turns", token, map[string]any{
		"message_id": turnCID,
		"content":    "Third queued message to stop-and-send",
	})
	if st != http.StatusOK && st != http.StatusAccepted {
		t.Fatalf("submit turnC failed: %d", st)
	}

	// Remove turnB before dispatching.
	st, rmResp := doJSON(t, http.MethodDelete, srv.URL+"/api/v1/work/threads/"+threadID+"/pending/"+turnBID, token, nil)
	if st != http.StatusOK || rmResp["withdrawn"] != true {
		t.Fatalf("DELETE pending turnB failed: %d %v", st, rmResp)
	}

	// Stop-and-send turnC: cancels turnA, waits for terminal settlement, dispatches turnC in same Session.
	st, _ = doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/threads/"+threadID+"/pending/"+turnCID+"/stop-and-send", token, nil)
	if st != http.StatusOK && st != http.StatusAccepted {
		t.Fatalf("POST stop-and-send turnC failed: %d", st)
	}

	waitForCondition(t, 5*time.Second, "turnA cancelled, turnB withdrawn, turnC completed", func() bool {
		var statusA, statusB, statusC string
		_ = pool.QueryRow(ctx, `SELECT status FROM turn_commands WHERE id = $1`, turnAID).Scan(&statusA)
		_ = pool.QueryRow(ctx, `SELECT status FROM turn_commands WHERE id = $1`, turnBID).Scan(&statusB)
		_ = pool.QueryRow(ctx, `SELECT status FROM turn_commands WHERE id = $1`, turnCID).Scan(&statusC)
		return statusA == "cancelled" && statusB == "cancelled" && statusC == "completed"
	})

	// Verify turnB was never dispatched to Harness and turnC was dispatched once.
	subEnv.Harness.Mu.Lock()
	var turnBCount, turnCCount int
	for _, c := range subEnv.Harness.Calls {
		if strings.Contains(c.UserText, "Second queued message to be removed") {
			turnBCount++
		}
		if strings.Contains(c.UserText, "Third queued message to stop-and-send") {
			turnCCount++
		}
	}
	subEnv.Harness.Mu.Unlock()
	if turnBCount != 0 || turnCCount != 1 {
		t.Fatalf("unexpected dispatch counts: turnB=%d (want 0), turnC=%d (want 1)", turnBCount, turnCCount)
	}

	// Verify session continuity: thread still holds the same active_actor_uid and orgID stayed intact.
	var finalActorUID string
	_ = pool.QueryRow(ctx, `SELECT COALESCE(active_actor_uid, '') FROM chats WHERE id = $1`, threadID).Scan(&finalActorUID)
	if finalActorUID != actorUID {
		t.Fatalf("expected same active_actor_uid %q after stop-and-send, got %q", actorUID, finalActorUID)
	}
	if orgID == "" {
		t.Fatal("missing orgID")
	}
}

// TestHubAndAdapterReviewFixesE2E verifies all WebSocket Hub & Adapter security and
// live-feed fixes end-to-end against real PostgreSQL and db.NotifyHub:
//   - #1: live thread delta authorization (unsynced/foreign sockets never receive deltas)
//   - #2: durable machine ownership check before WS claim + per-user machine RPC isolation
//   - #3: connect-time machine persistence on /api/v1/ws (immediate machine_list & Project bind)
//   - #4: periodic + per-frame session revalidation, revocation, and admin demotion
//   - #5: Activity subscriptions (activity_list, activity_conversation, activity_run) + NOTIFY
//   - #6: member-owned routine_list on initial sync + live NOTIFY with exact wire fields
//   - #12: archived_thread_list included in initial SyncMember
//   - #13: guild_workspace without parts + dedicated guild_projects/guild_machines/guild_machine_status
//   - #20: machine_list serialized with shipped MachineInfo wire shape (not raw MachineRow)
//   - #24: agent_list sent during initial SyncMember
func TestHubAndAdapterReviewFixesE2E(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-alice-admin",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	subEnv := newMockSubstrateEnv(t)
	defer subEnv.Close()

	notifyHub := db.NewNotifyHub(ctx, connStr, nil)
	defer notifyHub.Close()

	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)

	appOpts := append(subEnv.AppOptions(),
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithPushSender(&noopPushSender{}),
		httpapi.WithRoutinePollInterval(5*time.Second),
		httpapi.WithWSRevalidateInterval(40*time.Millisecond),
	)
	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.9.0-e2e", Commit: "0123456"},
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
	cfg.APIURL = srv.URL
	cfg.SelfBaseURL = srv.URL
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Sign in Alice (admin) and Bob (member).
	aliceTok, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusFound || aliceTok == "" {
		t.Fatalf("Alice OIDC login failed: status=%d body=%s", resp.StatusCode, body)
	}
	_, aliceMe := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", aliceTok, nil)
	orgID := aliceMe["org_id"].(string)
	aliceID := aliceMe["id"].(string)

	oidcSrv.SetProfile(testutil.MockOIDCProfile{
		Subject:       "kc-bob-member",
		Email:         "bob@example.com",
		EmailVerified: true,
		Name:          "Bob Example",
		Roles:         []string{},
		Groups:        []string{"/engineering"},
	})
	bobTok, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusFound || bobTok == "" {
		t.Fatalf("Bob OIDC login failed: status=%d body=%s", resp.StatusCode, body)
	}
	_, bobMe := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", bobTok, nil)
	bobID := bobMe["id"].(string)

	mintTicket := func(tok, surface string) string {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ws/ticket", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		if surface != "" {
			req.Header.Set("X-Guild-Client-Surface", surface)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil || r.StatusCode != http.StatusOK {
			t.Fatalf("mint ticket failed: err=%v resp=%v", err, r)
		}
		defer r.Body.Close()
		var out struct {
			Ticket string `json:"ticket"`
		}
		_ = json.NewDecoder(r.Body).Decode(&out)
		return out.Ticket
	}

	type frameRecorder struct {
		mu     sync.Mutex
		frames []map[string]any
		closed chan struct{}
	}
	startReader := func(conn *websocket.Conn) *frameRecorder {
		rec := &frameRecorder{closed: make(chan struct{})}
		go func() {
			defer close(rec.closed)
			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var f map[string]any
				if json.Unmarshal(raw, &f) == nil {
					rec.mu.Lock()
					rec.frames = append(rec.frames, f)
					rec.mu.Unlock()
				}
			}
		}()
		return rec
	}
	hasFrame := func(rec *frameRecorder, pred func(map[string]any) bool) bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		for _, f := range rec.frames {
			if pred(f) {
				return true
			}
		}
		return false
	}

	// =========================================================================
	// #3 & #20: Engine connects on /api/v1/ws WITHOUT prior POST /machines ->
	//           persisted in PG, appears in machine_list as shipped MachineInfo,
	//           and immediately bindable to a Project!
	// =========================================================================
	aliceWorkWS, _, err := websocket.DefaultDialer.Dial(wsBase+"/api/v1/ws?ticket="+mintTicket(aliceTok, "guild"), nil)
	if err != nil {
		t.Fatalf("dial alice work ws: %v", err)
	}
	defer aliceWorkWS.Close()
	aliceWorkRec := startReader(aliceWorkWS)

	machineID := "WORKSTATION-A"
	mTicket := mintTicket(aliceTok, "")
	mURL := wsBase + "/api/v1/ws?ticket=" + mTicket +
		"&machine_id=" + machineID +
		"&machine_name=Alice+Workstation" +
		"&machine_fingerprint=fp-alice-1" +
		"&machine_os=linux" +
		"&machine_os_version=6.8" +
		"&machine_app_version=0.8.0" +
		"&instance_id=" + crypto.UUIDv7()
	aliceMachineWS, _, err := websocket.DefaultDialer.Dial(mURL, nil)
	if err != nil {
		t.Fatalf("dial alice machine ws: %v", err)
	}
	waitForCondition(t, 3*time.Second, "alice machine online", func() bool {
		return app.LiveHub.MachineOnline(machineID)
	})

	// Verify machine row was persisted in PG with session_hash and metadata.
	var dbOwner, dbLabel, dbOS, dbSessHash string
	if err := pool.QueryRow(ctx,
		`SELECT user_id::text, COALESCE(label,''), COALESCE(os,''), COALESCE(session_hash,'') FROM machines WHERE machine_id = $1`,
		machineID,
	).Scan(&dbOwner, &dbLabel, &dbOS, &dbSessHash); err != nil {
		t.Fatalf("machine not persisted in PG on WS connect: %v", err)
	}
	if dbOwner != aliceID || dbLabel != "Alice Workstation" || dbOS != "linux" || dbSessHash != crypto.SHA256HexString(aliceTok) {
		t.Fatalf("unexpected persisted machine row: owner=%s label=%q os=%q hash=%q", dbOwner, dbLabel, dbOS, dbSessHash)
	}

	// Verify live machine_list arrived using shipped MachineInfo shape (#20) and NOT raw MachineRow!
	waitForCondition(t, 3*time.Second, "machine_list with MachineInfo shape", func() bool {
		return hasFrame(aliceWorkRec, func(f map[string]any) bool {
			if f["type"] != "machine_list" {
				return false
			}
			list, _ := f["machines"].([]any)
			for _, raw := range list {
				m, _ := raw.(map[string]any)
				if m["machine_id"] == machineID && m["name"] == "Alice Workstation" && m["connected"] == true {
					if _, hasLabel := m["label"]; hasLabel {
						t.Errorf("machine_list leaked raw MachineRow field 'label': %v", m)
					}
					if _, hasOnline := m["online"]; hasOnline {
						t.Errorf("machine_list leaked raw MachineRow field 'online': %v", m)
					}
					if m["os"] == "linux" && m["os_version"] == "6.8" && m["app_version"] == "0.8.0" &&
						m["first_connected_at"] != nil && m["last_connected_at"] != nil && m["last_seen_at"] != nil {
						return true
					}
				}
			}
			return false
		})
	})

	// Project creation bound to the WS-registered machine must succeed immediately!
	st, projResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/projects", aliceTok, map[string]any{
		"name":       "Core API",
		"folder":     "/home/user/core-api",
		"machine_id": machineID,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /work/projects for WS-registered machine failed: %d %v", st, projResp)
	}

	// =========================================================================
	// #2: Durable machine ownership check (even when offline) + RPC owner check
	// =========================================================================
	// While Alice's machine is online, Bob cannot dispatch MachineRequest to it.
	bobCtx := auth.WithUser(ctx, &auth.User{ID: bobID, OrgID: orgID, Role: "member"})
	if _, err := app.LiveHub.MachineRequest(bobCtx, machineID, orgID, "fs_home", nil, time.Second); err != hub.ErrForeignOwner {
		t.Fatalf("expected ErrForeignOwner for Bob MachineRequest, got %v", err)
	}
	// Bob also gets 403 trying to connect with Alice's machine_id while online.
	_, bobMachResp1, bobMachErr1 := websocket.DefaultDialer.Dial(
		wsBase+"/api/v1/ws?ticket="+mintTicket(bobTok, "")+"&machine_id="+machineID, nil,
	)
	if bobMachErr1 == nil || bobMachResp1 == nil || bobMachResp1.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for Bob claiming Alice's online machine, got err=%v resp=%v", bobMachErr1, bobMachResp1)
	}

	// Disconnect Alice's machine so it is OFFLINE, then verify Bob STILL gets 403 from durable DB check!
	_ = aliceMachineWS.Close()
	waitForCondition(t, 3*time.Second, "alice machine offline", func() bool {
		return !app.LiveHub.MachineOnline(machineID)
	})
	_, bobMachResp2, bobMachErr2 := websocket.DefaultDialer.Dial(
		wsBase+"/api/v1/ws?ticket="+mintTicket(bobTok, "")+"&machine_id="+machineID, nil,
	)
	if bobMachErr2 == nil || bobMachResp2 == nil || bobMachResp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for Bob claiming Alice's offline durable machine, got err=%v resp=%v", bobMachErr2, bobMachResp2)
	}

	// =========================================================================
	// #1, #6, #12, #13, #24: Initial sync (archived_thread_list, agent_list,
	// routine_list), live routine updates, dedicated notify channels, and
	// live broadcast authorization.
	// =========================================================================
	// Create active chat, archived chat, legacy agent, agent_thread, agent_run, and member routine for Alice.
	st, activeThr := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/threads", aliceTok, map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("create alice active thread: %d %v", st, activeThr)
	}
	aliceChatID := activeThr["id"].(string)

	st, archThr := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/threads", aliceTok, map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("create alice archived thread: %d %v", st, archThr)
	}
	aliceArchChatID := archThr["id"].(string)
	st, _ = doJSON(t, http.MethodPatch, srv.URL+"/api/v1/work/threads/"+aliceArchChatID, aliceTok, map[string]any{"archived": true})
	if st != http.StatusOK {
		t.Fatalf("archive alice thread: %d", st)
	}

	// Seed an Agent + AgentThread + AgentRun for #24 and #5.
	agentID := crypto.UUIDv7()
	agentThreadID := crypto.UUIDv7()
	runID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, description, model, tools_mode, visibility, status)
		 VALUES ($1, $2, $3, 'Research Agent', 'Finds docs', 'claude-sonnet-4', 'all', 'org', 'active')`,
		agentID, orgID, aliceID,
	); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_threads (id, agent_id, user_id, chat_id, title, type)
		 VALUES ($1, $2, $3, $4, 'Research Thread', 'user')`,
		agentThreadID, agentID, aliceID, aliceChatID,
	); err != nil {
		t.Fatalf("seed agent_thread: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, depth, trigger, status, tokens, internal)
		 VALUES ($1, $2, $3, $4, 0, 'message', 'succeeded', 250, false)`,
		runID, agentID, aliceID, agentThreadID,
	); err != nil {
		t.Fatalf("seed agent_run: %v", err)
	}

	// Create a Member-owned Routine for Alice.
	st, routineResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/routines", aliceTok, map[string]any{
		"name":     "Morning Summary",
		"kind":     "cron",
		"schedule": "0 9 * * *",
		"timezone": "UTC",
		"prompt":   "Summarize open work.",
	})
	if st != http.StatusOK {
		t.Fatalf("create routine failed: %d %v", st, routineResp)
	}
	routineID := routineResp["routine"].(map[string]any)["id"].(string)

	// Send initial sync on Alice's Work WS and verify #12, #24, #6!
	_ = aliceWorkWS.WriteJSON(map[string]any{"type": "sync", "chat_id": aliceChatID})
	waitForCondition(t, 3*time.Second, "alice initial sync frames (#12, #24, #6)", func() bool {
		hasArch := hasFrame(aliceWorkRec, func(f map[string]any) bool {
			if f["type"] != "archived_thread_list" {
				return false
			}
			chats, _ := f["chats"].([]any)
			for _, c := range chats {
				if c.(map[string]any)["id"] == aliceArchChatID {
					return true
				}
			}
			return false
		})
		hasAgents := hasFrame(aliceWorkRec, func(f map[string]any) bool {
			if f["type"] != "agent_list" {
				return false
			}
			agents, _ := f["agents"].([]any)
			for _, a := range agents {
				if a.(map[string]any)["id"] == agentID {
					return true
				}
			}
			return false
		})
		hasRoutines := hasFrame(aliceWorkRec, func(f map[string]any) bool {
			if f["type"] != "routine_list" {
				return false
			}
			list, _ := f["routines"].([]any)
			for _, raw := range list {
				r, _ := raw.(map[string]any)
				if r["id"] == routineID {
					for _, reqKey := range []string{
						"id", "agent_id", "owner_user_id", "delivery_chat_id", "created_by_user_id", "name",
						"kind", "prompt", "schedule", "timezone", "run_at", "context", "delivery", "enabled",
						"consecutive_failures", "last_failure_at", "auto_paused_at",
						"next_run_at", "last_run", "created_at", "updated_at",
					} {
						if _, ok := r[reqKey]; !ok {
							t.Errorf("routine_list row missing required key %q: %v", reqKey, r)
						}
					}
					return true
				}
			}
			return false
		})
		hasSyncDone := hasFrame(aliceWorkRec, func(f map[string]any) bool {
			return f["type"] == "sync_done" && f["chat_id"] == aliceChatID
		})
		return hasArch && hasAgents && hasRoutines && hasSyncDone
	})

	// Pause routine -> live routine_list pushed with paused=true (#6).
	st, _ = doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/routines/"+routineID+"/pause", aliceTok, nil)
	if st != http.StatusOK {
		t.Fatalf("pause routine failed: %d", st)
	}
	waitForCondition(t, 3*time.Second, "live routine_list push after pause", func() bool {
		return hasFrame(aliceWorkRec, func(f map[string]any) bool {
			if f["type"] != "routine_list" {
				return false
			}
			list, _ := f["routines"].([]any)
			for _, raw := range list {
				r, _ := raw.(map[string]any)
				if r["id"] == routineID && r["enabled"] == false {
					return true
				}
			}
			return false
		})
	})

	// Bob connects a Work WS and tries to sync Alice's chat -> must NOT receive Alice's deltas (#1)!
	bobWorkWS, _, err := websocket.DefaultDialer.Dial(wsBase+"/api/v1/ws?ticket="+mintTicket(bobTok, "guild"), nil)
	if err != nil {
		t.Fatalf("dial bob work ws: %v", err)
	}
	defer bobWorkWS.Close()
	bobWorkRec := startReader(bobWorkWS)

	_ = bobWorkWS.WriteJSON(map[string]any{"type": "sync", "chat_id": aliceChatID})
	// Wait for Bob's workspace sync to finish (ping/pong barrier).
	_ = bobWorkWS.WriteJSON(map[string]any{"type": "ping"})
	waitForCondition(t, 3*time.Second, "bob pong after rejected sync", func() bool {
		return hasFrame(bobWorkRec, func(f map[string]any) bool { return f["type"] == "pong" })
	})

	// Stream a live delta on Alice's chat -> Alice gets it, Bob NEVER gets it!
	app.LiveHub.OnLiveDelta(aliceChatID, crypto.UUIDv7(), "delta", "alice-only-secret")
	waitForCondition(t, 3*time.Second, "alice receives live_frame delta", func() bool {
		return hasFrame(aliceWorkRec, func(f map[string]any) bool {
			return f["type"] == "live_frame" && f["chat_id"] == aliceChatID
		})
	})
	_ = bobWorkWS.WriteJSON(map[string]any{"type": "ping"})
	time.Sleep(100 * time.Millisecond)
	if hasFrame(bobWorkRec, func(f map[string]any) bool {
		return (f["type"] == "live_frame" || f["type"] == "thread_state") && f["chat_id"] == aliceChatID
	}) {
		t.Fatal("unauthorized Bob received Alice's thread_state or live_frame!")
	}

	// =========================================================================
	// #5: Activity subscriptions on Control Center WS + live NOTIFY + access checks
	// =========================================================================
	aliceCtrlWS, _, err := websocket.DefaultDialer.Dial(wsBase+"/api/v1/ws?ticket="+mintTicket(aliceTok, "control"), nil)
	if err != nil {
		t.Fatalf("dial alice control ws: %v", err)
	}
	defer aliceCtrlWS.Close()
	aliceCtrlRec := startReader(aliceCtrlWS)

	_ = aliceCtrlWS.WriteJSON(map[string]any{
		"type":             "sync",
		"chat_id":          nil,
		"activity_list":    map[string]any{"period": "7d", "query": "", "background": false, "limit": 50},
		"activity_chat_id": aliceChatID,
		"run_id":           runID,
	})
	waitForCondition(t, 3*time.Second, "alice control initial activity_list, activity_conversation, activity_run", func() bool {
		hasActList := hasFrame(aliceCtrlRec, func(f map[string]any) bool {
			if f["type"] != "activity_list" {
				return false
			}
			convs, _ := f["conversations"].([]any)
			for _, raw := range convs {
				c, _ := raw.(map[string]any)
				if c["id"] == aliceChatID {
					if _, ok := c["tokens_in"]; !ok {
						t.Errorf("activity_list row missing tokens_in: %v", c)
					}
					return true
				}
			}
			return false
		})
		hasActConv := hasFrame(aliceCtrlRec, func(f map[string]any) bool {
			return f["type"] == "activity_conversation" && f["chat_id"] == aliceChatID && f["detail"] != nil
		})
		hasActRun := hasFrame(aliceCtrlRec, func(f map[string]any) bool {
			if f["type"] != "activity_run" {
				return false
			}
			runObj, _ := f["run"].(map[string]any)
			return runObj != nil && runObj["id"] == runID && f["counts"] != nil
		})
		return hasActList && hasActConv && hasActRun
	})

	// Bob (non-admin) is denied access to Control Center WS tickets (403 Forbidden).
	bobCtrlReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ws/ticket", nil)
	bobCtrlReq.Header.Set("Authorization", "Bearer "+bobTok)
	bobCtrlReq.Header.Set("X-Guild-Client-Surface", "control")
	bobCtrlResp, err := http.DefaultClient.Do(bobCtrlReq)
	if err != nil {
		t.Fatalf("bob control ws ticket request: %v", err)
	}
	bobCtrlResp.Body.Close()
	if bobCtrlResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden for non-admin bob control ws ticket, got %d", bobCtrlResp.StatusCode)
	}

	// Trigger live NOTIFY on guild_activity_list & guild_thread_events -> Alice Control WS receives fresh updates!
	beforeCtrlCount := func() int {
		aliceCtrlRec.mu.Lock()
		defer aliceCtrlRec.mu.Unlock()
		return len(aliceCtrlRec.frames)
	}()
	_ = db.Notify(ctx, pool, "guild_thread_events", aliceChatID)
	waitForCondition(t, 3*time.Second, "live activity update on guild_thread_events", func() bool {
		aliceCtrlRec.mu.Lock()
		defer aliceCtrlRec.mu.Unlock()
		for _, f := range aliceCtrlRec.frames[beforeCtrlCount:] {
			if f["type"] == "activity_conversation" && f["chat_id"] == aliceChatID {
				return true
			}
		}
		return false
	})

	// =========================================================================
	// #4: Admin demotion clears org-wide Activity subscriptions immediately,
	//     and session revocation sends auth_required (session_revoked) & closes!
	// =========================================================================
	// Seed a Bob-owned run + chat so when Alice is demoted from admin -> member,
	// her org-wide Activity subscriptions watching Bob's chat/run become unavailable!
	st, bobThr := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/threads", bobTok, map[string]any{})
	if st != http.StatusOK {
		t.Fatalf("create bob thread: %d %v", st, bobThr)
	}
	bobChatID := bobThr["id"].(string)
	bobAgentThreadID := crypto.UUIDv7()
	bobRunID := crypto.UUIDv7()
	_, _ = pool.Exec(ctx,
		`INSERT INTO agent_threads (id, agent_id, user_id, chat_id, title, type) VALUES ($1, $2, $3, $4, 'Bob Thread', 'user')`,
		bobAgentThreadID, agentID, bobID, bobChatID,
	)
	_, _ = pool.Exec(ctx,
		`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, depth, trigger, status, tokens, internal) VALUES ($1, $2, $3, $4, 0, 'message', 'running', 10, false)`,
		bobRunID, agentID, bobID, bobAgentThreadID,
	)

	// Alice (still admin) watches org-wide activity_list + Bob's run & conversation.
	_ = aliceCtrlWS.WriteJSON(map[string]any{
		"type":             "sync",
		"chat_id":          nil,
		"activity_list":    map[string]any{"period": "7d", "query": "", "background": true, "limit": 50},
		"activity_chat_id": bobChatID,
		"run_id":           bobRunID,
	})
	waitForCondition(t, 3*time.Second, "admin alice watches bob run", func() bool {
		return hasFrame(aliceCtrlRec, func(f map[string]any) bool {
			runObj, _ := f["run"].(map[string]any)
			return f["type"] == "activity_run" && runObj != nil && runObj["id"] == bobRunID
		})
	})

	// Demote Alice in PostgreSQL from admin -> member!
	if _, err := pool.Exec(ctx, `UPDATE users SET role = 'member' WHERE id = $1`, aliceID); err != nil {
		t.Fatalf("demote alice: %v", err)
	}
	waitForCondition(t, 3*time.Second, "demoted alice receives activity_list_unavailable & activity_run_unavailable", func() bool {
		hasListUnavail := hasFrame(aliceCtrlRec, func(f map[string]any) bool {
			return f["type"] == "activity_list_unavailable"
		})
		hasRunUnavail := hasFrame(aliceCtrlRec, func(f map[string]any) bool {
			return f["type"] == "activity_run_unavailable" && f["run_id"] == bobRunID
		})
		return hasListUnavail && hasRunUnavail
	})

	// Revoke Alice's session (bump auth_generation) -> BOTH Alice WS connections receive
	// {"type":"auth_required","reason":"session_revoked"} and close immediately!
	if _, err := pool.Exec(ctx, `UPDATE users SET auth_generation = auth_generation + 1 WHERE id = $1`, aliceID); err != nil {
		t.Fatalf("bump auth_generation: %v", err)
	}
	waitForCondition(t, 3*time.Second, "revoked alice work ws receives auth_required session_revoked", func() bool {
		return hasFrame(aliceWorkRec, func(f map[string]any) bool {
			return f["type"] == "auth_required" && f["reason"] == "session_revoked"
		})
	})
	select {
	case <-aliceWorkRec.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("expected revoked alice work ws to close immediately")
	}
	select {
	case <-aliceCtrlRec.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("expected revoked alice control ws to close immediately")
	}
}

// TestRoutineDeadlineCancellationNavigableRunsAndAgentThreads exercises end-to-end:
// - Routine Turn cancellation and settlement when execution deadline expires (#28)
// - Navigable AgentRun-shaped history records from /routines/{id}/runs resolving in /runs/{id} (#30)
// - Agent Thread list/create/turns endpoints across both Work and Control surfaces (#32).
func TestRoutineDeadlineCancellationNavigableRunsAndAgentThreads(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-alice-r2",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	subEnv := newMockSubstrateEnv(t)
	subEnv.Harness.HoldBlock = make(chan struct{})
	subEnv.Harness.HoldStarted = make(chan struct{})
	defer subEnv.Close()

	notifyHub := db.NewNotifyHub(ctx, connStr, nil)
	defer notifyHub.Close()

	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)

	appOpts := append(subEnv.AppOptions(),
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithPushSender(&noopPushSender{}),
		httpapi.WithRoutinePollInterval(5*time.Second),
		httpapi.WithRoutineRunTimeout(350*time.Millisecond),
	)
	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.9.0-e2e", Commit: "0123456"},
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
	cfg.APIURL = srv.URL
	cfg.SelfBaseURL = srv.URL

	aliceTok, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusFound || aliceTok == "" {
		t.Fatalf("Alice OIDC login failed: status=%d body=%s", resp.StatusCode, body)
	}
	_, aliceMe := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", aliceTok, nil)
	orgID := aliceMe["org_id"].(string)
	aliceID := aliceMe["id"].(string)

	// =========================================================================
	// 1. Deadline expiry cancels the routine Turn upstream & settles before returning (#28, #30).
	// =========================================================================
	st, rSlow := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/routines", aliceTok, map[string]any{
		"name":     "Slow Routine",
		"schedule": "0 9 * * *",
		"timezone": "UTC",
		"prompt":   "HOLD_FOR_STOP_AND_SEND until cancelled",
	})
	if st != http.StatusOK {
		t.Fatalf("create slow routine: %d %v", st, rSlow)
	}
	slowRoutineID := rSlow["routine"].(map[string]any)["id"].(string)
	slowChatID := rSlow["routine"].(map[string]any)["delivery_chat_id"].(string)

	st, timeoutRunResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/routines/"+slowRoutineID+"/run", aliceTok, nil)
	if st != http.StatusOK {
		t.Fatalf("run slow routine: %d %v", st, timeoutRunResp)
	}
	app.RoutinesScheduler.Wait()

	// Upstream CancelTurn must have been invoked and the Turn must already be settled!
	subEnv.Harness.Mu.Lock()
	canceledCount := len(subEnv.Harness.CanceledTurns)
	subEnv.Harness.Mu.Unlock()
	if canceledCount == 0 {
		t.Fatal("expected upstream CancelTurn to be called when routine deadline expired")
	}

	var cmdStatus string
	var generating bool
	var runID, runChatID string
	if err := pool.QueryRow(ctx,
		`SELECT tc.status, c.generating, COALESCE(ro.run_id::text, ''), COALESCE(ro.run_chat_id::text, '')
		 FROM routine_occurrences ro
		 JOIN turn_commands tc ON tc.id = ro.id
		 JOIN chats c ON c.id = tc.chat_id
		 WHERE ro.routine_id = $1::uuid
		 ORDER BY tc.position DESC LIMIT 1`,
		slowRoutineID,
	).Scan(&cmdStatus, &generating, &runID, &runChatID); err != nil {
		t.Fatalf("query settled routine turn: %v", err)
	}
	if cmdStatus != "cancelled" || generating {
		t.Fatalf("expected cancelled settled turn and generating=false, got status=%q generating=%v", cmdStatus, generating)
	}
	if !crypto.IsUUID(runID) {
		t.Fatalf("expected routine_occurrences.run_id populated on timeout/cancellation, got %q", runID)
	}
	if !crypto.IsUUID(runChatID) || runChatID == slowChatID {
		t.Fatalf("expected a separate internal run chat, got %q (delivery %q)", runChatID, slowChatID)
	}
	var runChatType string
	var runChatInternal bool
	var runChatParent string
	if err := pool.QueryRow(ctx,
		`SELECT type, internal, COALESCE(parent_chat_id::text, '') FROM chats WHERE id = $1::uuid`,
		runChatID,
	).Scan(&runChatType, &runChatInternal, &runChatParent); err != nil {
		t.Fatalf("query run chat relation: %v", err)
	}
	if runChatType != "routine" || !runChatInternal || runChatParent != slowChatID {
		t.Fatalf("run chat relation: type=%q internal=%v parent=%q, want routine/true/%q",
			runChatType, runChatInternal, runChatParent, slowChatID)
	}

	// GET /routines/{id}/runs returns navigable AgentRun record whose id resolves via GET /control/runs/{id}.
	st, slowRunsResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/work/routines/"+slowRoutineID+"/runs", aliceTok, nil)
	if st != http.StatusOK {
		t.Fatalf("list slow routine runs: %d %v", st, slowRunsResp)
	}
	slowRuns := slowRunsResp["runs"].([]any)
	if len(slowRuns) != 1 {
		t.Fatalf("expected 1 run for slow routine, got %d", len(slowRuns))
	}
	sr := slowRuns[0].(map[string]any)
	if sr["id"] != runID || sr["status"] != "cancelled" || sr["chat_id"] != runChatID || sr["occurrence_id"] == "" || sr["scheduled_for"] == "" {
		t.Fatalf("unexpected cancelled routine run record: %+v", sr)
	}
	st, runDetail := doJSON(t, http.MethodGet, srv.URL+"/api/v1/control/runs/"+runID, aliceTok, nil)
	if st != http.StatusOK || runDetail["run"].(map[string]any)["id"] != runID {
		t.Fatalf("expected Control Center /runs/{id} to resolve routine run %s, got %d %v", runID, st, runDetail)
	}

	// =========================================================================
	// 2. Fast succeeding routine populates navigable AgentRun record (#30).
	// =========================================================================
	st, rFast := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/routines", aliceTok, map[string]any{
		"name":     "Fast Digest",
		"schedule": "0 10 * * *",
		"timezone": "UTC",
		"prompt":   "Summarize status quickly",
	})
	if st != http.StatusOK {
		t.Fatalf("create fast routine: %d %v", st, rFast)
	}
	fastRoutineID := rFast["routine"].(map[string]any)["id"].(string)
	fastChatID := rFast["routine"].(map[string]any)["delivery_chat_id"].(string)

	st, fastRunResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/routines/"+fastRoutineID+"/run", aliceTok, nil)
	if st != http.StatusOK {
		t.Fatalf("run fast routine: %d %v", st, fastRunResp)
	}
	app.RoutinesScheduler.Wait()

	st, fastRunsResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/work/routines/"+fastRoutineID+"/runs", aliceTok, nil)
	if st != http.StatusOK {
		t.Fatalf("list fast routine runs: %d %v", st, fastRunsResp)
	}
	fastRuns := fastRunsResp["runs"].([]any)
	if len(fastRuns) != 1 {
		t.Fatalf("expected 1 fast routine run, got %d", len(fastRuns))
	}
	var fastRunChatID string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(run_chat_id::text, '') FROM routine_occurrences WHERE routine_id = $1::uuid ORDER BY created_at DESC LIMIT 1`,
		fastRoutineID,
	).Scan(&fastRunChatID); err != nil {
		t.Fatalf("query fast routine run chat: %v", err)
	}
	if !crypto.IsUUID(fastRunChatID) || fastRunChatID == fastChatID {
		t.Fatalf("expected a separate internal fast run chat, got %q (delivery %q)", fastRunChatID, fastChatID)
	}
	fr := fastRuns[0].(map[string]any)
	fastRunID := fr["id"].(string)
	if fr["status"] != "succeeded" || fr["trigger"] != "manual" || fr["chat_id"] != fastRunChatID || fr["summary"] != "Hello from guild!" {
		t.Fatalf("unexpected fast routine run record: %+v", fr)
	}
	st, fastDetail := doJSON(t, http.MethodGet, srv.URL+"/api/v1/control/runs/"+fastRunID, aliceTok, nil)
	if st != http.StatusOK || fastDetail["run"].(map[string]any)["id"] != fastRunID {
		t.Fatalf("expected Control Center /runs/{id} to resolve fast routine run %s, got %d %v", fastRunID, st, fastDetail)
	}

	// =========================================================================
	// 3. Agent Thread routes work on BOTH Work and Control surfaces (#32).
	// =========================================================================
	agentID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility)
		 VALUES ($1, $2, $3, 'Control Helper', 'gpt-5', 'org')`,
		agentID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert agent: %v", err)
	}

	for _, prefix := range []string{"/api/v1/control", "/api/v1/work"} {
		st, createdThr := doJSON(t, http.MethodPost, srv.URL+prefix+"/agents/"+agentID+"/threads", aliceTok, map[string]any{
			"title": "Thread via " + prefix,
		})
		if st != http.StatusOK {
			t.Fatalf("POST %s/agents/{id}/threads failed: %d %v", prefix, st, createdThr)
		}
		thr := createdThr["thread"].(map[string]any)
		thrID := thr["id"].(string)
		thrChatID := thr["chat_id"].(string)
		if thr["agent_id"] != agentID || thr["type"] != "user" {
			t.Fatalf("unexpected agent thread on %s: %+v", prefix, thr)
		}

		st, listedThr := doJSON(t, http.MethodGet, srv.URL+prefix+"/agents/"+agentID+"/threads", aliceTok, nil)
		if st != http.StatusOK {
			t.Fatalf("GET %s/agents/{id}/threads failed: %d %v", prefix, st, listedThr)
		}
		found := false
		for _, item := range listedThr["threads"].([]any) {
			if item.(map[string]any)["id"] == thrID {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected thread %s in GET %s/agents/{id}/threads", thrID, prefix)
		}

		st, turnAck := doJSON(t, http.MethodPost, srv.URL+prefix+"/agents/"+agentID+"/turns", aliceTok, map[string]any{
			"thread_id": thrID,
			"message":   "Hello via " + prefix,
		})
		if st != http.StatusOK || turnAck["accepted"] != true || turnAck["chat_id"] != thrChatID || turnAck["thread_id"] != thrID {
			t.Fatalf("POST %s/agents/{id}/turns failed: %d %v", prefix, st, turnAck)
		}
		msgID := turnAck["message_id"].(string)

		waitForCondition(t, 5*time.Second, "agent turn settled via "+prefix, func() bool {
			var status, runAgentID string
			err := pool.QueryRow(ctx,
				`SELECT status, agent_id::text FROM agent_runs WHERE id = $1::uuid`,
				msgID,
			).Scan(&status, &runAgentID)
			return err == nil && status == "succeeded" && runAgentID == agentID
		})
	}
}

// TestUsageTokenWireFieldsTreeProjectionsAndReconnectResync verifies end-to-end through httpapi.NewApp:
//   - GET /api/v1/usage, /api/v1/usage/series, and /api/v1/usage/summary emit tokens_in/tokens_out
//     wire fields alongside reasoning_tokens, cached_tokens, and unknown_count.
//   - Member WebSocket sync emits chat_tree and subagent_tree inside sync_begin..sync_done from real
//     PostgreSQL agent_threads, chats, and agent_runs rows (including parent, origin, and own flags),
//     and pushes live tree updates to both the child chat and every ancestor chat.
//   - PostgreSQL LISTEN reconnect republishes workspace identity, sidebar lists, domain catalogs,
//     open Thread state/trees/context usage, and Activity subscriptions respecting surface allowlists.
func TestUsageTokenWireFieldsTreeProjectionsAndReconnectResync(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-alice-r3",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	subEnv := newMockSubstrateEnv(t)
	defer subEnv.Close()

	notifyHub := db.NewNotifyHub(ctx, connStr, nil)
	defer notifyHub.Close()

	masterKey, _ := crypto.MasterKeyBytes(testMasterKeyHex)
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", oidcSrv)

	appOpts := append(subEnv.AppOptions(),
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithPushSender(&noopPushSender{}),
	)
	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.9.0-e2e", Commit: "0123456"},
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
	cfg.APIURL = srv.URL
	cfg.SelfBaseURL = srv.URL
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	// Authenticate Alice (member) and Bob (admin) via OIDC.
	aliceTok, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusFound || aliceTok == "" {
		t.Fatalf("Alice OIDC login failed: status=%d body=%s", resp.StatusCode, body)
	}
	st, meResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", aliceTok, nil)
	if st != http.StatusOK {
		t.Fatalf("auth/me: %d %v", st, meResp)
	}
	aliceID := meResp["id"].(string)
	orgID := meResp["org_id"].(string)

	oidcSrv.SetProfile(testutil.MockOIDCProfile{
		Subject:       "kc-bob-r3-admin",
		Email:         "bob@example.com",
		EmailVerified: true,
		Name:          "Bob Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	})
	bobTok, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusFound || bobTok == "" {
		t.Fatalf("Bob OIDC login failed: status=%d body=%s", resp.StatusCode, body)
	}

	// -------------------------------------------------------------------------
	// 1. Usage wire fields: tokens_in & tokens_out on breakdown, series, summary.
	// -------------------------------------------------------------------------
	inTok := int64(1200)
	outTok := int64(350)
	reasonTok := int64(80)
	cacheTok := int64(100)
	execKey1 := "e2e-usage-1"
	execKey2 := "e2e-usage-2"
	if _, err := pool.Exec(ctx,
		`INSERT INTO usage_events
		   (id, org_id, user_id, execution_key, model, input_tokens, output_tokens, reasoning_tokens, cached_tokens, token_known)
		 VALUES
		   ($1, $2, $3, $4, 'gpt-5', $5, $6, $7, $8, true),
		   ($9, $2, $3, $10, 'gpt-5', NULL, NULL, NULL, NULL, false)`,
		crypto.UUIDv7(), orgID, aliceID, execKey1, inTok, outTok, reasonTok, cacheTok,
		crypto.UUIDv7(), execKey2,
	); err != nil {
		t.Fatalf("insert usage_events: %v", err)
	}

	st, usageBreakdown := doJSON(t, http.MethodGet, srv.URL+"/api/v1/control/usage?group_by=user", bobTok, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /usage: %d %v", st, usageBreakdown)
	}
	uRows := usageBreakdown["rows"].([]any)
	if len(uRows) != 1 {
		t.Fatalf("expected 1 usage row, got %d", len(uRows))
	}
	uRow := uRows[0].(map[string]any)
	if uRow["tokens_in"] != float64(1200) || uRow["tokens_out"] != float64(350) ||
		uRow["reasoning_tokens"] != float64(80) || uRow["cached_tokens"] != float64(100) ||
		uRow["unknown_count"] != float64(1) || uRow["requests"] != float64(2) {
		t.Fatalf("unexpected usage breakdown row: %+v", uRow)
	}

	st, usageSeries := doJSON(t, http.MethodGet, srv.URL+"/api/v1/control/usage/series?bucket=day", bobTok, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /usage/series: %d %v", st, usageSeries)
	}
	sRows := usageSeries["rows"].([]any)
	if len(sRows) != 1 {
		t.Fatalf("expected 1 series row, got %d", len(sRows))
	}
	sRow := sRows[0].(map[string]any)
	if sRow["tokens_in"] != float64(1200) || sRow["tokens_out"] != float64(350) || sRow["unknown_count"] != float64(1) {
		t.Fatalf("unexpected usage series row: %+v", sRow)
	}

	st, usageSummary := doJSON(t, http.MethodGet, srv.URL+"/api/v1/control/usage/summary", bobTok, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /usage/summary: %d %v", st, usageSummary)
	}
	if usageSummary["today_tokens_in"] != float64(1200) || usageSummary["today_tokens_out"] != float64(350) ||
		usageSummary["today_tokens"] != float64(1550) || usageSummary["month_tokens_in"] != float64(1200) ||
		usageSummary["month_tokens_out"] != float64(350) || usageSummary["month_tokens"] != float64(1550) {
		t.Fatalf("unexpected usage summary: %+v", usageSummary)
	}

	// -------------------------------------------------------------------------
	// 2. Thread tree projections (chat_tree & subagent_tree) on sync and updates.
	// -------------------------------------------------------------------------
	agentID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility)
		 VALUES ($1, $2, $3, 'Researcher', 'gpt-5', 'org')`,
		agentID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert agent: %v", err)
	}

	originChatID := crypto.UUIDv7()
	rootChatID := crypto.UUIDv7()
	childChatID := crypto.UUIDv7()
	grandChatID := crypto.UUIDv7()
	for _, c := range []struct{ id, title string }{
		{originChatID, "Origin Briefing"},
		{rootChatID, "Root Investigation"},
		{childChatID, "Child Analysis"},
		{grandChatID, "Grandchild Lookup"},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, $4)`,
			c.id, orgID, aliceID, c.title,
		); err != nil {
			t.Fatalf("insert chat %s: %v", c.title, err)
		}
	}

	originThrID := crypto.UUIDv7()
	rootThrID := crypto.UUIDv7()
	childThrID := crypto.UUIDv7()
	grandThrID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_threads (id, agent_id, user_id, chat_id, title, type, parent_thread_id, origin_thread_id, depth) VALUES
		 ($1, $5, $6, $7, 'Origin Briefing', 'user', NULL, NULL, 0),
		 ($2, $5, $6, $8, 'Root Investigation', 'user', NULL, NULL, 0),
		 ($3, $5, $6, $9, 'Child Analysis', 'subagent', $2, $1, 1),
		 ($4, $5, $6, $10, 'Grandchild Lookup', 'subagent', $3, NULL, 2)`,
		originThrID, rootThrID, childThrID, grandThrID,
		agentID, aliceID,
		originChatID, rootChatID, childChatID, grandChatID,
	); err != nil {
		t.Fatalf("insert agent_threads tree: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, trigger, status) VALUES
		 ($1, $4, $5, $6, 'delegation', 'running'),
		 ($2, $4, $5, $7, 'delegation', 'queued'),
		 ($3, $4, $5, $8, 'message', 'running')`,
		crypto.UUIDv7(), crypto.UUIDv7(), crypto.UUIDv7(),
		agentID, aliceID, childThrID, grandThrID, rootThrID,
	); err != nil {
		t.Fatalf("insert agent_runs: %v", err)
	}
	if _, err := app.ThreadsStore.UpdateContextOccupancy(ctx, rootChatID, "sess-root-r3", 2048, 128000, "gpt-5"); err != nil {
		t.Fatalf("update context occupancy: %v", err)
	}

	mintTicket := func(tok, surface string) string {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/ws/ticket", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		if surface != "" {
			req.Header.Set("X-Guild-Client-Surface", surface)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil || r.StatusCode != http.StatusOK {
			t.Fatalf("mint ticket failed: err=%v resp=%v", err, r)
		}
		defer r.Body.Close()
		var out struct {
			Ticket string `json:"ticket"`
		}
		_ = json.NewDecoder(r.Body).Decode(&out)
		return out.Ticket
	}

	type frameRecorder struct {
		mu     sync.Mutex
		frames []map[string]any
	}
	startReader := func(conn *websocket.Conn) *frameRecorder {
		rec := &frameRecorder{}
		go func() {
			for {
				_, raw, err := conn.ReadMessage()
				if err != nil {
					return
				}
				var f map[string]any
				if json.Unmarshal(raw, &f) == nil {
					rec.mu.Lock()
					rec.frames = append(rec.frames, f)
					rec.mu.Unlock()
				}
			}
		}()
		return rec
	}
	clearFrames := func(rec *frameRecorder) {
		rec.mu.Lock()
		rec.frames = nil
		rec.mu.Unlock()
	}
	hasFrame := func(rec *frameRecorder, pred func(map[string]any) bool) bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		for _, f := range rec.frames {
			if pred(f) {
				return true
			}
		}
		return false
	}

	aliceWorkWS, _, err := websocket.DefaultDialer.Dial(wsBase+"/api/v1/ws?ticket="+mintTicket(aliceTok, "guild"), nil)
	if err != nil {
		t.Fatalf("dial alice work ws: %v", err)
	}
	defer aliceWorkWS.Close()
	aliceWorkRec := startReader(aliceWorkWS)

	bobWorkWS, _, err := websocket.DefaultDialer.Dial(wsBase+"/api/v1/ws?ticket="+mintTicket(bobTok, "guild"), nil)
	if err != nil {
		t.Fatalf("dial bob work ws: %v", err)
	}
	defer bobWorkWS.Close()
	bobWorkRec := startReader(bobWorkWS)

	adminCtrlWS, _, err := websocket.DefaultDialer.Dial(wsBase+"/api/v1/ws?ticket="+mintTicket(bobTok, "control"), nil)
	if err != nil {
		t.Fatalf("dial admin control ws: %v", err)
	}
	defer adminCtrlWS.Close()
	adminCtrlRec := startReader(adminCtrlWS)

	// Alice syncs childChatID -> sync bracket includes BOTH subagent_tree (child + grandchild)
	// and chat_tree (parent=root, origin=origin, agent_name=Researcher, status=running, own=true).
	_ = aliceWorkWS.WriteJSON(map[string]any{"type": "sync", "chat_id": childChatID})
	waitForCondition(t, 4*time.Second, "alice sync bracket with subagent_tree and chat_tree", func() bool {
		aliceWorkRec.mu.Lock()
		defer aliceWorkRec.mu.Unlock()
		var inBracket, gotSub, gotTree, gotDone bool
		for _, f := range aliceWorkRec.frames {
			switch f["type"] {
			case "sync_begin":
				if f["chat_id"] == childChatID {
					inBracket = true
				}
			case "subagent_tree":
				if inBracket && f["chat_id"] == childChatID {
					nodes, _ := f["nodes"].([]any)
					if len(nodes) == 2 {
						n0 := nodes[0].(map[string]any)
						n1 := nodes[1].(map[string]any)
						if n0["chat_id"] == childChatID && n0["status"] == "running" &&
							n1["chat_id"] == grandChatID && n1["parent_thread_id"] == childThrID && n1["status"] == "queued" {
							gotSub = true
						}
					}
				}
			case "chat_tree":
				if inBracket && f["chat_id"] == childChatID {
					tr, _ := f["tree"].(map[string]any)
					parent, _ := tr["parent"].(map[string]any)
					origin, _ := tr["origin"].(map[string]any)
					if tr["type"] == "subagent" && tr["agent_id"] == agentID && tr["agent_name"] == "Researcher" &&
						tr["status"] == "running" && tr["depth"] == float64(1) && tr["own"] == true &&
						parent != nil && parent["chat_id"] == rootChatID && parent["title"] == "Root Investigation" &&
						origin != nil && origin["chat_id"] == originChatID && origin["title"] == "Origin Briefing" {
						gotTree = true
					}
				}
			case "sync_done":
				if f["chat_id"] == childChatID {
					inBracket = false
					gotDone = true
				}
			}
		}
		return gotSub && gotTree && gotDone
	})

	// Admin Bob syncing Alice's childChatID receives chat_tree with own=false.
	_ = bobWorkWS.WriteJSON(map[string]any{"type": "sync", "chat_id": childChatID})
	waitForCondition(t, 4*time.Second, "admin bob sync chat_tree own=false", func() bool {
		return hasFrame(bobWorkRec, func(f map[string]any) bool {
			if f["type"] != "chat_tree" || f["chat_id"] != childChatID {
				return false
			}
			tr, _ := f["tree"].(map[string]any)
			return tr["own"] == false
		})
	})

	// Switch Alice's Work WS to rootChatID and subscribe Control WS to Activity list.
	clearFrames(aliceWorkRec)
	_ = aliceWorkWS.WriteJSON(map[string]any{"type": "sync", "chat_id": rootChatID})
	waitForCondition(t, 4*time.Second, "alice sync rootChatID", func() bool {
		return hasFrame(aliceWorkRec, func(f map[string]any) bool {
			return f["type"] == "sync_done" && f["chat_id"] == rootChatID
		})
	})
	_ = adminCtrlWS.WriteJSON(map[string]any{
		"type":          "sync",
		"activity_list": map[string]any{"period": "7d", "query": "", "background": false, "limit": 50},
	})
	waitForCondition(t, 4*time.Second, "admin control initial activity_list", func() bool {
		return hasFrame(adminCtrlRec, func(f map[string]any) bool {
			return f["type"] == "activity_list"
		})
	})

	// Rename grandchild chat -> PG trigger notifies guild_subagent_tree -> Alice receives updated
	// subagent_tree for rootChatID (ancestor!) AND chat_tree for grandChatID!
	clearFrames(aliceWorkRec)
	if _, err := pool.Exec(ctx, `UPDATE chats SET title = 'Grandchild Updated' WHERE id = $1::uuid`, grandChatID); err != nil {
		t.Fatalf("rename grandchild chat: %v", err)
	}
	waitForCondition(t, 4*time.Second, "ancestor root subagent_tree and grandchild chat_tree updated live", func() bool {
		gotRootSub := hasFrame(aliceWorkRec, func(f map[string]any) bool {
			if f["type"] != "subagent_tree" || f["chat_id"] != rootChatID {
				return false
			}
			nodes, _ := f["nodes"].([]any)
			for _, raw := range nodes {
				n, _ := raw.(map[string]any)
				if n["chat_id"] == grandChatID && n["title"] == "Grandchild Updated" {
					return true
				}
			}
			return false
		})
		gotGrandTree := hasFrame(aliceWorkRec, func(f map[string]any) bool {
			if f["type"] != "chat_tree" || f["chat_id"] != grandChatID {
				return false
			}
			tr, _ := f["tree"].(map[string]any)
			return tr["title"] == "Grandchild Updated"
		})
		return gotRootSub && gotGrandTree
	})

	// -------------------------------------------------------------------------
	// 3. PostgreSQL LISTEN reconnect resyncs workspace, catalogs, open Thread,
	//    and Activity subscriptions respecting Work vs Control surfaces.
	// -------------------------------------------------------------------------
	clearFrames(aliceWorkRec)
	clearFrames(adminCtrlRec)

	if _, err := pool.Exec(ctx,
		`SELECT pg_terminate_backend(pid)
		 FROM pg_stat_activity
		 WHERE datname = current_database()
		   AND pid <> pg_backend_pid()
		   AND query ILIKE 'LISTEN %'`,
	); err != nil {
		t.Fatalf("terminate LISTEN backend: %v", err)
	}

	wantWork := []string{
		"workspace_identity",
		"thread_list", "archived_thread_list", "project_list", "machine_list",
		"agent_list", "app_list", "skill_catalog", "routine_list",
		"thread_state", "chat_tree", "subagent_tree", "context_usage",
	}
	wantCtrl := []string{
		"workspace_identity",
		"agent_list", "app_list", "skill_catalog", "routine_list",
		"activity_list",
	}
	waitForCondition(t, 5*time.Second, "work and control sockets resynced after LISTEN reconnect", func() bool {
		for _, w := range wantWork {
			if !hasFrame(aliceWorkRec, func(f map[string]any) bool { return f["type"] == w }) {
				return false
			}
		}
		for _, c := range wantCtrl {
			if !hasFrame(adminCtrlRec, func(f map[string]any) bool { return f["type"] == c }) {
				return false
			}
		}
		return true
	})

	// Verify strict surface isolation after reconnect resync.
	for _, forbidden := range []string{"activity_list", "activity_conversation", "activity_run"} {
		if hasFrame(aliceWorkRec, func(f map[string]any) bool { return f["type"] == forbidden }) {
			t.Fatalf("work socket received control-only frame %q on LISTEN reconnect", forbidden)
		}
	}
	for _, forbidden := range []string{
		"thread_list", "archived_thread_list", "project_list", "machine_list",
		"thread_state", "chat_tree", "subagent_tree", "context_usage",
	} {
		if hasFrame(adminCtrlRec, func(f map[string]any) bool { return f["type"] == forbidden }) {
			t.Fatalf("control socket received work-only frame %q on LISTEN reconnect", forbidden)
		}
	}
}
