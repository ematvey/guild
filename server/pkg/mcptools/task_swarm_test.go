package mcptools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/testutil"
	"strings"
)

type spySwarmDispatcher struct {
	mu         sync.Mutex
	dispatched []channels.SwarmDispatchEvent
	wokenMsgs  []channels.TaskComment
}

func (s *spySwarmDispatcher) DispatchSwarmMember(_ context.Context, ev channels.SwarmDispatchEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatched = append(s.dispatched, ev)
}

func (s *spySwarmDispatcher) WakeSwarmPeersForMessage(_ context.Context, _, _, _ string, _ bool, msg channels.TaskComment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.wokenMsgs = append(s.wokenMsgs, msg)
}

func TestTaskSwarmMCPTools(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'Alice')`, aliceID, orgID)
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		VALUES ($1, $2, 'pi', 'Pi', 'guild.example.com/pi:latest')`, harnessID, orgID)
	mustExec(`INSERT INTO profiles (id, org_id, slug, label, harness_id, runtime_kind, external_harness)
		VALUES ($1, $2, 'pi-worker', 'Pi Worker', $3, 'external_harness', 'pi')`, profileID, orgID, harnessID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'Lead Thread')`, chatID, orgID, aliceID)

	chStore := channels.NewStore(pool)
	ch, err := chStore.Create(ctx, orgID, aliceID, "swarm-room", "", nil)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	task, err := chStore.CreateTask(ctx, orgID, aliceID, false, ch.ID, channels.CreateTaskInput{
		Title:  "Run real Pi swarm",
		Status: "in_progress",
	})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, err := chStore.EnsureIndividual(ctx, orgID, task.ID, profileID, chatID); err != nil {
		t.Fatalf("EnsureIndividual: %v", err)
	}

	actorChat := chatID
	spy := &spySwarmDispatcher{}
	h := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
			return &mcptools.ActorIdentity{
				OrgID:        orgID,
				UserID:       aliceID,
				ChatID:       actorChat,
				ProfileID:    profileID,
				ProfileLabel: "Pi Worker",
				Role:         "member",
				Email:        "alice@example.com",
				Label:        "Alice",
			}, nil
		}),
	}).WithChannelTasks(chStore).WithTaskSwarm(chStore, spy)

	callRPC := func(method string, params any) map[string]any {
		t.Helper()
		payload := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools", bytes.NewReader(raw))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("RPC %s HTTP %d: %s", method, rr.Code, rr.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode RPC %s: %v", method, err)
		}
		return out
	}

	// 1. tools/list exposes all 5 swarm tools.
	listResp := callRPC("tools/list", nil)
	found := map[string]bool{}
	for _, item := range listResp["result"].(map[string]any)["tools"].([]any) {
		found[item.(map[string]any)["name"].(string)] = true
	}
	for _, want := range []string{"task_swarm_assignment", "task_swarm_roster", "task_swarm_spawn_worker", "task_swarm_post", "task_swarm_read", "task_swarm_set_status"} {
		if !found[want] {
			t.Fatalf("missing tool %q in tools/list", want)
		}
	}

	// 2. Spawn worker via MCP tool.
	spawnResp := callRPC("tools/call", map[string]any{
		"name": "task_swarm_spawn_worker",
		"arguments": map[string]any{
			"task_id":       task.ID,
			"profile_slug":  "pi-worker",
			"handle":        "pi-alpha",
			"brief":         "Analyze kernel latency",
			"output_schema": map[string]any{"type": "object"},
		},
	})
	if spawnResp["result"].(map[string]any)["isError"] == true {
		t.Fatalf("task_swarm_spawn_worker error: %+v", spawnResp)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		spy.mu.Lock()
		n := len(spy.dispatched)
		spy.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	spy.mu.Lock()
	if len(spy.dispatched) != 1 {
		t.Fatalf("expected 1 async dispatch, got %d", len(spy.dispatched))
	}
	spy.mu.Unlock()

	worker, err := chStore.LookupSwarmMemberByHandle(ctx, orgID, task.ID, "pi-alpha")
	if err != nil || worker == nil || worker.DelegationID == "" {
		t.Fatalf("missing worker assignment: %v", err)
	}
	workerChat := crypto.UUIDv7()
	mustExec(`INSERT INTO chats(id,org_id,user_id,title) VALUES($1,$2,$3,'Worker')`, workerChat, orgID, aliceID)
	mustExec(`UPDATE task_swarm_members SET chat_id=$1 WHERE id=$2`, workerChat, worker.ID)
	var owner, parent string
	if err := pool.QueryRow(ctx, `SELECT owner_kind,supervisor_chat_id::text FROM thread_supervision WHERE chat_id=$1`, workerChat).Scan(&owner, &parent); err != nil || owner != "task_swarm" || parent != chatID {
		t.Fatalf("invalid supervision link %s %s %v", owner, parent, err)
	}
	actorChat = workerChat
	update := map[string]any{"name": "channel_task_update", "arguments": map[string]any{"task_id": task.ID, "status": "done"}}
	if resp := callRPC("tools/call", update); resp["result"].(map[string]any)["isError"] != true {
		t.Fatal("delegated worker changed parent task")
	}
	actorChat = chatID
	native := crypto.UUIDv7()
	mustExec(`INSERT INTO subagent_runs(id,org_id,parent_chat_id,role,prompt,mode,status) VALUES($1,$2,$3,'review','check','async','running')`, native, orgID, workerChat)
	if _, err := chStore.SubmitDelegation(ctx, orgID, task.ID, worker.ID, worker.DelegationID, "premature"); err == nil {
		t.Fatal("settled over a running native child")
	}
	mustExec(`UPDATE subagent_runs SET status='completed' WHERE id=$1`, native)
	list := callRPC("tools/call", map[string]any{"name": "task_swarm_assignment", "arguments": map[string]any{"task_id": task.ID, "action": "list"}})
	if list["result"].(map[string]any)["isError"] == true {
		t.Fatal(list)
	}

	// 3. Post a peer DM to @pi-alpha via task_swarm_post and read back via task_swarm_read.
	postResp := callRPC("tools/call", map[string]any{
		"name": "task_swarm_post",
		"arguments": map[string]any{
			"task_id":   task.ID,
			"to_handle": "pi-alpha",
			"body":      "Focus on attention projection first.",
		},
	})
	if postResp["result"].(map[string]any)["isError"] == true {
		t.Fatalf("task_swarm_post error: %+v", postResp)
	}
	spy.mu.Lock()
	if len(spy.wokenMsgs) != 1 || spy.wokenMsgs[0].RecipientHandle != "pi-alpha" {
		t.Fatalf("expected peer wakeup for pi-alpha, got %+v", spy.wokenMsgs)
	}
	spy.mu.Unlock()

	for _, args := range []map[string]any{{}, {"recipients": []string{}}, {"recipients": []string{"pi-alpha", "unknown"}}, {"recipients": []string{"pi-alpha"}, "broadcast": true}, {"broadcast": true, "to_handle": "pi-alpha"}} {
		args["task_id"] = task.ID
		args["body"] = "invalid audience"
		resp := callRPC("tools/call", map[string]any{"name": "task_swarm_post", "arguments": args})
		if resp["result"].(map[string]any)["isError"] != true {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, args := range []map[string]any{{"recipients": []string{"@pi-alpha", "pi-alpha"}}, {"broadcast": true}} {
		args["task_id"] = task.ID
		args["body"] = "explicit audience"
		resp := callRPC("tools/call", map[string]any{"name": "task_swarm_post", "arguments": args})
		if resp["result"].(map[string]any)["isError"] == true {
			t.Fatal(resp)
		}
	}
	// 4. Read roster and set worker status to done.
	rosterResp := callRPC("tools/call", map[string]any{
		"name":      "task_swarm_roster",
		"arguments": map[string]any{"task_id": task.ID},
	})
	if rosterResp["result"].(map[string]any)["isError"] == true {
		t.Fatalf("task_swarm_roster error: %+v", rosterResp)
	}
	statusResp := callRPC("tools/call", map[string]any{
		"name":      "task_swarm_set_status",
		"arguments": map[string]any{"task_id": task.ID, "handle": "pi-alpha", "status": "done"},
	})
	if statusResp["result"].(map[string]any)["isError"] == true {
		t.Fatalf("task_swarm_set_status error: %+v", statusResp)
	}
	nativeChat := crypto.UUIDv7()
	mustExec(`INSERT INTO chats(id,org_id,user_id,title) VALUES($1,$2,$3,'Native child')`, nativeChat, orgID, aliceID)
	mustExec(`UPDATE subagent_runs SET child_chat_id=$1 WHERE id=$2`, nativeChat, native)
	_, _, err = runtime.NewStore(pool).ReserveSubagentRun(ctx, runtime.SubagentRunRow{OrgID: orgID, ParentChatID: nativeChat, Role: "review", Prompt: "verify", Mode: "async"}, "", 0, 0)
	if err == nil || !strings.Contains(err.Error(), "swarm supervisor is inactive") {
		t.Fatalf("native grandchild bypassed retirement: %v", err)
	}

	if resp := callRPC("tools/call", update); resp["result"].(map[string]any)["isError"] == true {
		t.Fatalf("unsupervised peer could not complete task: %v", resp)
	}

}

func TestTaskSwarmMCPToolsACL(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	secTeamID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	generalProfileID := crypto.UUIDv7()
	restrictedProfileID := crypto.UUIDv7()
	leadChatID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Swarm ACL Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES
		($1, $3, 'alice@example.com', 'hash', 'member', 'Alice'),
		($2, $3, 'bob@example.com', 'hash', 'member', 'Bob')`, aliceID, bobID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Security')`, secTeamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, secTeamID, aliceID)
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'pi', 'Pi', 'guild.example.com/pi:latest')`, harnessID, orgID)
	mustExec(`INSERT INTO profiles (id, org_id, slug, label, harness_id, allowed_teams) VALUES
		($1, $3, 'general-worker', 'General Worker', $4, '{}'),
		($2, $3, 'sec-ops', 'SecOps Worker', $4, ARRAY['Security'])`, generalProfileID, restrictedProfileID, orgID, harnessID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'lead-thread', true)`, leadChatID, orgID, aliceID)

	chStore := channels.NewStore(pool)
	privCh, err := chStore.Create(ctx, orgID, aliceID, "secret-room", "", nil)
	if err != nil {
		t.Fatalf("create privCh: %v", err)
	}
	roCh, err := chStore.Create(ctx, orgID, aliceID, "ro-room", "", []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &bobID, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("create roCh: %v", err)
	}
	pubCh, err := chStore.Create(ctx, orgID, aliceID, "public-room", "", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("create pubCh: %v", err)
	}

	privTask, err := chStore.CreateTask(ctx, orgID, aliceID, false, privCh.ID, channels.CreateTaskInput{Title: "Private swarm task", Status: "in_progress"})
	if err != nil {
		t.Fatalf("create privTask: %v", err)
	}
	roTask, err := chStore.CreateTask(ctx, orgID, aliceID, false, roCh.ID, channels.CreateTaskInput{Title: "RO swarm task", Status: "in_progress"})
	if err != nil {
		t.Fatalf("create roTask: %v", err)
	}
	pubTask, err := chStore.CreateTask(ctx, orgID, aliceID, false, pubCh.ID, channels.CreateTaskInput{Title: "Public swarm task", Status: "in_progress"})
	if err != nil {
		t.Fatalf("create pubTask: %v", err)
	}

	privLead, err := chStore.EnsureIndividual(ctx, orgID, privTask.ID, generalProfileID, leadChatID)
	if err != nil {
		t.Fatalf("EnsureIndividual privTask: %v", err)
	}
	roLead, err := chStore.EnsureIndividual(ctx, orgID, roTask.ID, generalProfileID, "")
	if err != nil {
		t.Fatalf("EnsureIndividual roTask: %v", err)
	}
	if _, err := chStore.EnsureIndividual(ctx, orgID, pubTask.ID, generalProfileID, ""); err != nil {
		t.Fatalf("EnsureIndividual pubTask: %v", err)
	}

	var activeActor *mcptools.ActorIdentity
	h := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
			return activeActor, nil
		}),
	}).WithChannelTasks(chStore).WithTaskSwarm(chStore, nil)

	callTool := func(actor *mcptools.ActorIdentity, name string, args map[string]any) bool {
		t.Helper()
		activeActor = actor
		payload := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools", bytes.NewReader(raw))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		var out map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode RPC %s: %v", name, err)
		}
		isErr, _ := out["result"].(map[string]any)["isError"].(bool)
		return isErr
	}

	aliceActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, Role: "member", Email: "alice@example.com"}
	bobActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: bobID, Role: "member", Email: "bob@example.com"}
	leadSwarmActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: bobID, ChatID: leadChatID, ProfileID: generalProfileID, Role: "member"}

	// 1. Bob (no access to privTask) is rejected on ALL 5 task_swarm_* tools.
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"task_swarm_roster", map[string]any{"task_id": privTask.ID}},
		{"task_swarm_read", map[string]any{"task_id": privTask.ID}},
		{"task_swarm_post", map[string]any{"task_id": privTask.ID, "body": "sneak"}},
		{"task_swarm_spawn_worker", map[string]any{"task_id": privTask.ID, "profile_slug": "general-worker", "brief": "sneak"}},
		{"task_swarm_set_status", map[string]any{"task_id": privTask.ID, "handle": privLead.Handle, "status": "paused"}},
	} {
		if !callTool(bobActor, tc.tool, tc.args) {
			t.Fatalf("expected Bob to be denied %s on private task", tc.tool)
		}
	}

	// 2. Bob (read-only on roTask) can read roster/messages, but cannot post, spawn, or change status.
	if callTool(bobActor, "task_swarm_roster", map[string]any{"task_id": roTask.ID}) {
		t.Fatal("expected Bob to read roster on read-only task")
	}
	if callTool(bobActor, "task_swarm_read", map[string]any{"task_id": roTask.ID}) {
		t.Fatal("expected Bob to read swarm messages on read-only task")
	}
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"task_swarm_post", map[string]any{"task_id": roTask.ID, "body": "write denied"}},
		{"task_swarm_spawn_worker", map[string]any{"task_id": roTask.ID, "profile_slug": "general-worker", "brief": "write denied"}},
		{"task_swarm_set_status", map[string]any{"task_id": roTask.ID, "handle": roLead.Handle, "status": "paused"}},
	} {
		if !callTool(bobActor, tc.tool, tc.args) {
			t.Fatalf("expected Bob to be denied write tool %s on read-only task", tc.tool)
		}
	}

	// 3. On pubTask, Bob (not in Security team) cannot spawn restricted sec-ops profile,
	//    but can spawn unrestricted general-worker.
	if !callTool(bobActor, "task_swarm_spawn_worker", map[string]any{"task_id": pubTask.ID, "profile_slug": "sec-ops", "brief": "unauthorized profile"}) {
		t.Fatal("expected Bob to be denied spawning profile restricted to Security team")
	}
	if callTool(bobActor, "task_swarm_spawn_worker", map[string]any{"task_id": pubTask.ID, "profile_slug": "general-worker", "brief": "allowed profile"}) {
		t.Fatal("expected Bob to spawn unrestricted general-worker on public task")
	}

	// 4. Alice (member of Security team and owner of privTask) succeeds on spawning sec-ops.
	if callTool(aliceActor, "task_swarm_spawn_worker", map[string]any{"task_id": privTask.ID, "profile_slug": "sec-ops", "brief": "authorized security audit"}) {
		t.Fatal("expected Alice in Security team to spawn sec-ops on privTask")
	}

	// 5. Active swarm member on privTask (identified by ChatID) succeeds on roster/read/post/status
	//    and unrestricted worker spawn, but STILL enforces CanUserAccessProfile for actor.UserID!
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"task_swarm_roster", map[string]any{"task_id": privTask.ID}},
		{"task_swarm_read", map[string]any{"task_id": privTask.ID}},
		{"task_swarm_post", map[string]any{"task_id": privTask.ID, "body": "lead update", "broadcast": true}},
		{"task_swarm_spawn_worker", map[string]any{"task_id": privTask.ID, "profile_slug": "general-worker", "brief": "dispatched by lead"}},
		{"task_swarm_set_status", map[string]any{"task_id": privTask.ID, "status": "idle"}},
	} {
		if callTool(leadSwarmActor, tc.tool, tc.args) {
			t.Fatalf("expected active swarm member to succeed on %s for privTask", tc.tool)
		}
	}
	// Bob (not in Security team) acting as a swarm member MUST still be denied spawning sec-ops.
	if !callTool(leadSwarmActor, "task_swarm_spawn_worker", map[string]any{"task_id": privTask.ID, "profile_slug": "sec-ops", "brief": "unauthorized escalation"}) {
		t.Fatal("expected swarm member running under Bob to be denied spawning Security-restricted sec-ops")
	}
	// Alice (in Security team) acting as the swarm lead succeeds spawning sec-ops.
	aliceLeadSwarmActor := &mcptools.ActorIdentity{OrgID: orgID, UserID: aliceID, ChatID: leadChatID, ProfileID: generalProfileID, Role: "member"}
	if callTool(aliceLeadSwarmActor, "task_swarm_spawn_worker", map[string]any{"task_id": privTask.ID, "profile_slug": "sec-ops", "brief": "authorized lead dispatch"}) {
		t.Fatal("expected swarm member running under Alice (Security team) to spawn sec-ops")
	}
}
