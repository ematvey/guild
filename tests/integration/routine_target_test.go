package integration_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/kagent"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/threads"
)

func TestRoutineExecutesAgainstConfiguredRoutineAgentAndReplacesArchivedDeliveryThread(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-routine-target",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	const personalAgent = "kagent/personal-assistant"
	const personalSession = "sess-personal-1"
	const routineAgent = "kagent/routine-runner"

	type a2aReqRecord struct {
		Target    string
		ContextID string
		Text      string
	}
	var a2aMu sync.Mutex
	var a2aReqs []a2aReqRecord
	var taskSeq int

	kagentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/sessions") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"id":"sess-ok"}}`))
			return
		}
		target := strings.TrimPrefix(r.URL.Path, "/api/a2a/")
		target = strings.TrimPrefix(target, "/agents/")
		target = strings.Trim(target, "/")

		var rpc struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if rpc.Method != "SendStreamingMessage" {
			http.Error(w, "unexpected method "+rpc.Method, http.StatusBadRequest)
			return
		}
		var p struct {
			Message kagent.A2AMessage `json:"message"`
		}
		_ = json.Unmarshal(rpc.Params, &p)
		text := ""
		if len(p.Message.Parts) > 0 {
			text = p.Message.Parts[0].Text
		}

		a2aMu.Lock()
		taskSeq++
		seq := taskSeq
		a2aReqs = append(a2aReqs, a2aReqRecord{
			Target:    target,
			ContextID: p.Message.ContextID,
			Text:      text,
		})
		a2aMu.Unlock()

		doneTask := &kagent.A2ATask{
			ID:        fmt.Sprintf("task-routine-e2e-%d", seq),
			ContextID: fmt.Sprintf("sess-routine-e2e-%d", seq),
			Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
			Artifacts: []kagent.A2AArtifact{{
				ArtifactID: fmt.Sprintf("art-%d", seq),
				Parts:      []kagent.A2APart{{Text: fmt.Sprintf("Routine result #%d from %s", seq, target)}},
			}},
		}
		streamSSE(w, kagent.A2AUpdate{Task: doneTask})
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
	cfg.Kagent.PersonalAgent = personalAgent

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.8.0-test", Commit: "0123456"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithRoutinePollInterval(5*time.Second),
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

	token, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusFound || token == "" {
		t.Fatalf("OIDC login failed: status=%d body=%s", resp.StatusCode, body)
	}
	st, me := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /auth/me failed: %d %v", st, me)
	}
	orgID := me["org_id"].(string)
	userID := me["id"].(string)

	// Configure a separate organization Routine Agent in Control Center org_kv.
	if _, err := pool.Exec(ctx,
		`INSERT INTO org_kv (org_id, key, value) VALUES ($1::uuid, $2, $3)
		 ON CONFLICT (org_id, key) DO UPDATE SET value = EXCLUDED.value`,
		orgID, org.KVRoutineKagentAgent, routineAgent,
	); err != nil {
		t.Fatalf("set routine_kagent_agent: %v", err)
	}

	// Create an active personal Thread already bound to personal-assistant + sess-personal-1.
	st, createdChat := doJSON(t, http.MethodPost, srv.URL+"/api/v1/threads", token, map[string]any{
		"title": "Alice Personal Thread",
	})
	if st != http.StatusOK {
		t.Fatalf("POST /threads failed: %d %v", st, createdChat)
	}
	personalChatID := createdChat["id"].(string)
	if _, err := pool.Exec(ctx,
		`UPDATE chats SET kagent_agent = $2, kagent_session_id = $3 WHERE id = $1::uuid`,
		personalChatID, personalAgent, personalSession,
	); err != nil {
		t.Fatalf("bind personal chat session: %v", err)
	}
	personalAgentID := threads.KagentEventID("hosted-agent:" + orgID + ":" + personalAgent)
	routineAgentID := threads.KagentEventID("hosted-agent:" + orgID + ":" + routineAgent)
	personalThreadID := threads.KagentEventID("agent-thread:" + personalChatID)
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility, is_personal, status)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, 'personal-assistant', '', 'org', false, 'active')
		 ON CONFLICT (id) DO NOTHING`,
		personalAgentID, orgID, userID,
	); err != nil {
		t.Fatalf("seed personal hosted agent: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type)
		 VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, 'Alice Personal Thread', 'user')
		 ON CONFLICT (chat_id) DO NOTHING`,
		personalThreadID, personalAgentID, personalChatID, userID,
	); err != nil {
		t.Fatalf("seed personal agent_thread: %v", err)
	}

	// Create a Routine delivering into that existing personal Thread.
	st, createdRoutine := doJSON(t, http.MethodPost, srv.URL+"/api/v1/routines", token, map[string]any{
		"name":             "Daily Ops Check",
		"schedule":         "0 9 * * *",
		"timezone":         "UTC",
		"prompt":           "Check overnight ops alerts.",
		"delivery":         "thread",
		"delivery_chat_id": personalChatID,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /routines failed: %d %v", st, createdRoutine)
	}
	routineObj := createdRoutine["routine"].(map[string]any)
	routineID := routineObj["id"].(string)
	if got := routineObj["delivery_chat_id"]; got != personalChatID {
		t.Fatalf("expected delivery_chat_id=%q, got %v", personalChatID, got)
	}

	// 1. Trigger RunNow -> must execute on routineAgent (NOT personalAgent), deliver into
	// personalChatID, and preserve personalChatID's personalAgent / personalSession binding.
	st, runResp1 := doJSON(t, http.MethodPost, srv.URL+"/api/v1/routines/"+routineID+"/run", token, nil)
	if st != http.StatusOK {
		t.Fatalf("POST /routines/%s/run failed: %d %v", routineID, st, runResp1)
	}
	run1, _ := runResp1["run"].(map[string]any)
	if run1 == nil || (run1["status"] != "running" && run1["status"] != "succeeded") {
		t.Fatalf("expected first RunNow accepted receipt, got %v", runResp1)
	}
	if chatID1, _ := runResp1["chat_id"].(string); chatID1 != personalChatID {
		t.Fatalf("expected first RunNow chat_id=%q, got %v", personalChatID, runResp1["chat_id"])
	}
	occID1, _ := run1["occurrence_id"].(string)
	if !crypto.IsUUID(occID1) {
		t.Fatalf("expected UUID occurrence_id on first RunNow, got %v", run1["occurrence_id"])
	}
	app.RoutinesScheduler.Wait()
	st, runsResp1 := doJSON(t, http.MethodGet, srv.URL+"/api/v1/routines/"+routineID+"/runs", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /routines/%s/runs failed: %d %v", routineID, st, runsResp1)
	}
	if runsList, _ := runsResp1["runs"].([]any); len(runsList) == 0 || runsList[0].(map[string]any)["status"] != "succeeded" {
		t.Fatalf("expected first RunNow settled succeeded, got %v", runsResp1)
	}
	var cmd1Status, cmd1ChatID, cmd1TaskID string
	if err := pool.QueryRow(ctx,
		`SELECT status, chat_id::text, COALESCE(kagent_task_id, '') FROM turn_commands WHERE id = $1::uuid`,
		occID1,
	).Scan(&cmd1Status, &cmd1ChatID, &cmd1TaskID); err != nil {
		t.Fatalf("expected durable turn_commands row with id == occurrence_id (%s): %v", occID1, err)
	}
	if cmd1Status != "completed" || cmd1ChatID != personalChatID || cmd1TaskID == "" {
		t.Fatalf("unexpected linked turn_commands row for occ %s: status=%q chat=%q task=%q", occID1, cmd1Status, cmd1ChatID, cmd1TaskID)
	}

	a2aMu.Lock()
	if len(a2aReqs) != 1 {
		a2aMu.Unlock()
		t.Fatalf("expected 1 kagent request, got %d", len(a2aReqs))
	}
	req1 := a2aReqs[0]
	a2aMu.Unlock()

	if req1.Target != routineAgent {
		t.Fatalf("expected routine execution target %q, got %q", routineAgent, req1.Target)
	}
	if req1.ContextID != "" {
		t.Fatalf("expected empty ContextID so personal session is not reused by routine agent, got %q", req1.ContextID)
	}

	// Verify personal Thread received the Routine's assistant message.
	var sawRoutineMsg bool
	rows, err := pool.Query(ctx, `SELECT payload::text FROM thread_events WHERE chat_id = $1::uuid AND type = 'assistant_message'`, personalChatID)
	if err != nil {
		t.Fatalf("query personal chat events: %v", err)
	}
	for rows.Next() {
		var payload string
		_ = rows.Scan(&payload)
		if strings.Contains(payload, "Routine result #1 from "+routineAgent) {
			sawRoutineMsg = true
		}
	}
	rows.Close()
	if !sawRoutineMsg {
		t.Fatalf("expected Routine assistant message delivered into %s", personalChatID)
	}

	// Verify personal Thread kept its personalAgent and personalSession binding untouched.
	var boundAgent, boundSession string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(kagent_agent, ''), COALESCE(kagent_session_id, '') FROM chats WHERE id = $1::uuid`,
		personalChatID,
	).Scan(&boundAgent, &boundSession); err != nil {
		t.Fatalf("query personal chat binding: %v", err)
	}
	if boundAgent != personalAgent || boundSession != personalSession {
		t.Fatalf("expected personal thread binding (%q, %q) preserved, got (%q, %q)",
			personalAgent, personalSession, boundAgent, boundSession)
	}

	// Verify agent_runs attributes the Routine Run to routineAgent via kagent_agent without
	// synthesizing a shadow agents row, preserves agent_runs.chat_id and thread_id pointing to
	// the delivery Thread, preserves agent_threads.agent_id on personalAgent, and Agent-filtered
	// /api/v1/runs queries agree.
	var run1AgentID *string
	var run1ThreadID, run1ChatID, run1Kagent string
	if err := pool.QueryRow(ctx,
		`SELECT agent_id::text, thread_id::text, chat_id::text, COALESCE(kagent_agent, '') FROM agent_runs WHERE id = $1::uuid`,
		occID1,
	).Scan(&run1AgentID, &run1ThreadID, &run1ChatID, &run1Kagent); err != nil {
		t.Fatalf("query agent_runs for %s: %v", occID1, err)
	}
	if run1AgentID != nil {
		t.Fatalf("expected agent_runs.agent_id=nil for forced routine run, got %q", *run1AgentID)
	}
	if run1Kagent != routineAgent {
		t.Fatalf("expected agent_runs.kagent_agent=%q for routine run, got %q", routineAgent, run1Kagent)
	}
	if run1ChatID != personalChatID {
		t.Fatalf("expected agent_runs.chat_id=%q, got %q", personalChatID, run1ChatID)
	}
	if run1ThreadID != personalThreadID {
		t.Fatalf("expected agent_runs.thread_id=%q pointing to delivery thread, got %q", personalThreadID, run1ThreadID)
	}
	var shadowCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM agents WHERE id = $1::uuid`, routineAgentID).Scan(&shadowCount); err != nil {
		t.Fatalf("count shadow routine agent: %v", err)
	}
	if shadowCount != 0 {
		t.Fatalf("expected zero shadow agents row for %q, got %d", routineAgent, shadowCount)
	}
	var deliveryThreadAgentID string
	if err := pool.QueryRow(ctx,
		`SELECT agent_id::text FROM agent_threads WHERE chat_id = $1::uuid`,
		personalChatID,
	).Scan(&deliveryThreadAgentID); err != nil {
		t.Fatalf("query agent_threads for delivery chat: %v", err)
	}
	if deliveryThreadAgentID != personalAgentID {
		t.Fatalf("expected delivery agent_threads.agent_id=%q preserved, got %q", personalAgentID, deliveryThreadAgentID)
	}

	st, routineRunsResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/runs?agent="+routineAgent, token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /runs?agent=routineAgent failed: %d %v", st, routineRunsResp)
	}
	routineRuns, _ := routineRunsResp["runs"].([]any)
	foundRoutineRun := false
	for _, item := range routineRuns {
		m, _ := item.(map[string]any)
		if m["id"] == occID1 {
			foundRoutineRun = true
			if m["agent_id"] != nil || m["kagent_agent"] != routineAgent || m["chat_id"] != personalChatID || m["thread_id"] != personalThreadID {
				t.Fatalf("unexpected routine run projection: %+v", m)
			}
		}
	}
	if !foundRoutineRun {
		t.Fatalf("expected routine run %s in GET /api/v1/runs?agent=%s, got %v", occID1, routineAgent, routineRunsResp)
	}

	st, personalRunsResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/runs?agent="+personalAgentID, token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /runs?agent=personalAgent failed: %d %v", st, personalRunsResp)
	}
	personalRuns, _ := personalRunsResp["runs"].([]any)
	for _, item := range personalRuns {
		m, _ := item.(map[string]any)
		if m["id"] == occID1 {
			t.Fatalf("routine run %s must NOT be attributed to personal agent %s", occID1, personalAgentID)
		}
	}

	// 2. Archive the delivery Thread and trigger RunNow again -> Routine must create & persist
	// a replacement active Thread and execute against routineAgent.
	st, archiveResp := doJSON(t, http.MethodPatch, srv.URL+"/api/v1/threads/"+personalChatID, token, map[string]any{
		"archived": true,
	})
	if st != http.StatusOK {
		t.Fatalf("PATCH /threads/%s archive failed: %d %v", personalChatID, st, archiveResp)
	}

	st, runResp2 := doJSON(t, http.MethodPost, srv.URL+"/api/v1/routines/"+routineID+"/run", token, nil)
	if st != http.StatusOK {
		t.Fatalf("second POST /routines/%s/run failed: %d %v", routineID, st, runResp2)
	}
	run2, _ := runResp2["run"].(map[string]any)
	if run2 == nil || (run2["status"] != "running" && run2["status"] != "succeeded") {
		t.Fatalf("expected second RunNow accepted receipt after archiving delivery thread, got %v", runResp2)
	}
	replacementChatID, _ := runResp2["chat_id"].(string)
	if replacementChatID == "" || replacementChatID == personalChatID {
		t.Fatalf("expected fresh replacement chat_id, got %q (old=%q, resp=%v)", replacementChatID, personalChatID, runResp2)
	}
	occID2, _ := run2["occurrence_id"].(string)
	if !crypto.IsUUID(occID2) {
		t.Fatalf("expected UUID occurrence_id on second RunNow, got %v", run2["occurrence_id"])
	}
	app.RoutinesScheduler.Wait()
	st, runsResp2 := doJSON(t, http.MethodGet, srv.URL+"/api/v1/routines/"+routineID+"/runs", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /routines/%s/runs after second run failed: %d %v", routineID, st, runsResp2)
	}
	if runsList, _ := runsResp2["runs"].([]any); len(runsList) == 0 || runsList[0].(map[string]any)["status"] != "succeeded" {
		t.Fatalf("expected second RunNow settled succeeded, got %v", runsResp2)
	}
	var cmd2Status, cmd2ChatID string
	if err := pool.QueryRow(ctx,
		`SELECT status, chat_id::text FROM turn_commands WHERE id = $1::uuid`,
		occID2,
	).Scan(&cmd2Status, &cmd2ChatID); err != nil {
		t.Fatalf("expected durable turn_commands row with id == occurrence_id (%s): %v", occID2, err)
	}
	if cmd2Status != "completed" || cmd2ChatID != replacementChatID {
		t.Fatalf("unexpected linked turn_commands row for occ %s: status=%q chat=%q", occID2, cmd2Status, cmd2ChatID)
	}

	// Verify agent_routines persisted the replacement delivery_chat_id.
	st, routineGet := doJSON(t, http.MethodGet, srv.URL+"/api/v1/routines/"+routineID, token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /routines/%s failed: %d %v", routineID, st, routineGet)
	}
	gotRoutine := routineGet["routine"].(map[string]any)
	if gotRoutine["delivery_chat_id"] != replacementChatID {
		t.Fatalf("expected persisted delivery_chat_id=%q on routine, got %v", replacementChatID, gotRoutine["delivery_chat_id"])
	}

	// Verify the second kagent call targeted routineAgent.
	a2aMu.Lock()
	if len(a2aReqs) != 2 {
		a2aMu.Unlock()
		t.Fatalf("expected 2 kagent requests, got %d", len(a2aReqs))
	}
	req2 := a2aReqs[1]
	a2aMu.Unlock()
	if req2.Target != routineAgent {
		t.Fatalf("expected second routine execution target %q, got %q", routineAgent, req2.Target)
	}

	// Verify the replacement Thread is active and contains the second Routine's assistant message.
	var replacementActive bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM chats WHERE id = $1::uuid AND archived_at IS NULL AND deleted_at IS NULL
		 )`,
		replacementChatID,
	).Scan(&replacementActive); err != nil || !replacementActive {
		t.Fatalf("expected replacement chat %s to be active: active=%v err=%v", replacementChatID, replacementActive, err)
	}
	var sawReplacementMsg bool
	rows, err = pool.Query(ctx, `SELECT payload::text FROM thread_events WHERE chat_id = $1::uuid AND type = 'assistant_message'`, replacementChatID)
	if err != nil {
		t.Fatalf("query replacement chat events: %v", err)
	}
	for rows.Next() {
		var payload string
		_ = rows.Scan(&payload)
		if strings.Contains(payload, "Routine result #2 from "+routineAgent) {
			sawReplacementMsg = true
		}
	}
	rows.Close()
	if !sawReplacementMsg {
		t.Fatalf("expected second Routine assistant message in replacement Thread %s", replacementChatID)
	}
}

func TestRoutineCommandScopedSessionAuthenticatesGuildToolsAndPersonalMCP(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	oidcSrv := testutil.NewMockOIDCServer("guild-client", "guild-secret", testutil.MockOIDCProfile{
		Subject:       "kc-routine-scoped-tools",
		Email:         "alice@example.com",
		EmailVerified: true,
		Name:          "Alice Example",
		Roles:         []string{"guild-admin"},
		Groups:        []string{"/engineering"},
	})
	defer oidcSrv.Close()

	mcpUpstream, _ := newMockMCPServer()
	defer mcpUpstream.Close()

	const (
		personalAgent   = "kagent/personal-assistant"
		personalSession = "sess-personal-1"
		routineAgent    = "kagent/routine-runner"
		routineSession  = "sess-routine-1"
		routineTaskID   = "task-routine-scoped-1"
		historyNote     = "Alice overnight runbook note"
	)

	type probeOutcome struct {
		called              bool
		err                 error
		historyStatus       int
		historyBody         string
		skillStatus         int
		skillBody           string
		personalMCPStatus   int
		personalMCPBody     string
		wrongAgentStatus    int
		wrongAgentBody      string
	}

	postMCP := func(endpoint, bearer, method string, params any) (int, string, error) {
		body, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  method,
			"params":  params,
		})
		if err != nil {
			return 0, "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return resp.StatusCode, "", err
		}
		return resp.StatusCode, string(raw), nil
	}

	var (
		probeMu        sync.Mutex
		probe          probeOutcome
		appBaseURL     string
		personalChatID string
	)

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
			if err := json.Unmarshal(raw, &claims); err != nil || claims.SessionID == "" || claims.Namespace == "" || claims.Agent == "" {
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
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if rpc.Method != "SendStreamingMessage" {
			http.Error(w, "unexpected method "+rpc.Method, http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)

		// Emit a running status update so kagent.Runtime calls LinkCommandTaskOnly
		// and persists sess-routine-1 on turn_commands.payload while keeping chats intact.
		writeSSEFrame(w, fl, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        routineTaskID,
				ContextID: routineSession,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_WORKING"},
			},
		})

		probeMu.Lock()
		baseURL := appBaseURL
		chatID := personalChatID
		probeMu.Unlock()

		var out probeOutcome
		out.called = true

		deadline := time.Now().Add(5 * time.Second)
		linked := false
		for time.Now().Before(deadline) {
			var exists bool
			err := pool.QueryRow(r.Context(),
				`SELECT EXISTS (
				   SELECT 1 FROM turn_commands
				   WHERE chat_id = $1::uuid
				     AND status = 'running'
				     AND COALESCE((payload->>'force_kagent_target')::boolean, false)
				     AND payload->>'kagent_session_id' = $2
				 )`,
				chatID, routineSession,
			).Scan(&exists)
			if err == nil && exists {
				linked = true
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !linked {
			out.err = fmt.Errorf("timed out waiting for LinkCommandTaskOnly to record %s on running turn_command", routineSession)
		} else {
			routineToolsJWT := makeTestActorJWT("guild-tools", routineSession, "kagent", "routine-runner")
			out.historyStatus, out.historyBody, out.err = postMCP(
				baseURL+"/api/v1/internal/guild-tools",
				routineToolsJWT,
				"tools/call",
				map[string]any{
					"name":      "thread_history",
					"arguments": map[string]any{"limit": 10},
				},
			)
			if out.err == nil {
				out.skillStatus, out.skillBody, out.err = postMCP(
					baseURL+"/api/v1/internal/guild-tools",
					routineToolsJWT,
					"tools/call",
					map[string]any{
						"name":      "skill_search",
						"arguments": map[string]any{"query": "ops"},
					},
				)
			}
			if out.err == nil {
				routinePersonalMCPJWT := makeTestActorJWT("guild-personal-mcp", routineSession, "kagent", "routine-runner")
				out.personalMCPStatus, out.personalMCPBody, out.err = postMCP(
					baseURL+"/api/v1/internal/personal-mcp",
					routinePersonalMCPJWT,
					"tools/list",
					map[string]any{},
				)
			}
			if out.err == nil {
				wrongAgentJWT := makeTestActorJWT("guild-tools", routineSession, "kagent", "personal-assistant")
				out.wrongAgentStatus, out.wrongAgentBody, out.err = postMCP(
					baseURL+"/api/v1/internal/guild-tools",
					wrongAgentJWT,
					"tools/call",
					map[string]any{
						"name":      "thread_history",
						"arguments": map[string]any{"limit": 10},
					},
				)
			}
		}

		probeMu.Lock()
		probe = out
		probeMu.Unlock()

		writeSSEFrame(w, fl, kagent.A2AUpdate{
			Task: &kagent.A2ATask{
				ID:        routineTaskID,
				ContextID: routineSession,
				Status:    kagent.A2ATaskStatus{State: "TASK_STATE_COMPLETED"},
				Artifacts: []kagent.A2AArtifact{{
					ArtifactID: "art-routine-scoped-1",
					Parts:      []kagent.A2APart{{Text: "Routine completed with tools access."}},
				}},
			},
		})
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
	cfg.Kagent.PersonalAgent = personalAgent

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.8.0-test", Commit: "0123456"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithRoutinePollInterval(5*time.Second),
		httpapi.WithMCPURLPolicy(mcp.URLPolicy{AllowPrivate: true}),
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

	token, resp, body := performOIDCLogin(t, srv.URL, "")
	if resp.StatusCode != http.StatusFound || token == "" {
		t.Fatalf("OIDC login failed: status=%d body=%s", resp.StatusCode, body)
	}
	st, me := doJSON(t, http.MethodGet, srv.URL+"/api/v1/auth/me", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /auth/me failed: %d %v", st, me)
	}
	orgID := me["org_id"].(string)

	// Configure a separate organization Routine Agent in org_kv.
	if _, err := pool.Exec(ctx,
		`INSERT INTO org_kv (org_id, key, value) VALUES ($1::uuid, $2, $3)
		 ON CONFLICT (org_id, key) DO UPDATE SET value = EXCLUDED.value`,
		orgID, org.KVRoutineKagentAgent, routineAgent,
	); err != nil {
		t.Fatalf("set routine_kagent_agent: %v", err)
	}

	// Register a personal MCP server for Alice so personal-mcp tools/list returns her tools.
	st, mcpSrvResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/mcp/servers", token, map[string]any{
		"name": "notes",
		"url":  mcpUpstream.URL,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /work/mcp/servers failed: %d %v", st, mcpSrvResp)
	}

	// Create Alice's personal Thread bound to personal-assistant + sess-personal-1 with existing history.
	st, createdChat := doJSON(t, http.MethodPost, srv.URL+"/api/v1/threads", token, map[string]any{
		"title": "Alice Ops Thread",
	})
	if st != http.StatusOK {
		t.Fatalf("POST /threads failed: %d %v", st, createdChat)
	}
	chatID := createdChat["id"].(string)
	if _, err := pool.Exec(ctx,
		`UPDATE chats SET kagent_agent = $2, kagent_session_id = $3 WHERE id = $1::uuid`,
		chatID, personalAgent, personalSession,
	); err != nil {
		t.Fatalf("bind personal chat session: %v", err)
	}
	if _, _, err := app.ThreadsStore.AppendEvent(ctx, chatID, crypto.UUIDv7(), "user_message", map[string]any{
		"content": historyNote,
	}); err != nil {
		t.Fatalf("seed thread history: %v", err)
	}

	probeMu.Lock()
	appBaseURL = srv.URL
	personalChatID = chatID
	probeMu.Unlock()

	// Create a Routine delivering into Alice's existing personal Thread.
	st, createdRoutine := doJSON(t, http.MethodPost, srv.URL+"/api/v1/routines", token, map[string]any{
		"name":             "Overnight Runbook Digest",
		"schedule":         "0 8 * * *",
		"timezone":         "UTC",
		"prompt":           "Review Thread history and summarize overnight notes.",
		"delivery":         "thread",
		"delivery_chat_id": chatID,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /routines failed: %d %v", st, createdRoutine)
	}
	routineID := createdRoutine["routine"].(map[string]any)["id"].(string)

	// Trigger the Routine (returns prompt running receipt) and await detached completion;
	// during execution the mock kagent handler probes /api/v1/internal/guild-tools and
	// /api/v1/internal/personal-mcp using sess-routine-1.
	st, runResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/routines/"+routineID+"/run", token, nil)
	if st != http.StatusOK {
		t.Fatalf("POST /routines/%s/run failed: %d %v", routineID, st, runResp)
	}
	runObj, _ := runResp["run"].(map[string]any)
	if runObj == nil || (runObj["status"] != "running" && runObj["status"] != "succeeded") {
		t.Fatalf("expected Routine RunNow accepted receipt, got %v", runResp)
	}
	app.RoutinesScheduler.Wait()
	st, runsListResp := doJSON(t, http.MethodGet, srv.URL+"/api/v1/routines/"+routineID+"/runs", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /routines/%s/runs failed: %d %v", routineID, st, runsListResp)
	}
	if runsList, _ := runsListResp["runs"].([]any); len(runsList) == 0 || runsList[0].(map[string]any)["status"] != "succeeded" {
		t.Fatalf("expected Routine RunNow settled succeeded, got %v", runsListResp)
	}

	probeMu.Lock()
	gotProbe := probe
	probeMu.Unlock()

	if !gotProbe.called {
		t.Fatal("expected mock kagent handler to execute in-flight Actor tool probes")
	}
	if gotProbe.err != nil {
		t.Fatalf("in-flight Actor tool probe error: %v", gotProbe.err)
	}
	if gotProbe.historyStatus != http.StatusOK {
		t.Fatalf("in-flight guild-tools thread_history status=%d want 200 (body=%s)", gotProbe.historyStatus, gotProbe.historyBody)
	}
	if !strings.Contains(gotProbe.historyBody, historyNote) {
		t.Fatalf("expected in-flight thread_history to contain %q, got %s", historyNote, gotProbe.historyBody)
	}
	if gotProbe.skillStatus != http.StatusOK {
		t.Fatalf("in-flight guild-tools skill_search status=%d want 200 (body=%s)", gotProbe.skillStatus, gotProbe.skillBody)
	}
	var skillRPC struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if err := json.Unmarshal([]byte(gotProbe.skillBody), &skillRPC); err != nil || skillRPC.Error != nil || skillRPC.Result.IsError {
		t.Fatalf("expected successful skill_search response, got err=%v body=%s", err, gotProbe.skillBody)
	}
	if gotProbe.personalMCPStatus != http.StatusOK {
		t.Fatalf("in-flight personal-mcp tools/list status=%d want 200 (body=%s)", gotProbe.personalMCPStatus, gotProbe.personalMCPBody)
	}
	if !strings.Contains(gotProbe.personalMCPBody, "notes__echo_note") {
		t.Fatalf("expected in-flight personal-mcp tools/list to expose notes__echo_note, got %s", gotProbe.personalMCPBody)
	}
	if gotProbe.wrongAgentStatus != http.StatusUnauthorized {
		t.Fatalf("expected wrong-agent token with routine session to fail closed with 401, got %d (%s)", gotProbe.wrongAgentStatus, gotProbe.wrongAgentBody)
	}

	// After the Routine Turn has settled, sess-routine-1 MUST fail closed on both guild-tools and personal-mcp.
	routineToolsJWT := makeTestActorJWT("guild-tools", routineSession, "kagent", "routine-runner")
	settledStatus, settledBody, err := postMCP(
		srv.URL+"/api/v1/internal/guild-tools",
		routineToolsJWT,
		"tools/call",
		map[string]any{
			"name":      "thread_history",
			"arguments": map[string]any{"limit": 10},
		},
	)
	if err != nil {
		t.Fatalf("post-settle guild-tools request failed: %v", err)
	}
	if settledStatus != http.StatusUnauthorized {
		t.Fatalf("expected settled command-scoped session to fail closed with 401 on guild-tools, got %d (%s)", settledStatus, settledBody)
	}

	routinePersonalMCPJWT := makeTestActorJWT("guild-personal-mcp", routineSession, "kagent", "routine-runner")
	settledPMCPStatus, settledPMCPBody, err := postMCP(
		srv.URL+"/api/v1/internal/personal-mcp",
		routinePersonalMCPJWT,
		"tools/list",
		map[string]any{},
	)
	if err != nil {
		t.Fatalf("post-settle personal-mcp request failed: %v", err)
	}
	if settledPMCPStatus != http.StatusUnauthorized {
		t.Fatalf("expected settled command-scoped session to fail closed with 401 on personal-mcp, got %d (%s)", settledPMCPStatus, settledPMCPBody)
	}

	// Verify the Thread's original personal Agent binding remained untouched and still authenticates.
	personalToolsJWT := makeTestActorJWT("guild-tools", personalSession, "kagent", "personal-assistant")
	persStatus, persBody, err := postMCP(
		srv.URL+"/api/v1/internal/guild-tools",
		personalToolsJWT,
		"tools/call",
		map[string]any{
			"name":      "thread_history",
			"arguments": map[string]any{"limit": 10},
		},
	)
	if err != nil || persStatus != http.StatusOK || !strings.Contains(persBody, historyNote) {
		t.Fatalf("expected preserved personal session to remain valid: status=%d err=%v body=%s", persStatus, err, persBody)
	}
}
