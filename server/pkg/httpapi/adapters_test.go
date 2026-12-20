package httpapi

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/libraries"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/testutil"
)

func TestAppApprovalReceiptBoundToActiveTask(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	appID := crypto.UUIDv7()
	const fnName = "move_deal"

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, kagent_agent, kagent_session_id)
		 VALUES ($1, $2, $3, 'App Approval Task Scope', 'kagent/guild-assistant', $4)`,
		chatID, orgID, userID, crypto.UUIDv7(),
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}

	rawArgs := map[string]any{
		"app_id":   appID,
		"function": fnName,
		"params": map[string]any{
			"deal_id": "deal-101",
			"stage":   "closed_won",
		},
	}
	canonicalArgs, argsHash, err := machines.ArgsHash(rawArgs)
	if err != nil {
		t.Fatalf("ArgsHash: %v", err)
	}

	insertApproval := func(callID string, approved, expired bool) {
		t.Helper()
		reqJSON, err := json.Marshal(map[string]any{
			"call_id":   callID,
			"name":      "app_call_function",
			"arguments": canonicalArgs,
			"args_hash": argsHash,
		})
		if err != nil {
			t.Fatalf("marshal approval_request: %v", err)
		}
		decJSON, err := json.Marshal(map[string]any{
			"call_id":  callID,
			"approved": approved,
			"expired":  expired,
		})
		if err != nil {
			t.Fatalf("marshal approval_decision: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_request', $3::jsonb)`,
			crypto.UUIDv7(), chatID, string(reqJSON),
		); err != nil {
			t.Fatalf("insert approval_request: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_decision', $3::jsonb)`,
			crypto.UUIDv7(), chatID, string(decJSON),
		); err != nil {
			t.Fatalf("insert approval_decision: %v", err)
		}
	}

	insertTurnCommand := func(status string, taskID *string) string {
		t.Helper()
		cmdID := crypto.UUIDv7()
		var invID *string
		if taskID != nil && *taskID != "" {
			v := "kagent:" + *taskID
			invID = &v
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, kagent_task_id)
			 VALUES ($1, $2, $3, $4, '{}'::jsonb, '{}'::jsonb, $5, $6, $7)`,
			cmdID, orgID, userID, chatID, status, invID, taskID,
		); err != nil {
			t.Fatalf("insert turn_command (%s): %v", status, err)
		}
		return cmdID
	}

	adapter := &appApprovalAdapter{pool: pool}

	// Seed an earlier cancelled Task whose approved receipt was never consumed before cancellation.
	oldTaskID := "task-old"
	insertTurnCommand("cancelled", &oldTaskID)
	insertApproval("kagent:task-old:call-1", true, false)

	// 1. With no active command on the Thread, claiming MUST fail closed.
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected ClaimAppCallApproval to fail closed when no active turn command exists")
	}

	// 2. With an active command that has no linked kagent_task_id (NULL or empty), claiming MUST fail closed.
	unlinkedCmdID := insertTurnCommand("running", nil)
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected ClaimAppCallApproval to fail closed when active command has NULL kagent_task_id")
	}
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET kagent_task_id = '' WHERE id = $1::uuid`, unlinkedCmdID); err != nil {
		t.Fatalf("set empty kagent_task_id: %v", err)
	}
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected ClaimAppCallApproval to fail closed when active command has empty kagent_task_id")
	}
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET status = 'cancelled', kagent_task_id = NULL WHERE id = $1::uuid`, unlinkedCmdID); err != nil {
		t.Fatalf("cancel unlinked command: %v", err)
	}

	// 3. Start a newer active Task (task-new). The unused approved receipt from task-old MUST NOT authorize it,
	// nor may a prefix-colliding task (task-new-2) or an expired decision for task-new authorize it.
	newTaskID := "task-new"
	newCmdID := insertTurnCommand("running", &newTaskID)
	insertApproval("kagent:task-new-2:call-prefix", true, false)
	insertApproval("kagent:task-new:call-expired", true, true)
	insertApproval("kagent:task-new:", true, false)

	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected ClaimAppCallApproval to reject unused receipts from task-old, prefix-colliding tasks, expired decisions, and empty call IDs")
	}

	// 4. An unused approved receipt matching the active Task (kagent:task-new:call-2) MUST succeed once,
	// and a second claim for the same receipt MUST fail closed (single-use).
	insertApproval("kagent:task-new:call-2", true, false)
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err != nil {
		t.Fatalf("expected ClaimAppCallApproval to claim matching active-task receipt, got err=%v", err)
	}
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected second ClaimAppCallApproval for already-claimed receipt to fail closed")
	}

	// 5. Wildcard characters in kagent_task_id must be matched literally, never as LIKE patterns.
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET status = 'completed' WHERE id = $1::uuid`, newCmdID); err != nil {
		t.Fatalf("complete newCmdID: %v", err)
	}
	wildTaskID := "task%_wild"
	insertTurnCommand("running", &wildTaskID)
	insertApproval("kagent:taskXXwild:call-spoof", true, false)
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected literal prefix match to reject LIKE-wildcard spoofed call_id")
	}
	insertApproval("kagent:task%_wild:call-exact", true, false)
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, chatID, appID, fnName, rawArgs); err != nil {
		t.Fatalf("expected literal prefix match to accept exact wildcard-containing task ID, got err=%v", err)
	}
}

func TestChatTreeUsesTypedRelationsAndLatestRoutineRunOrigin(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}
	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	deliveryID := crypto.UUIDv7()
	oldRunID := crypto.UUIDv7()
	latestRunID := crypto.UUIDv7()
	subagentID := crypto.UUIDv7()
	plainID := crypto.UUIDv7()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Chat Tree Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role)
		VALUES ($1, $2, 'alice@example.com', 'hash', 'member')`, userID, orgID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, type, internal, created_at) VALUES
		($1, $3, $4, 'Morning digest', 'user', false, now() - interval '2 hours'),
		($2, $3, $4, 'Morning digest — 2026-11-01T08:00:00.000000Z', 'routine', true, now() - interval '1 hour'),
		($5, $3, $4, 'Morning digest — 2026-11-01T09:00:00.000000Z', 'routine', true, now()),
		($6, $3, $4, 'Subagent child', 'subagent', false, now()),
		($7, $3, $4, 'Plain chat', 'user', false, now())`,
		deliveryID, oldRunID, orgID, userID, latestRunID, subagentID, plainID)
	mustExec(`UPDATE chats SET parent_chat_id = $2 WHERE id IN ($1, $3, $4)`, oldRunID, deliveryID, latestRunID, subagentID)

	providers := buildSnapshotProviders(pool, nil, BuildInfo{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	if providers.ChatTree == nil {
		t.Fatal("ChatTree provider is nil")
	}
	type link struct {
		ChatID string `json:"chat_id"`
		Title  string `json:"title"`
	}
	type tree struct {
		ChatID string `json:"chat_id"`
		Type   string `json:"type"`
		Title  string `json:"title"`
		Depth  int    `json:"depth"`
		Parent *link  `json:"parent"`
		Origin *link  `json:"origin"`
	}
	readTree := func(chatID string) tree {
		t.Helper()
		raw, err := providers.ChatTree(ctx, orgID, chatID, userID)
		if err != nil {
			t.Fatalf("ChatTree(%s): %v", chatID, err)
		}
		var got tree
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal ChatTree(%s): %v", chatID, err)
		}
		return got
	}

	delivery := readTree(deliveryID)
	if delivery.Type != "user" || delivery.Parent != nil || delivery.Depth != 0 {
		t.Fatalf("delivery tree = %+v", delivery)
	}
	if delivery.Origin == nil || delivery.Origin.ChatID != latestRunID {
		t.Fatalf("delivery origin = %+v, want latest run %s", delivery.Origin, latestRunID)
	}
	run := readTree(latestRunID)
	if run.Type != "routine" || run.Depth != 1 || run.Parent == nil || run.Parent.ChatID != deliveryID || run.Origin != nil {
		t.Fatalf("run tree = %+v", run)
	}
	oldRun := readTree(oldRunID)
	if oldRun.Type != "routine" || oldRun.Depth != 1 || oldRun.Parent == nil || oldRun.Parent.ChatID != deliveryID || oldRun.Origin != nil {
		t.Fatalf("old run tree = %+v", oldRun)
	}
	sub := readTree(subagentID)
	if sub.Type != "subagent" || sub.Depth != 1 || sub.Parent == nil || sub.Parent.ChatID != deliveryID || sub.Origin != nil {
		t.Fatalf("subagent tree = %+v", sub)
	}
	plain := readTree(plainID)
	if plain.Type != "user" || plain.Depth != 0 || plain.Parent != nil || plain.Origin != nil {
		t.Fatalf("plain tree = %+v", plain)
	}
}

func TestClaimAppCallApprovalBubbledSyncSubagent(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	otherOrgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	parentChatID := crypto.UUIDv7()
	childChatID := crypto.UUIDv7()
	otherChildChatID := crypto.UUIDv7()
	childRunID := crypto.UUIDv7()
	appID := crypto.UUIDv7()
	const fnName = "move_deal"

	for _, id := range []string{orgID, otherOrgID} {
		if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, id); err != nil {
			t.Fatalf("insert org: %v", err)
		}
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, type) VALUES
		 ($1, $4, $5, 'Parent Thread', 'user'),
		 ($2, $4, $5, 'Sync Subagent', 'subagent'),
		 ($3, $4, $5, 'Other Subagent', 'subagent')`,
		parentChatID, childChatID, otherChildChatID, orgID, userID,
	); err != nil {
		t.Fatalf("insert chats: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE chats SET parent_chat_id = $1 WHERE id IN ($2, $3)`, parentChatID, childChatID, otherChildChatID); err != nil {
		t.Fatalf("set parent_chat_id: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id)
		 VALUES ($1, $2, $3, $4, '{}'::jsonb, '{}'::jsonb, 'running', 'inv_child', $5)`,
		childRunID, orgID, userID, childChatID, childRunID,
	); err != nil {
		t.Fatalf("insert child turn_command: %v", err)
	}

	rawArgs := map[string]any{
		"app_id":   appID,
		"function": fnName,
		"params":   map[string]any{"deal_id": "deal-42", "stage": "won"},
	}
	canonicalArgs, argsHash, err := machines.ArgsHash(rawArgs)
	if err != nil {
		t.Fatalf("ArgsHash: %v", err)
	}

	insertBubbled := func(callID string, approved, expired bool, hashOverride string) {
		t.Helper()
		reqID := crypto.UUIDv7()
		reqJSON, _ := json.Marshal(map[string]any{
			"call_id":       callID,
			"name":          "app_call_function",
			"arguments":     canonicalArgs,
			"args_hash":     argsHash,
			"child_chat_id": childChatID,
		})
		decJSON, _ := json.Marshal(map[string]any{
			"call_id":  callID,
			"approved": approved,
			"expired":  expired,
		})
		if _, err := pool.Exec(ctx,
			`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_request', $3::jsonb)`,
			reqID, parentChatID, string(reqJSON),
		); err != nil {
			t.Fatalf("insert parent approval_request: %v", err)
		}
		h := argsHash
		if hashOverride != "" {
			h = hashOverride
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO dispatch_approvals (request_event_id, org_id, chat_id, runtime_run_id, tool_name, arguments_hash, approved)
			 VALUES ($1, $2, $3, $4, 'app_call_function', $5, $6)`,
			reqID, orgID, childChatID, childRunID, h, approved && !expired,
		); err != nil {
			t.Fatalf("insert dispatch_approvals: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'approval_decision', $3::jsonb)`,
			crypto.UUIDv7(), parentChatID, string(decJSON),
		); err != nil {
			t.Fatalf("insert parent approval_decision: %v", err)
		}
	}

	adapter := &appApprovalAdapter{pool: pool}

	// Denied, expired, and mismatched-hash bubbled decisions MUST fail closed.
	insertBubbled("call-denied", false, false, "")
	insertBubbled("call-expired", true, true, "")
	insertBubbled("call-bad-hash", true, false, "deadbeef")
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, childChatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected denied/expired/mismatched bubbled approval to fail closed")
	}

	// Approved bubbled decision MUST reject wrong org, wrong child chat, and wrong args,
	// then succeed ONCE for childChatID and fail closed on replay.
	insertBubbled("call-ok", true, false, "")
	if err := adapter.ClaimAppCallApproval(ctx, otherOrgID, userID, childChatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected wrong org to fail closed")
	}
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, otherChildChatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected wrong child chat to fail closed")
	}
	wrongArgs := map[string]any{"app_id": appID, "function": fnName, "params": map[string]any{"deal_id": "deal-99"}}
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, childChatID, appID, fnName, wrongArgs); err == nil {
		t.Fatal("expected wrong arguments to fail closed")
	}
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, childChatID, appID, fnName, rawArgs); err != nil {
		t.Fatalf("expected bubbled sync subagent approval claim to succeed, got %v", err)
	}
	if err := adapter.ClaimAppCallApproval(ctx, orgID, userID, childChatID, appID, fnName, rawArgs); err == nil {
		t.Fatal("expected second claim of bubbled approval to fail closed (single-use)")
	}
}

func TestGatewayEmbedderAdapter_RerankAndCompleteText(t *testing.T) {
	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()

	var gotRerankReq gateway.RerankRequest
	var gotRerankOrg, gotRerankUser, gotRerankKey string
	var gotChatBody map[string]any
	var gotChatOrg, gotChatUser, gotChatKey string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/rerank":
			gotRerankOrg = r.Header.Get("X-Guild-Org-ID")
			gotRerankUser = r.Header.Get("X-Guild-User-ID")
			gotRerankKey = r.Header.Get("X-Guild-Gateway-Key")
			if err := json.NewDecoder(r.Body).Decode(&gotRerankReq); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{"index": 0, "relevance_score": 0.25},
					{"index": 1, "relevance_score": 0.92},
				},
			})
		case "/v1/chat/completions":
			gotChatOrg = r.Header.Get("X-Guild-Org-ID")
			gotChatUser = r.Header.Get("X-Guild-User-ID")
			gotChatKey = r.Header.Get("X-Guild-Gateway-Key")
			if err := json.NewDecoder(r.Body).Decode(&gotChatBody); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{
						"message": map[string]any{
							"role":    "assistant",
							"content": "  This chunk summarizes the rollback runbook.  ",
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Nil client must fail cleanly.
	var nilAdapter *gatewayEmbedderAdapter
	if _, err := nilAdapter.Rerank(context.Background(), orgID, userID, "rerank-model", "q", []string{"a"}, 1); err == nil {
		t.Fatal("expected error from nil adapter Rerank")
	}
	if _, err := nilAdapter.CompleteText(context.Background(), orgID, userID, "helper-model", "sys", "usr", 64); err == nil {
		t.Fatal("expected error from nil adapter CompleteText")
	}

	adapter := &gatewayEmbedderAdapter{
		client: gateway.NewClient(srv.URL, "secret-gw-key", ""),
	}

	// Verify interface satisfaction and Rerank delegation.
	var reranker libraries.Reranker = adapter
	results, err := reranker.Rerank(
		context.Background(),
		orgID,
		userID,
		"bge-reranker",
		"how to rollback",
		[]string{"unrelated note", "use helm rollback guild"},
		2,
	)
	if err != nil {
		t.Fatalf("Rerank: %v", err)
	}
	if gotRerankOrg != orgID || gotRerankUser != userID || gotRerankKey != "secret-gw-key" {
		t.Fatalf("unexpected rerank headers: org=%q user=%q key=%q", gotRerankOrg, gotRerankUser, gotRerankKey)
	}
	if gotRerankReq.Model != "bge-reranker" || gotRerankReq.Query != "how to rollback" || gotRerankReq.TopN != 2 || len(gotRerankReq.Documents) != 2 {
		t.Fatalf("unexpected rerank request payload: %+v", gotRerankReq)
	}
	if len(results) != 2 || results[0].Index != 1 || math.Abs(results[0].RelevanceScore-0.92) > 1e-6 || results[1].Index != 0 {
		t.Fatalf("unexpected rerank results: %+v", results)
	}

	// Verify interface satisfaction and CompleteText delegation.
	var completer libraries.TextCompleter = adapter
	text, err := completer.CompleteText(
		context.Background(),
		orgID,
		userID,
		"context-helper",
		"Provide concise context.",
		"Chunk body text.",
		120,
	)
	if err != nil {
		t.Fatalf("CompleteText: %v", err)
	}
	if gotChatOrg != orgID || gotChatUser != userID || gotChatKey != "secret-gw-key" {
		t.Fatalf("unexpected chat headers: org=%q user=%q key=%q", gotChatOrg, gotChatUser, gotChatKey)
	}
	if gotChatBody["model"] != "context-helper" {
		t.Fatalf("unexpected chat model: %v", gotChatBody["model"])
	}
	if maxTok, ok := gotChatBody["max_tokens"].(float64); !ok || int(maxTok) != 120 {
		t.Fatalf("unexpected max_tokens: %v", gotChatBody["max_tokens"])
	}
	if text != "This chunk summarizes the rollback runbook." {
		t.Fatalf("unexpected CompleteText output: %q", text)
	}
}
