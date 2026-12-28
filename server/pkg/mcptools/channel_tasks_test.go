package mcptools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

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

	// 3. channel_task_claim
	claimResp := callRPC("tools/call", map[string]any{
		"name": "channel_task_claim",
		"arguments": map[string]any{
			"channel_id": ch.ID,
			"task_id":    taskID,
		},
	})
	claimRes := claimResp["result"].(map[string]any)
	if claimRes["isError"].(bool) {
		t.Fatalf("channel_task_claim error: %+v", claimRes)
	}
	if claimRes["structuredContent"].(map[string]any)["status"].(string) != "in_progress" {
		t.Fatalf("expected in_progress after claim: %+v", claimRes)
	}

	// 4. channel_task_update
	updateResp := callRPC("tools/call", map[string]any{
		"name": "channel_task_update",
		"arguments": map[string]any{
			"channel_id":             ch.ID,
			"task_id":                taskID,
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
