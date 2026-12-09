package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/httpapi"
	"guild.dev/server/internal/kagent"
	"guild.dev/server/internal/org"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/testutil"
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
	if run1 == nil || run1["status"] != "succeeded" {
		t.Fatalf("expected first RunNow succeeded, got %v", runResp1)
	}
	if chatID1, _ := runResp1["chat_id"].(string); chatID1 != personalChatID {
		t.Fatalf("expected first RunNow chat_id=%q, got %v", personalChatID, runResp1["chat_id"])
	}
	occID1, _ := run1["occurrence_id"].(string)
	if !crypto.IsUUID(occID1) {
		t.Fatalf("expected UUID occurrence_id on first RunNow, got %v", run1["occurrence_id"])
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
	if run2 == nil || run2["status"] != "succeeded" {
		t.Fatalf("expected second RunNow succeeded after archiving delivery thread, got %v", runResp2)
	}
	replacementChatID, _ := runResp2["chat_id"].(string)
	if replacementChatID == "" || replacementChatID == personalChatID {
		t.Fatalf("expected fresh replacement chat_id, got %q (old=%q, resp=%v)", replacementChatID, personalChatID, runResp2)
	}
	occID2, _ := run2["occurrence_id"].(string)
	if !crypto.IsUUID(occID2) {
		t.Fatalf("expected UUID occurrence_id on second RunNow, got %v", run2["occurrence_id"])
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
