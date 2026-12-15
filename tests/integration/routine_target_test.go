package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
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

	subEnv := newMockSubstrateEnv(t)
	defer subEnv.Close()

	type turnRecord struct {
		TargetActor string
		TurnID      string
		Text        string
		Unattended  bool
	}
	var turnMu sync.Mutex
	var turnReqs []turnRecord
	var turnSeq int

	subEnv.Harness.OnTurn = func(targetActor string, start *harnesspb.StartTurn, stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) error {
		turnMu.Lock()
		turnSeq++
		seq := turnSeq
		turnReqs = append(turnReqs, turnRecord{
			TargetActor: targetActor,
			TurnID:      start.GetTurnId(),
			Text:        start.GetUserText(),
			Unattended:  start.GetUnattended(),
		})
		turnMu.Unlock()

		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: start.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: fmt.Sprintf("Routine result #%d from routine-runner", seq),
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

	appOpts := append(subEnv.AppOptions(),
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithRoutinePollInterval(5*time.Second),
	)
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

	// Look up the default thread Profile and create a dedicated Routine Profile (is_default_routine=true).
	st, profList := doJSON(t, http.MethodGet, srv.URL+"/api/v1/control/org/profiles", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /control/org/profiles failed: %d %v", st, profList)
	}
	defaultProf := profList["profiles"].([]any)[0].(map[string]any)
	personalProfileID := defaultProf["id"].(string)
	harnessID := defaultProf["harness_id"].(string)

	st, createdRoutineProf := doJSON(t, http.MethodPost, srv.URL+"/api/v1/control/org/profiles", token, map[string]any{
		"slug":               "routine-runner",
		"display_name":       "Routine Runner",
		"harness_id":         harnessID,
		"model_route":        "claude-sonnet-4",
		"system_prompt":      "You execute unattended org routines.",
		"is_default_routine": true,
	})
	if st != http.StatusOK && st != http.StatusCreated {
		t.Fatalf("POST /control/org/profiles failed: %d %v", st, createdRoutineProf)
	}
	routineProfileID := createdRoutineProf["id"].(string)

	// Create an active personal Thread bound to personalProfileID + a personal Actor.
	st, createdChat := doJSON(t, http.MethodPost, srv.URL+"/api/v1/threads", token, map[string]any{
		"title": "Alice Personal Thread",
	})
	if st != http.StatusOK {
		t.Fatalf("POST /threads failed: %d %v", st, createdChat)
	}
	personalChatID := createdChat["id"].(string)
	personalActorUID := crypto.UUIDv7()
	const personalActorName = "personal-actor-1"
	if _, err := pool.Exec(ctx,
		`INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, chat_id, profile_id)
		 VALUES ($1, 'guild', $2, $3::uuid, $4::uuid, 'human', 'alice@example.com', 'admin', $5::uuid, $6::uuid)`,
		personalActorUID, personalActorName, orgID, userID, personalChatID, personalProfileID,
	); err != nil {
		t.Fatalf("insert personal actor_bindings: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE chats SET profile_id = $2::uuid, active_actor_uid = $3, active_actor_name = $4 WHERE id = $1::uuid`,
		personalChatID, personalProfileID, personalActorUID, personalActorName,
	); err != nil {
		t.Fatalf("bind personal chat actor: %v", err)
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

	// 1. Trigger RunNow -> must execute on an ephemeral routine-runner Actor (NOT personalActorName),
	// deliver into personalChatID, and preserve personalChatID's personalProfileID / personalActor binding.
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
	runsList1, _ := runsResp1["runs"].([]any)
	if len(runsList1) == 0 || runsList1[0].(map[string]any)["status"] != "succeeded" {
		t.Fatalf("expected first RunNow settled succeeded, got %v", runsResp1)
	}
	var run1ChatID string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(run_chat_id::text, '') FROM routine_occurrences WHERE id = $1::uuid`,
		occID1,
	).Scan(&run1ChatID); err != nil {
		t.Fatalf("query occurrence run chat for %s: %v", occID1, err)
	}
	if !crypto.IsUUID(run1ChatID) || run1ChatID == personalChatID {
		t.Fatalf("expected separate internal run chat for occ %s, got %q (delivery %q)", occID1, run1ChatID, personalChatID)
	}
	if got := runsList1[0].(map[string]any)["chat_id"]; got != run1ChatID {
		t.Fatalf("expected run history chat_id=%q, got %v", run1ChatID, got)
	}
	var cmd1Status, cmd1ChatID, cmd1ProfileID string
	if err := pool.QueryRow(ctx,
		`SELECT status, chat_id::text, COALESCE(profile_id::text, '') FROM turn_commands WHERE id = $1::uuid`,
		occID1,
	).Scan(&cmd1Status, &cmd1ChatID, &cmd1ProfileID); err != nil {
		t.Fatalf("expected durable turn_commands row with id == occurrence_id (%s): %v", occID1, err)
	}
	if cmd1Status != "completed" || cmd1ChatID != run1ChatID || cmd1ProfileID != routineProfileID {
		t.Fatalf("unexpected linked turn_commands row for occ %s: status=%q chat=%q profile=%q (want chat %q, profile %q)",
			occID1, cmd1Status, cmd1ChatID, cmd1ProfileID, run1ChatID, routineProfileID)
	}

	turnMu.Lock()
	if len(turnReqs) != 1 {
		turnMu.Unlock()
		t.Fatalf("expected 1 harness request, got %d", len(turnReqs))
	}
	req1 := turnReqs[0]
	turnMu.Unlock()

	if !req1.Unattended {
		t.Fatalf("expected unattended=true on routine turn")
	}
	if req1.TargetActor == "guild/"+personalActorName {
		t.Fatalf("expected ephemeral routine actor, must NOT reuse personal actor %q", req1.TargetActor)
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
		if strings.Contains(payload, "Routine result #1 from routine-runner") {
			sawRoutineMsg = true
		}
	}
	rows.Close()
	if !sawRoutineMsg {
		t.Fatalf("expected Routine assistant message delivered into %s", personalChatID)
	}

	// Verify personal Thread kept its personalProfileID and personalActor binding untouched.
	var boundProfile, boundUID, boundName string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(profile_id::text, ''), COALESCE(active_actor_uid, ''), COALESCE(active_actor_name, '') FROM chats WHERE id = $1::uuid`,
		personalChatID,
	).Scan(&boundProfile, &boundUID, &boundName); err != nil {
		t.Fatalf("query personal chat binding: %v", err)
	}
	if boundProfile != personalProfileID || boundUID != personalActorUID || boundName != personalActorName {
		t.Fatalf("expected personal thread binding (%q, %q, %q) preserved, got (%q, %q, %q)",
			personalProfileID, personalActorUID, personalActorName, boundProfile, boundUID, boundName)
	}

	// Verify agent_runs attributes the Routine Run to routineProfileID and the internal run chat.
	var run1ProfileID, run1RunChatID string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(profile_id::text, ''), chat_id::text FROM agent_runs WHERE id = $1::uuid`,
		occID1,
	).Scan(&run1ProfileID, &run1RunChatID); err != nil {
		t.Fatalf("query agent_runs for %s: %v", occID1, err)
	}
	if run1ProfileID != routineProfileID {
		t.Fatalf("expected agent_runs.profile_id=%q for routine run, got %q", routineProfileID, run1ProfileID)
	}
	if run1RunChatID != run1ChatID {
		t.Fatalf("expected agent_runs.chat_id=%q, got %q", run1ChatID, run1RunChatID)
	}

	// 2. Archive the delivery Thread and trigger RunNow again -> Routine must create & persist
	// a replacement active Thread and execute against routine-runner.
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
	var run2ChatID string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(run_chat_id::text, '') FROM routine_occurrences WHERE id = $1::uuid`,
		occID2,
	).Scan(&run2ChatID); err != nil {
		t.Fatalf("query occurrence run chat for %s: %v", occID2, err)
	}
	if !crypto.IsUUID(run2ChatID) || run2ChatID == replacementChatID {
		t.Fatalf("expected separate internal run chat for occ %s, got %q (delivery %q)", occID2, run2ChatID, replacementChatID)
	}
	var cmd2Status, cmd2ChatID, cmd2ProfileID string
	if err := pool.QueryRow(ctx,
		`SELECT status, chat_id::text, COALESCE(profile_id::text, '') FROM turn_commands WHERE id = $1::uuid`,
		occID2,
	).Scan(&cmd2Status, &cmd2ChatID, &cmd2ProfileID); err != nil {
		t.Fatalf("expected durable turn_commands row with id == occurrence_id (%s): %v", occID2, err)
	}
	if cmd2Status != "completed" || cmd2ChatID != run2ChatID || cmd2ProfileID != routineProfileID {
		t.Fatalf("unexpected linked turn_commands row for occ %s: status=%q chat=%q profile=%q (want chat %q, profile %q)",
			occID2, cmd2Status, cmd2ChatID, cmd2ProfileID, run2ChatID, routineProfileID)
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
		if strings.Contains(payload, "Routine result #2 from routine-runner") {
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

	subEnv := newMockSubstrateEnv(t)
	defer subEnv.Close()

	const (
		personalActorName = "personal-actor-scoped"
		historyNote       = "Alice overnight runbook note"
	)

	type probeOutcome struct {
		called            bool
		err               error
		routineActorName  string
		routineActorUID   string
		historyStatus     int
		historyBody       string
		skillStatus       int
		skillBody         string
		personalMCPStatus int
		personalMCPBody   string
		wrongActorStatus  int
		wrongActorBody    string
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
		probeMu    sync.Mutex
		probe      probeOutcome
		appBaseURL string
	)

	subEnv.Harness.OnTurn = func(targetActor string, start *harnesspb.StartTurn, stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) error {
		atespace, actorName, _ := strings.Cut(targetActor, "/")
		var actorUID string
		if err := pool.QueryRow(ctx,
			`SELECT actor_uid FROM actor_bindings WHERE atespace = $1 AND actor_name = $2 AND revoked_at IS NULL LIMIT 1`,
			atespace, actorName,
		).Scan(&actorUID); err != nil {
			return fmt.Errorf("lookup live actor_bindings for %s: %w", targetActor, err)
		}

		probeMu.Lock()
		baseURL := appBaseURL
		probeMu.Unlock()

		var out probeOutcome
		out.called = true
		out.routineActorName = actorName
		out.routineActorUID = actorUID

		routineJWT, err := subEnv.IDP.MintActorJWT(atespace, actorName, actorUID, []string{subEnv.ControlAudience}, 10*time.Minute)
		if err != nil {
			out.err = err
		} else {
			out.historyStatus, out.historyBody, out.err = postMCP(
				baseURL+"/api/v1/internal/guild-tools",
				routineJWT,
				"tools/call",
				map[string]any{
					"name":      "thread_history",
					"arguments": map[string]any{"limit": 10},
				},
			)
			if out.err == nil {
				out.skillStatus, out.skillBody, out.err = postMCP(
					baseURL+"/api/v1/internal/guild-tools",
					routineJWT,
					"tools/call",
					map[string]any{
						"name":      "skill_search",
						"arguments": map[string]any{"query": "ops"},
					},
				)
			}
			if out.err == nil {
				out.personalMCPStatus, out.personalMCPBody, out.err = postMCP(
					baseURL+"/api/v1/internal/personal-mcp",
					routineJWT,
					"tools/list",
					map[string]any{},
				)
			}
			if out.err == nil {
				// Mismatched actor_name for the live actorUID MUST fail closed with 401!
				wrongActorJWT, merr := subEnv.IDP.MintActorJWT(atespace, personalActorName, actorUID, []string{subEnv.ControlAudience}, 10*time.Minute)
				if merr != nil {
					out.err = merr
				} else {
					out.wrongActorStatus, out.wrongActorBody, out.err = postMCP(
						baseURL+"/api/v1/internal/guild-tools",
						wrongActorJWT,
						"tools/call",
						map[string]any{
							"name":      "thread_history",
							"arguments": map[string]any{"limit": 10},
						},
					)
				}
			}
		}

		probeMu.Lock()
		probe = out
		probeMu.Unlock()

		return stream.Send(&harnesspb.ServerFrame{
			Seq:    1,
			TurnId: start.GetTurnId(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: "Routine completed with tools access.",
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

	appOpts := append(subEnv.AppOptions(),
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithRoutinePollInterval(5*time.Second),
		httpapi.WithMCPURLPolicy(mcp.URLPolicy{AllowPrivate: true}),
	)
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

	// Create dedicated Routine Profile so the Routine runs on an ephemeral command-scoped Actor.
	st, profList := doJSON(t, http.MethodGet, srv.URL+"/api/v1/control/org/profiles", token, nil)
	if st != http.StatusOK {
		t.Fatalf("GET /control/org/profiles failed: %d %v", st, profList)
	}
	defaultProf := profList["profiles"].([]any)[0].(map[string]any)
	personalProfileID := defaultProf["id"].(string)
	harnessID := defaultProf["harness_id"].(string)

	st, createdRoutineProf := doJSON(t, http.MethodPost, srv.URL+"/api/v1/control/org/profiles", token, map[string]any{
		"slug":               "routine-runner",
		"display_name":       "Routine Runner",
		"harness_id":         harnessID,
		"model_route":        "claude-sonnet-4",
		"system_prompt":      "You execute unattended org routines.",
		"is_default_routine": true,
	})
	if st != http.StatusOK && st != http.StatusCreated {
		t.Fatalf("POST /control/org/profiles failed: %d %v", st, createdRoutineProf)
	}

	// Register a personal MCP server for Alice so personal-mcp tools/list returns her tools.
	st, mcpSrvResp := doJSON(t, http.MethodPost, srv.URL+"/api/v1/work/mcp/servers", token, map[string]any{
		"name": "notes",
		"url":  mcpUpstream.URL,
	})
	if st != http.StatusOK {
		t.Fatalf("POST /work/mcp/servers failed: %d %v", st, mcpSrvResp)
	}

	// Create Alice's personal Thread bound to personalProfileID + personalActor with existing history.
	st, createdChat := doJSON(t, http.MethodPost, srv.URL+"/api/v1/threads", token, map[string]any{
		"title": "Alice Ops Thread",
	})
	if st != http.StatusOK {
		t.Fatalf("POST /threads failed: %d %v", st, createdChat)
	}
	chatID := createdChat["id"].(string)
	personalActorUID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, chat_id, profile_id)
		 VALUES ($1, 'guild', $2, $3::uuid, $4::uuid, 'human', 'alice@example.com', 'admin', $5::uuid, $6::uuid)`,
		personalActorUID, personalActorName, orgID, userID, chatID, personalProfileID,
	); err != nil {
		t.Fatalf("insert personal actor_bindings: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE chats SET profile_id = $2::uuid, active_actor_uid = $3, active_actor_name = $4 WHERE id = $1::uuid`,
		chatID, personalProfileID, personalActorUID, personalActorName,
	); err != nil {
		t.Fatalf("bind personal chat actor: %v", err)
	}
	if _, _, err := app.ThreadsStore.AppendEvent(ctx, chatID, crypto.UUIDv7(), "user_message", map[string]any{
		"content": historyNote,
	}); err != nil {
		t.Fatalf("seed thread history: %v", err)
	}

	probeMu.Lock()
	appBaseURL = srv.URL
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

	// Trigger the Routine and await detached completion; during execution the harness probes
	// /api/v1/internal/guild-tools and /api/v1/internal/personal-mcp with its ephemeral ActorJWT.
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
		t.Fatal("expected mock harness to execute in-flight Actor tool probes")
	}
	if gotProbe.err != nil {
		t.Fatalf("in-flight Actor tool probe error: %v", gotProbe.err)
	}
	if gotProbe.historyStatus != http.StatusOK {
		t.Fatalf("in-flight guild-tools thread_history status=%d want 200 (body=%s)", gotProbe.historyStatus, gotProbe.historyBody)
	}
	if !strings.Contains(gotProbe.historyBody, "Review Thread history and summarize overnight notes.") {
		t.Fatalf("expected in-flight thread_history to contain the routine prompt, got %s", gotProbe.historyBody)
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
	if gotProbe.wrongActorStatus != http.StatusUnauthorized {
		t.Fatalf("expected wrong-actor token with routine actorUID to fail closed with 401, got %d (%s)", gotProbe.wrongActorStatus, gotProbe.wrongActorBody)
	}

	// After the Routine Turn has settled, the ephemeral routine Actor's binding is revoked
	// and MUST fail closed with 401 on both guild-tools and personal-mcp.
	revokedJWT := subEnv.MintActorJWT(t, "guild", gotProbe.routineActorName, gotProbe.routineActorUID)
	settledStatus, settledBody, err := postMCP(
		srv.URL+"/api/v1/internal/guild-tools",
		revokedJWT,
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
		t.Fatalf("expected revoked ephemeral routine actor to fail closed with 401 on guild-tools, got %d (%s)", settledStatus, settledBody)
	}

	settledPMCPStatus, settledPMCPBody, err := postMCP(
		srv.URL+"/api/v1/internal/personal-mcp",
		revokedJWT,
		"tools/list",
		map[string]any{},
	)
	if err != nil {
		t.Fatalf("post-settle personal-mcp request failed: %v", err)
	}
	if settledPMCPStatus != http.StatusUnauthorized {
		t.Fatalf("expected revoked ephemeral routine actor to fail closed with 401 on personal-mcp, got %d (%s)", settledPMCPStatus, settledPMCPBody)
	}

	// Verify the Thread's original personal Actor binding remained untouched and still authenticates.
	personalToolsJWT := subEnv.MintActorJWT(t, "guild", personalActorName, personalActorUID)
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
		t.Fatalf("expected preserved personal actor to remain valid: status=%d err=%v body=%s", persStatus, err, persBody)
	}
}
