package mcptools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/testutil"
)

func TestChannelTaskTools(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		 VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'Alice')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}

	chStore := channels.NewStore(pool)
	ch, err := chStore.Create(ctx, orgID, aliceID, "ops", "", nil)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}

	h := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
			return &mcptools.ActorIdentity{
				OrgID:  orgID,
				UserID: aliceID,
				Role:   "member",
				Email:  "alice@example.com",
				Label:  "Alice",
			}, nil
		}),
	}).WithChannelTasks(chStore)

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

	// 1. tools/list includes all four channel task tools.
	listResp := callRPC("tools/list", nil)
	resObj := listResp["result"].(map[string]any)
	toolsArr := resObj["tools"].([]any)
	found := map[string]bool{}
	for _, item := range toolsArr {
		name := item.(map[string]any)["name"].(string)
		found[name] = true
	}
	for _, want := range []string{"channel_tasks_list", "channel_task_create", "channel_task_claim", "channel_task_update"} {
		if !found[want] {
			t.Fatalf("expected tool %q in tools/list", want)
		}
	}

	// 2. channel_task_create
	createResp := callRPC("tools/call", map[string]any{
		"name": "channel_task_create",
		"arguments": map[string]any{
			"channel_id":  ch.ID,
			"title":       "Verify backups",
			"description": "Check nightly snapshots",
		},
	})
	createRes := createResp["result"].(map[string]any)
	if createRes["isError"].(bool) {
		t.Fatalf("channel_task_create error: %+v", createRes)
	}
	createdTask := createRes["structuredContent"].(map[string]any)
	taskID := createdTask["id"].(string)
	taskKey, _ := createdTask["task_key"].(string)
	if taskKey != "OPS-1" {
		t.Fatalf("expected task_key=OPS-1, got %+v", createdTask)
	}
	if int(createdTask["task_number"].(float64)) != 1 {
		t.Fatalf("expected task_number=1, got %+v", createdTask)
	}

	// 3. channel_task_claim (using task_key instead of UUID)
	claimResp := callRPC("tools/call", map[string]any{
		"name": "channel_task_claim",
		"arguments": map[string]any{
			"channel_id": ch.ID,
			"task_id":    taskKey,
		},
	})
	claimRes := claimResp["result"].(map[string]any)
	if claimRes["isError"].(bool) {
		t.Fatalf("channel_task_claim error: %+v", claimRes)
	}
	if claimRes["structuredContent"].(map[string]any)["status"].(string) != "in_progress" {
		t.Fatalf("expected in_progress after claim: %+v", claimRes)
	}

	// 4. channel_task_update (using task_key)
	updateResp := callRPC("tools/call", map[string]any{
		"name": "channel_task_update",
		"arguments": map[string]any{
			"channel_id":             ch.ID,
			"task_id":                taskKey,
			"status":                 "done",
			"expected_claim_version": 1,
		},
	})
	updateRes := updateResp["result"].(map[string]any)
	if updateRes["isError"].(bool) {
		t.Fatalf("channel_task_update error: %+v", updateRes)
	}
	if updateRes["structuredContent"].(map[string]any)["status"].(string) != "done" {
		t.Fatalf("expected done after update: %+v", updateRes)
	}

	// 4b. task_comment_post (using task_key)
	commentResp := callRPC("tools/call", map[string]any{
		"name": "task_comment_post",
		"arguments": map[string]any{
			"task_id": taskKey,
			"body":    "Verified [OPS-1 Verify backups](/task/" + taskID + ")",
		},
	})
	if commentResp["result"].(map[string]any)["isError"].(bool) {
		t.Fatalf("task_comment_post by task_key error: %+v", commentResp)
	}

	// 5. channel_tasks_list
	tasksResp := callRPC("tools/call", map[string]any{
		"name":      "channel_tasks_list",
		"arguments": map[string]any{"channel_id": ch.ID},
	})
	tasksRes := tasksResp["result"].(map[string]any)
	if tasksRes["isError"].(bool) {
		t.Fatalf("channel_tasks_list error: %+v", tasksRes)
	}
	listed := tasksRes["structuredContent"].(map[string]any)["tasks"].([]any)
	if len(listed) != 1 {
		t.Fatalf("expected 1 task in list, got %d", len(listed))
	}

	// 6. Standalone & project-linked tasks without channel_id
	projectID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, visibility) VALUES ($1, $2, $3, 'Ops Project', 'private')`,
		projectID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	projCreateResp := callRPC("tools/call", map[string]any{
		"name": "channel_task_create",
		"arguments": map[string]any{
			"project_id": projectID,
			"title":      "Audit project docs",
		},
	})
	projCreateRes := projCreateResp["result"].(map[string]any)
	if projCreateRes["isError"].(bool) {
		t.Fatalf("channel_task_create (project) error: %+v", projCreateRes)
	}
	projTask := projCreateRes["structuredContent"].(map[string]any)
	projTaskID := projTask["id"].(string)
	if projTask["project_id"].(string) != projectID {
		t.Fatalf("expected project_id=%s, got %+v", projectID, projTask)
	}

	// Claim without channel_id
	projClaimResp := callRPC("tools/call", map[string]any{
		"name": "channel_task_claim",
		"arguments": map[string]any{
			"task_id": projTaskID,
		},
	})
	if projClaimResp["result"].(map[string]any)["isError"].(bool) {
		t.Fatalf("channel_task_claim (no channel_id) error: %+v", projClaimResp)
	}

	// Update without channel_id
	projUpdateResp := callRPC("tools/call", map[string]any{
		"name": "channel_task_update",
		"arguments": map[string]any{
			"task_id": projTaskID,
			"status":  "needs_review",
		},
	})
	if projUpdateResp["result"].(map[string]any)["isError"].(bool) {
		t.Fatalf("channel_task_update (no channel_id) error: %+v", projUpdateResp)
	}

	// List all visible tasks (no channel_id) -> 2 tasks
	allResp := callRPC("tools/call", map[string]any{
		"name":      "channel_tasks_list",
		"arguments": map[string]any{},
	})
	allRes := allResp["result"].(map[string]any)
	if allRes["isError"].(bool) {
		t.Fatalf("channel_tasks_list (all) error: %+v", allRes)
	}
	allTasks := allRes["structuredContent"].(map[string]any)["tasks"].([]any)
	if len(allTasks) != 2 {
		t.Fatalf("expected 2 total visible tasks, got %d", len(allTasks))
	}

	// List filtered by project_id + needs_review -> 1 task
	projListResp := callRPC("tools/call", map[string]any{
		"name": "channel_tasks_list",
		"arguments": map[string]any{
			"project_id":   projectID,
			"needs_review": true,
		},
	})
	projListRes := projListResp["result"].(map[string]any)
	if projListRes["isError"].(bool) {
		t.Fatalf("channel_tasks_list (project) error: %+v", projListRes)
	}
	projTasks := projListRes["structuredContent"].(map[string]any)["tasks"].([]any)
	if len(projTasks) != 1 {
		t.Fatalf("expected 1 project needs_review task, got %d", len(projTasks))
	}
}

func TestListBoardsAndBoardAwareTaskCreate(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	coordProfileID := crypto.UUIDv7()
	leadProfileID := crypto.UUIDv7()
	workerProfileID := crypto.UUIDv7()
	otherProfileID := crypto.UUIDv7()

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		 VALUES ($1, $2, 'alice@example.com', 'hash', 'admin', 'Alice')`,
		aliceID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		 VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`,
		harnessID, orgID,
	); err != nil {
		t.Fatalf("insert harness: %v", err)
	}
	for _, p := range []struct {
		id, slug, label string
	}{
		{coordProfileID, "coordinator", "Coordinator"},
		{leadProfileID, "research-lead", "Research Lead"},
		{workerProfileID, "research-worker", "Research Worker"},
		{otherProfileID, "unaffiliated", "Unaffiliated Agent"},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO profiles (id, org_id, slug, label, description, harness_id, model_route)
			 VALUES ($1, $2, $3, $4, '', $5, 'default')`,
			p.id, orgID, p.slug, p.label, harnessID,
		); err != nil {
			t.Fatalf("insert profile %s: %v", p.slug, err)
		}
	}

	chStore := channels.NewStore(pool)
	swarm, err := chStore.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:                  "research-swarm",
		Label:                 "Research Swarm",
		Description:           "Deep technical research",
		LeadProfileID:         &leadProfileID,
		ParticipantProfileIDs: []string{workerProfileID},
	})
	if err != nil {
		t.Fatalf("create swarm: %v", err)
	}

	resBoard, err := chStore.CreateBoard(ctx, orgID, aliceID, channels.CreateBoardInput{
		BoardKey:         "RES",
		Name:             "Research",
		Description:      "Research investigations",
		MemberProfileIDs: []string{coordProfileID},
		MemberSwarmIDs:   []string{swarm.ID},
	})
	if err != nil {
		t.Fatalf("create RES board: %v", err)
	}
	_, err = chStore.CreateBoard(ctx, orgID, aliceID, channels.CreateBoardInput{
		BoardKey:    "OPS",
		Name:        "Operations",
		Description: "Ops runbooks",
	})
	if err != nil {
		t.Fatalf("create OPS board: %v", err)
	}

	ch, err := chStore.Create(ctx, orgID, aliceID, "general", "", nil)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	srcMsg, _, err := chStore.PostMessage(ctx, orgID, aliceID, true, ch.ID, "Please investigate latency", "", "", nil)
	if err != nil {
		t.Fatalf("post source message: %v", err)
	}

	activeActor := &mcptools.ActorIdentity{
		OrgID:        orgID,
		UserID:       aliceID,
		ProfileID:    coordProfileID,
		ProfileLabel: "Coordinator",
		Role:         "admin",
		Email:        "alice@example.com",
		Label:        "Alice",
	}

	h := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
			return activeActor, nil
		}),
	}).WithChannelTasks(chStore)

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

	// 1. tools/list includes list_boards.
	listResp := callRPC("tools/list", nil)
	toolsArr := listResp["result"].(map[string]any)["tools"].([]any)
	hasListBoards := false
	for _, item := range toolsArr {
		if item.(map[string]any)["name"].(string) == "list_boards" {
			hasListBoards = true
			break
		}
	}
	if !hasListBoards {
		t.Fatalf("expected list_boards in tools/list")
	}

	// 2. list_boards (default all=false) returns only boards where Coordinator participates.
	boardsResp := callRPC("tools/call", map[string]any{
		"name":      "list_boards",
		"arguments": map[string]any{},
	})
	boardsRes := boardsResp["result"].(map[string]any)
	if boardsRes["isError"].(bool) {
		t.Fatalf("list_boards error: %+v", boardsRes)
	}
	boards := boardsRes["structuredContent"].(map[string]any)["boards"].([]any)
	if len(boards) != 1 {
		t.Fatalf("expected 1 participating board, got %d: %+v", len(boards), boards)
	}
	b0 := boards[0].(map[string]any)
	if b0["board_key"].(string) != "RES" || b0["id"].(string) != resBoard.ID {
		t.Fatalf("unexpected board: %+v", b0)
	}
	memberProfiles := b0["member_profiles"].([]any)
	if len(memberProfiles) != 1 || memberProfiles[0].(map[string]any)["slug"].(string) != "coordinator" {
		t.Fatalf("unexpected member_profiles: %+v", memberProfiles)
	}
	memberSwarms := b0["member_swarms"].([]any)
	if len(memberSwarms) != 1 {
		t.Fatalf("expected 1 member swarm, got %+v", memberSwarms)
	}
	sw0 := memberSwarms[0].(map[string]any)
	if sw0["slug"].(string) != "research-swarm" || sw0["lead_label"].(string) != "Research Lead" || int(sw0["participant_count"].(float64)) != 1 {
		t.Fatalf("unexpected member_swarm summary: %+v", sw0)
	}

	// 3. list_boards with all=true returns all org boards.
	allBoardsResp := callRPC("tools/call", map[string]any{
		"name":      "list_boards",
		"arguments": map[string]any{"all": true},
	})
	allBoards := allBoardsResp["result"].(map[string]any)["structuredContent"].(map[string]any)["boards"].([]any)
	if len(allBoards) != 2 {
		t.Fatalf("expected 2 org boards with all=true, got %d", len(allBoards))
	}

	// 4. list_boards for a profile not listed on any board falls back to all org boards.
	activeActor = &mcptools.ActorIdentity{
		OrgID:        orgID,
		UserID:       aliceID,
		ProfileID:    otherProfileID,
		ProfileLabel: "Unaffiliated Agent",
		Role:         "admin",
	}
	fallbackResp := callRPC("tools/call", map[string]any{
		"name":      "list_boards",
		"arguments": map[string]any{},
	})
	fallbackBoards := fallbackResp["result"].(map[string]any)["structuredContent"].(map[string]any)["boards"].([]any)
	if len(fallbackBoards) != 2 {
		t.Fatalf("expected fallback to all 2 org boards for unaffiliated profile, got %d", len(fallbackBoards))
	}

	// 5. channel_task_create with board_key ("res" case-insensitive), source_channel_id, source_message_id,
	//    and automatic coordinator_profile_id from actor.ProfileID.
	activeActor = &mcptools.ActorIdentity{
		OrgID:        orgID,
		UserID:       aliceID,
		ProfileID:    coordProfileID,
		ProfileLabel: "Coordinator",
		Role:         "admin",
	}
	createResp := callRPC("tools/call", map[string]any{
		"name": "channel_task_create",
		"arguments": map[string]any{
			"board_id":          "res",
			"source_channel_id": ch.ID,
			"source_message_id": srcMsg.ID,
			"title":             "Investigate API latency",
			"description":       "Profile p99 tail latency",
		},
	})
	createRes := createResp["result"].(map[string]any)
	if createRes["isError"].(bool) {
		t.Fatalf("channel_task_create with board_key error: %+v", createRes)
	}
	task := createRes["structuredContent"].(map[string]any)
	if task["board_id"].(string) != resBoard.ID {
		t.Fatalf("expected board_id=%s, got %+v", resBoard.ID, task["board_id"])
	}
	if task["task_key"].(string) != "RES-1" {
		t.Fatalf("expected task_key=RES-1, got %+v", task["task_key"])
	}
	if task["coordinator_profile_id"].(string) != coordProfileID {
		t.Fatalf("expected coordinator_profile_id=%s, got %+v", coordProfileID, task["coordinator_profile_id"])
	}
	if task["source_channel_id"].(string) != ch.ID {
		t.Fatalf("expected source_channel_id=%s, got %+v", ch.ID, task["source_channel_id"])
	}
	if task["source_message_id"].(string) != srcMsg.ID {
		t.Fatalf("expected source_message_id=%s, got %+v", srcMsg.ID, task["source_message_id"])
	}

	// 6. channel_tasks_list filters by board_id (UUID or board_key) and rejects unknown board_id.
	listByKeyResp := callRPC("tools/call", map[string]any{
		"name":      "channel_tasks_list",
		"arguments": map[string]any{"board_id": "RES"},
	})
	listByKeyRes := listByKeyResp["result"].(map[string]any)
	if listByKeyRes["isError"].(bool) {
		t.Fatalf("channel_tasks_list(board_id=RES) error: %+v", listByKeyRes)
	}
	listedTasks := listByKeyRes["structuredContent"].(map[string]any)["tasks"].([]any)
	if len(listedTasks) != 1 || listedTasks[0].(map[string]any)["id"].(string) != task["id"].(string) {
		t.Fatalf("expected 1 task on board RES, got %+v", listedTasks)
	}

	listBadBoardResp := callRPC("tools/call", map[string]any{
		"name":      "channel_tasks_list",
		"arguments": map[string]any{"board_id": "NONEXISTENT_BOARD"},
	})
	if !listBadBoardResp["result"].(map[string]any)["isError"].(bool) {
		t.Fatalf("expected error for invalid board_id on channel_tasks_list")
	}

	// 7. channel_task_create accepts legacy alias assignee_swarm_id when assignee_id is omitted.
	aliasResp := callRPC("tools/call", map[string]any{
		"name": "channel_task_create",
		"arguments": map[string]any{
			"board_id":          resBoard.ID,
			"title":             "Swarm alias task",
			"assignee_type":     "swarm",
			"assignee_swarm_id": "research-swarm",
		},
	})
	aliasRes := aliasResp["result"].(map[string]any)
	if aliasRes["isError"].(bool) {
		t.Fatalf("channel_task_create with assignee_swarm_id alias failed: %+v", aliasRes)
	}
	aliasTask := aliasRes["structuredContent"].(map[string]any)
	if aliasTask["assignee_type"].(string) != "swarm" || aliasTask["assignee_id"].(string) == "" {
		t.Fatalf("expected swarm assignee resolved via assignee_swarm_id alias, got %+v", aliasTask)
	}
}

func TestChannelPostMessageRecordsMentionsAndTaskCommentResolvesSwarmMember(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	worker1ChatID := crypto.UUIDv7()
	worker2ChatID := crypto.UUIDv7()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, []any{orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'alice@example.com', 'hash', 'admin', 'Alice')`, []any{aliceID, orgID}},
		{`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, []any{harnessID, orgID}},
		{`INSERT INTO profiles (id, org_id, slug, label, description, harness_id, model_route) VALUES ($1, $2, 'worker', 'Worker', '', $3, 'default')`, []any{profileID, orgID, harnessID}},
		{`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $3, $4, 'worker-1', true), ($2, $3, $4, 'worker-2', true)`, []any{worker1ChatID, worker2ChatID, orgID, aliceID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %q: %v", q.sql, err)
		}
	}

	chStore := channels.NewStore(pool)
	ch, err := chStore.Create(ctx, orgID, aliceID, "ops", "", nil)
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	task, err := chStore.CreateTask(ctx, orgID, aliceID, true, ch.ID, channels.CreateTaskInput{Title: "Verify MCP paths"})
	if err != nil {
		t.Fatalf("create task: %v", err)
	}
	w1, err := chStore.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "worker-1",
		Role:      channels.SwarmRoleWorker,
		ChatID:    worker1ChatID,
	})
	if err != nil {
		t.Fatalf("add worker-1: %v", err)
	}
	w2, err := chStore.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "worker-2",
		Role:      channels.SwarmRoleWorker,
		ChatID:    worker2ChatID,
	})
	if err != nil {
		t.Fatalf("add worker-2: %v", err)
	}

	actor := &mcptools.ActorIdentity{
		OrgID:        orgID,
		UserID:       aliceID,
		ChatID:       worker1ChatID,
		ProfileID:    profileID,
		ProfileLabel: "Worker",
		Role:         "admin",
		Email:        "alice@example.com",
		Label:        "Alice",
	}
	h := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
			return actor, nil
		}),
	}).WithChannelTasks(chStore).WithTaskSwarm(chStore, nil)

	callRPC := func(name string, args map[string]any) map[string]any {
		t.Helper()
		payload := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/guild-tools", bytes.NewReader(raw))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		var out map[string]any
		if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode RPC %s: %v", name, err)
		}
		res := out["result"].(map[string]any)
		if res["isError"].(bool) {
			t.Fatalf("RPC %s error: %+v", name, res)
		}
		return res["structuredContent"].(map[string]any)
	}

	// 1. channel_post_message records @Alice mention in channel_mentions.
	callRPC("channel_post_message", map[string]any{
		"channel_id": ch.ID,
		"body":       "Hey @Alice, build is green.",
	})
	mentions, err := chStore.ListUnreadMentions(ctx, orgID, aliceID)
	if err != nil {
		t.Fatalf("ListUnreadMentions: %v", err)
	}
	if len(mentions) != 1 {
		t.Fatalf("expected 1 unread mention for Alice after MCP channel_post_message, got %d", len(mentions))
	}

	// 2. task_comment_post from worker-1's chat attributes sender_member_id=w1.ID,
	// so HasAgentCommentSince is true for w1 and false for sibling w2 sharing profileID!
	commentObj := callRPC("task_comment_post", map[string]any{
		"task_id": task.ID,
		"body":    "Worker 1 completed slice A.",
	})
	if gotMemberID, _ := commentObj["sender_member_id"].(string); gotMemberID != w1.ID {
		t.Fatalf("expected sender_member_id=%s, got %q (%+v)", w1.ID, gotMemberID, commentObj)
	}
	if !chStore.HasAgentCommentSince(ctx, orgID, task.ID, profileID, w1.ID, task.CreatedAt) {
		t.Fatalf("expected HasAgentCommentSince true for worker-1")
	}
	if chStore.HasAgentCommentSince(ctx, orgID, task.ID, profileID, w2.ID, task.CreatedAt) {
		t.Fatalf("expected HasAgentCommentSince false for sibling worker-2 sharing profileID")
	}

	// 3. A legacy/non-swarm comment (sender_member_id IS NULL) from profileID still matches HasAgentCommentSince.
	if _, err := chStore.PostAgentTaskComment(ctx, orgID, task.ID, profileID, "Worker", "Legacy unattributed comment"); err != nil {
		t.Fatalf("PostAgentTaskComment: %v", err)
	}
	if !chStore.HasAgentCommentSince(ctx, orgID, task.ID, profileID, w2.ID, task.CreatedAt) {
		t.Fatalf("expected HasAgentCommentSince true when sender_member_id IS NULL and author_profile_id matches")
	}
}

func TestChannelReadPostAndTaskCommentACLs(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgAID := crypto.UUIDv7()
	orgBID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	adminAID := crypto.UUIDv7()
	carolID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	swarmChatID := crypto.UUIDv7()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Org A'), ($2, 'Org B')`, []any{orgAID, orgBID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES
		   ($1, $5, 'alice@example.com', 'hash', 'member', 'Alice'),
		   ($2, $5, 'bob@example.com', 'hash', 'member', 'Bob'),
		   ($3, $5, 'admin@example.com', 'hash', 'admin', 'Admin A'),
		   ($4, $6, 'carol@example.com', 'hash', 'member', 'Carol')`, []any{aliceID, bobID, adminAID, carolID, orgAID, orgBID}},
		{`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, []any{harnessID, orgAID}},
		{`INSERT INTO profiles (id, org_id, slug, label, description, harness_id, model_route) VALUES ($1, $2, 'worker', 'Worker', '', $3, 'default')`, []any{profileID, orgAID, harnessID}},
		{`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'swarm-worker', true)`, []any{swarmChatID, orgAID, aliceID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %q: %v", q.sql, err)
		}
	}

	chStore := channels.NewStore(pool)
	orgCh, err := chStore.Create(ctx, orgAID, aliceID, "org-public", "", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("create orgCh: %v", err)
	}
	privCh, err := chStore.Create(ctx, orgAID, aliceID, "alice-private", "", nil)
	if err != nil {
		t.Fatalf("create privCh: %v", err)
	}
	roCh, err := chStore.Create(ctx, orgAID, aliceID, "bob-readonly", "", []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &bobID, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("create roCh: %v", err)
	}
	orgBCh, err := chStore.Create(ctx, orgBID, carolID, "orgb-secret", "", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("create orgBCh: %v", err)
	}

	// Post top-level messages + thread replies into private, org, and Org B channels.
	privRoot, _, err := chStore.PostMessage(ctx, orgAID, aliceID, false, privCh.ID, "Top-secret private note", "", "", nil)
	if err != nil {
		t.Fatalf("post privRoot: %v", err)
	}
	if _, _, err := chStore.PostMessage(ctx, orgAID, aliceID, false, privCh.ID, "Private reply", "", privRoot.ID, nil); err != nil {
		t.Fatalf("post privReply: %v", err)
	}
	orgBRoot, _, err := chStore.PostMessage(ctx, orgBID, carolID, false, orgBCh.ID, "Org B confidential message", "", "", nil)
	if err != nil {
		t.Fatalf("post orgBRoot: %v", err)
	}
	if _, _, err := chStore.PostMessage(ctx, orgBID, carolID, false, orgBCh.ID, "Org B reply", "", orgBRoot.ID, nil); err != nil {
		t.Fatalf("post orgBReply: %v", err)
	}
	if _, _, err := chStore.PostMessage(ctx, orgAID, aliceID, false, orgCh.ID, "Public update", "", "", nil); err != nil {
		t.Fatalf("post orgMsg: %v", err)
	}

	privTask, err := chStore.CreateTask(ctx, orgAID, aliceID, false, privCh.ID, channels.CreateTaskInput{Title: "Private task"})
	if err != nil {
		t.Fatalf("create privTask: %v", err)
	}
	roTask, err := chStore.CreateTask(ctx, orgAID, aliceID, false, roCh.ID, channels.CreateTaskInput{Title: "Read-only task"})
	if err != nil {
		t.Fatalf("create roTask: %v", err)
	}
	if _, err := chStore.AddSwarmMember(ctx, orgAID, privTask.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "priv-worker",
		Role:      channels.SwarmRoleWorker,
		ChatID:    swarmChatID,
	}); err != nil {
		t.Fatalf("AddSwarmMember: %v", err)
	}

	var activeActor *mcptools.ActorIdentity
	h := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
			return activeActor, nil
		}),
	}).WithChannelTasks(chStore).WithTaskSwarm(chStore, nil)

	callTool := func(actor *mcptools.ActorIdentity, name string, args map[string]any) (bool, map[string]any) {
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
		res := out["result"].(map[string]any)
		isErr, _ := res["isError"].(bool)
		sc, _ := res["structuredContent"].(map[string]any)
		return isErr, sc
	}

	aliceActor := &mcptools.ActorIdentity{OrgID: orgAID, UserID: aliceID, Role: "member", Email: "alice@example.com"}
	bobActor := &mcptools.ActorIdentity{OrgID: orgAID, UserID: bobID, Role: "member", Email: "bob@example.com"}
	adminActor := &mcptools.ActorIdentity{OrgID: orgAID, UserID: adminAID, Role: "admin", Email: "admin@example.com"}
	swarmWorkerActor := &mcptools.ActorIdentity{OrgID: orgAID, UserID: bobID, ChatID: swarmChatID, ProfileID: profileID, ProfileLabel: "Worker", Role: "member"}

	// 1. Cross-org channel_read_messages MUST fail (even for Org A admin) on top-level and thread replies.
	if isErr, _ := callTool(adminActor, "channel_read_messages", map[string]any{"channel_id": orgBCh.ID}); !isErr {
		t.Fatal("expected Org A admin to be denied reading Org B channel top-level messages")
	}
	if isErr, _ := callTool(adminActor, "channel_read_messages", map[string]any{"channel_id": orgBCh.ID, "parent_message_id": orgBRoot.ID}); !isErr {
		t.Fatal("expected Org A admin to be denied reading Org B thread replies")
	}
	// Store-level org scoping also blocks cross-org reads directly.
	if msgs, err := chStore.ListRecentTopLevelMessages(ctx, orgAID, orgBCh.ID, 10); err != nil || len(msgs) != 0 {
		t.Fatalf("expected 0 cross-org top-level messages from store, got len=%d err=%v", len(msgs), err)
	}
	if replies, err := chStore.ListAllThreadReplies(ctx, orgAID, orgBCh.ID, orgBRoot.ID, 10); err != nil || len(replies) != 0 {
		t.Fatalf("expected 0 cross-org thread replies from store, got len=%d err=%v", len(replies), err)
	}

	// 2. Non-member Bob MUST NOT read Alice's private channel (top-level or thread replies).
	if isErr, _ := callTool(bobActor, "channel_read_messages", map[string]any{"channel_id": privCh.ID}); !isErr {
		t.Fatal("expected Bob to be denied reading Alice's private channel")
	}
	if isErr, _ := callTool(bobActor, "channel_read_messages", map[string]any{"channel_id": privCh.ID, "parent_message_id": privRoot.ID}); !isErr {
		t.Fatal("expected Bob to be denied reading Alice's private channel replies")
	}
	// Owner Alice CAN read her private channel, and Bob CAN read org-visible channel.
	if isErr, sc := callTool(aliceActor, "channel_read_messages", map[string]any{"channel_id": privCh.ID}); isErr || len(sc["messages"].([]any)) != 1 {
		t.Fatalf("expected Alice to read private channel, isErr=%v sc=%+v", isErr, sc)
	}
	if isErr, sc := callTool(bobActor, "channel_read_messages", map[string]any{"channel_id": orgCh.ID}); isErr || len(sc["messages"].([]any)) != 1 {
		t.Fatalf("expected Bob to read org channel, isErr=%v sc=%+v", isErr, sc)
	}

	// 3. channel_post_message rejects private channel, read-only channel, and cross-org channel for Bob.
	if isErr, _ := callTool(bobActor, "channel_post_message", map[string]any{"channel_id": privCh.ID, "body": "intrusion"}); !isErr {
		t.Fatal("expected Bob to be denied posting to Alice's private channel")
	}
	if isErr, _ := callTool(bobActor, "channel_post_message", map[string]any{"channel_id": roCh.ID, "body": "ro intrusion"}); !isErr {
		t.Fatal("expected Bob to be denied posting to read-only channel")
	}
	if isErr, _ := callTool(adminActor, "channel_post_message", map[string]any{"channel_id": orgBCh.ID, "body": "cross-org"}); !isErr {
		t.Fatal("expected Org A admin to be denied posting to Org B channel")
	}
	if isErr, _ := callTool(aliceActor, "channel_post_message", map[string]any{"channel_id": privCh.ID, "body": "owner post"}); isErr {
		t.Fatal("expected Alice to post to her private channel")
	}
	if isErr, _ := callTool(bobActor, "channel_post_message", map[string]any{"channel_id": orgCh.ID, "body": "org post"}); isErr {
		t.Fatal("expected Bob to post to org channel")
	}

	// 4. task_comment_post enforces task read + write ACLs, while allowing active swarm members on that task.
	if isErr, _ := callTool(bobActor, "task_comment_post", map[string]any{"task_id": privTask.ID, "body": "unauth comment"}); !isErr {
		t.Fatal("expected Bob to be denied commenting on private channel task")
	}
	if isErr, _ := callTool(bobActor, "task_comment_post", map[string]any{"task_id": roTask.ID, "body": "ro comment"}); !isErr {
		t.Fatal("expected Bob to be denied commenting on read-only channel task")
	}
	if isErr, _ := callTool(aliceActor, "task_comment_post", map[string]any{"task_id": privTask.ID, "body": "owner comment"}); isErr {
		t.Fatal("expected Alice to comment on her private channel task")
	}
	if isErr, _ := callTool(swarmWorkerActor, "task_comment_post", map[string]any{"task_id": privTask.ID, "body": "swarm worker update"}); isErr {
		t.Fatal("expected active swarm member on privTask to post comment")
	}
}
