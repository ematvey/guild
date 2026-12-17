package integration_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
)

func TestThreadSearchPreservesSourceThreadIdentity(t *testing.T) {
	pool, connStr := testutil.NewTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	subEnv := newMockSubstrateEnv(t)
	defer subEnv.Close()

	t.Cleanup(db.BindBus(pool, subEnv.Bus))
	notifyHub := db.NewNotifyHub(ctx, subEnv.Bus, nil)
	defer notifyHub.Close()

	masterKey, err := crypto.MasterKeyBytes(testMasterKeyHex)
	if err != nil {
		t.Fatalf("MasterKeyBytes: %v", err)
	}
	cfg := newTestConfig(connStr, "http://127.0.0.1:8080", nil)
	cfg.MCPAllowPrivate = true

	opts := append(subEnv.AppOptions(),
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithMCPURLPolicy(mcp.URLPolicy{AllowPrivate: true}),
	)
	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: "0.9.0-test", Commit: "0123456"},
		pool,
		s3.NewMemoryStore(),
		masterKey,
		nil,
		opts...,
	)
	if err := app.Start(ctx); err != nil {
		t.Fatalf("app.Start: %v", err)
	}
	defer app.Close(context.Background())

	srv := httptest.NewServer(app)
	defer srv.Close()

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, "INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')", orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES
		 ($1, $3, 'alice@example.com', '', 'Alice', 'member'),
		 ($2, $3, 'bob@example.com', '', 'Bob', 'member')`,
		aliceID, bobID, orgID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}

	titleA := "Active Sprint"
	threadA, err := app.ThreadsStore.CreateChat(ctx, orgID, aliceID, &titleA, nil)
	if err != nil {
		t.Fatalf("create thread A: %v", err)
	}
	titleB := "Release Notes"
	threadB, err := app.ThreadsStore.CreateChat(ctx, orgID, aliceID, &titleB, nil)
	if err != nil {
		t.Fatalf("create thread B: %v", err)
	}
	titleC := "Bob Secret"
	threadC, err := app.ThreadsStore.CreateChat(ctx, orgID, bobID, &titleC, nil)
	if err != nil {
		t.Fatalf("create thread C: %v", err)
	}

	// Bind Alice's active Substrate Actor session to Thread A via actor_bindings.
	aliceActorUID := crypto.UUIDv7()
	const aliceActorName = "thread-a-actor"
	if _, err := pool.Exec(ctx,
		`INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, chat_id)
		 VALUES ($1, 'guild', $2, $3::uuid, $4::uuid, 'human', 'alice@example.com', 'member', $5::uuid)`,
		aliceActorUID, aliceActorName, orgID, aliceID, threadA.ID,
	); err != nil {
		t.Fatalf("insert actor_bindings for thread A: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE chats SET active_actor_uid = $2, active_actor_name = $3 WHERE id = $1::uuid`,
		threadA.ID, aliceActorUID, aliceActorName,
	); err != nil {
		t.Fatalf("bind thread A actor: %v", err)
	}

	const keyword = "zephyr-cutover-9412"
	fullPrefix := "FULL_PREFIX_MARKER " + strings.Repeat("planning details ", 10)
	fullSuffix := strings.Repeat(" verification steps", 10) + " FULL_SUFFIX_MARKER"
	fullThreadBText := fullPrefix + "Scheduled " + keyword + " for Friday morning." + fullSuffix

	if _, _, err := app.ThreadsStore.AppendEvent(ctx, threadA.ID, crypto.UUIDv7(), "user_message", map[string]any{
		"content": "Unrelated active sprint backlog review.",
	}); err != nil {
		t.Fatalf("append thread A event: %v", err)
	}
	if _, _, err := app.ThreadsStore.AppendEvent(ctx, threadB.ID, crypto.UUIDv7(), "user_message", map[string]any{
		"content": "Draft the upcoming release notes.",
	}); err != nil {
		t.Fatalf("append thread B user event: %v", err)
	}
	threadBMsg, _, err := app.ThreadsStore.AppendEvent(ctx, threadB.ID, crypto.UUIDv7(), "assistant_message", map[string]any{
		"blocks": []map[string]any{
			{"type": "text", "text": fullThreadBText},
		},
	})
	if err != nil {
		t.Fatalf("append thread B assistant event: %v", err)
	}
	if _, _, err := app.ThreadsStore.AppendEvent(ctx, threadC.ID, crypto.UUIDv7(), "user_message", map[string]any{
		"content": "Bob private note referencing " + keyword + " must stay hidden.",
	}); err != nil {
		t.Fatalf("append thread C event: %v", err)
	}

	endpoint := srv.URL + "/api/v1/internal/guild-tools"
	aliceJWT := subEnv.MintActorJWT(t, "guild", aliceActorName, aliceActorUID)

	extractToolText := func(t *testing.T, rpcResp map[string]any) (string, bool) {
		t.Helper()
		res, ok := rpcResp["result"].(map[string]any)
		if !ok {
			t.Fatalf("missing result in MCP response: %v", rpcResp)
		}
		isErr, _ := res["isError"].(bool)
		content, ok := res["content"].([]any)
		if !ok || len(content) == 0 {
			t.Fatalf("missing content in MCP result: %v", res)
		}
		first, _ := content[0].(map[string]any)
		text, _ := first["text"].(string)
		return text, isErr
	}

	// 1. Alice's Actor (bound to Thread A) searches for the keyword.
	// It must find Thread B's hit with source chat_id & chat_title, and exclude Bob's Thread C.
	searchRPC := callMCPJSONRPC(t, endpoint, aliceJWT, "tools/call", map[string]any{
		"name":      "thread_search",
		"arguments": map[string]any{"query": keyword},
	})
	searchText, searchIsErr := extractToolText(t, searchRPC)
	if searchIsErr {
		t.Fatalf("thread_search returned error: %s", searchText)
	}
	var searchOut struct {
		Events []mcptools.HistoryEvent `json:"events"`
	}
	if err := json.Unmarshal([]byte(searchText), &searchOut); err != nil {
		t.Fatalf("decode thread_search output: %v (%s)", err, searchText)
	}
	if len(searchOut.Events) != 1 {
		t.Fatalf("expected exactly 1 search hit (Thread B only, excluding Bob's Thread C), got %d: %s", len(searchOut.Events), searchText)
	}
	hit := searchOut.Events[0]
	if hit.ChatID != threadB.ID {
		t.Fatalf("expected search hit chat_id=%s, got %q", threadB.ID, hit.ChatID)
	}
	if hit.ChatTitle != "Release Notes" {
		t.Fatalf("expected search hit chat_title=%q, got %q", "Release Notes", hit.ChatTitle)
	}
	if hit.Seq != threadBMsg.Seq {
		t.Fatalf("expected search hit seq=%d, got %d", threadBMsg.Seq, hit.Seq)
	}
	if hit.Kind != "assistant_message" || hit.Role != "assistant" {
		t.Fatalf("unexpected hit kind/role: kind=%q role=%q", hit.Kind, hit.Role)
	}
	if !strings.Contains(hit.Text, keyword) {
		t.Fatalf("expected search hit snippet to contain %q, got %q", keyword, hit.Text)
	}
	if strings.Contains(searchText, threadC.ID) || strings.Contains(searchText, "Bob Secret") || strings.Contains(searchText, "Bob private note") {
		t.Fatalf("search output leaked Bob's Thread C: %s", searchText)
	}

	// 2. Pass chat_id directly from the search hit to thread_history to retrieve Thread B's full message.
	histRPC := callMCPJSONRPC(t, endpoint, aliceJWT, "tools/call", map[string]any{
		"name": "thread_history",
		"arguments": map[string]any{
			"chat_id": hit.ChatID,
			"limit":   10,
		},
	})
	histText, histIsErr := extractToolText(t, histRPC)
	if histIsErr {
		t.Fatalf("thread_history for hit chat_id returned error: %s", histText)
	}
	var histOut mcptools.HistoryPage
	if err := json.Unmarshal([]byte(histText), &histOut); err != nil {
		t.Fatalf("decode thread_history output: %v (%s)", err, histText)
	}
	var foundFull bool
	for _, ev := range histOut.Events {
		if ev.ChatID != threadB.ID {
			t.Fatalf("expected thread_history event chat_id=%s, got %q", threadB.ID, ev.ChatID)
		}
		if ev.Seq == hit.Seq {
			if ev.Text != fullThreadBText {
				t.Fatalf("expected full Thread B message text, got %q", ev.Text)
			}
			foundFull = true
		}
	}
	if !foundFull {
		t.Fatalf("expected thread_history to contain full message for seq=%d, got %+v", hit.Seq, histOut.Events)
	}
	if strings.Contains(histText, "Unrelated active sprint backlog review.") {
		t.Fatalf("thread_history for Thread B unexpectedly returned Thread A content: %s", histText)
	}

	// 3. Cross-member isolation: Alice cannot pass Bob's Thread C as anchor to thread_search or target to thread_history.
	foreignSearchRPC := callMCPJSONRPC(t, endpoint, aliceJWT, "tools/call", map[string]any{
		"name": "thread_search",
		"arguments": map[string]any{
			"query":   keyword,
			"chat_id": threadC.ID,
		},
	})
	if foreignText, isErr := extractToolText(t, foreignSearchRPC); !isErr {
		t.Fatalf("expected thread_search with foreign chat_id to fail, got: %s", foreignText)
	}

	foreignHistRPC := callMCPJSONRPC(t, endpoint, aliceJWT, "tools/call", map[string]any{
		"name": "thread_history",
		"arguments": map[string]any{
			"chat_id": threadC.ID,
			"limit":   10,
		},
	})
	if foreignText, isErr := extractToolText(t, foreignHistRPC); !isErr {
		t.Fatalf("expected thread_history for foreign chat_id to fail, got: %s", foreignText)
	}
}
