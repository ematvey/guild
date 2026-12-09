package mcptools_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"guild.dev/server/internal/access"
	"guild.dev/server/internal/apps"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/mcp"
	"guild.dev/server/internal/mcptools"
	"guild.dev/server/internal/routines"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/skills"
	"guild.dev/server/internal/testutil"
)

var _ mcptools.RoutineService = (*routines.Store)(nil)

type fakeHistoryReader struct {
	mu               sync.Mutex
	events           []mcptools.HistoryEvent
	lastSearchChatID string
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

func (f *fakeHistoryReader) SearchHistory(_ context.Context, _, _, chatID, query string, limit int) ([]mcptools.HistoryEvent, error) {
	f.mu.Lock()
	f.lastSearchChatID = chatID
	f.mu.Unlock()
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

type mockAppToolInvoker struct {
	mu           sync.Mutex
	writeCalls   int
	readCalls    int
	denyReachFor func(v apps.Viewer, integration, tool string) bool
}

func (m *mockAppToolInvoker) CheckReach(_ context.Context, v apps.Viewer, integration, tool string) (*apps.ToolMetadata, error) {
	if m.denyReachFor != nil && m.denyReachFor(v, integration, tool) {
		return &apps.ToolMetadata{
			Integration: integration,
			Tool:        tool,
			RawName:     tool,
			Available:   false,
			Reason:      "tool is not reachable for this member",
		}, nil
	}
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
	m.mu.Lock()
	if strings.Contains(tool, "write") || strings.Contains(tool, "update") {
		m.writeCalls++
	} else {
		m.readCalls++
	}
	m.mu.Unlock()
	b, _ := json.Marshal(map[string]any{
		"viewer":      v.UserID,
		"integration": integration,
		"tool":        tool,
		"args":        args,
	})
	return &apps.ToolCallResult{OK: true, Content: string(b)}, nil
}

func (m *mockAppToolInvoker) WriteCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.writeCalls
}

func (m *mockAppToolInvoker) ReadCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.readCalls
}

type approvalClaimRecord struct {
	OrgID   string
	UserID  string
	ChatID  string
	AppID   string
	FnName  string
	RawArgs map[string]any
}

type fakeAppApprovalVerifier struct {
	mu       sync.Mutex
	allow    bool
	allowErr error
	claims   []approvalClaimRecord
}

func (f *fakeAppApprovalVerifier) SetAllow(allow bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.allow = allow
	f.allowErr = err
}

func (f *fakeAppApprovalVerifier) ClaimAppCallApproval(_ context.Context, orgID, userID, chatID, appID, fnName string, rawArgs map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims = append(f.claims, approvalClaimRecord{
		OrgID:   orgID,
		UserID:  userID,
		ChatID:  chatID,
		AppID:   appID,
		FnName:  fnName,
		RawArgs: rawArgs,
	})
	if !f.allow {
		if f.allowErr != nil {
			return f.allowErr
		}
		return errors.New("no verified Thread approval found")
	}
	return nil
}

func (f *fakeAppApprovalVerifier) Claims() []approvalClaimRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]approvalClaimRecord, len(f.claims))
	copy(out, f.claims)
	return out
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

	invoker := &mockAppToolInvoker{}
	appsSvc := apps.NewService(apps.NewStore(pool), access.NewStore(pool), invoker, "mcptools-test-secret")
	approvalVerifier := &fakeAppApprovalVerifier{}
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
	}).WithAppApprovals(approvalVerifier)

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
	got := make(map[string]mcp.Tool)
	for _, tl := range tools {
		got[tl.Name] = tl
	}
	for _, want := range wantTools {
		if _, ok := got[want]; !ok {
			t.Errorf("missing expected tool %q in tools/list", want)
		}
	}
	for _, unexpected := range []string{"list_routines", "create_routine", "update_routine", "delete_routine"} {
		if _, ok := got[unexpected]; ok {
			t.Errorf("unexpected routine tool %q when routines service is not configured", unexpected)
		}
	}
	// app_call_function must NOT expose confirmed/remember flags to models.
	var callFnSchema struct {
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(got["app_call_function"].InputSchema, &callFnSchema); err != nil {
		t.Fatalf("unmarshal app_call_function inputSchema: %v (%s)", err, string(got["app_call_function"].InputSchema))
	}
	if _, has := callFnSchema.Properties["confirmed"]; has {
		t.Error("app_call_function inputSchema must not expose confirmed")
	}
	if _, has := callFnSchema.Properties["remember"]; has {
		t.Error("app_call_function inputSchema must not expose remember")
	}
	for _, wantProp := range []string{"app_id", "function", "params"} {
		if _, has := callFnSchema.Properties[wantProp]; !has {
			t.Errorf("app_call_function inputSchema missing expected property %q", wantProp)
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

	// app_call_function: read succeeds without approval; write rejects model-supplied confirmed/remember
	// and requires a verified Thread approval claim.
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
	if len(approvalVerifier.Claims()) != 0 {
		t.Fatalf("expected read function call not to touch AppApprovalVerifier, got %d claims", len(approvalVerifier.Claims()))
	}

	unconfRes, err := client.CallTool(ctx, endpoint, bobHdr, "app_call_function", map[string]any{
		"app_id":    pubOut.AppID,
		"function":  "reset_cache",
		"confirmed": true,
		"remember":  true,
	})
	if err != nil || !unconfRes.IsError || !strings.Contains(unconfRes.Content, "approval_required") {
		t.Fatalf("expected approval_required on unapproved write even with confirmed/remember, got res=%+v err=%v", unconfRes, err)
	}
	if invoker.WriteCount() != 0 {
		t.Fatalf("expected 0 write invocations when unapproved, got %d", invoker.WriteCount())
	}

	approvalVerifier.SetAllow(true, nil)
	confRes, err := client.CallTool(ctx, endpoint, bobHdr, "app_call_function", map[string]any{
		"app_id":   pubOut.AppID,
		"function": "reset_cache",
	})
	if err != nil || confRes.IsError || !strings.Contains(confRes.Content, `"ok":true`) {
		t.Fatalf("expected verified-approval write to succeed, got res=%+v err=%v", confRes, err)
	}
	if invoker.WriteCount() != 1 {
		t.Fatalf("expected 1 write invocation after verified approval, got %d", invoker.WriteCount())
	}
	var grantRows int
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM app_grants WHERE app_id = $1", pubOut.AppID).Scan(&grantRows); err != nil || grantRows != 0 {
		t.Fatalf("expected 0 app_grants rows from Actor calls, got %d (err=%v)", grantRows, err)
	}

	// 5. Skills MCP tools: skill_publish -> skill_search -> skill_read (verifying PG skill_read_events and inline supporting files).
	refGuide := "# Index Checklist\n\nVerify selectivity and check pg_stat_user_indexes.\n"
	reportTmpl := "Query: {{query}}\nPlan: {{plan}}\n"
	spRes, err := client.CallTool(ctx, endpoint, aliceHdr, "skill_publish", map[string]any{
		"slug":        "sql-tuning",
		"description": "PostgreSQL query plan analysis guide",
		"body":        "# SQL Tuning\n\nAlways run EXPLAIN (ANALYZE, BUFFERS) before adding an index. See references/checklist.md.",
		"files": []map[string]any{
			{"path": "references/checklist.md", "content": refGuide},
			{"path": "templates/report.tmpl", "content": reportTmpl},
		},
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
	var readOut skills.SkillReadResult
	if err := json.Unmarshal([]byte(srRes.Content), &readOut); err != nil {
		t.Fatalf("decode skill_read output: %v (%s)", err, srRes.Content)
	}
	readFiles := make(map[string]skills.SourceFile, len(readOut.Files))
	for _, f := range readOut.Files {
		readFiles[f.Path] = f
	}
	if f, ok := readFiles["references/checklist.md"]; !ok || f.Content == nil || *f.Content != refGuide {
		t.Fatalf("expected MCP skill_read to include inline references/checklist.md, got %+v", readOut.Files)
	}
	if f, ok := readFiles["templates/report.tmpl"]; !ok || f.Content == nil || *f.Content != reportTmpl {
		t.Fatalf("expected MCP skill_read to include inline templates/report.tmpl, got %+v", readOut.Files)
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

func TestRoutineMCPToolsEndToEnd(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	orgAID := crypto.UUIDv7()
	orgBID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	carolID := crypto.UUIDv7()

	if _, err := pool.Exec(ctx,
		"INSERT INTO orgs (id, name) VALUES ($1, 'Alpha Org'), ($2, 'Beta Org')",
		orgAID, orgBID,
	); err != nil {
		t.Fatalf("insert orgs: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES
		 ($1, $4, 'alice@example.com', '', 'Alice', 'member'),
		 ($2, $4, 'bob@example.com', '', 'Bob', 'member'),
		 ($3, $5, 'carol@example.com', '', 'Carol', 'member')`,
		aliceID, bobID, carolID, orgAID, orgBID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}

	routineStore := routines.NewStore(pool)
	actors := map[string]*mcptools.ActorIdentity{
		"alice-actor": {OrgID: orgAID, UserID: aliceID, Role: "member", Email: "alice@example.com", Label: "Alice"},
		"bob-actor":   {OrgID: orgAID, UserID: bobID, Role: "member", Email: "bob@example.com", Label: "Bob"},
		"carol-actor": {OrgID: orgBID, UserID: carolID, Role: "member", Email: "carol@example.com", Label: "Carol"},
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
	}).WithRoutines(routineStore)

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	endpoint := srv.URL + "/api/v1/internal/guild-tools"
	client := mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	aliceHdr := map[string]string{"Authorization": "Bearer alice-actor"}
	bobHdr := map[string]string{"Authorization": "Bearer bob-actor"}
	carolHdr := map[string]string{"Authorization": "Bearer carol-actor"}

	// 1. tools/list exposes all 4 routine tools when RoutineService is configured.
	_, tools, err := client.ListTools(ctx, endpoint, aliceHdr)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	gotTools := make(map[string]bool)
	for _, tl := range tools {
		gotTools[tl.Name] = true
	}
	for _, want := range []string{"list_routines", "create_routine", "update_routine", "delete_routine"} {
		if !gotTools[want] {
			t.Errorf("missing expected routine tool %q in tools/list", want)
		}
	}

	type routinePayload struct {
		ID            string  `json:"id"`
		Name          string  `json:"name"`
		Prompt        string  `json:"prompt"`
		Schedule      string  `json:"schedule"`
		HumanSchedule string  `json:"human_schedule"`
		Timezone      string  `json:"timezone"`
		Delivery      string  `json:"delivery"`
		Enabled       bool    `json:"enabled"`
		Paused        bool    `json:"paused"`
		AutoPausedAt  *string `json:"auto_paused_at"`
	}
	type routineSingleResp struct {
		Routine routinePayload `json:"routine"`
	}
	type routineListResp struct {
		Routines []routinePayload `json:"routines"`
	}

	// 2. list_routines returns an empty list initially.
	initListRes, err := client.CallTool(ctx, endpoint, aliceHdr, "list_routines", map[string]any{})
	if err != nil || initListRes.IsError {
		t.Fatalf("initial list_routines failed: res=%+v err=%v", initListRes, err)
	}
	var initList routineListResp
	if err := json.Unmarshal([]byte(initListRes.Content), &initList); err != nil || len(initList.Routines) != 0 {
		t.Fatalf("expected 0 routines initially, got %s (err=%v)", initListRes.Content, err)
	}

	// 3. create_routine creates recurring routines (accepting "same_chat" and "new_chat").
	create1Res, err := client.CallTool(ctx, endpoint, aliceHdr, "create_routine", map[string]any{
		"name":     "Morning Digest",
		"prompt":   "Summarize overnight alerts and open incidents.",
		"schedule": "0 9 * * 1-5",
		"timezone": "America/New_York",
		"delivery": "same_chat",
	})
	if err != nil || create1Res.IsError {
		t.Fatalf("create_routine 1 failed: res=%+v err=%v", create1Res, err)
	}
	var created1 routineSingleResp
	if err := json.Unmarshal([]byte(create1Res.Content), &created1); err != nil {
		t.Fatalf("decode create_routine 1: %v (%s)", err, create1Res.Content)
	}
	if created1.Routine.ID == "" ||
		created1.Routine.Name != "Morning Digest" ||
		created1.Routine.Schedule != "0 9 * * 1-5" ||
		created1.Routine.HumanSchedule != "Weekdays at 09:00" ||
		created1.Routine.Timezone != "America/New_York" ||
		created1.Routine.Delivery != "thread" ||
		!created1.Routine.Enabled ||
		created1.Routine.Paused ||
		created1.Routine.AutoPausedAt != nil {
		t.Fatalf("unexpected created1 routine: %+v", created1.Routine)
	}

	create2Res, err := client.CallTool(ctx, endpoint, aliceHdr, "create_routine", map[string]any{
		"name":     "Queue Health Check",
		"prompt":   "Check queue depth and report anomalies.",
		"schedule": "every 30m",
		"timezone": "UTC",
		"delivery": "new_chat",
	})
	if err != nil || create2Res.IsError {
		t.Fatalf("create_routine 2 failed: res=%+v err=%v", create2Res, err)
	}
	var created2 routineSingleResp
	if err := json.Unmarshal([]byte(create2Res.Content), &created2); err != nil {
		t.Fatalf("decode create_routine 2: %v (%s)", err, create2Res.Content)
	}
	if created2.Routine.Schedule != "*/30 * * * *" ||
		created2.Routine.HumanSchedule != "Every 30 minutes" ||
		created2.Routine.Delivery != "new_chat" {
		t.Fatalf("unexpected created2 routine: %+v", created2.Routine)
	}

	// 4. One-time reminders and invalid inputs are rejected cleanly.
	oneTimeCases := []struct {
		label string
		args  map[string]any
	}{
		{
			label: "kind=once",
			args: map[string]any{
				"name":     "One Shot",
				"prompt":   "Remind me once.",
				"kind":     "once",
				"schedule": "0 9 * * *",
			},
		},
		{
			label: "run_at set",
			args: map[string]any{
				"name":     "One Shot Timestamp",
				"prompt":   "Remind me once.",
				"schedule": "0 9 * * *",
				"run_at":   "2026-12-10T09:00:00Z",
			},
		},
		{
			label: "iso timestamp in schedule",
			args: map[string]any{
				"name":     "ISO Schedule",
				"prompt":   "Remind me once.",
				"schedule": "2026-12-10T09:00:00Z",
			},
		},
		{
			label: "invalid timezone",
			args: map[string]any{
				"name":     "Bad TZ",
				"prompt":   "Check status.",
				"schedule": "0 9 * * *",
				"timezone": "Invalid/Zone",
			},
		},
		{
			label: "invalid delivery",
			args: map[string]any{
				"name":     "Bad Delivery",
				"prompt":   "Check status.",
				"schedule": "0 9 * * *",
				"delivery": "email",
			},
		},
	}
	for _, tc := range oneTimeCases {
		res, err := client.CallTool(ctx, endpoint, aliceHdr, "create_routine", tc.args)
		if err != nil {
			t.Fatalf("create_routine (%s) transport error: %v", tc.label, err)
		}
		if !res.IsError {
			t.Fatalf("expected create_routine (%s) to fail, got %s", tc.label, res.Content)
		}
	}

	// 5. Simulate auto-pause in PG and verify list_routines exposes auto_paused_at and paused=true.
	if _, err := pool.Exec(ctx,
		"UPDATE agent_routines SET enabled = false, consecutive_failures = 3, auto_paused_at = now() WHERE id = $1::uuid",
		created1.Routine.ID,
	); err != nil {
		t.Fatalf("simulate auto-pause: %v", err)
	}

	aliceListRes, err := client.CallTool(ctx, endpoint, aliceHdr, "list_routines", map[string]any{})
	if err != nil || aliceListRes.IsError {
		t.Fatalf("alice list_routines failed: res=%+v err=%v", aliceListRes, err)
	}
	var aliceList routineListResp
	if err := json.Unmarshal([]byte(aliceListRes.Content), &aliceList); err != nil {
		t.Fatalf("decode alice list_routines: %v", err)
	}
	if len(aliceList.Routines) != 2 {
		t.Fatalf("expected 2 routines for Alice, got %d", len(aliceList.Routines))
	}
	var foundPaused bool
	for _, r := range aliceList.Routines {
		if r.ID == created1.Routine.ID {
			if r.Enabled || !r.Paused || r.AutoPausedAt == nil || *r.AutoPausedAt == "" {
				t.Fatalf("expected auto-paused metadata for %s, got %+v", r.ID, r)
			}
			foundPaused = true
		}
	}
	if !foundPaused {
		t.Fatalf("routine %s missing from Alice list_routines", created1.Routine.ID)
	}

	// 6. Cross-member and cross-org isolation: Bob and Carol cannot list, update, or delete Alice's routines.
	for name, hdr := range map[string]map[string]string{"bob": bobHdr, "carol": carolHdr} {
		listRes, err := client.CallTool(ctx, endpoint, hdr, "list_routines", map[string]any{})
		if err != nil || listRes.IsError {
			t.Fatalf("%s list_routines failed: res=%+v err=%v", name, listRes, err)
		}
		var otherList routineListResp
		if err := json.Unmarshal([]byte(listRes.Content), &otherList); err != nil || len(otherList.Routines) != 0 {
			t.Fatalf("%s should not see Alice's routines, got %s", name, listRes.Content)
		}

		updRes, err := client.CallTool(ctx, endpoint, hdr, "update_routine", map[string]any{
			"routine_id": created1.Routine.ID,
			"name":       "Hijacked Name",
		})
		if err != nil || !updRes.IsError {
			t.Fatalf("%s update_routine on Alice's routine must fail, got res=%+v err=%v", name, updRes, err)
		}

		delRes, err := client.CallTool(ctx, endpoint, hdr, "delete_routine", map[string]any{
			"routine_id": created1.Routine.ID,
		})
		if err != nil || !delRes.IsError {
			t.Fatalf("%s delete_routine on Alice's routine must fail, got res=%+v err=%v", name, delRes, err)
		}
	}

	// Bob creates his own routine; Alice still sees only her 2 routines, Bob sees only his 1.
	bobCreateRes, err := client.CallTool(ctx, endpoint, bobHdr, "create_routine", map[string]any{
		"name":     "Bob Weekly Sync",
		"prompt":   "Prepare Monday standup notes.",
		"schedule": "0 8 * * 1",
		"timezone": "UTC",
	})
	if err != nil || bobCreateRes.IsError {
		t.Fatalf("bob create_routine failed: res=%+v err=%v", bobCreateRes, err)
	}
	var bobCreated routineSingleResp
	_ = json.Unmarshal([]byte(bobCreateRes.Content), &bobCreated)

	bobListRes, err := client.CallTool(ctx, endpoint, bobHdr, "list_routines", map[string]any{})
	if err != nil || bobListRes.IsError {
		t.Fatalf("bob list_routines failed: res=%+v err=%v", bobListRes, err)
	}
	var bobList routineListResp
	_ = json.Unmarshal([]byte(bobListRes.Content), &bobList)
	if len(bobList.Routines) != 1 || bobList.Routines[0].ID != bobCreated.Routine.ID {
		t.Fatalf("expected Bob to see only his routine, got %+v", bobList.Routines)
	}

	// 7. update_routine for Alice updates fields and re-enabling clears auto_paused_at.
	updRes, err := client.CallTool(ctx, endpoint, aliceHdr, "update_routine", map[string]any{
		"routine_id": created1.Routine.ID,
		"name":       "Daily Digest",
		"prompt":     "Summarize daily alerts and status.",
		"schedule":   "30 8 * * *",
		"timezone":   "UTC",
		"delivery":   "new_chat",
		"enabled":    true,
	})
	if err != nil || updRes.IsError {
		t.Fatalf("alice update_routine failed: res=%+v err=%v", updRes, err)
	}
	var updated1 routineSingleResp
	if err := json.Unmarshal([]byte(updRes.Content), &updated1); err != nil {
		t.Fatalf("decode update_routine: %v", err)
	}
	if updated1.Routine.Name != "Daily Digest" ||
		updated1.Routine.Prompt != "Summarize daily alerts and status." ||
		updated1.Routine.Schedule != "30 8 * * *" ||
		updated1.Routine.HumanSchedule != "Daily at 08:30" ||
		updated1.Routine.Timezone != "UTC" ||
		updated1.Routine.Delivery != "new_chat" ||
		!updated1.Routine.Enabled ||
		updated1.Routine.Paused ||
		updated1.Routine.AutoPausedAt != nil {
		t.Fatalf("unexpected updated routine: %+v", updated1.Routine)
	}

	// Pausing via enabled=false works; invalid routine_id and one-time updates are rejected.
	pauseRes, err := client.CallTool(ctx, endpoint, aliceHdr, "update_routine", map[string]any{
		"routine_id": created1.Routine.ID,
		"enabled":    false,
	})
	if err != nil || pauseRes.IsError {
		t.Fatalf("pause via update_routine failed: res=%+v err=%v", pauseRes, err)
	}
	var paused1 routineSingleResp
	_ = json.Unmarshal([]byte(pauseRes.Content), &paused1)
	if paused1.Routine.Enabled || !paused1.Routine.Paused {
		t.Fatalf("expected paused routine, got %+v", paused1.Routine)
	}

	badUpdRes, err := client.CallTool(ctx, endpoint, aliceHdr, "update_routine", map[string]any{
		"routine_id": "not-a-uuid",
		"name":       "Nope",
	})
	if err != nil || !badUpdRes.IsError {
		t.Fatalf("expected invalid routine_id error, got res=%+v err=%v", badUpdRes, err)
	}

	oneTimeUpdRes, err := client.CallTool(ctx, endpoint, aliceHdr, "update_routine", map[string]any{
		"routine_id": created1.Routine.ID,
		"kind":       "once",
	})
	if err != nil || !oneTimeUpdRes.IsError {
		t.Fatalf("expected one-time update rejection, got res=%+v err=%v", oneTimeUpdRes, err)
	}

	// 8. delete_routine deletes Alice's routine and rejects non-existent / invalid IDs.
	badDelRes, err := client.CallTool(ctx, endpoint, aliceHdr, "delete_routine", map[string]any{
		"routine_id": "not-a-uuid",
	})
	if err != nil || !badDelRes.IsError {
		t.Fatalf("expected invalid routine_id error on delete, got res=%+v err=%v", badDelRes, err)
	}

	delRes, err := client.CallTool(ctx, endpoint, aliceHdr, "delete_routine", map[string]any{
		"routine_id": created1.Routine.ID,
	})
	if err != nil || delRes.IsError {
		t.Fatalf("alice delete_routine failed: res=%+v err=%v", delRes, err)
	}
	var delOut struct {
		Deleted   bool   `json:"deleted"`
		RoutineID string `json:"routine_id"`
	}
	if err := json.Unmarshal([]byte(delRes.Content), &delOut); err != nil || !delOut.Deleted || delOut.RoutineID != created1.Routine.ID {
		t.Fatalf("unexpected delete_routine payload: %s", delRes.Content)
	}

	// Deleting again fails with not found.
	delAgainRes, err := client.CallTool(ctx, endpoint, aliceHdr, "delete_routine", map[string]any{
		"routine_id": created1.Routine.ID,
	})
	if err != nil || !delAgainRes.IsError {
		t.Fatalf("expected second delete_routine to fail, got res=%+v err=%v", delAgainRes, err)
	}

	// Alice now sees only created2; Bob's routine is unaffected.
	afterDelRes, err := client.CallTool(ctx, endpoint, aliceHdr, "list_routines", map[string]any{})
	if err != nil || afterDelRes.IsError {
		t.Fatalf("alice list_routines after delete failed: res=%+v err=%v", afterDelRes, err)
	}
	var afterDel routineListResp
	_ = json.Unmarshal([]byte(afterDelRes.Content), &afterDel)
	if len(afterDel.Routines) != 1 || afterDel.Routines[0].ID != created2.Routine.ID {
		t.Fatalf("expected only created2 remaining for Alice, got %+v", afterDel.Routines)
	}
}

func TestAppCallFunctionApprovalEnforcement(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	carolID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()

	if _, err := pool.Exec(ctx, "INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')", orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES
		 ($1, $4, 'alice@example.com', '', 'Alice', 'member'),
		 ($2, $4, 'bob@example.com', '', 'Bob', 'member'),
		 ($3, $4, 'carol@example.com', '', 'Carol', 'member')`,
		aliceID, bobID, carolID, orgID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	if _, err := pool.Exec(ctx,
		"INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'Approval Enforcement Thread')",
		chatID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}

	// Alice has reach to both read and write tools; Bob has reach only to read tools.
	invoker := &mockAppToolInvoker{
		denyReachFor: func(v apps.Viewer, _, tool string) bool {
			return v.UserID == bobID && strings.Contains(tool, "write")
		},
	}
	appsSvc := apps.NewService(apps.NewStore(pool), access.NewStore(pool), invoker, "approval-enforcement-secret")

	aliceViewer := apps.Viewer{OrgID: orgID, UserID: aliceID, Email: "alice@example.com", Role: "member"}
	appRow, err := appsSvc.Publish(ctx, aliceViewer, apps.PublishInput{
		Name:        "Ops Console",
		Description: "App for Actor approval enforcement testing",
		HTML:        "<!doctype html><html><body>Ops</body></html>",
		Functions: []apps.AppFunction{
			{
				Name:        "read_status",
				Description: "Read service status",
				Integration: "ops",
				Tool:        "read_status",
				Args:        map[string]any{"service": map[string]any{"$param": "service"}},
				Params: map[string]apps.AppParam{
					"service": {Type: "string", Default: "api"},
				},
			},
			{
				Name:        "restart_service",
				Description: "Restart a service",
				Integration: "ops",
				Tool:        "write_restart_service",
				Args:        map[string]any{"service": map[string]any{"$param": "service"}},
				Params: map[string]apps.AppParam{
					"service": {Type: "string", Required: true},
				},
			},
			{
				Name:        "purge_queue",
				Description: "Admin purge queue",
				Integration: "ops",
				Tool:        "write_purge_queue",
				Class:       apps.ClassAdmin,
				Args:        map[string]any{"queue": map[string]any{"$param": "queue"}},
				Params: map[string]apps.AppParam{
					"queue": {Type: "string", Required: true},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("publish app: %v", err)
	}
	// Share with Bob (read); Carol has no visibility.
	if _, err := appsSvc.Share(ctx, aliceViewer, appRow.ID, []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &bobID, Level: access.LevelRead},
	}); err != nil {
		t.Fatalf("share app with bob: %v", err)
	}

	actors := map[string]*mcptools.ActorIdentity{
		"alice-actor":        {OrgID: orgID, UserID: aliceID, ChatID: chatID, Role: "member", Email: "alice@example.com", Label: "Alice"},
		"alice-nochat-actor": {OrgID: orgID, UserID: aliceID, ChatID: "", Role: "member", Email: "alice@example.com", Label: "Alice"},
		"bob-actor":          {OrgID: orgID, UserID: bobID, ChatID: chatID, Role: "member", Email: "bob@example.com", Label: "Bob"},
		"carol-actor":        {OrgID: orgID, UserID: carolID, ChatID: chatID, Role: "member", Email: "carol@example.com", Label: "Carol"},
	}
	resolver := mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		a := actors[tok]
		if a == nil {
			return nil, errors.New("unauthorized")
		}
		return a, nil
	})

	client := mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	aliceHdr := map[string]string{"Authorization": "Bearer alice-actor"}
	aliceNoChatHdr := map[string]string{"Authorization": "Bearer alice-nochat-actor"}
	bobHdr := map[string]string{"Authorization": "Bearer bob-actor"}
	carolHdr := map[string]string{"Authorization": "Bearer carol-actor"}

	// Server A: AppApprovals is nil -> must fail closed on write/admin calls even with confirmed/remember.
	noApprovalsHandler := mcptools.NewHandler(mcptools.Deps{
		Resolver: resolver,
		Apps:     appsSvc,
	})
	muxA := http.NewServeMux()
	noApprovalsHandler.RegisterRoutes(muxA)
	srvA := httptest.NewServer(muxA)
	t.Cleanup(srvA.Close)
	endpointA := srvA.URL + "/api/v1/internal/guild-tools"

	resNoVerifier, err := client.CallTool(ctx, endpointA, aliceHdr, "app_call_function", map[string]any{
		"app_id":    appRow.ID,
		"function":  "restart_service",
		"params":    map[string]any{"service": "billing"},
		"confirmed": true,
		"remember":  true,
	})
	if err != nil || !resNoVerifier.IsError || !strings.Contains(resNoVerifier.Content, "approval_required") {
		t.Fatalf("expected approval_required when AppApprovals is nil, got res=%+v err=%v", resNoVerifier, err)
	}
	if invoker.WriteCount() != 0 {
		t.Fatalf("expected 0 write executions when AppApprovals is nil, got %d", invoker.WriteCount())
	}
	var grantCount int
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM app_grants WHERE app_id = $1", appRow.ID).Scan(&grantCount); err != nil || grantCount != 0 {
		t.Fatalf("expected 0 app_grants rows after rejected Actor write, got %d (err=%v)", grantCount, err)
	}

	// Server B: AppApprovals wired via WithAppApprovals.
	verifier := &fakeAppApprovalVerifier{}
	handlerB := mcptools.NewHandler(mcptools.Deps{
		Resolver: resolver,
		Apps:     appsSvc,
	}).WithAppApprovals(verifier)
	muxB := http.NewServeMux()
	handlerB.RegisterRoutes(muxB)
	srvB := httptest.NewServer(muxB)
	t.Cleanup(srvB.Close)
	endpointB := srvB.URL + "/api/v1/internal/guild-tools"

	// 1. Model passing confirmed=true, remember=true on a write function without Thread approval is REJECTED,
	// executes nothing, and writes zero app_grants rows.
	rejRes, err := client.CallTool(ctx, endpointB, aliceHdr, "app_call_function", map[string]any{
		"app_id":    appRow.ID,
		"function":  "restart_service",
		"params":    map[string]any{"service": "billing"},
		"confirmed": true,
		"remember":  true,
	})
	if err != nil || !rejRes.IsError || !strings.Contains(rejRes.Content, "approval_required") {
		t.Fatalf("expected approval_required when verifier rejects, got res=%+v err=%v", rejRes, err)
	}
	if invoker.WriteCount() != 0 {
		t.Fatalf("expected 0 write executions after verifier rejection, got %d", invoker.WriteCount())
	}
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM app_grants WHERE app_id = $1", appRow.ID).Scan(&grantCount); err != nil || grantCount != 0 {
		t.Fatalf("expected 0 app_grants rows after model sent confirmed+remember, got %d (err=%v)", grantCount, err)
	}

	// 2. Member creates a remembered browser/page app_grants row for (app_id, aliceID, v1, restart_service).
	browserRes, err := appsSvc.CallFunction(ctx, aliceViewer, appRow.ID, "restart_service", map[string]any{"service": "billing"}, true, true)
	if err != nil || !browserRes.OK {
		t.Fatalf("browser CallFunction setup failed: res=%+v err=%v", browserRes, err)
	}
	if invoker.WriteCount() != 1 {
		t.Fatalf("expected 1 browser write call, got %d", invoker.WriteCount())
	}
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM app_grants WHERE app_id = $1 AND user_id = $2", appRow.ID, aliceID).Scan(&grantCount); err != nil || grantCount != 1 {
		t.Fatalf("expected 1 browser app_grants row, got %d (err=%v)", grantCount, err)
	}

	// Even WITH the remembered browser app_grants row, an unapproved Actor call MUST STILL BE REJECTED!
	rejWithGrant, err := client.CallTool(ctx, endpointB, aliceHdr, "app_call_function", map[string]any{
		"app_id":    appRow.ID,
		"function":  "restart_service",
		"params":    map[string]any{"service": "billing"},
		"confirmed": true,
		"remember":  true,
	})
	if err != nil || !rejWithGrant.IsError || !strings.Contains(rejWithGrant.Content, "approval_required") {
		t.Fatalf("expected approval_required despite existing browser app_grant, got res=%+v err=%v", rejWithGrant, err)
	}
	if invoker.WriteCount() != 1 {
		t.Fatalf("expected no additional write execution despite browser app_grant, got %d", invoker.WriteCount())
	}

	// 3. Even when verifier would approve, missing actor.ChatID fails closed!
	verifier.SetAllow(true, nil)
	claimsBeforeNoChat := len(verifier.Claims())
	noChatRes, err := client.CallTool(ctx, endpointB, aliceNoChatHdr, "app_call_function", map[string]any{
		"app_id":   appRow.ID,
		"function": "restart_service",
		"params":   map[string]any{"service": "billing"},
	})
	if err != nil || !noChatRes.IsError || !strings.Contains(noChatRes.Content, "approval_required") {
		t.Fatalf("expected approval_required when actor.ChatID is empty, got res=%+v err=%v", noChatRes, err)
	}
	if len(verifier.Claims()) != claimsBeforeNoChat {
		t.Fatalf("expected ClaimAppCallApproval not to be called when ChatID is empty")
	}
	if invoker.WriteCount() != 1 {
		t.Fatalf("expected no write execution when ChatID is empty, got %d", invoker.WriteCount())
	}

	// 4. When a verified Thread approval claim succeeds via AppApprovalVerifier, Actor write & admin calls succeed
	// and create ZERO browser app_grants rows (even if model passes remember=true).
	approvedArgs := map[string]any{
		"app_id":   appRow.ID,
		"function": "purge_queue",
		"params":   map[string]any{"queue": "deadletter"},
		"remember": true,
	}
	okWriteRes, err := client.CallTool(ctx, endpointB, aliceHdr, "app_call_function", approvedArgs)
	if err != nil || okWriteRes.IsError {
		t.Fatalf("expected approved Actor write/admin call to succeed, got res=%+v err=%v", okWriteRes, err)
	}
	var writeEnvelope struct {
		OK      bool   `json:"ok"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(okWriteRes.Content), &writeEnvelope); err != nil || !writeEnvelope.OK || !strings.Contains(writeEnvelope.Content, `"queue":"deadletter"`) {
		t.Fatalf("unexpected approved Actor write/admin payload: %s (err=%v)", okWriteRes.Content, err)
	}
	if invoker.WriteCount() != 2 {
		t.Fatalf("expected 2 total writes (1 browser + 1 approved actor), got %d", invoker.WriteCount())
	}
	// Verify exact fields delivered to AppApprovalVerifier.
	claims := verifier.Claims()
	lastClaim := claims[len(claims)-1]
	if lastClaim.OrgID != orgID || lastClaim.UserID != aliceID || lastClaim.ChatID != chatID || lastClaim.AppID != appRow.ID || lastClaim.FnName != "purge_queue" {
		t.Fatalf("unexpected ClaimAppCallApproval arguments: %+v", lastClaim)
	}
	if pMap, ok := lastClaim.RawArgs["params"].(map[string]any); !ok || pMap["queue"] != "deadletter" {
		t.Fatalf("expected rawArgs to preserve params, got %+v", lastClaim.RawArgs)
	}
	// Verify ZERO browser app_grants rows were created for purge_queue (total still only the 1 browser grant for restart_service).
	if err := pool.QueryRow(ctx, "SELECT COUNT(*) FROM app_grants WHERE app_id = $1 AND function = 'purge_queue'", appRow.ID).Scan(&grantCount); err != nil || grantCount != 0 {
		t.Fatalf("expected 0 app_grants rows for purge_queue after approved Actor call, got %d (err=%v)", grantCount, err)
	}

	// Verify audit event recorded under via='app_actor' with approval_verified='true'.
	var actorAuditCount int
	if err := pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM events WHERE org_id = $1 AND kind = 'integration.tool_called' AND payload->>'via' = 'app_actor' AND payload->>'function' = 'purge_queue' AND payload->>'approval_verified' = 'true'",
		orgID,
	).Scan(&actorAuditCount); err != nil || actorAuditCount != 1 {
		t.Fatalf("expected 1 verified app_actor audit event for purge_queue, got %d (err=%v)", actorAuditCount, err)
	}

	// 5. Actor read calls succeed without requiring approval (even when verifier rejects), while enforcing visibility & reach.
	verifier.SetAllow(false, errors.New("denied"))
	claimsBeforeRead := len(verifier.Claims())
	bobReadRes, err := client.CallTool(ctx, endpointB, bobHdr, "app_call_function", map[string]any{
		"app_id":   appRow.ID,
		"function": "read_status",
		"params":   map[string]any{"service": "payments"},
	})
	if err != nil || bobReadRes.IsError {
		t.Fatalf("expected Bob Actor read call to succeed without approval, got res=%+v err=%v", bobReadRes, err)
	}
	var bobReadEnvelope struct {
		OK      bool   `json:"ok"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(bobReadRes.Content), &bobReadEnvelope); err != nil || !bobReadEnvelope.OK || !strings.Contains(bobReadEnvelope.Content, `"service":"payments"`) {
		t.Fatalf("unexpected Bob Actor read payload: %s (err=%v)", bobReadRes.Content, err)
	}
	if len(verifier.Claims()) != claimsBeforeRead {
		t.Fatalf("expected read function call not to invoke AppApprovalVerifier")
	}

	// Invisible viewer Carol cannot call read function.
	carolReadRes, err := client.CallTool(ctx, endpointB, carolHdr, "app_call_function", map[string]any{
		"app_id":   appRow.ID,
		"function": "read_status",
	})
	if err != nil || !carolReadRes.IsError || !strings.Contains(carolReadRes.Content, "no such app") {
		t.Fatalf("expected Carol read call to fail visibility check, got res=%+v err=%v", carolReadRes, err)
	}

	// Bob lacks write reach -> fails reach check BEFORE touching AppApprovalVerifier.
	claimsBeforeBobWrite := len(verifier.Claims())
	bobWriteRes, err := client.CallTool(ctx, endpointB, bobHdr, "app_call_function", map[string]any{
		"app_id":   appRow.ID,
		"function": "restart_service",
		"params":   map[string]any{"service": "payments"},
	})
	if err != nil || !bobWriteRes.IsError || !strings.Contains(bobWriteRes.Content, "not reachable") {
		t.Fatalf("expected Bob write call to fail viewer reach check, got res=%+v err=%v", bobWriteRes, err)
	}
	if len(verifier.Claims()) != claimsBeforeBobWrite {
		t.Fatalf("expected Bob write call lacking reach not to invoke AppApprovalVerifier")
	}
}

func TestThreadSearchMetadataAndScope(t *testing.T) {
	ctx := context.Background()
	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	activeChatID := crypto.UUIDv7()
	otherChatID := crypto.UUIDv7()

	history := &fakeHistoryReader{
		events: []mcptools.HistoryEvent{
			{
				ChatID:    otherChatID,
				ChatTitle: "Release Notes",
				Seq:       42,
				Kind:      "assistant_message",
				Role:      "assistant",
				Text:      "Published rollout checklist for v0.8",
				CreatedAt: "2026-01-02T03:04:05Z",
			},
		},
	}

	actors := map[string]*mcptools.ActorIdentity{
		"alice-bound":   {OrgID: orgID, UserID: aliceID, ChatID: activeChatID, Role: "member", Email: "alice@example.com", Label: "Alice"},
		"alice-unbound": {OrgID: orgID, UserID: aliceID, ChatID: "", Role: "member", Email: "alice@example.com", Label: "Alice"},
	}
	handler := mcptools.NewHandler(mcptools.Deps{
		Resolver: mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
			tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if a := actors[tok]; a != nil {
				return a, nil
			}
			return nil, errors.New("unauthorized")
		}),
		History: history,
	})
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	endpoint := srv.URL + "/api/v1/internal/guild-tools"
	client := mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	boundHdr := map[string]string{"Authorization": "Bearer alice-bound"}
	unboundHdr := map[string]string{"Authorization": "Bearer alice-unbound"}

	// 1. tools/list advertises cross-Thread search scope and source Thread metadata.
	_, tools, err := client.ListTools(ctx, endpoint, boundHdr)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var searchTool *mcp.Tool
	for i := range tools {
		if tools[i].Name == "thread_search" {
			searchTool = &tools[i]
			break
		}
	}
	if searchTool == nil {
		t.Fatal("thread_search missing from tools/list")
	}
	lowerDesc := strings.ToLower(searchTool.Description)
	for _, want := range []string{"all", "threads", "chat_id", "chat_title", "thread_history"} {
		if !strings.Contains(lowerDesc, want) {
			t.Errorf("thread_search description %q missing %q", searchTool.Description, want)
		}
	}
	var searchSchema struct {
		Properties map[string]struct {
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(searchTool.InputSchema, &searchSchema); err != nil {
		t.Fatalf("unmarshal thread_search schema: %v", err)
	}
	chatIDDesc := strings.ToLower(searchSchema.Properties["chat_id"].Description)
	if !strings.Contains(chatIDDesc, "anchor") || !strings.Contains(chatIDDesc, "all threads") {
		t.Errorf("thread_search chat_id description %q should clarify optional anchor scope across all Threads", searchSchema.Properties["chat_id"].Description)
	}

	// 2. thread_search JSON output preserves chat_id and chat_title and forwards bound actor.ChatID.
	res, err := client.CallTool(ctx, endpoint, boundHdr, "thread_search", map[string]any{"query": "rollout"})
	if err != nil || res.IsError {
		t.Fatalf("thread_search failed: res=%+v err=%v", res, err)
	}
	var out struct {
		Events []mcptools.HistoryEvent `json:"events"`
	}
	if err := json.Unmarshal([]byte(res.Content), &out); err != nil {
		t.Fatalf("decode thread_search output: %v (%s)", err, res.Content)
	}
	if len(out.Events) != 1 {
		t.Fatalf("expected 1 search hit, got %d (%s)", len(out.Events), res.Content)
	}
	hit := out.Events[0]
	if hit.ChatID != otherChatID || hit.ChatTitle != "Release Notes" || hit.Seq != 42 {
		t.Fatalf("expected hit to preserve source Thread identity (chat_id=%s, chat_title=%q, seq=42), got %+v", otherChatID, "Release Notes", hit)
	}
	history.mu.Lock()
	gotBoundAnchor := history.lastSearchChatID
	history.mu.Unlock()
	if gotBoundAnchor != activeChatID {
		t.Fatalf("expected bound actor.ChatID %s to be forwarded to SearchHistory, got %q", activeChatID, gotBoundAnchor)
	}

	// 3. thread_search succeeds when neither args["chat_id"] nor actor.ChatID is set.
	unboundRes, err := client.CallTool(ctx, endpoint, unboundHdr, "thread_search", map[string]any{"query": "rollout"})
	if err != nil || unboundRes.IsError {
		t.Fatalf("expected unbound thread_search to succeed, got res=%+v err=%v", unboundRes, err)
	}
	history.mu.Lock()
	gotUnboundAnchor := history.lastSearchChatID
	history.mu.Unlock()
	if gotUnboundAnchor != "" {
		t.Fatalf("expected empty anchor chatID for unbound actor, got %q", gotUnboundAnchor)
	}

	// 4. Explicit args["chat_id"] overrides actor.ChatID when supplied.
	explicitRes, err := client.CallTool(ctx, endpoint, boundHdr, "thread_search", map[string]any{
		"query":   "rollout",
		"chat_id": otherChatID,
	})
	if err != nil || explicitRes.IsError {
		t.Fatalf("expected explicit-anchor thread_search to succeed, got res=%+v err=%v", explicitRes, err)
	}
	history.mu.Lock()
	gotExplicitAnchor := history.lastSearchChatID
	history.mu.Unlock()
	if gotExplicitAnchor != otherChatID {
		t.Fatalf("expected explicit chat_id %s to be forwarded to SearchHistory, got %q", otherChatID, gotExplicitAnchor)
	}
}
