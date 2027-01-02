package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/testutil"
)

type noopSwarmDispatcher struct {
	runCalls     atomic.Int64
	deliverCalls atomic.Int64
}

func (d *noopSwarmDispatcher) RunPendingPeers(_, _ string) {
	d.runCalls.Add(1)
}

func (d *noopSwarmDispatcher) DeliverLivePeerPost(_ context.Context, _, _ string, _ channels.SwarmPost) {
	d.deliverCalls.Add(1)
}

func TestPersonalSwarmsLifecyclePrivacyAndMCP(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}
	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref, builtin, enabled) VALUES ($1, $2, 'general', 'General', 'guild.example.com/general:latest', true, true)`, crypto.UUIDv7(), orgID)
	mustExec(`INSERT INTO users (id, org_id, email, display_name, password_hash, role, active) VALUES ($1, $2, 'alice@example.com', 'Alice', '', 'member', true)`, aliceID, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, display_name, password_hash, role, active) VALUES ($1, $2, 'bob@example.com', 'Bob', '', 'member', true)`, bobID, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, display_name, password_hash, role, active) VALUES ($1, $2, 'admin@example.com', 'Admin', '', 'admin', true)`, adminID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Engineering')`, teamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, aliceID)

	// Connect a personal machine for Alice with discovered external harnesses.
	mStore := machines.NewStore(pool)
	aliceMachineID := "alice-workstation"
	label := "Alice Workstation"
	if _, err := mStore.UpsertConnected(ctx, machines.UpsertInput{
		OrgID:     orgID,
		UserID:    aliceID,
		MachineID: aliceMachineID,
		Label:     &label,
	}); err != nil {
		t.Fatalf("UpsertConnected: %v", err)
	}
	if _, err := mStore.RecordTelemetry(ctx, orgID, aliceMachineID, machines.MachineTelemetry{}, []machines.HarnessHealth{
		{
			Harness:   "claude",
			Installed: true,
			Status:    machines.HarnessStatusHealthy,
			SignedIn:  true,
			Models:    []string{"claude-sonnet-4-5"},
		},
	}, nil); err != nil {
		t.Fatalf("RecordTelemetry: %v", err)
	}
	rows, err := mStore.ListForUser(ctx, orgID, aliceID)
	if err != nil || len(rows) != 1 || len(rows[0].Harnesses) != 1 || rows[0].Harnesses[0].Harness != "claude" {
		t.Fatalf("expected personal machine with claude harness, got %+v (err=%v)", rows, err)
	}

	store := channels.NewStore(pool)
	disp := &noopSwarmDispatcher{}

	// 1. Non-admin member Alice creates a personal swarm via HTTP.
	makeSwarmHandler := func(userID string, isAdmin bool) http.Handler {
		mux := http.NewServeMux()
		h := channels.NewHandler(
			store,
			func(next http.Handler) http.Handler { return next },
			func(context.Context) (channels.Caller, bool) {
				return channels.Caller{OrgID: orgID, UserID: userID, IsAdmin: isAdmin}, true
			},
		).WithSwarmDispatcher(disp)
		h.RegisterSwarmRoutes(mux)
		return mux
	}

	doJSON := func(h http.Handler, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var r *bytes.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			r = bytes.NewReader(b)
		} else {
			r = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	aliceHTTP := makeSwarmHandler(aliceID, false)
	bobHTTP := makeSwarmHandler(bobID, false)
	adminHTTP := makeSwarmHandler(adminID, true)

	// Non-admin cannot create a team swarm.
	if rec := doJSON(aliceHTTP, http.MethodPost, "/api/v1/swarms", map[string]any{
		"label":   "Team Swarm",
		"team_id": teamID,
		"new_participants": []map[string]any{
			{"label": "Lead", "slug": "lead"},
			{"label": "Worker", "slug": "worker"},
		},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin team swarm create status = %d, want 403", rec.Code)
	}

	// Non-admin CAN create a personal swarm.
	rec := doJSON(aliceHTTP, http.MethodPost, "/api/v1/swarms", map[string]any{
		"label":        "Local Coding Swarm",
		"personal":     true,
		"machine_pool": aliceMachineID,
		"new_participants": []map[string]any{
			{"label": "Architect", "slug": "architect", "runtime_kind": "external_harness", "external_harness": "claude", "model_route": "claude-sonnet-4-5"},
			{"label": "Implementer", "slug": "implementer", "runtime_kind": "external_harness", "external_harness": "claude", "model_route": "claude-sonnet-4-5"},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("personal swarm create status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var createdResp struct {
		Swarm channels.AgentSwarm `json:"swarm"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createdResp); err != nil {
		t.Fatal(err)
	}
	sw := createdResp.Swarm
	if !sw.Personal || sw.OwnerUserID != aliceID || sw.TeamID != "" || len(sw.Participants) != 2 {
		t.Fatalf("unexpected personal swarm: %+v", sw)
	}

	// 2. Strict privacy: Bob and Admin cannot see, read, edit, delete, or start Alice's personal swarm.
	for name, uid := range map[string]string{"bob": bobID, "admin": adminID} {
		vis, err := store.VisibleSwarms(ctx, orgID, uid)
		if err != nil {
			t.Fatalf("VisibleSwarms(%s): %v", name, err)
		}
		for _, item := range vis {
			if item.ID == sw.ID {
				t.Fatalf("%s unexpectedly saw Alice's personal swarm", name)
			}
		}
	}
	if rec := doJSON(bobHTTP, http.MethodGet, "/api/v1/swarms/"+sw.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("bob get personal swarm = %d, want 404", rec.Code)
	}
	if rec := doJSON(adminHTTP, http.MethodGet, "/api/v1/swarms/"+sw.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("admin get personal swarm = %d, want 404", rec.Code)
	}
	if rec := doJSON(adminHTTP, http.MethodDelete, "/api/v1/swarms/"+sw.ID, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("admin delete personal swarm = %d, want 404", rec.Code)
	}
	if err := store.CanUserAccessProfile(ctx, orgID, bobID, false, sw.ParticipantProfileIDs[0], ""); err == nil {
		t.Fatal("bob unexpectedly allowed to access Alice's personal swarm participant profile")
	}

	// 3. Cannot assign a personal swarm to a shared Task or attach it to a Board.
	assigneeType := "swarm"
	assigneeID := sw.ID
	if _, err := store.CreateTask(ctx, orgID, aliceID, false, "", channels.CreateTaskInput{
		Title:        "Do not assign personal swarm",
		AssigneeType: &assigneeType,
		AssigneeID:   &assigneeID,
	}); err == nil {
		t.Fatal("expected error when assigning personal swarm to a task")
	}
	if _, err := store.CreateBoard(ctx, orgID, adminID, channels.CreateBoardInput{
		Name:           "Shared Board",
		MemberSwarmIDs: []string{sw.ID},
	}); err == nil {
		t.Fatal("expected error when adding personal swarm to board member_swarm_ids")
	}

	// 4. Personal chat MCP tools: list_machines, list_swarms, swarm_create, swarm_start,
	//    swarm_instance_get, swarm_instance_message, swarm_instance_control, swarm_delete.
	makeMCP := func(userID, role string) http.Handler {
		return mcptools.NewHandler(mcptools.Deps{
			Resolver: mcptools.ActorResolverFunc(func(*http.Request) (*mcptools.ActorIdentity, error) {
				return &mcptools.ActorIdentity{
					OrgID:  orgID,
					UserID: userID,
					Role:   role,
				}, nil
			}),
		}).
			WithChannelTasks(store).
			WithSwarmRuntime(store, disp).
			WithMachines(mStore, func(id string) bool { return id == aliceMachineID })
	}

	callTool := func(h http.Handler, name string, args map[string]any) (map[string]any, bool) {
		t.Helper()
		rec := doJSON(h, http.MethodPost, "/api/v1/internal/guild-tools", map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("mcp %s http=%d body=%s", name, rec.Code, rec.Body.String())
		}
		var env struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if len(env.Result.Content) > 0 {
			_ = json.Unmarshal([]byte(env.Result.Content[0].Text), &payload)
		}
		return payload, env.Result.IsError
	}

	aliceMCP := makeMCP(aliceID, "member")
	bobMCP := makeMCP(bobID, "member")

	// list_machines returns Alice's personal machine with discovered harnesses.
	machinesRes, isErr := callTool(aliceMCP, "list_machines", map[string]any{"scope": "personal"})
	if isErr || int(machinesRes["count"].(float64)) != 1 {
		t.Fatalf("alice list_machines(personal) = (%+v, isErr=%v)", machinesRes, isErr)
	}
	// Bob does not see Alice's personal machine.
	bobMachinesRes, isErr := callTool(bobMCP, "list_machines", map[string]any{"scope": "personal"})
	if isErr || int(bobMachinesRes["count"].(float64)) != 0 {
		t.Fatalf("bob list_machines(personal) = (%+v, isErr=%v)", bobMachinesRes, isErr)
	}

	// Start Alice's personal swarm via MCP and verify clickable URL & IsPersonalSwarmRun.
	startRes, isErr := callTool(aliceMCP, "swarm_start", map[string]any{
		"swarm_id": sw.ID,
		"body":     "Review the architecture on my laptop.",
	})
	if isErr {
		t.Fatalf("swarm_start failed: %+v", startRes)
	}
	instanceID, _ := startRes["instance_id"].(string)
	if !crypto.IsUUID(instanceID) || startRes["url"] != "/agents/swarm:run:"+instanceID {
		t.Fatalf("unexpected swarm_start response: %+v", startRes)
	}
	if !store.IsPersonalSwarmRun(ctx, orgID, aliceID, instanceID, "") {
		t.Fatal("expected IsPersonalSwarmRun=true for Alice's personal swarm")
	}
	if store.IsPersonalSwarmRun(ctx, orgID, bobID, instanceID, "") {
		t.Fatal("expected IsPersonalSwarmRun=false for Bob on Alice's personal swarm")
	}

	// Bob cannot inspect or message Alice's personal swarm instance via MCP.
	if _, isErr := callTool(bobMCP, "swarm_instance_get", map[string]any{"instance_id": instanceID}); !isErr {
		t.Fatal("expected Bob swarm_instance_get to fail")
	}
	if _, isErr := callTool(bobMCP, "swarm_instance_message", map[string]any{"instance_id": instanceID, "body": "hi"}); !isErr {
		t.Fatal("expected Bob swarm_instance_message to fail")
	}

	// Alice pauses, resumes, and inspects via MCP.
	if res, isErr := callTool(aliceMCP, "swarm_instance_control", map[string]any{"instance_id": instanceID, "action": "pause"}); isErr {
		t.Fatalf("pause failed: %+v", res)
	}
	if res, isErr := callTool(aliceMCP, "swarm_instance_control", map[string]any{"instance_id": instanceID, "action": "resume"}); isErr {
		t.Fatalf("resume failed: %+v", res)
	}

	// Clear pending_by so the instance is idle and can be ended & deleted cleanly.
	mustExec(`UPDATE swarm_peers SET pending_by = NULL, status = 'idle', running = false WHERE instance_id = $1`, instanceID)
	if res, isErr := callTool(aliceMCP, "swarm_instance_control", map[string]any{"instance_id": instanceID, "action": "end"}); isErr {
		t.Fatalf("end failed: %+v", res)
	}

	// Create a personal swarm with label-only participants (slugs auto-derived),
	// verify partial participant_updates preserves omitted fields (system_prompt,
	// runtime_kind, external_harness), and delete via MCP.
	createdViaMCP, isErr := callTool(aliceMCP, "swarm_create", map[string]any{
		"label": "MCP Personal Swarm",
		"new_participants": []map[string]any{
			{
				"label":            "Lead Architect",
				"system_prompt":    "Own architecture decisions.",
				"runtime_kind":     "external_harness",
				"external_harness": "claude",
				"model_route":      "claude-sonnet-4-5",
			},
			{
				"label": "Code Reviewer",
			},
		},
	})
	if isErr {
		t.Fatalf("swarm_create via MCP failed: %+v", createdViaMCP)
	}
	mcpSwarm := createdViaMCP["swarm"].(map[string]any)
	mcpSwarmID := mcpSwarm["id"].(string)
	if createdViaMCP["url"] != "/agents/swarm:"+mcpSwarmID {
		t.Fatalf("unexpected url: %+v", createdViaMCP["url"])
	}
	mcpParts := mcpSwarm["participants"].([]any)
	leadPartID := mcpParts[0].(map[string]any)["id"].(string)
	if mcpParts[0].(map[string]any)["slug"] != "lead-architect" {
		t.Fatalf("expected auto-derived slug lead-architect, got %+v", mcpParts[0])
	}

	// Partial update of model_route must preserve system_prompt, runtime_kind, and external_harness.
	updatedViaMCP, isErr := callTool(aliceMCP, "swarm_update", map[string]any{
		"swarm_id": mcpSwarmID,
		"participant_updates": map[string]any{
			leadPartID: map[string]any{
				"model_route": "claude-opus-4-5",
			},
		},
	})
	if isErr {
		t.Fatalf("swarm_update via MCP failed: %+v", updatedViaMCP)
	}
	updParts := updatedViaMCP["swarm"].(map[string]any)["participants"].([]any)
	updLead := updParts[0].(map[string]any)
	if updLead["model_route"] != "claude-opus-4-5" ||
		updLead["system_prompt"] != "Own architecture decisions." ||
		updLead["runtime_kind"] != "external_harness" ||
		updLead["external_harness"] != "claude" {
		t.Fatalf("partial swarm_update lost participant fields: %+v", updLead)
	}

	if delRes, isErr := callTool(aliceMCP, "swarm_delete", map[string]any{"swarm_id": mcpSwarmID}); isErr || delRes["deleted"] != true {
		t.Fatalf("swarm_delete via MCP failed: %+v", delRes)
	}
}
