package mcptools_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"guild.dev/server/internal/access"
	"guild.dev/server/internal/apps"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/mcp"
	"guild.dev/server/internal/mcptools"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/skills"
	"guild.dev/server/internal/testutil"
)

type fakeHistoryReader struct {
	events []mcptools.HistoryEvent
}

func (f *fakeHistoryReader) ReadHistory(_ context.Context, _, _, _ string, beforeSeq *int64, limit int) (*mcptools.HistoryPage, error) {
	var out []mcptools.HistoryEvent
	for _, ev := range f.events {
		if beforeSeq != nil && ev.Seq >= *beforeSeq {
			continue
		}
		out = append(out, ev)
		if len(out) >= limit {
			break
		}
	}
	return &mcptools.HistoryPage{Events: out, HasMore: false}, nil
}

func (f *fakeHistoryReader) SearchHistory(_ context.Context, _, _, _, query string, limit int) ([]mcptools.HistoryEvent, error) {
	q := strings.ToLower(query)
	var out []mcptools.HistoryEvent
	for _, ev := range f.events {
		if strings.Contains(strings.ToLower(ev.Text), q) {
			out = append(out, ev)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

type mockAppToolInvoker struct{}

func (m *mockAppToolInvoker) CheckReach(_ context.Context, _ apps.Viewer, integration, tool string) (*apps.ToolMetadata, error) {
	cls := apps.ClassRead
	if strings.Contains(tool, "write") || strings.Contains(tool, "update") {
		cls = apps.ClassWrite
	}
	return &apps.ToolMetadata{
		Integration: integration,
		Tool:        tool,
		RawName:     tool,
		Class:       cls,
		Available:   true,
	}, nil
}

func (m *mockAppToolInvoker) Invoke(_ context.Context, v apps.Viewer, integration, tool string, args map[string]any) (*apps.ToolCallResult, error) {
	b, _ := json.Marshal(map[string]any{
		"viewer":      v.UserID,
		"integration": integration,
		"tool":        tool,
		"args":        args,
	})
	return &apps.ToolCallResult{OK: true, Content: string(b)}, nil
}

func TestGuildToolsMCPEndpointEndToEnd(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()

	if _, err := pool.Exec(ctx, "INSERT INTO orgs (id, name) VALUES ($1, $2)", orgID, "Example Org"); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		"INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, 'alice@example.com', '', 'Alice', 'member'), ($3, $2, 'bob@example.com', '', 'Bob', 'member')",
		aliceID, orgID, bobID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	if _, err := pool.Exec(ctx,
		"INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'App Authoring Thread')",
		chatID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}

	appsSvc := apps.NewService(apps.NewStore(pool), access.NewStore(pool), &mockAppToolInvoker{}, "mcptools-test-secret")
	skillsStore := skills.NewStore(pool)
	skillsSvc := skills.NewService(skillsStore, s3.NewMemoryStore())
	history := &fakeHistoryReader{
		events: []mcptools.HistoryEvent{
			{Seq: 1, Kind: "member_message", Role: "user", Text: "Deploy checklist for billing service", CreatedAt: "2026-01-01T00:00:00Z"},
			{Seq: 2, Kind: "assistant_message", Role: "assistant", Text: "Checked rollout status and pods are healthy", CreatedAt: "2026-01-01T00:01:00Z"},
		},
	}

	actors := map[string]*mcptools.ActorIdentity{
		"alice-actor": {OrgID: orgID, UserID: aliceID, ChatID: chatID, Role: "member", Email: "alice@example.com", Label: "Alice"},
		"bob-actor":   {OrgID: orgID, UserID: bobID, ChatID: chatID, Role: "member", Email: "bob@example.com", Label: "Bob"},
	}
	handler := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			a := actors[tok]
			if a == nil {
				return nil, fmt.Errorf("unauthorized")
			}
			return a, nil
		}),
		History: history,
		Apps:    appsSvc,
		Skills:  skillsSvc,
	})

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	endpoint := srv.URL + "/api/v1/internal/guild-tools"
	client := mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	aliceHdr := map[string]string{"Authorization": "Bearer alice-actor"}
	bobHdr := map[string]string{"Authorization": "Bearer bob-actor"}

	// 1. Unauthenticated request returns 401.
	if _, _, err := client.ListTools(ctx, endpoint, nil); err == nil {
		t.Fatal("expected unauthenticated request to fail")
	}

	// 2. tools/list exposes all 11 built-in Guild Actor tools.
	_, tools, err := client.ListTools(ctx, endpoint, aliceHdr)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	wantTools := []string{
		"thread_history", "thread_search",
		"app_list", "app_get", "app_publish", "app_update", "app_share", "app_call_function",
		"skill_search", "skill_read", "skill_publish",
	}
	got := make(map[string]bool)
	for _, tl := range tools {
		got[tl.Name] = true
	}
	for _, want := range wantTools {
		if !got[want] {
			t.Errorf("missing expected tool %q in tools/list", want)
		}
	}

	// 3. thread_history and thread_search.
	histRes, err := client.CallTool(ctx, endpoint, aliceHdr, "thread_history", map[string]any{"limit": 10})
	if err != nil || histRes.IsError || !strings.Contains(histRes.Content, "billing service") {
		t.Fatalf("unexpected thread_history result: res=%+v err=%v", histRes, err)
	}
	searchRes, err := client.CallTool(ctx, endpoint, aliceHdr, "thread_search", map[string]any{"query": "rollout"})
	if err != nil || searchRes.IsError || !strings.Contains(searchRes.Content, "pods are healthy") {
		t.Fatalf("unexpected thread_search result: res=%+v err=%v", searchRes, err)
	}

	// 4. Create App chat flow via MCP tools: publish -> list -> get -> update -> share -> call_function.
	pubRes, err := client.CallTool(ctx, endpoint, aliceHdr, "app_publish", map[string]any{
		"name":        "Metrics App",
		"description": "Live org metrics",
		"html":        "<!doctype html><html><body>Metrics v1</body></html>",
		"functions": []map[string]any{
			{
				"name":        "fetch_metrics",
				"description": "Fetch metrics",
				"integration": "ops",
				"tool":        "read_metrics",
				"args":        map[string]any{"window": map[string]any{"$param": "window"}},
				"params":      map[string]any{"window": map[string]any{"type": "string", "default": "7d"}},
			},
			{
				"name":        "reset_cache",
				"description": "Reset cache",
				"integration": "ops",
				"tool":        "write_reset_cache",
				"args":        map[string]any{},
				"params":      map[string]any{},
			},
		},
	})
	if err != nil || pubRes.IsError {
		t.Fatalf("app_publish failed: res=%+v err=%v", pubRes, err)
	}
	var pubOut struct {
		AppID   string `json:"app_id"`
		Version int    `json:"version"`
	}
	_ = json.Unmarshal([]byte(pubRes.Content), &pubOut)
	if pubOut.AppID == "" || pubOut.Version != 1 {
		t.Fatalf("unexpected app_publish output: %s", pubRes.Content)
	}

	// Update to v2.
	updRes, err := client.CallTool(ctx, endpoint, aliceHdr, "app_update", map[string]any{
		"app_id":      pubOut.AppID,
		"name":        "Metrics App v2",
		"description": "Updated metrics",
		"html":        "<!doctype html><html><body>Metrics v2</body></html>",
		"functions": []map[string]any{
			{
				"name":        "fetch_metrics",
				"description": "Fetch metrics",
				"integration": "ops",
				"tool":        "read_metrics",
				"args":        map[string]any{"window": map[string]any{"$param": "window"}},
				"params":      map[string]any{"window": map[string]any{"type": "string", "default": "7d"}},
			},
			{
				"name":        "reset_cache",
				"description": "Reset cache",
				"integration": "ops",
				"tool":        "write_reset_cache",
				"args":        map[string]any{},
				"params":      map[string]any{},
			},
		},
	})
	if err != nil || updRes.IsError || !strings.Contains(updRes.Content, `"version":2`) {
		t.Fatalf("app_update failed: res=%+v err=%v", updRes, err)
	}

	// Share App with Bob at read level.
	shareRes, err := client.CallTool(ctx, endpoint, aliceHdr, "app_share", map[string]any{
		"app_id": pubOut.AppID,
		"entries": []map[string]any{
			{"subject_kind": "user", "subject_id": bobID, "level": "read"},
		},
	})
	if err != nil || shareRes.IsError {
		t.Fatalf("app_share failed: res=%+v err=%v", shareRes, err)
	}

	// Bob sees the shared App via app_list and inspects it via app_get.
	listRes, err := client.CallTool(ctx, endpoint, bobHdr, "app_list", map[string]any{})
	if err != nil || listRes.IsError || !strings.Contains(listRes.Content, pubOut.AppID) {
		t.Fatalf("bob app_list failed: res=%+v err=%v", listRes, err)
	}
	getRes, err := client.CallTool(ctx, endpoint, bobHdr, "app_get", map[string]any{"app_id": pubOut.AppID})
	if err != nil || getRes.IsError || !strings.Contains(getRes.Content, "Metrics v2") {
		t.Fatalf("bob app_get failed: res=%+v err=%v", getRes, err)
	}

	// app_call_function: read succeeds; write returns confirmation_required until confirmed.
	readFnRes, err := client.CallTool(ctx, endpoint, bobHdr, "app_call_function", map[string]any{
		"app_id":   pubOut.AppID,
		"function": "fetch_metrics",
		"params":   map[string]any{"window": "30d"},
	})
	if err != nil || readFnRes.IsError {
		t.Fatalf("app_call_function read failed: res=%+v err=%v", readFnRes, err)
	}
	var readFnEnvelope struct {
		OK      bool   `json:"ok"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(readFnRes.Content), &readFnEnvelope); err != nil || !readFnEnvelope.OK || !strings.Contains(readFnEnvelope.Content, `"window":"30d"`) {
		t.Fatalf("unexpected app_call_function read payload: %s", readFnRes.Content)
	}
	unconfRes, err := client.CallTool(ctx, endpoint, bobHdr, "app_call_function", map[string]any{
		"app_id":   pubOut.AppID,
		"function": "reset_cache",
	})
	if err != nil || !unconfRes.IsError || !strings.Contains(unconfRes.Content, "confirmation_required") {
		t.Fatalf("expected confirmation_required on unconfirmed write, got res=%+v err=%v", unconfRes, err)
	}
	confRes, err := client.CallTool(ctx, endpoint, bobHdr, "app_call_function", map[string]any{
		"app_id":    pubOut.AppID,
		"function":  "reset_cache",
		"confirmed": true,
		"remember":  true,
	})
	if err != nil || confRes.IsError || !strings.Contains(confRes.Content, `"ok":true`) {
		t.Fatalf("expected confirmed write to succeed, got res=%+v err=%v", confRes, err)
	}

	// 5. Skills MCP tools: skill_publish -> skill_search -> skill_read (verifying PG skill_read_events!).
	spRes, err := client.CallTool(ctx, endpoint, aliceHdr, "skill_publish", map[string]any{
		"slug":        "sql-tuning",
		"description": "PostgreSQL query plan analysis guide",
		"body":        "# SQL Tuning\n\nAlways run EXPLAIN (ANALYZE, BUFFERS) before adding an index.",
	})
	if err != nil || spRes.IsError || !strings.Contains(spRes.Content, `"version":"v1"`) {
		t.Fatalf("skill_publish failed: res=%+v err=%v", spRes, err)
	}
	ssRes, err := client.CallTool(ctx, endpoint, bobHdr, "skill_search", map[string]any{"query": "PostgreSQL"})
	if err != nil || ssRes.IsError || !strings.Contains(ssRes.Content, "sql-tuning") {
		t.Fatalf("skill_search failed: res=%+v err=%v", ssRes, err)
	}
	srRes, err := client.CallTool(ctx, endpoint, bobHdr, "skill_read", map[string]any{"slug": "sql-tuning"})
	if err != nil || srRes.IsError || !strings.Contains(srRes.Content, "EXPLAIN (ANALYZE, BUFFERS)") {
		t.Fatalf("skill_read failed: res=%+v err=%v", srRes, err)
	}

	// Verify skill_read recorded an analytics row in PostgreSQL skill_read_events!
	ctrl, err := skillsStore.ItemControl(ctx, orgID, "skill", "sql-tuning")
	if err != nil || ctrl == nil {
		t.Fatalf("ItemControl sql-tuning: %v", err)
	}
	stats, err := skillsSvc.ReadStats(ctx, orgID, ctrl.ID)
	if err != nil {
		t.Fatalf("ReadStats: %v", err)
	}
	if stats.Total != 1 || stats.UniqueReaders != 1 || stats.Last7Days != 1 {
		t.Fatalf("expected 1 recorded skill_read_event from MCP skill_read, got %+v", stats)
	}
}
