package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/testutil"
)

func TestMalleableSwarmInstancesEndToEnd(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}

	orgID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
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
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref, builtin, enabled) VALUES ($1, $2, 'general', 'General', 'guild.example.com/general:latest', true, true)`, harnessID, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, display_name, password_hash, role, active) VALUES ($1, $2, 'alice@example.com', 'Alice', '', 'member', true)`, aliceID, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, display_name, password_hash, role, active) VALUES ($1, $2, 'bob@example.com', 'Bob', '', 'member', true)`, bobID, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, display_name, password_hash, role, active) VALUES ($1, $2, 'admin@example.com', 'Admin', '', 'admin', true)`, adminID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Core')`, teamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, aliceID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, adminID)

	rtStore := runtime.NewStore(pool)
	chStore := channels.NewStore(pool)

	globalLead, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           orgID,
		Slug:            "lead",
		Label:           "Lead Engineer",
		Description:     "Leads design",
		HarnessID:       harnessID,
		ModelRoute:      "model-alpha",
		SystemPrompt:    "Original global lead prompt.",
		MCPPolicy:       runtime.MCPPolicy{Mode: "all_allowed"},
		AvailableInWork: true,
		IsDefaultThread: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile globalLead: %v", err)
	}
	globalWorker, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
		OrgID:           orgID,
		Slug:            "worker",
		Label:           "Worker Engineer",
		Description:     "Implements changes",
		HarnessID:       harnessID,
		ModelRoute:      "model-beta",
		SystemPrompt:    "Original global worker prompt.",
		MCPPolicy:       runtime.MCPPolicy{Mode: "all_allowed"},
		AvailableInWork: true,
	})
	if err != nil {
		t.Fatalf("UpsertProfile globalWorker: %v", err)
	}

	runner := &recordingSwarmRunner{replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
		return channels.HeadlessRunResult{Status: "completed", FinalText: "NO_REPLY"}
	}}
	disp := channels.NewAgentDispatcher(chStore, nil, runner, nil)

	makeHTTP := func(userID string, isAdmin bool) http.Handler {
		mux := http.NewServeMux()
		h := channels.NewHandler(
			chStore,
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
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	aliceHTTP := makeHTTP(aliceID, false)
	bobHTTP := makeHTTP(bobID, false)
	adminHTTP := makeHTTP(adminID, true)

	// -------------------------------------------------------------------------
	// 1. Template Launch Snapshots & Template Deletion Safety (ON DELETE SET NULL)
	// -------------------------------------------------------------------------
	tpl, err := chStore.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Personal:              true,
		Label:                 "Release Blueprint",
		Instructions:          "Blueprint instructions v1.",
		MachinePool:           "pool-a",
		ParticipantProfileIDs: []string{globalLead.ID, globalWorker.ID},
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	instID, err := chStore.StartDirectSwarm(ctx, orgID, aliceID, false, tpl.ID, "Launch from template", "")
	if err != nil {
		t.Fatalf("StartDirectSwarm: %v", err)
	}

	// Verify peers got isolated instance-owned profiles (swarm_instance_id = instID, swarm_id = NULL).
	inst, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, false, instID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil {
		t.Fatalf("GetSwarmInstance: %v", err)
	}
	if inst.Label != "Release Blueprint" || inst.Instructions != "Blueprint instructions v1." || inst.MachinePool != "pool-a" {
		t.Fatalf("instance did not snapshot template metadata: %+v", inst)
	}
	if len(inst.Peers) != 2 {
		t.Fatalf("expected 2 peers, got %d", len(inst.Peers))
	}
	for _, peer := range inst.Peers {
		prof, err := rtStore.GetProfile(ctx, orgID, peer.ProfileID)
		if err != nil {
			t.Fatalf("GetProfile peer %s: %v", peer.Handle, err)
		}
		if prof.SwarmID != nil || prof.SwarmInstanceID == nil || *prof.SwarmInstanceID != instID {
			t.Fatalf("peer profile not owned by swarm_instance_id: swarm_id=%v swarm_instance_id=%v", prof.SwarmID, prof.SwarmInstanceID)
		}
		if prof.AvailableInWork || prof.IsDefaultThread || prof.IsDefaultRoutine {
			t.Fatalf("instance profile must stay private: %+v", prof)
		}
		if peer.SystemPrompt == "" || peer.HarnessID == "" || peer.MCPPolicy == nil {
			t.Fatalf("expected hydrated peer config fields, got %+v", peer)
		}
	}

	// Verify DB constraints: profile cannot belong to both swarm_id and swarm_instance_id,
	// and instance profiles cannot be available_in_work.
	if _, err := pool.Exec(ctx, `
		INSERT INTO profiles (id, org_id, slug, label, harness_id, swarm_id, swarm_instance_id, available_in_work)
		VALUES ($1, $2, 'dual-owner', 'Dual', $3, $4, $5, false)`,
		crypto.UUIDv7(), orgID, harnessID, tpl.ID, instID,
	); err == nil {
		t.Fatal("expected CHECK constraint failure for dual swarm_id + swarm_instance_id")
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO profiles (id, org_id, slug, label, harness_id, swarm_instance_id, available_in_work)
		VALUES ($1, $2, 'leaky-inst', 'Leaky', $3, $4, true)`,
		crypto.UUIDv7(), orgID, harnessID, instID,
	); err == nil {
		t.Fatal("expected CHECK constraint failure for available_in_work on swarm_instance_id profile")
	}

	// Verify instance profiles are completely hidden from global listings, slug lookup, default resolution, delete, and auto-dreaming.
	listedProfiles, err := rtStore.ListProfiles(ctx, orgID, false)
	if err != nil || len(listedProfiles) != 2 {
		t.Fatalf("expected only 2 global profiles, got %d (err=%v)", len(listedProfiles), err)
	}
	if err := rtStore.DeleteProfile(ctx, orgID, inst.Peers[0].ProfileID); err == nil {
		t.Fatal("expected DeleteProfile to reject swarm_instance_id profile")
	}
	dreamProfiles, err := rtStore.ListProfilesDueForAutoDream(ctx)
	if err != nil {
		t.Fatalf("ListProfilesDueForAutoDream: %v", err)
	}
	for _, dp := range dreamProfiles {
		if dp.SwarmInstanceID != nil {
			t.Fatalf("auto-dreaming unexpectedly returned instance profile %s", dp.ID)
		}
	}

	// Verify access isolation on instance-owned profiles.
	if err := chStore.CanUserAccessProfile(ctx, orgID, aliceID, false, inst.Peers[0].ProfileID, ""); err != nil {
		t.Fatalf("owner Alice should access her instance profile: %v", err)
	}
	if err := chStore.CanUserAccessProfile(ctx, orgID, bobID, false, inst.Peers[0].ProfileID, ""); err == nil {
		t.Fatal("Bob must NOT access Alice's personal swarm instance profile")
	}
	if err := chStore.CanUserAccessProfile(ctx, orgID, adminID, true, inst.Peers[0].ProfileID, ""); err == nil {
		t.Fatal("Admin must NOT access Alice's personal swarm instance profile")
	}

	// Delete the source template WHILE the swarm instance is still active!
	// The running instance MUST survive with swarm_id = "" and all peers intact.
	if err := chStore.DeleteAgentSwarm(ctx, orgID, tpl.ID); err != nil {
		t.Fatalf("DeleteAgentSwarm while instance running: %v", err)
	}
	afterDel, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, false, instID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil {
		t.Fatalf("running swarm instance vanished after template deletion: %v", err)
	}
	if afterDel.SwarmID != "" || len(afterDel.Peers) != 2 {
		t.Fatalf("expected detached instance with 2 intact peers, got %+v", afterDel)
	}
	visInsts, err := chStore.ListVisibleSwarmInstances(ctx, orgID, aliceID)
	if err != nil || len(visInsts) != 1 || visInsts[0].ID != instID {
		t.Fatalf("expected detached running instance in ListVisibleSwarmInstances, got %+v (err=%v)", visInsts, err)
	}

	// -------------------------------------------------------------------------
	// 2. Ad-Hoc Swarm Creation (No Template), Live Edits, Inline Add, Retire, Save Template
	// -------------------------------------------------------------------------
	createRec := doJSON(aliceHTTP, http.MethodPost, "/api/v1/swarm-instances", map[string]any{
		"personal":     true,
		"label":        "Incident Triage",
		"instructions": "Triage quickly and cite logs.",
		"machine_pool": "pool-triage",
		"message":      "Investigate spike in 502s.",
		"participants": []map[string]any{
			{
				"profile_id":   globalLead.ID,
				"handle":       "commander",
				"system_prompt": "Lead the incident response.",
			},
			{
				"handle":        "log-analyst",
				"label":         "Log Analyst",
				"role_summary":  "Inspects service logs",
				"system_prompt": "Grep logs for errors.",
				"model_route":   "model-gamma",
				"runtime_kind":  "guild",
			},
		},
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/swarm-instances status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	var adhoc channels.SwarmInstance
	if err := json.Unmarshal(createRec.Body.Bytes(), &adhoc); err != nil {
		t.Fatal(err)
	}
	if adhoc.SwarmID != "" || adhoc.Label != "Incident Triage" || len(adhoc.Peers) != 2 {
		t.Fatalf("unexpected ad-hoc instance: %+v", adhoc)
	}
	// Global lead profile must NOT have been mutated by inline override.
	recheckLead, err := rtStore.GetProfile(ctx, orgID, globalLead.ID)
	if err != nil || recheckLead.SystemPrompt != "Original global lead prompt." {
		t.Fatalf("global lead profile mutated by ad-hoc launch override: %+v", recheckLead)
	}

	// Wait for initial ad-hoc dispatch to finish cleanly.
	waitForCount(t, runner, 2)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		cur, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, false, adhoc.ID, channels.SwarmPeerQuery{IncludeDormant: true})
		if err == nil && len(cur.Peers) == 2 && cur.Peers[0].Status == channels.SwarmStatusIdle && cur.Peers[1].Status == channels.SwarmStatusIdle {
			adhoc = *cur
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Live instance mutation: PATCH /api/v1/swarm-instances/{id}
	patchInstRec := doJSON(aliceHTTP, http.MethodPatch, "/api/v1/swarm-instances/"+adhoc.ID, map[string]any{
		"label":        "Incident Triage v2",
		"instructions": "New live shared instructions.",
		"machine_pool": "pool-fast",
	})
	if patchInstRec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/swarm-instances status=%d body=%s", patchInstRec.Code, patchInstRec.Body.String())
	}
	var patchedInst channels.SwarmInstance
	if err := json.Unmarshal(patchInstRec.Body.Bytes(), &patchedInst); err != nil {
		t.Fatal(err)
	}
	if patchedInst.Label != "Incident Triage v2" || patchedInst.Instructions != "New live shared instructions." || patchedInst.MachinePool != "pool-fast" {
		t.Fatalf("unexpected patched instance: %+v", patchedInst)
	}
	foundSettingsNotice := false
	for _, post := range patchedInst.Posts {
		if post.Author == "System" && strings.Contains(post.Body, "updated swarm instructions") {
			foundSettingsNotice = true
		}
	}
	if !foundSettingsNotice {
		t.Fatalf("expected system notice for live instance settings change, got posts=%+v", patchedInst.Posts)
	}

	// Live peer addition (pure inline custom spec, no profile_id/profile_slug).
	addPeerRec := doJSON(aliceHTTP, http.MethodPost, "/api/v1/swarm-instances/"+adhoc.ID+"/peers", map[string]any{
		"handle":           "db-sleuth",
		"label":            "DB Sleuth",
		"role_summary":     "Checks slow queries",
		"system_prompt":    "Inspect pg_stat_activity.",
		"model_route":      "model-delta",
		"runtime_kind":     "external_harness",
		"external_harness": "claude",
		"machine_pool":     "db-box",
		"start":            false,
	})
	if addPeerRec.Code != http.StatusCreated {
		t.Fatalf("POST inline peer status=%d body=%s", addPeerRec.Code, addPeerRec.Body.String())
	}
	var addedPeer channels.SwarmPeer
	if err := json.Unmarshal(addPeerRec.Body.Bytes(), &addedPeer); err != nil {
		t.Fatal(err)
	}
	if addedPeer.Handle != "db-sleuth" || addedPeer.SystemPrompt != "Inspect pg_stat_activity." || addedPeer.ModelRoute != "model-delta" || addedPeer.Harness != "claude" || addedPeer.MachinePool != "db-box" {
		t.Fatalf("unexpected inline peer: %+v", addedPeer)
	}

	// Live peer editing: rename handle, update prompt/model (clearing legacy model_override), check handle conflict.
	mustExec(`UPDATE swarm_peers SET model_override = 'stale-override' WHERE id = $1`, addedPeer.ID)
	conflictRec := doJSON(aliceHTTP, http.MethodPatch, "/api/v1/swarm-instances/"+adhoc.ID+"/peers/"+addedPeer.ID, map[string]any{
		"handle": "commander",
	})
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate handle rename, got %d body=%s", conflictRec.Code, conflictRec.Body.String())
	}
	editPeerRec := doJSON(aliceHTTP, http.MethodPatch, "/api/v1/swarm-instances/"+adhoc.ID+"/peers/"+addedPeer.ID, map[string]any{
		"handle":        "pg-expert",
		"label":         "Postgres Expert",
		"role_summary":  "Deep SQL diagnostics",
		"system_prompt": "Analyze query plans and locks.",
		"model_route":   "model-omega",
		"runtime_kind":  "guild",
		"machine_pool":  "db-box-2",
		"mcp_policy":    map[string]any{"mode": "none"},
	})
	if editPeerRec.Code != http.StatusOK {
		t.Fatalf("PATCH peer status=%d body=%s", editPeerRec.Code, editPeerRec.Body.String())
	}
	var editedPeer channels.SwarmPeer
	if err := json.Unmarshal(editPeerRec.Body.Bytes(), &editedPeer); err != nil {
		t.Fatal(err)
	}
	if editedPeer.Handle != "pg-expert" || editedPeer.ProfileLabel != "Postgres Expert" ||
		editedPeer.SystemPrompt != "Analyze query plans and locks." ||
		editedPeer.ModelRoute != "model-omega" || editedPeer.ModelOverride != "" ||
		editedPeer.RuntimeKind != "guild" || editedPeer.Harness != "" ||
		editedPeer.MachinePool != "db-box-2" || editedPeer.MCPPolicy == nil || editedPeer.MCPPolicy.Mode != "none" {
		t.Fatalf("unexpected edited peer: %+v", editedPeer)
	}

	// Copy-on-write cloning on a legacy pre-migration peer still pointing at a global profile.
	legacyPeerID := crypto.UUIDv7()
	mustExec(`INSERT INTO swarm_peers (id, instance_id, handle, profile_id, status) VALUES ($1, $2, 'legacy-1', $3, 'idle')`,
		legacyPeerID, adhoc.ID, globalWorker.ID)
	cowRec := doJSON(aliceHTTP, http.MethodPatch, "/api/v1/swarm-instances/"+adhoc.ID+"/peers/"+legacyPeerID, map[string]any{
		"system_prompt": "Cloned and customized live prompt.",
	})
	if cowRec.Code != http.StatusOK {
		t.Fatalf("PATCH legacy peer CoW status=%d body=%s", cowRec.Code, cowRec.Body.String())
	}
	var cowPeer channels.SwarmPeer
	if err := json.Unmarshal(cowRec.Body.Bytes(), &cowPeer); err != nil {
		t.Fatal(err)
	}
	if cowPeer.ProfileID == globalWorker.ID || cowPeer.SystemPrompt != "Cloned and customized live prompt." {
		t.Fatalf("expected CoW clone for legacy peer, got %+v", cowPeer)
	}
	recheckWorker, err := rtStore.GetProfile(ctx, orgID, globalWorker.ID)
	if err != nil || recheckWorker.SystemPrompt != "Original global worker prompt." {
		t.Fatalf("global worker profile was mutated during CoW edit: %+v", recheckWorker)
	}

	// Live peer retirement: DELETE /api/v1/swarm-instances/{id}/peers/{peerID}
	retireRec := doJSON(aliceHTTP, http.MethodDelete, "/api/v1/swarm-instances/"+adhoc.ID+"/peers/"+legacyPeerID, nil)
	if retireRec.Code != http.StatusOK {
		t.Fatalf("DELETE peer status=%d body=%s", retireRec.Code, retireRec.Body.String())
	}
	var retiredPeer channels.SwarmPeer
	if err := json.Unmarshal(retireRec.Body.Bytes(), &retiredPeer); err != nil {
		t.Fatal(err)
	}
	if retiredPeer.Status != channels.SwarmStatusDone || retiredPeer.StatusReason != "Retired" {
		t.Fatalf("expected retired peer status=done reason=Retired, got %+v", retiredPeer)
	}

	// Broadcast / unaddressed human message MUST NOT wake retired peer.
	beforeBroadcast := runner.count()
	postRec := doJSON(aliceHTTP, http.MethodPost, "/api/v1/swarm-instances/"+adhoc.ID+"/messages", map[string]any{
		"body": "Status check everyone",
	})
	if postRec.Code != http.StatusAccepted {
		t.Fatalf("POST message status=%d body=%s", postRec.Code, postRec.Body.String())
	}
	// Only the 3 active peers (commander, log-analyst, pg-expert) should run, NOT retired legacy-1.
	waitForCount(t, runner, beforeBroadcast+3)
	time.Sleep(80 * time.Millisecond)
	if runner.count() != beforeBroadcast+3 {
		t.Fatalf("expected exactly 3 active peer runs (retired peer excluded), got %d", runner.count()-beforeBroadcast)
	}
	for _, call := range runner.snapshot()[beforeBroadcast:] {
		if call.Metadata["swarm_handle"] == "legacy-1" {
			t.Fatal("retired peer legacy-1 was unexpectedly dispatched")
		}
	}

	// Save live swarm as template: POST /api/v1/swarm-instances/{id}/save-template
	// Must exclude retired peer (legacy-1) and capture edited peers' latest configs.
	saveTplRec := doJSON(aliceHTTP, http.MethodPost, "/api/v1/swarm-instances/"+adhoc.ID+"/save-template", map[string]any{
		"label": "Saved Triage Blueprint",
	})
	if saveTplRec.Code != http.StatusCreated {
		t.Fatalf("POST save-template status=%d body=%s", saveTplRec.Code, saveTplRec.Body.String())
	}
	var savedTplResp struct {
		Swarm channels.AgentSwarm `json:"swarm"`
	}
	if err := json.Unmarshal(saveTplRec.Body.Bytes(), &savedTplResp); err != nil {
		t.Fatal(err)
	}
	savedTpl := savedTplResp.Swarm
	if !savedTpl.Personal || savedTpl.Label != "Saved Triage Blueprint" ||
		savedTpl.Instructions != "New live shared instructions." ||
		savedTpl.MachinePool != "pool-fast" || len(savedTpl.Participants) != 3 {
		t.Fatalf("unexpected saved template: %+v", savedTpl)
	}
	foundPgExpert := false
	for _, p := range savedTpl.Participants {
		if p.Label == "Postgres Expert" && p.SystemPrompt == "Analyze query plans and locks." && p.ModelRoute == "model-omega" {
			foundPgExpert = true
		}
	}
	if !foundPgExpert {
		t.Fatalf("saved template missing edited peer config: %+v", savedTpl.Participants)
	}

	// Explicit re-activation via PATCH status:'idle' works on retired peer.
	reactRec := doJSON(aliceHTTP, http.MethodPatch, "/api/v1/swarm-instances/"+adhoc.ID+"/peers/"+legacyPeerID, map[string]any{
		"status": "idle",
	})
	if reactRec.Code != http.StatusOK {
		t.Fatalf("re-activate peer status=%d body=%s", reactRec.Code, reactRec.Body.String())
	}
	var reactPeer channels.SwarmPeer
	if err := json.Unmarshal(reactRec.Body.Bytes(), &reactPeer); err != nil {
		t.Fatal(err)
	}
	if reactPeer.Status != channels.SwarmStatusIdle {
		t.Fatalf("expected re-activated peer status=idle, got %+v", reactPeer)
	}

	// Team save-template requires org admin; non-admin team member gets 403.
	teamCreateRec := doJSON(aliceHTTP, http.MethodPost, "/api/v1/swarm-instances", map[string]any{
		"personal": false,
		"team_id":  teamID,
		"label":    "Team Ad-hoc",
		"participants": []map[string]any{
			{"handle": "a1", "label": "Agent One"},
			{"handle": "a2", "label": "Agent Two"},
		},
	})
	if teamCreateRec.Code != http.StatusCreated {
		t.Fatalf("team ad-hoc create status=%d body=%s", teamCreateRec.Code, teamCreateRec.Body.String())
	}
	var teamInst channels.SwarmInstance
	if err := json.Unmarshal(teamCreateRec.Body.Bytes(), &teamInst); err != nil {
		t.Fatal(err)
	}
	if rec := doJSON(bobHTTP, http.MethodGet, "/api/v1/swarm-instances/"+teamInst.ID, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-team-member Bob get team instance status=%d, want 403", rec.Code)
	}
	if rec := doJSON(aliceHTTP, http.MethodPost, "/api/v1/swarm-instances/"+teamInst.ID+"/save-template", map[string]any{}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin Alice save team template status=%d, want 403", rec.Code)
	}
	if rec := doJSON(adminHTTP, http.MethodPost, "/api/v1/swarm-instances/"+teamInst.ID+"/save-template", map[string]any{}); rec.Code != http.StatusCreated {
		t.Fatalf("admin save team template status=%d body=%s", rec.Code, rec.Body.String())
	}

	// -------------------------------------------------------------------------
	// 3. Personal-Chat & In-Swarm MCP Tools
	// -------------------------------------------------------------------------
	makeMCP := func(actor *mcptools.ActorIdentity) http.Handler {
		return mcptools.NewHandler(mcptools.Deps{
			Resolver: mcptools.ActorResolverFunc(func(*http.Request) (*mcptools.ActorIdentity, error) {
				return actor, nil
			}),
		}).WithChannelTasks(chStore).WithSwarmRuntime(chStore, disp)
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

	aliceMCP := makeMCP(&mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Role: "member"})
	// Ad-hoc launch via swarm_start (no swarm_id).
	mcpStart, isErr := callTool(aliceMCP, "swarm_start", map[string]any{
		"label":        "MCP Ad-Hoc",
		"instructions": "Work fast.",
		"personal":     true,
		"message":      "Start audit.",
		"participants": []map[string]any{
			{"handle": "auditor", "label": "Auditor", "system_prompt": "Audit endpoints."},
		},
	})
	if isErr {
		t.Fatalf("mcp swarm_start ad-hoc failed: %+v", mcpStart)
	}
	mcpInstID, _ := mcpStart["instance_id"].(string)
	if !crypto.IsUUID(mcpInstID) {
		t.Fatalf("invalid mcp instance_id: %+v", mcpStart)
	}
	// Update live instance via swarm_instance_update.
	if res, isErr := callTool(aliceMCP, "swarm_instance_update", map[string]any{
		"instance_id":  mcpInstID,
		"label":        "MCP Ad-Hoc Renamed",
		"instructions": "Updated via MCP.",
		"machine_pool": "laptop-1",
	}); isErr {
		t.Fatalf("swarm_instance_update failed: %+v", res)
	}
	// Add inline custom peer via swarm_instance_add_peer.
	addRes, isErr := callTool(aliceMCP, "swarm_instance_add_peer", map[string]any{
		"instance_id":   mcpInstID,
		"handle":        "sec-bot",
		"label":         "Security Bot",
		"system_prompt": "Check auth boundaries.",
		"model_route":   "model-sec",
		"start":         false,
	})
	if isErr {
		t.Fatalf("swarm_instance_add_peer failed: %+v", addRes)
	}
	// Update peer config via swarm_instance_update_peer.
	updRes, isErr := callTool(aliceMCP, "swarm_instance_update_peer", map[string]any{
		"instance_id":   mcpInstID,
		"peer":          "sec-bot",
		"handle":        "sec-lead",
		"system_prompt": "Lead security review.",
		"model_route":   "model-sec-v2",
	})
	if isErr {
		t.Fatalf("swarm_instance_update_peer failed: %+v", updRes)
	}
	// Save live instance as template via swarm_instance_save_template.
	saveRes, isErr := callTool(aliceMCP, "swarm_instance_save_template", map[string]any{
		"instance_id": mcpInstID,
		"label":       "MCP Saved Blueprint",
	})
	if isErr {
		t.Fatalf("swarm_instance_save_template failed: %+v", saveRes)
	}
	if !strings.HasPrefix(saveRes["url"].(string), "/agents/swarm:") {
		t.Fatalf("unexpected template url: %+v", saveRes)
	}

	// In-swarm MCP `swarm_add_peer` with inline custom peer spec.
	mcpInst, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, false, mcpInstID, channels.SwarmPeerQuery{IncludeDormant: true})
	if err != nil {
		t.Fatal(err)
	}
	var auditorPeer channels.SwarmPeer
	for _, p := range mcpInst.Peers {
		if p.Handle == "auditor" {
			auditorPeer = p
		}
	}
	peerChatID := crypto.UUIDv7()
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'auditor', true)`, peerChatID, orgID, aliceID)
	mustExec(`UPDATE swarm_peers SET chat_id = $1, status = 'working', running = true WHERE id = $2`, peerChatID, auditorPeer.ID)

	peerMCP := makeMCP(&mcptools.ActorIdentity{
		OrgID:     orgID,
		UserID:    aliceID,
		Role:      "member",
		ChatID:    peerChatID,
		ProfileID: auditorPeer.ProfileID,
	})
	inSwarmAdd, isErr := callTool(peerMCP, "swarm_add_peer", map[string]any{
		"handle":        "fuzz-helper",
		"label":         "Fuzz Helper",
		"role_summary":  "Fuzzes JSON parsers",
		"system_prompt": "Run targeted fuzz inputs.",
		"model_route":   "model-fuzz",
		"brief":         "Fuzz the webhook handler.",
	})
	if isErr {
		t.Fatalf("in-swarm swarm_add_peer inline failed: %+v", inSwarmAdd)
	}
	peerObj := inSwarmAdd["peer"].(map[string]any)
	if peerObj["handle"] != "fuzz-helper" || peerObj["system_prompt"] != "Run targeted fuzz inputs." || peerObj["model_route"] != "model-fuzz" {
		t.Fatalf("unexpected in-swarm inline peer: %+v", peerObj)
	}
	// Let the async fuzz-helper turn settle cleanly before test DB pool closes.
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		cur, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, false, mcpInstID, channels.SwarmPeerQuery{IncludeDormant: true})
		if err == nil {
			settled := false
			for _, p := range cur.Peers {
				if p.Handle == "fuzz-helper" && p.TurnCount >= 1 && p.Status == channels.SwarmStatusIdle {
					settled = true
				}
			}
			if settled {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestMalleableSwarmsReviewRegressions(t *testing.T) {
	ctx := context.Background()
	pool, _ := testutil.NewTestDB(t)
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatal(err)
	}

	orgID := crypto.UUIDv7()
	generalHarnessID := crypto.UUIDv7()
	customHarnessID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	spaceID := crypto.UUIDv7()

	mustExec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref, builtin, enabled) VALUES ($1, $2, 'general', 'General', 'guild.example.com/general:latest', true, true)`, generalHarnessID, orgID)
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref, builtin, enabled) VALUES ($1, $2, 'special', 'Special', 'guild.example.com/special:latest', false, true)`, customHarnessID, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, display_name, password_hash, role, active) VALUES ($1, $2, 'alice@example.com', 'Alice', '', 'admin', true)`, aliceID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Core')`, teamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, aliceID)

	rtStore := runtime.NewStore(pool)
	chStore := channels.NewStore(pool)

	// -------------------------------------------------------------------------
	// Regression 1 [P1]: Renaming a working peer mid-turn settles cleanly by peer ID
	// and publishes the reply under the new handle.
	// -------------------------------------------------------------------------
	t.Run("rename_working_peer_mid_turn_settles_with_new_handle", func(t *testing.T) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		runner := &recordingSwarmRunner{replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return channels.HeadlessRunResult{Status: "completed", FinalText: "Finished after rename."}
		}}
		disp := channels.NewAgentDispatcher(chStore, nil, runner, nil)

		inst, shouldDispatch, err := chStore.CreateAdHocSwarmInstance(ctx, orgID, aliceID, true, channels.CreateAdHocSwarmInput{
			Label:   "Rename Race",
			Message: "Run long check",
			Participants: []channels.AddSwarmPeerInput{
				{Handle: "old-handle", Label: "Worker"},
			},
		})
		if err != nil || !shouldDispatch {
			t.Fatalf("CreateAdHocSwarmInstance: err=%v shouldDispatch=%v", err, shouldDispatch)
		}
		peerID := inst.Peers[0].ID
		go disp.RunPendingPeers(orgID, inst.ID)

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for working peer turn to start")
		}

		// Rename the peer WHILE its turn is actively running.
		newHandle := "new-handle"
		updatedPeer, _, err := chStore.UpdateSwarmPeer(ctx, orgID, aliceID, true, inst.ID, peerID, channels.UpdateSwarmPeerInput{
			Handle: &newHandle,
		})
		if err != nil || updatedPeer.Handle != "new-handle" {
			t.Fatalf("UpdateSwarmPeer rename mid-turn: peer=%+v err=%v", updatedPeer, err)
		}

		// Release the turn and verify settlement succeeds under new-handle.
		close(release)
		var finalInst *channels.SwarmInstance
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			cur, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, true, inst.ID, channels.SwarmPeerQuery{IncludeDormant: true})
			if err == nil && len(cur.Peers) == 1 && cur.Peers[0].Status == channels.SwarmStatusIdle {
				finalInst = cur
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if finalInst == nil {
			t.Fatal("renamed working peer stayed stranded instead of settling to idle")
		}
		var foundReply bool
		for _, post := range finalInst.Posts {
			if post.Author == "@new-handle" && post.SenderHandle == "new-handle" && strings.Contains(post.Body, "Finished after rename.") {
				foundReply = true
			}
		}
		if !foundReply {
			t.Fatalf("expected settled reply published under @new-handle, got posts=%+v", finalInst.Posts)
		}
	})

	// -------------------------------------------------------------------------
	// Regression 3 [P2]: Ad-hoc launch from template blueprint clones full profile
	// config (subagent_policy, default_space_ids, egress_profile, custom harness_id).
	// -------------------------------------------------------------------------
	t.Run("adhoc_launch_from_template_clones_full_profile_config", func(t *testing.T) {
		richProfile, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
			OrgID:           orgID,
			Slug:            "rich-architect",
			Label:           "Rich Architect",
			HarnessID:       customHarnessID,
			ModelRoute:      "model-base",
			SystemPrompt:    "Keep invariants.",
			EgressProfile:   runtime.EgressProfileConfig{Name: "restricted-egress", HTTPSAllowlist: []string{"api.example.com"}},
			SubagentPolicy:  runtime.SubagentPolicy{Enabled: true, MaxDepth: 2, MaxConcurrent: 3},
			DefaultSpaceIDs: []string{spaceID},
			AvailableInWork: true,
		})
		if err != nil {
			t.Fatalf("UpsertProfile richProfile: %v", err)
		}
		tpl, err := chStore.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
			Personal:              true,
			Label:                 "Rich Blueprint",
			ParticipantProfileIDs: []string{richProfile.ID, richProfile.ID},
		})
		if err != nil {
			t.Fatalf("CreateAgentSwarm: %v", err)
		}

		inst, _, err := chStore.CreateAdHocSwarmInstance(ctx, orgID, aliceID, true, channels.CreateAdHocSwarmInput{
			TemplateSwarmID: tpl.ID,
			Label:           "From Blueprint",
			Participants: []channels.AddSwarmPeerInput{
				{
					ProfileID:  tpl.ParticipantProfileIDs[0],
					Handle:     "arch-custom",
					ModelRoute: "model-overridden",
				},
			},
		})
		if err != nil {
			t.Fatalf("CreateAdHocSwarmInstance with template_swarm_id: %v", err)
		}
		if len(inst.Peers) != 1 {
			t.Fatalf("expected 1 peer, got %d", len(inst.Peers))
		}
		cloned, err := rtStore.GetProfile(ctx, orgID, inst.Peers[0].ProfileID)
		if err != nil {
			t.Fatalf("GetProfile cloned: %v", err)
		}
		if cloned.SwarmInstanceID == nil || *cloned.SwarmInstanceID != inst.ID {
			t.Fatalf("expected instance-owned profile, got %+v", cloned)
		}
		if cloned.HarnessID != customHarnessID ||
			!cloned.SubagentPolicy.Enabled || cloned.SubagentPolicy.MaxDepth != 2 ||
			cloned.EgressProfile.Name != "restricted-egress" ||
			len(cloned.DefaultSpaceIDs) != 1 || cloned.DefaultSpaceIDs[0] != spaceID ||
			cloned.ModelRoute != "model-overridden" {
			t.Fatalf("cloned profile lost template fields or override: %+v", cloned)
		}
	})

	// -------------------------------------------------------------------------
	// Regression 5 [P2]: Rerunning a task assigned to a swarm succeeds after the
	// source template has been deleted.
	// -------------------------------------------------------------------------
	t.Run("assigned_task_rerun_succeeds_after_template_deletion", func(t *testing.T) {
		p1, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
			OrgID: orgID, Slug: "task-peer-a", Label: "Peer A", HarnessID: generalHarnessID, AvailableInWork: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		p2, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
			OrgID: orgID, Slug: "task-peer-b", Label: "Peer B", HarnessID: generalHarnessID, AvailableInWork: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		tpl, err := chStore.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
			TeamID:                teamID,
			Label:                 "Task Swarm Blueprint",
			ParticipantProfileIDs: []string{p1.ID, p2.ID},
		})
		if err != nil {
			t.Fatal(err)
		}

		runner := &recordingSwarmRunner{}
		disp := channels.NewAgentDispatcher(chStore, nil, runner, nil)
		chStore.SetTaskAutoDispatcher(disp.AutoDispatcher())

		mux := http.NewServeMux()
		h := channels.NewHandler(
			chStore,
			func(next http.Handler) http.Handler { return next },
			func(context.Context) (channels.Caller, bool) {
				return channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: true}, true
			},
		).WithSwarmDispatcher(disp)
		h.RegisterRoutes(mux)
		h.RegisterSwarmRoutes(mux)

		ch, err := chStore.Create(ctx, orgID, aliceID, "rerun-room", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		task, err := chStore.CreateTask(ctx, orgID, aliceID, true, ch.ID, channels.CreateTaskInput{
			Title:        "Survive template delete",
			AssigneeType: strPtr("swarm"),
			AssigneeID:   strPtr(tpl.ID),
		})
		if err != nil {
			t.Fatal(err)
		}
		waitForCount(t, runner, 2)
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			cur, err := chStore.GetTaskSwarmInstance(ctx, orgID, aliceID, true, task.ID, channels.SwarmPeerQuery{IncludeDormant: true})
			if err == nil && cur != nil && len(cur.Peers) == 2 && cur.Peers[0].Status == channels.SwarmStatusIdle && cur.Peers[1].Status == channels.SwarmStatusIdle {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		// Delete the template while the task keeps its assigned swarm instance.
		if err := chStore.DeleteAgentSwarm(ctx, orgID, tpl.ID); err != nil {
			t.Fatalf("DeleteAgentSwarm: %v", err)
		}

		// Manually rerun the task via HTTP — must succeed (202) and wake both peers!
		beforeRerun := runner.count()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.ID+"/run", bytes.NewBufferString(`{}`)))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("POST /api/v1/tasks/{id}/run after template delete: status=%d body=%s", rec.Code, rec.Body.String())
		}
		waitForCount(t, runner, beforeRerun+2)
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			cur, err := chStore.GetTaskSwarmInstance(ctx, orgID, aliceID, true, task.ID, channels.SwarmPeerQuery{IncludeDormant: true})
			if err == nil && cur != nil && len(cur.Peers) == 2 && cur.Peers[0].Status == channels.SwarmStatusIdle && cur.Peers[1].Status == channels.SwarmStatusIdle {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
	})

	// -------------------------------------------------------------------------
	// Regression 6 [P2]: Concurrent PATCH /api/v1/swarm-instances/{id} merges
	// fields under FOR UPDATE without clobbering sibling updates.
	// -------------------------------------------------------------------------
	t.Run("concurrent_update_swarm_instance_merges_under_lock", func(t *testing.T) {
		inst, _, err := chStore.CreateAdHocSwarmInstance(ctx, orgID, aliceID, true, channels.CreateAdHocSwarmInput{
			Label:        "Initial Label",
			Instructions: "Initial Instructions",
			MachinePool:  "initial-pool",
			Participants: []channels.AddSwarmPeerInput{{Handle: "solo", Label: "Solo"}},
		})
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		errs := make(chan error, 3)
		startGate := make(chan struct{})
		patches := []channels.UpdateSwarmInstanceInput{
			{Label: strPtr("Concurrent Label")},
			{Instructions: strPtr("Concurrent Instructions")},
			{MachinePool: strPtr("concurrent-pool")},
		}
		for _, patch := range patches {
			p := patch
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				if _, uErr := chStore.UpdateSwarmInstance(ctx, orgID, aliceID, true, inst.ID, p); uErr != nil {
					errs <- uErr
				}
			}()
		}
		close(startGate)
		wg.Wait()
		close(errs)
		for uErr := range errs {
			t.Fatalf("concurrent UpdateSwarmInstance error: %v", uErr)
		}

		finalInst, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, true, inst.ID, channels.SwarmPeerQuery{IncludeDormant: true})
		if err != nil {
			t.Fatal(err)
		}
		if finalInst.Label != "Concurrent Label" ||
			finalInst.Instructions != "Concurrent Instructions" ||
			finalInst.MachinePool != "concurrent-pool" {
			t.Fatalf("concurrent UpdateSwarmInstance clobbered a sibling field: %+v", finalInst)
		}
	})

	// -------------------------------------------------------------------------
	// Regression 7 [P2]: Edited peer brief is delivered on subsequent turns
	// (when initial == false).
	// -------------------------------------------------------------------------
	t.Run("edited_peer_brief_delivered_on_subsequent_turn", func(t *testing.T) {
		runner := &recordingSwarmRunner{}
		disp := channels.NewAgentDispatcher(chStore, nil, runner, nil)

		inst, shouldDispatch, err := chStore.CreateAdHocSwarmInstance(ctx, orgID, aliceID, true, channels.CreateAdHocSwarmInput{
			Label:   "Brief Update Swarm",
			Message: "Start turn 1",
			Participants: []channels.AddSwarmPeerInput{
				{Handle: "reviewer", Label: "Reviewer", Brief: "Initial brief v1."},
			},
		})
		if err != nil || !shouldDispatch {
			t.Fatalf("CreateAdHocSwarmInstance: err=%v shouldDispatch=%v", err, shouldDispatch)
		}
		peerID := inst.Peers[0].ID
		disp.RunPendingPeers(orgID, inst.ID)
		waitForCount(t, runner, 1)
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			cur, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, true, inst.ID, channels.SwarmPeerQuery{IncludeDormant: true})
			if err == nil && len(cur.Peers) == 1 && cur.Peers[0].Status == channels.SwarmStatusIdle {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		// Edit brief after Turn 1 completes.
		newBrief := "Focus exclusively on TLS certificate validation."
		if _, _, err := chStore.UpdateSwarmPeer(ctx, orgID, aliceID, true, inst.ID, peerID, channels.UpdateSwarmPeerInput{
			Brief: &newBrief,
		}); err != nil {
			t.Fatalf("UpdateSwarmPeer brief: %v", err)
		}

		// Trigger Turn 2 and confirm Turn 2 prompt carries the newly edited brief.
		if _, err := chStore.PostHumanSwarmMessage(ctx, orgID, aliceID, true, inst.ID, "@reviewer please proceed", "", ""); err != nil {
			t.Fatalf("PostHumanSwarmMessage: %v", err)
		}
		disp.RunPendingPeers(orgID, inst.ID)
		waitForCount(t, runner, 2)
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			cur, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, true, inst.ID, channels.SwarmPeerQuery{IncludeDormant: true})
			if err == nil && len(cur.Peers) == 1 && cur.Peers[0].Status == channels.SwarmStatusIdle {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		turn2Prompt := runner.snapshot()[1].Prompt
		if !strings.Contains(turn2Prompt, newBrief) {
			t.Fatalf("expected Turn 2 prompt to contain edited brief %q, got:\n%s", newBrief, turn2Prompt)
		}
	})

	t.Run("round2_dm_rename_empty_overrides_cow_model_override_and_brief", func(t *testing.T) {
		// 1. Explicit empty overrides on JSON-decoded AddSwarmPeerInput clear cloned source fields.
		srcProf, err := rtStore.UpsertProfile(ctx, runtime.ProfileRow{
			OrgID:        orgID,
			Slug:         "src-template-clear",
			Label:        "Source Clear",
			HarnessID:    generalHarnessID,
			ModelRoute:   "gpt-source",
			SystemPrompt: "Original source instructions",
			MachinePool:  "pool-src",
			Description:  "Source summary",
		})
		if err != nil {
			t.Fatalf("UpsertProfile: %v", err)
		}
		rawReq := `{"profile_id":"` + srcProf.ID + `","handle":"cleared","label":"Cleared Peer","system_prompt":"","model_route":"","machine_pool":"","role_summary":""}`
		var clearPeerIn channels.AddSwarmPeerInput
		if err := json.Unmarshal([]byte(rawReq), &clearPeerIn); err != nil {
			t.Fatalf("unmarshal AddSwarmPeerInput: %v", err)
		}
		personalTrue := true
		inst, _, err := chStore.CreateAdHocSwarmInstance(ctx, orgID, aliceID, true, channels.CreateAdHocSwarmInput{
			Personal:     &personalTrue,
			Label:        "Round2 Swarm",
			Participants: []channels.AddSwarmPeerInput{clearPeerIn, {Handle: "other", Label: "Other"}},
		})
		if err != nil {
			t.Fatalf("CreateAdHocSwarmInstance: %v", err)
		}
		var clearedPeer, otherPeer channels.SwarmPeer
		for _, p := range inst.Peers {
			if p.Handle == "cleared" {
				clearedPeer = p
			} else {
				otherPeer = p
			}
		}
		if clearedPeer.SystemPrompt != "" || clearedPeer.ModelRoute != "" || clearedPeer.MachinePool != "" || clearedPeer.RoleSummary != "" {
			t.Fatalf("expected explicit empty overrides to clear cloned fields, got prompt=%q model=%q pool=%q summary=%q",
				clearedPeer.SystemPrompt, clearedPeer.ModelRoute, clearedPeer.MachinePool, clearedPeer.RoleSummary)
		}

		subExec := func(sql string, args ...any) {
			t.Helper()
			if _, err := pool.Exec(ctx, sql, args...); err != nil {
				t.Fatalf("%s: %v", sql, err)
			}
		}

		// 2. Rename peer preserves DM access and prevents new peer with old handle from reading old DMs.
		chatCleared := crypto.UUIDv7()
		chatOther := crypto.UUIDv7()
		subExec(`INSERT INTO chats (id, org_id, user_id, title, internal, profile_id) VALUES ($1,$2,$3,'c1',true,$4)`, chatCleared, orgID, aliceID, clearedPeer.ProfileID)
		subExec(`INSERT INTO chats (id, org_id, user_id, title, internal, profile_id) VALUES ($1,$2,$3,'c2',true,$4)`, chatOther, orgID, aliceID, otherPeer.ProfileID)
		subExec(`UPDATE swarm_peers SET chat_id=$2, status='working', running=true WHERE id=$1`, clearedPeer.ID, chatCleared)
		subExec(`UPDATE swarm_peers SET chat_id=$2, status='working', running=true WHERE id=$1`, otherPeer.ID, chatOther)

		if _, _, err := chStore.PostAgentSwarmMessage(ctx, orgID, aliceID, true, chatOther, otherPeer.ProfileID, channels.SwarmPostInput{
			Body:     "Secret DM for cleared",
			ToHandle: "cleared",
		}); err != nil {
			t.Fatalf("PostAgentSwarmMessage DM: %v", err)
		}
		renamedHandle := "renamed-peer"
		if _, _, err := chStore.UpdateSwarmPeer(ctx, orgID, aliceID, true, inst.ID, clearedPeer.ID, channels.UpdateSwarmPeerInput{
			Handle: &renamedHandle,
		}); err != nil {
			t.Fatalf("UpdateSwarmPeer rename: %v", err)
		}
		postsAfterRename, err := chStore.ReadSwarmPosts(ctx, orgID, aliceID, chatCleared, clearedPeer.ProfileID, true, 0, 20)
		if err != nil {
			t.Fatalf("ReadSwarmPosts after rename: %v", err)
		}
		foundDM := false
		for _, p := range postsAfterRename {
			if p.Body == "Secret DM for cleared" && p.RecipientHandle == "renamed-peer" {
				foundDM = true
			}
		}
		if !foundDM {
			t.Fatalf("expected renamed peer to retain migrated DM, got %+v", postsAfterRename)
		}
		// Reusing old handle must not expose the previous peer's private DM.
		reusedPeer, err := chStore.AddSwarmPeer(ctx, orgID, inst.ID, channels.AddSwarmPeerInput{
			Handle: "cleared", Label: "New Cleared", CallerUserID: aliceID, CallerIsAdmin: true,
		})
		if err != nil {
			t.Fatalf("AddSwarmPeer reuse old handle: %v", err)
		}
		chatReused := crypto.UUIDv7()
		subExec(`INSERT INTO chats (id, org_id, user_id, title, internal, profile_id) VALUES ($1,$2,$3,'c3',true,$4)`, chatReused, orgID, aliceID, reusedPeer.ProfileID)
		subExec(`UPDATE swarm_peers SET chat_id=$2, status='working', running=true WHERE id=$1`, reusedPeer.ID, chatReused)
		reusedPosts, err := chStore.ReadSwarmPosts(ctx, orgID, aliceID, chatReused, reusedPeer.ProfileID, true, 0, 20)
		if err != nil {
			t.Fatalf("ReadSwarmPosts reused: %v", err)
		}
		for _, p := range reusedPosts {
			if p.Body == "Secret DM for cleared" {
				t.Fatalf("reused handle leaked previous peer DM: %+v", p)
			}
		}

		// 3. Legacy copy-on-write during an active working turn keeps running turn_command profile authorized.
		subExec(`UPDATE swarm_peers SET profile_id=$2 WHERE id=$1`, otherPeer.ID, srcProf.ID)
		subExec(`INSERT INTO turn_commands (id, org_id, user_id, chat_id, profile_id, status, payload, request) VALUES ($1,$2,$3,$4,$5,'running','{}'::jsonb,'{}'::jsonb)`,
			crypto.UUIDv7(), orgID, aliceID, chatOther, srcProf.ID)
		updatedPrompt := "Live COW prompt update"
		if _, _, err := chStore.UpdateSwarmPeer(ctx, orgID, aliceID, true, inst.ID, otherPeer.ID, channels.UpdateSwarmPeerInput{
			SystemPrompt: &updatedPrompt,
		}); err != nil {
			t.Fatalf("UpdateSwarmPeer legacy COW: %v", err)
		}
		if _, _, err := chStore.PostAgentSwarmMessage(ctx, orgID, aliceID, true, chatOther, srcProf.ID, channels.SwarmPostInput{
			Body: "In-flight turn still posts after legacy COW",
		}); err != nil {
			t.Fatalf("expected active turn using pre-COW profile_id to remain authorized: %v", err)
		}

		// 4. SaveSwarmInstanceAsTemplate snapshots effective model_override even when profile has model_route.
		subExec(`UPDATE profiles SET model_route='base-model' WHERE id=$1`, clearedPeer.ProfileID)
		subExec(`UPDATE swarm_peers SET model_override='override-model' WHERE id=$1`, clearedPeer.ID)
		savedTpl, err := chStore.SaveSwarmInstanceAsTemplate(ctx, orgID, aliceID, true, inst.ID, channels.SaveSwarmInstanceAsTemplateInput{
			Label: "Saved Override Template",
		})
		if err != nil {
			t.Fatalf("SaveSwarmInstanceAsTemplate: %v", err)
		}
		matchedOverride := false
		for _, part := range savedTpl.Participants {
			if part.Slug == "renamed-peer" && part.ModelRoute == "override-model" {
				matchedOverride = true
			}
		}
		if !matchedOverride {
			t.Fatalf("expected saved template to capture effective model_override 'override-model', got %+v", savedTpl.Participants)
		}

		// 5. Deleting a template while a legacy pre-migration peer is actively working keeps its profile alive so settlement succeeds.
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		runner := &recordingSwarmRunner{replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return channels.HeadlessRunResult{Status: "completed", FinalText: "Settled after template delete."}
		}}
		disp := channels.NewAgentDispatcher(chStore, nil, runner, nil)
		delTpl, err := chStore.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
			Personal: true,
			Slug:     "legacy-del-tpl",
			Label:    "Legacy Delete Template",
			NewParticipants: []runtime.ProfileRow{
				{Slug: "alpha", Label: "Alpha", HarnessID: generalHarnessID, ModelRoute: "m1"},
				{Slug: "beta", Label: "Beta", HarnessID: generalHarnessID, ModelRoute: "m1"},
			},
		})
		if err != nil {
			t.Fatalf("CreateAgentSwarm: %v", err)
		}
		liveInstID, err := chStore.StartDirectSwarm(ctx, orgID, aliceID, true, delTpl.ID, "Go", "")
		if err != nil {
			t.Fatalf("StartDirectSwarm: %v", err)
		}
		liveInst, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, true, liveInstID, channels.SwarmPeerQuery{IncludeDormant: true})
		if err != nil {
			t.Fatalf("GetSwarmInstance: %v", err)
		}
		// Simulate legacy pre-migration state where peer still points directly to the template-owned profile.
		legacyPeerID := liveInst.Peers[0].ID
		templateProfileID := delTpl.Participants[0].ID
		subExec(`UPDATE swarm_peers SET profile_id=$2 WHERE id=$1`, legacyPeerID, templateProfileID)
		subExec(`UPDATE swarm_peers SET pending_by=NULL WHERE instance_id=$1 AND id<>$2`, liveInst.ID, legacyPeerID)

		go disp.RunPendingPeers(orgID, liveInst.ID)
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for working legacy peer turn")
		}

		// Delete template while the legacy peer is actively working.
		if err := chStore.DeleteAgentSwarm(ctx, orgID, delTpl.ID); err != nil {
			t.Fatalf("DeleteAgentSwarm while legacy peer working: %v", err)
		}

		close(release)
		settled := false
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			cur, err := chStore.GetSwarmInstance(ctx, orgID, aliceID, true, liveInst.ID, channels.SwarmPeerQuery{IncludeDormant: true})
			if err == nil {
				for _, p := range cur.Peers {
					if p.ID == legacyPeerID && p.Status == channels.SwarmStatusIdle {
						for _, post := range cur.Posts {
							if strings.Contains(post.Body, "Settled after template delete.") {
								settled = true
							}
						}
					}
				}
			}
			if settled {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !settled {
			t.Fatal("expected working legacy peer to settle and publish reply after template deletion")
		}
	})
}
