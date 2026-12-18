package analytics_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"guild.dev/server/pkg/analytics"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

type callerKey struct{}

func int64Ptr(v int64) *int64        { return &v }
func strPtr(v string) *string        { return &v }
func timePtr(t time.Time) *time.Time { return &t }

func TestUsageAggregatesUnknownTokensAndScoping(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	engTeamID := crypto.UUIDv7()
	opsTeamID := crypto.UUIDv7()

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role, avatar_url) VALUES
		 ($1, $3, 'alice@example.com', '', 'member', 'https://cdn.example.com/alice.png'),
		 ($2, $3, 'bob@example.com', '', 'admin', NULL)`,
		aliceID, bobID, orgID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO teams (id, org_id, name) VALUES ($1, $3, 'Engineering'), ($2, $3, 'Operations')`,
		engTeamID, opsTeamID, orgID,
	); err != nil {
		t.Fatalf("insert teams: %v", err)
	}

	now := time.Date(2026, 7, 15, 14, 30, 0, 0, time.UTC)
	store := analytics.NewStore(pool)
	store.SetClock(func() time.Time { return now })

	// Alice: 1 known usage event today + 1 unknown-token event today.
	if err := store.RecordUsageEvent(ctx, analytics.UsageEventInput{
		OrgID:           orgID,
		UserID:          &aliceID,
		TeamID:          &engTeamID,
		ExecutionKey:    strPtr("exec-1"),
		Model:           "gpt-5",
		InputTokens:     int64Ptr(1000),
		OutputTokens:    int64Ptr(400),
		ReasoningTokens: int64Ptr(150),
		CachedTokens:    int64Ptr(200),
		TokenKnown:      true,
		CreatedAt:       timePtr(now.Add(-2 * time.Hour)),
	}); err != nil {
		t.Fatalf("record usage 1: %v", err)
	}
	// Duplicate execution_key is ignored idempotently.
	if err := store.RecordUsageEvent(ctx, analytics.UsageEventInput{
		OrgID:        orgID,
		UserID:       &aliceID,
		TeamID:       &engTeamID,
		ExecutionKey: strPtr("exec-1"),
		Model:        "gpt-5",
		InputTokens:  int64Ptr(99999),
		TokenKnown:   true,
		CreatedAt:    timePtr(now.Add(-2 * time.Hour)),
	}); err != nil {
		t.Fatalf("record dup usage: %v", err)
	}
	// Unknown token row (token_known = false): stays distinct from 0!
	if err := store.RecordUsageEvent(ctx, analytics.UsageEventInput{
		OrgID:        orgID,
		UserID:       &aliceID,
		TeamID:       &engTeamID,
		ExecutionKey: strPtr("exec-2"),
		Model:        "gpt-5",
		TokenKnown:   false,
		CreatedAt:    timePtr(now.Add(-1 * time.Hour)),
	}); err != nil {
		t.Fatalf("record unknown usage: %v", err)
	}
	// Bob: 1 known usage event earlier this month (not today).
	if err := store.RecordUsageEvent(ctx, analytics.UsageEventInput{
		OrgID:        orgID,
		UserID:       &bobID,
		TeamID:       &opsTeamID,
		ExecutionKey: strPtr("exec-3"),
		Model:        "claude-4",
		InputTokens:  int64Ptr(500),
		OutputTokens: int64Ptr(250),
		TokenKnown:   true,
		CreatedAt:    timePtr(time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC)),
	}); err != nil {
		t.Fatalf("record usage 3: %v", err)
	}

	mux := http.NewServeMux()
	h := analytics.NewHandler(
		store,
		nil,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (analytics.Caller, bool) {
			c, ok := ctx.Value(callerKey{}).(analytics.Caller)
			return c, ok
		},
	)
	h.RegisterRoutes(mux)

	doGet := func(c analytics.Caller, url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, url, nil)
		req = req.WithContext(context.WithValue(req.Context(), callerKey{}, c))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	alice := analytics.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	bobAdmin := analytics.Caller{OrgID: orgID, UserID: bobID, IsAdmin: true}

	// 1. Admin group_by=user sees both alice@example.com and bob@example.com with tokens_in/tokens_out & unknown_count preserved.
	rec := doGet(bobAdmin, "/api/v1/usage?group_by=user")
	if rec.Code != http.StatusOK {
		t.Fatalf("usage user: %d %s", rec.Code, rec.Body.String())
	}
	var rawUserResp struct {
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rawUserResp); err != nil {
		t.Fatalf("decode raw usage user: %v", err)
	}
	if len(rawUserResp.Rows) != 2 {
		t.Fatalf("expected 2 raw user rows for admin, got %d: %+v", len(rawUserResp.Rows), rawUserResp.Rows)
	}
	aliceRaw := rawUserResp.Rows[0]
	if aliceRaw["tokens_in"] != float64(1000) || aliceRaw["tokens_out"] != float64(400) ||
		aliceRaw["reasoning_tokens"] != float64(150) || aliceRaw["cached_tokens"] != float64(200) ||
		aliceRaw["unknown_count"] != float64(1) || aliceRaw["requests"] != float64(2) {
		t.Fatalf("unexpected raw alice usage JSON fields: %+v", aliceRaw)
	}
	if _, hasOldIn := aliceRaw["input_tokens"]; hasOldIn {
		t.Fatalf("usage breakdown must emit tokens_in, not input_tokens: %+v", aliceRaw)
	}
	if _, hasOldOut := aliceRaw["output_tokens"]; hasOldOut {
		t.Fatalf("usage breakdown must emit tokens_out, not output_tokens: %+v", aliceRaw)
	}
	var userResp struct {
		Rows []analytics.UsageGroupRow `json:"rows"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &userResp)
	if len(userResp.Rows) != 2 {
		t.Fatalf("expected 2 user rows for admin, got %d: %+v", len(userResp.Rows), userResp.Rows)
	}
	if userResp.Rows[0].Group != "alice@example.com" ||
		userResp.Rows[0].InputTokens != 1000 ||
		userResp.Rows[0].OutputTokens != 400 ||
		userResp.Rows[0].ReasoningTokens != 150 ||
		userResp.Rows[0].CachedTokens != 200 ||
		userResp.Rows[0].UnknownCount != 1 ||
		userResp.Rows[0].Requests != 2 ||
		userResp.Rows[0].CostUSD != nil {
		t.Fatalf("unexpected alice usage row: %+v", userResp.Rows[0])
	}

	// 2. Member group_by=user sees ONLY their own row.
	rec = doGet(alice, "/api/v1/usage?group_by=user")
	if rec.Code != http.StatusOK {
		t.Fatalf("member usage: %d %s", rec.Code, rec.Body.String())
	}
	var memberResp struct {
		Rows []analytics.UsageGroupRow `json:"rows"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &memberResp)
	if len(memberResp.Rows) != 1 || memberResp.Rows[0].Group != "alice@example.com" {
		t.Fatalf("member should see only own usage, got %+v", memberResp.Rows)
	}

	// 3. Admin group_by=team joins Keycloak-synced team names.
	rec = doGet(bobAdmin, "/api/v1/usage?group_by=team")
	if rec.Code != http.StatusOK {
		t.Fatalf("usage team: %d %s", rec.Code, rec.Body.String())
	}
	var teamResp struct {
		Rows []analytics.UsageGroupRow `json:"rows"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &teamResp)
	if len(teamResp.Rows) != 2 || teamResp.Rows[0].Group != "Engineering" || teamResp.Rows[1].Group != "Operations" {
		t.Fatalf("unexpected team rows: %+v", teamResp.Rows)
	}

	// 4. Admin group_by=model & timeseries.
	rec = doGet(bobAdmin, "/api/v1/usage?group_by=model")
	if rec.Code != http.StatusOK {
		t.Fatalf("usage model: %d %s", rec.Code, rec.Body.String())
	}
	var modelResp struct {
		Rows []analytics.UsageGroupRow `json:"rows"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &modelResp)
	if len(modelResp.Rows) != 2 || modelResp.Rows[0].Group != "gpt-5" || modelResp.Rows[1].Group != "claude-4" {
		t.Fatalf("unexpected model rows: %+v", modelResp.Rows)
	}

	rec = doGet(bobAdmin, "/api/v1/usage/series?bucket=day")
	if rec.Code != http.StatusOK {
		t.Fatalf("usage series: %d %s", rec.Code, rec.Body.String())
	}
	var rawSeriesResp struct {
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rawSeriesResp); err != nil {
		t.Fatalf("decode raw series: %v", err)
	}
	if len(rawSeriesResp.Rows) != 2 {
		t.Fatalf("expected 2 daily buckets, got %+v", rawSeriesResp.Rows)
	}
	for _, row := range rawSeriesResp.Rows {
		if _, ok := row["tokens_in"]; !ok {
			t.Fatalf("series row missing tokens_in: %+v", row)
		}
		if _, ok := row["tokens_out"]; !ok {
			t.Fatalf("series row missing tokens_out: %+v", row)
		}
		if _, ok := row["input_tokens"]; ok {
			t.Fatalf("series row must emit tokens_in, not input_tokens: %+v", row)
		}
		if _, ok := row["output_tokens"]; ok {
			t.Fatalf("series row must emit tokens_out, not output_tokens: %+v", row)
		}
	}
	var seriesResp struct {
		Rows []analytics.UsageSeriesRow `json:"rows"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &seriesResp)
	if len(seriesResp.Rows) != 2 || seriesResp.Rows[1].InputTokens != 1000 || seriesResp.Rows[1].OutputTokens != 400 {
		t.Fatalf("expected 2 daily buckets with tokens_in/tokens_out, got %+v", seriesResp.Rows)
	}

	// 5. Usage summary: today has only Alice (1400 tokens, 1 unknown); month has Alice + Bob (2150 tokens, 1 unknown).
	rec = doGet(bobAdmin, "/api/v1/usage/summary")
	if rec.Code != http.StatusOK {
		t.Fatalf("usage summary: %d %s", rec.Code, rec.Body.String())
	}
	var rawSum map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rawSum); err != nil {
		t.Fatalf("decode raw summary: %v", err)
	}
	if rawSum["today_tokens_in"] != float64(1000) || rawSum["today_tokens_out"] != float64(400) ||
		rawSum["today_tokens"] != float64(1400) || rawSum["today_unknown_count"] != float64(1) ||
		rawSum["month_tokens_in"] != float64(1500) || rawSum["month_tokens_out"] != float64(650) ||
		rawSum["month_tokens"] != float64(2150) || rawSum["month_unknown_count"] != float64(1) {
		t.Fatalf("unexpected raw summary JSON fields: %+v", rawSum)
	}
	if _, ok := rawSum["today_input_tokens"]; ok {
		t.Fatalf("summary must emit today_tokens_in, not today_input_tokens: %+v", rawSum)
	}
	if _, ok := rawSum["month_input_tokens"]; ok {
		t.Fatalf("summary must emit month_tokens_in, not month_input_tokens: %+v", rawSum)
	}
	var sum analytics.UsageSummary
	_ = json.Unmarshal(rec.Body.Bytes(), &sum)
	if sum.TodayTokens != 1400 || sum.TodayUnknownCount != 1 || sum.MonthTokens != 2150 || sum.MonthUnknownCount != 1 {
		t.Fatalf("unexpected admin summary: %+v", sum)
	}
}

func TestActivityConversationsFromPGAndRetiredCoordinator(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	agentID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	threadID := crypto.UUIDv7()
	runID := crypto.UUIDv7()
	inputID := crypto.UUIDv7()

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role, avatar_url) VALUES
		 ($1, $3, 'alice@example.com', '', 'member', 'https://cdn.example.com/alice.png'),
		 ($2, $3, 'bob@example.com', '', 'admin', NULL)`,
		aliceID, bobID, orgID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility) VALUES ($1, $2, $3, 'Ops Helper', 'gpt-5', 'org')`,
		agentID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'Quarterly Budget Review')`,
		chatID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert chat: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type) VALUES ($1, $2, $3, $4, 'Quarterly Budget Review', 'user')`,
		threadID, agentID, chatID, aliceID,
	); err != nil {
		t.Fatalf("insert thread: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES
		 ($1, $3, 'user_message', '{"content":"Check Q3 numbers"}'::jsonb),
		 ($2, $3, 'assistant_message', '{"blocks":[{"type":"text","text":"Q3 numbers look healthy."}]}'::jsonb)`,
		crypto.UUIDv7(), crypto.UUIDv7(), chatID,
	); err != nil {
		t.Fatalf("insert thread events: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, trigger, status, tokens)
		 VALUES ($1, $2, $3, $4, 'message', 'succeeded', 1200)`,
		runID, agentID, aliceID, threadID,
	); err != nil {
		t.Fatalf("insert run: %v", err)
	}

	// Historical coordinator records preserved in PG (G10).
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_coordination_state (agent_id, paused_at) VALUES ($1, now())`,
		agentID,
	); err != nil {
		t.Fatalf("insert coordination state: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_coordination_inputs
		   (id, agent_id, user_id, source_thread_id, kind, content,
		    source_name, source_key, source_policy, decision, decision_reason, matched_rule,
		    accepted_scope, accepted_agent_id, accepted_parent_run_id, launch_due_at, launched_run_id)
		 VALUES
		   ($1, $2, $3, $4, 'candidate', 'historical triage',
		    'webhook', 'evt-1', '{}'::jsonb, 'accepted', 'preserved audit record', 'rule-1',
		    'ops', $2, $5, now(), $5)`,
		inputID, agentID, aliceID, threadID, runID,
	); err != nil {
		t.Fatalf("insert coordination input: %v", err)
	}

	store := analytics.NewStore(pool)
	if err := store.RecordUsageEvent(ctx, analytics.UsageEventInput{
		OrgID:        orgID,
		UserID:       &aliceID,
		ChatID:       &chatID,
		RunID:        &runID,
		ExecutionKey: strPtr("conv-exec-1"),
		Model:        "gpt-5",
		InputTokens:  int64Ptr(800),
		OutputTokens: int64Ptr(400),
		TokenKnown:   true,
	}); err != nil {
		t.Fatalf("record conv usage: %v", err)
	}

	mux := http.NewServeMux()
	h := analytics.NewHandler(
		store,
		nil,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (analytics.Caller, bool) {
			c, ok := ctx.Value(callerKey{}).(analytics.Caller)
			return c, ok
		},
	)
	h.RegisterRoutes(mux)

	doReq := func(c analytics.Caller, method, url string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, url, nil)
		req = req.WithContext(context.WithValue(req.Context(), callerKey{}, c))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	alice := analytics.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	bobAdmin := analytics.Caller{OrgID: orgID, UserID: bobID, IsAdmin: true}

	// 1. Conversation list computes PG totals (input_tokens, output_tokens, run_count) and supports search q.
	rec := doReq(bobAdmin, http.MethodGet, "/api/v1/activity/conversations?q=Budget")
	if rec.Code != http.StatusOK {
		t.Fatalf("list conversations: %d %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Conversations []analytics.ActivityConversationRow `json:"conversations"`
		Total         int                                 `json:"total"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if listResp.Total != 1 || len(listResp.Conversations) != 1 {
		t.Fatalf("expected 1 matching conversation, got %+v", listResp)
	}
	conv := listResp.Conversations[0]
	if conv.InputTokens != 800 || conv.OutputTokens != 400 || conv.Runs != 1 || conv.Messages != 2 {
		t.Fatalf("unexpected PG conversation totals: %+v", conv)
	}
	if conv.Owner.AvatarURL == nil || *conv.Owner.AvatarURL != "https://cdn.example.com/alice.png" {
		t.Fatalf("expected conversation owner avatar_url, got %+v", conv.Owner)
	}

	// 2. Conversation detail returns events + normalized event type + metadata.
	rec = doReq(alice, http.MethodGet, "/api/v1/activity/conversations/"+chatID)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail conversation: %d %s", rec.Code, rec.Body.String())
	}
	var detail analytics.ConversationDetail
	_ = json.Unmarshal(rec.Body.Bytes(), &detail)
	if detail.Conversation.Runs != 1 || detail.Conversation.Messages != 2 || len(detail.Events) != 2 || len(detail.Items) != 2 {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	if detail.Conversation.Owner.AvatarURL == nil || *detail.Conversation.Owner.AvatarURL != "https://cdn.example.com/alice.png" {
		t.Fatalf("expected detail owner avatar_url, got %+v", detail.Conversation.Owner)
	}

	// 3. Runs history API returns run + thread linkage (both /api/v1/runs/{id} and /api/v1/activity/runs/{id}).
	rec = doReq(alice, http.MethodGet, "/api/v1/runs/"+runID)
	if rec.Code != http.StatusOK {
		t.Fatalf("get run: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(alice, http.MethodGet, "/api/v1/activity/runs/"+runID)
	if rec.Code != http.StatusOK {
		t.Fatalf("get activity run: %d %s", rec.Code, rec.Body.String())
	}
	var activityRunBody struct {
		Run *struct {
			ID string `json:"id"`
		} `json:"run"`
		Thread *struct {
			ChatID string `json:"chat_id"`
		} `json:"thread"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &activityRunBody); err != nil {
		t.Fatalf("decode activity run: %v", err)
	}
	if activityRunBody.Run == nil || activityRunBody.Run.ID != runID || activityRunBody.Thread == nil || activityRunBody.Thread.ChatID != chatID {
		t.Fatalf("unexpected activity run payload: %+v", activityRunBody)
	}

	// 4. Historical coordinator records remain readable (G10).
	rec = doReq(alice, http.MethodGet, "/api/v1/agents/"+agentID+"/coordination")
	if rec.Code != http.StatusOK {
		t.Fatalf("get coordination history: %d %s", rec.Code, rec.Body.String())
	}
	var snap analytics.CoordinationSnapshot
	_ = json.Unmarshal(rec.Body.Bytes(), &snap)
	if !snap.Retired || !snap.Paused || len(snap.Outcomes) != 1 || snap.Outcomes[0].ID != inputID {
		t.Fatalf("unexpected coordination snapshot: %+v", snap)
	}

	// 5. All coordinator/worker write/start endpoints return 410 Gone so retired workers never start (G10).
	retiredEndpoints := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/agents/" + agentID + "/coordination/pause"},
		{http.MethodPut, "/api/v1/agents/" + agentID + "/coordination/pause"},
		{http.MethodPost, "/api/v1/agents/" + agentID + "/coordination/start"},
		{http.MethodPost, "/api/v1/agents/" + agentID + "/coordination/" + inputID + "/reevaluate"},
		{http.MethodPost, "/api/v1/agents/" + agentID + "/sources/slack/events"},
		{http.MethodPost, "/api/v1/agents/" + agentID + "/work/" + inputID + "/retry"},
		{http.MethodPost, "/api/v1/agents/specialists"},
	}
	for _, ep := range retiredEndpoints {
		rec = doReq(bobAdmin, ep.method, ep.path)
		if rec.Code != http.StatusGone {
			t.Errorf("%s %s = %d, want 410 Gone (%s)", ep.method, ep.path, rec.Code, rec.Body.String())
		}
	}
}

type stubAgentTurnSubmitter struct {
	mu       sync.Mutex
	requests []analytics.AgentTurnRequest
}

func (s *stubAgentTurnSubmitter) SubmitAgentTurn(_ context.Context, req analytics.AgentTurnRequest) (*analytics.AgentTurnReceipt, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	return &analytics.AgentTurnReceipt{
		CommandID: req.MessageID,
		ChatID:    req.ChatID,
		Status:    "running",
	}, nil
}

func TestAgentThreadsListCreateAndTurns(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobAdminID := crypto.UUIDv7()
	carolID := crypto.UUIDv7()
	orgAgentID := crypto.UUIDv7()
	privAgentID := crypto.UUIDv7()

	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES
		 ($1, $4, 'alice@example.com', '', 'member'),
		 ($2, $4, 'bob@example.com', '', 'admin'),
		 ($3, $4, 'carol@example.com', '', 'member')`,
		aliceID, bobAdminID, carolID, orgID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility, is_personal) VALUES
		 ($1, $3, $4, 'Org Assistant', 'gpt-5', 'org', false),
		 ($2, $3, $4, 'Private Helper', 'gpt-5', 'private', false)`,
		orgAgentID, privAgentID, orgID, aliceID,
	); err != nil {
		t.Fatalf("insert agents: %v", err)
	}

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(pool, b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	defer notifyHub.Close()
	readyCtx, readyCancel := context.WithTimeout(ctx, 5*time.Second)
	if err := notifyHub.WaitReady(readyCtx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}
	readyCancel()

	var notifyMu sync.Mutex
	var agentThreadNotifies, workspaceNotifies []string
	notifyHub.Subscribe("guild_agent_threads", func(_, payload string) {
		notifyMu.Lock()
		agentThreadNotifies = append(agentThreadNotifies, payload)
		notifyMu.Unlock()
	})
	notifyHub.Subscribe("guild_workspace", func(_, payload string) {
		notifyMu.Lock()
		workspaceNotifies = append(workspaceNotifies, payload)
		notifyMu.Unlock()
	})

	store := analytics.NewStore(pool)
	submitter := &stubAgentTurnSubmitter{}
	mux := http.NewServeMux()
	h := analytics.NewHandler(
		store,
		nil,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (analytics.Caller, bool) {
			c, ok := ctx.Value(callerKey{}).(analytics.Caller)
			return c, ok
		},
	).WithAgentThreads(nil, submitter)
	h.RegisterRoutes(mux)

	doJSON := func(c analytics.Caller, method, url string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, url, &buf)
		req = req.WithContext(context.WithValue(req.Context(), callerKey{}, c))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	alice := analytics.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	bobAdmin := analytics.Caller{OrgID: orgID, UserID: bobAdminID, IsAdmin: true}
	carol := analytics.Caller{OrgID: orgID, UserID: carolID, IsAdmin: false}

	// 1. Alice creates a thread on Org Assistant -> returns AgentThread and emits NOTIFY.
	rec := doJSON(alice, http.MethodPost, "/api/v1/agents/"+orgAgentID+"/threads", map[string]any{"title": "Sprint Planning"})
	if rec.Code != http.StatusOK {
		t.Fatalf("create agent thread: %d %s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Thread analytics.AgentThreadRow `json:"thread"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode create thread: %v", err)
	}
	aliceThread := createResp.Thread
	if aliceThread.ID == "" || aliceThread.ChatID == "" || aliceThread.AgentID != orgAgentID || aliceThread.UserID != aliceID || aliceThread.Title != "Sprint Planning" || aliceThread.Type != "user" || aliceThread.IsDefault {
		t.Fatalf("unexpected created agent thread: %+v", aliceThread)
	}

	// Verify both guild_agent_threads and guild_workspace NOTIFY fired.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		notifyMu.Lock()
		ok := len(agentThreadNotifies) > 0 && len(workspaceNotifies) > 0
		notifyMu.Unlock()
		if ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	notifyMu.Lock()
	if len(agentThreadNotifies) == 0 || len(workspaceNotifies) == 0 {
		notifyMu.Unlock()
		t.Fatalf("expected guild_agent_threads and guild_workspace notifications")
	}
	notifyMu.Unlock()

	// 2. GET /agents/{id}/threads scoping: Alice sees hers, Carol sees none, Admin Bob sees Alice's.
	rec = doJSON(alice, http.MethodGet, "/api/v1/agents/"+orgAgentID+"/threads", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("alice list threads: %d %s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Threads []analytics.AgentThreadRow `json:"threads"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if len(listResp.Threads) != 1 || listResp.Threads[0].ID != aliceThread.ID {
		t.Fatalf("expected alice to see her thread, got %+v", listResp.Threads)
	}

	rec = doJSON(carol, http.MethodGet, "/api/v1/agents/"+orgAgentID+"/threads", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("carol list threads: %d %s", rec.Code, rec.Body.String())
	}
	listResp.Threads = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if len(listResp.Threads) != 0 {
		t.Fatalf("expected carol to see 0 threads, got %+v", listResp.Threads)
	}

	rec = doJSON(bobAdmin, http.MethodGet, "/api/v1/agents/"+orgAgentID+"/threads", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin list threads: %d %s", rec.Code, rec.Body.String())
	}
	listResp.Threads = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if len(listResp.Threads) != 1 || listResp.Threads[0].ID != aliceThread.ID {
		t.Fatalf("expected admin bob to see alice's thread, got %+v", listResp.Threads)
	}

	// Carol cannot list or create threads on Alice's private agent -> 404.
	if rec := doJSON(carol, http.MethodGet, "/api/v1/agents/"+privAgentID+"/threads", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for carol on private agent, got %d", rec.Code)
	}

	// 3. POST /agents/{id}/turns by thread_id, by chat_id, and with auto-created thread.
	rec = doJSON(alice, http.MethodPost, "/api/v1/agents/"+orgAgentID+"/turns", map[string]any{
		"thread_id": aliceThread.ID,
		"message":   "Draft sprint goals",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("submit turn by thread_id: %d %s", rec.Code, rec.Body.String())
	}
	var turnResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &turnResp)
	if turnResp["accepted"] != true || turnResp["thread_id"] != aliceThread.ID || turnResp["chat_id"] != aliceThread.ChatID {
		t.Fatalf("unexpected turn response: %+v", turnResp)
	}

	rec = doJSON(alice, http.MethodPost, "/api/v1/agents/"+orgAgentID+"/turns", map[string]any{
		"chat_id": aliceThread.ChatID,
		"message": "Add timeline",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("submit turn by chat_id: %d %s", rec.Code, rec.Body.String())
	}

	// Foreign user (and even admin) cannot post into Alice's thread -> 404.
	if rec := doJSON(carol, http.MethodPost, "/api/v1/agents/"+orgAgentID+"/turns", map[string]any{
		"thread_id": aliceThread.ID,
		"message":   "hijack attempt",
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for carol posting to alice's thread, got %d", rec.Code)
	}
	if rec := doJSON(bobAdmin, http.MethodPost, "/api/v1/agents/"+orgAgentID+"/turns", map[string]any{
		"thread_id": aliceThread.ID,
		"message":   "admin post to foreign thread",
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for admin posting to foreign thread, got %d", rec.Code)
	}

	// Carol posting without thread_id auto-creates her own thread linked to orgAgentID.
	rec = doJSON(carol, http.MethodPost, "/api/v1/agents/"+orgAgentID+"/turns", map[string]any{
		"message": "Start my own thread",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("carol auto-thread turn: %d %s", rec.Code, rec.Body.String())
	}
	turnResp = nil
	_ = json.Unmarshal(rec.Body.Bytes(), &turnResp)
	if turnResp["accepted"] != true || turnResp["thread_id"] == "" || turnResp["thread_id"] == aliceThread.ID {
		t.Fatalf("expected fresh carol thread on auto-created turn, got %+v", turnResp)
	}

	submitter.mu.Lock()
	gotCount := len(submitter.requests)
	submitter.mu.Unlock()
	if gotCount != 3 {
		t.Fatalf("expected 3 submitted turns, got %d", gotCount)
	}
}

func TestAgentRowMatchesProtocolContract(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	ownerID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	editorID := crypto.UUIDv7()
	readerID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	sharedAgentID := crypto.UUIDv7()
	archivedAgentID := crypto.UUIDv7()
	deletedAgentID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Contract Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, 'owner@example.com', 'hash', 'Owner User', 'member')`, ownerID, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, 'admin@example.com', 'hash', 'Admin User', 'admin')`, adminID, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, 'editor@example.com', 'hash', 'Editor User', 'member')`, editorID, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, 'reader@example.com', 'hash', 'Reader User', 'member')`, readerID, orgID)
	mustExec(`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Core')`, teamID, orgID)
	mustExec(`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, teamID, readerID)
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, description, model, tools, tools_mode, generative_ui, visibility, is_personal, status, resources)
		VALUES ($1, $2, $3, 'Shared Agent', 'Team agent', 'claude-sonnet-4', '["thread_history"]'::jsonb, 'selected', true, 'private', false, 'active', '{}'::jsonb)`,
		sharedAgentID, orgID, ownerID)
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, description, model, tools, tools_mode, generative_ui, visibility, is_personal, status, resources)
		VALUES ($1, $2, $3, 'Archived Agent', 'Old', 'claude-sonnet-4', '[]'::jsonb, 'selected', false, 'org', false, 'archived', '{}'::jsonb)`,
		archivedAgentID, orgID, ownerID)
	mustExec(`INSERT INTO agents (id, org_id, owner_user_id, name, description, model, tools, tools_mode, generative_ui, visibility, is_personal, status, resources)
		VALUES ($1, $2, $3, 'Deleted Agent', 'Gone', 'claude-sonnet-4', '[]'::jsonb, 'selected', false, 'org', false, 'deleted', '{}'::jsonb)`,
		deletedAgentID, orgID, ownerID)
	mustExec(`INSERT INTO agent_access (agent_id, team_id, level) VALUES ($1, $2, 'read')`, sharedAgentID, teamID)
	mustExec(`INSERT INTO agent_access (agent_id, user_id, level) VALUES ($1, $2, 'edit')`, sharedAgentID, editorID)

	store := analytics.NewStore(pool)

	// Admin with includeArchived=true sees active + archived, never deleted.
	rows, err := store.ListAgents(ctx, orgID, adminID, true, true, "")
	if err != nil {
		t.Fatalf("ListAgents(admin): %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 agents (active + archived, excluding deleted), got %d", len(rows))
	}

	// Verify exact JSON serialization has non-null team_ids, tools, owner metadata, and can_manage.
	byViewer := []struct {
		name     string
		viewerID string
		isAdmin  bool
		wantEdit bool
	}{
		{"admin", adminID, true, true},
		{"owner", ownerID, false, true},
		{"editor", editorID, false, true},
		{"team-reader", readerID, false, false},
	}
	for _, tc := range byViewer {
		a, err := store.GetAgent(ctx, orgID, tc.viewerID, tc.isAdmin, sharedAgentID)
		if err != nil {
			t.Fatalf("GetAgent(%s): %v", tc.name, err)
		}
		if a.CanManage != tc.wantEdit {
			t.Errorf("%s: can_manage=%v, want %v", tc.name, a.CanManage, tc.wantEdit)
		}
		if a.OwnerLabel == nil || *a.OwnerLabel != "Owner User" {
			t.Errorf("%s: owner_label=%v, want Owner User", tc.name, a.OwnerLabel)
		}
		if a.OwnerEmail == nil || *a.OwnerEmail != "owner@example.com" {
			t.Errorf("%s: owner_email=%v, want owner@example.com", tc.name, a.OwnerEmail)
		}
		if len(a.TeamIDs) != 1 || a.TeamIDs[0] != teamID {
			t.Errorf("%s: team_ids=%v, want [%s]", tc.name, a.TeamIDs, teamID)
		}
		if len(a.Tools) != 1 || a.Tools[0] != "thread_history" {
			t.Errorf("%s: tools=%v, want [thread_history]", tc.name, a.Tools)
		}
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatalf("marshal agent: %v", err)
		}
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		for _, required := range []string{
			"id", "org_id", "owner_user_id", "owner_label", "owner_email", "owner_avatar_url",
			"name", "description", "model", "model_alias", "tools", "tools_mode",
			"generative_ui", "visibility", "resources", "status", "is_personal",
			"can_manage", "team_ids", "deleted_at", "purge_after", "created_at", "updated_at",
		} {
			if _, ok := m[required]; !ok {
				t.Errorf("%s: JSON missing required protocol field %q", tc.name, required)
			}
		}
	}
}

func TestConversationDetailNormalizesLegacyEventType(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Legacy Org')`, orgID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES ($1, $2, 'alice@example.com', 'hash', 'Alice', 'admin')`, userID, orgID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'Legacy Chat')`, chatID, orgID, userID); err != nil {
		t.Fatal(err)
	}
	// Insert a legacy payload without an embedded "type" key.
	if _, err := pool.Exec(ctx, `INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2, 'user_message', '{"content":"Hello legacy","attachments":[]}'::jsonb)`,
		crypto.UUIDv7(), chatID); err != nil {
		t.Fatal(err)
	}

	store := analytics.NewStore(pool)
	detail, err := store.GetConversationDetail(ctx, orgID, userID, true, chatID, nil, 50)
	if err != nil {
		t.Fatalf("GetConversationDetail: %v", err)
	}
	if len(detail.Events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(detail.Events))
	}
	raw, _ := json.Marshal(detail.Events[0])
	var row map[string]any
	_ = json.Unmarshal(raw, &row)
	if _, hasTopType := row["type"]; hasTopType {
		t.Fatalf("ThreadEventRow JSON must not include top-level 'type' field: %s", string(raw))
	}
	evMap, _ := row["event"].(map[string]any)
	if evMap["type"] != "user_message" {
		t.Fatalf("expected normalized event.type='user_message', got %v (%s)", evMap["type"], string(raw))
	}
}

func TestActivityProfileAttributionAndV09RelatedThreads(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profLabelID := crypto.UUIDv7()
	profSlugOnlyID := crypto.UUIDv7()
	rootChatID := crypto.UUIDv7()
	child1ChatID := crypto.UUIDv7()
	child2ChatID := crypto.UUIDv7()
	internalChildID := crypto.UUIDv7()
	upgradedChatID := crypto.UUIDv7()
	sr1ID := crypto.UUIDv7()
	sr2ID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'V09 Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, display_name, role) VALUES
	  ($1, $3, 'alice@example.com', '', 'Alice', 'member'),
	  ($2, $3, 'admin@example.com', '', 'Admin', 'admin')`, aliceID, adminID, orgID)
	mustExec(`INSERT INTO harnesses (id, slug, label, image_ref) VALUES ($1, 'general', 'General', 'example.com/general:v09')`, harnessID)
	mustExec(`INSERT INTO profiles (id, org_id, slug, label, harness_id) VALUES
	  ($1, $3, 'deep-researcher', 'Deep Researcher', $4),
	  ($2, $3, 'coder-slug-only', '', $4)`, profLabelID, profSlugOnlyID, orgID, harnessID)

	mustExec(`INSERT INTO chats (id, org_id, user_id, title, profile_id) VALUES
	  ($1, $3, $4, 'V09 Root Investigation', $5),
	  ($2, $3, $4, 'Upgraded Thread', $5)`, rootChatID, upgradedChatID, orgID, aliceID, profLabelID)
	mustExec(`UPDATE chats SET kagent_agent = 'kagent/stale-legacy' WHERE id = $1`, upgradedChatID)

	mustExec(`INSERT INTO subagent_runs (id, org_id, parent_chat_id, profile_id, role, prompt, mode, depth, status) VALUES
	  ($1, $3, $4, $5, 'Code Reader', 'Inspect pkg', 'sync', 1, 'running'),
	  ($2, $3, $4, $5, 'Leaf Verifier', 'Verify fix', 'sync', 2, 'completed')`,
		sr1ID, sr2ID, orgID, rootChatID, profSlugOnlyID)
	mustExec(`UPDATE subagent_runs SET parent_subagent_id = $2 WHERE id = $1`, sr2ID, sr1ID)

	mustExec(`INSERT INTO chats (id, org_id, user_id, title, profile_id, parent_chat_id, subagent_run_id, internal, type) VALUES
	  ($1, $4, $5, 'Child Step 1', $6, $7, $8, false, 'subagent'),
	  ($2, $4, $5, 'Child Step 2', $6, $7, $9, false, 'subagent'),
	  ($3, $4, $5, 'Internal Background Subchat', $10, $7, NULL, true, 'subagent')`,
		child1ChatID, child2ChatID, internalChildID, orgID, aliceID, profSlugOnlyID, rootChatID, sr1ID, sr2ID, profLabelID)
	mustExec(`UPDATE subagent_runs SET child_chat_id = CASE id WHEN $1::uuid THEN $2::uuid WHEN $3::uuid THEN $4::uuid ELSE child_chat_id END WHERE id IN ($1::uuid, $3::uuid)`,
		sr1ID, child1ChatID, sr2ID, child2ChatID)

	store := analytics.NewStore(pool)

	// 1. ListConversations returns Profile label attribution, slug fallback, filter by profile ID/slug/query, and thread parent metadata.
	rows, total, _, err := store.ListConversations(ctx, analytics.ConversationFilters{
		OrgID:             orgID,
		IncludeBackground: false,
		Limit:             50,
	})
	if err != nil {
		t.Fatalf("ListConversations: %v", err)
	}
	if total != 4 || len(rows) != 4 {
		t.Fatalf("expected 4 non-internal v0.9 conversations, got total=%d len=%d", total, len(rows))
	}
	byID := make(map[string]analytics.ActivityConversationRow, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}

	rootConv := byID[rootChatID]
	if rootConv.Agent == nil || rootConv.Agent.ID != profLabelID || rootConv.Agent.Name != "Deep Researcher" {
		t.Fatalf("expected rootChat profile attribution {id=%s name='Deep Researcher'}, got %+v", profLabelID, rootConv.Agent)
	}
	if rootConv.Thread != nil {
		t.Fatalf("expected rootChat Thread=nil, got %+v", rootConv.Thread)
	}

	upgradedConv := byID[upgradedChatID]
	if upgradedConv.Agent == nil || upgradedConv.Agent.ID != profLabelID || upgradedConv.Agent.Name != "Deep Researcher" {
		t.Fatalf("expected upgraded chat to prefer profile label over stale kagent_agent, got %+v", upgradedConv.Agent)
	}

	child1Conv := byID[child1ChatID]
	if child1Conv.Agent == nil || child1Conv.Agent.ID != profSlugOnlyID || child1Conv.Agent.Name != "coder-slug-only" {
		t.Fatalf("expected child1 slug fallback attribution 'coder-slug-only', got %+v", child1Conv.Agent)
	}
	if child1Conv.Thread == nil || child1Conv.Thread.Type != "subagent" || child1Conv.Thread.ParentChatID == nil || *child1Conv.Thread.ParentChatID != rootChatID || child1Conv.Thread.ParentTitle == nil || *child1Conv.Thread.ParentTitle != "V09 Root Investigation" {
		t.Fatalf("unexpected child1 Thread linkage: %+v", child1Conv.Thread)
	}

	child2Conv := byID[child2ChatID]
	if child2Conv.Thread == nil || child2Conv.Thread.ParentChatID == nil || *child2Conv.Thread.ParentChatID != child1ChatID {
		t.Fatalf("expected depth-2 child2 immediate parent_chat_id=%s, got %+v", child1ChatID, child2Conv.Thread)
	}

	// Filtering by profile UUID, profile slug, and search query works.
	byUUID, cntUUID, _, err := store.ListConversations(ctx, analytics.ConversationFilters{OrgID: orgID, AgentID: profLabelID, Limit: 50})
	if err != nil || cntUUID != 2 || len(byUUID) != 2 {
		t.Fatalf("filter by profile UUID failed: cnt=%d len=%d err=%v", cntUUID, len(byUUID), err)
	}
	bySlug, cntSlug, _, err := store.ListConversations(ctx, analytics.ConversationFilters{OrgID: orgID, AgentID: "coder-slug-only", Limit: 50})
	if err != nil || cntSlug != 2 || len(bySlug) != 2 {
		t.Fatalf("filter by profile slug failed: cnt=%d len=%d err=%v", cntSlug, len(bySlug), err)
	}
	byQuery, cntQuery, _, err := store.ListConversations(ctx, analytics.ConversationFilters{OrgID: orgID, Query: "Deep Researcher", Limit: 50})
	if err != nil || cntQuery != 2 || len(byQuery) != 2 {
		t.Fatalf("filter by profile label query failed: cnt=%d len=%d err=%v", cntQuery, len(byQuery), err)
	}

	// 2. GetConversationDetail includes v0.9 child chats in related_threads while keeping internal chats hidden from non-admins.
	aliceDetail, err := store.GetConversationDetail(ctx, orgID, aliceID, false, rootChatID, nil, 50)
	if err != nil {
		t.Fatalf("GetConversationDetail(alice, root): %v", err)
	}
	if aliceDetail.Conversation.Agent == nil || aliceDetail.Conversation.Agent.Name != "Deep Researcher" {
		t.Fatalf("expected detail profile attribution, got %+v", aliceDetail.Conversation.Agent)
	}
	aliceRel := make(map[string]bool)
	for _, rt := range aliceDetail.RelatedThreads {
		aliceRel[rt.ID] = true
	}
	if !aliceRel[child1ChatID] || !aliceRel[child2ChatID] || aliceRel[internalChildID] {
		t.Fatalf("unexpected non-admin related_threads: %+v", aliceDetail.RelatedThreads)
	}

	adminDetail, err := store.GetConversationDetail(ctx, orgID, adminID, true, rootChatID, nil, 50)
	if err != nil {
		t.Fatalf("GetConversationDetail(admin, root): %v", err)
	}
	adminRel := make(map[string]bool)
	for _, rt := range adminDetail.RelatedThreads {
		adminRel[rt.ID] = true
	}
	if !adminRel[child1ChatID] || !adminRel[child2ChatID] || !adminRel[internalChildID] {
		t.Fatalf("expected admin related_threads to include internal child chat, got %+v", adminDetail.RelatedThreads)
	}

	child1Detail, err := store.GetConversationDetail(ctx, orgID, aliceID, false, child1ChatID, nil, 50)
	if err != nil {
		t.Fatalf("GetConversationDetail(alice, child1): %v", err)
	}
	if len(child1Detail.RelatedThreads) != 1 || child1Detail.RelatedThreads[0].ID != child2ChatID {
		t.Fatalf("expected child1 related_threads=[child2], got %+v", child1Detail.RelatedThreads)
	}
}

func TestActivityConversationsIncludeTypedRoutineRunThreadsWhenBackgroundRequested(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("ApplyAllMigrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	deliveryChatID := crypto.UUIDv7()
	runChatID := crypto.UUIDv7()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}
	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Routine Activity Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, display_name, role)
		VALUES ($1, $2, 'alice@example.com', '', 'Alice', 'member')`, userID, orgID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES
		($1, $3, $4, 'Morning digest', false),
		($2, $3, $4, 'Morning digest — 2026-11-01T09:00:00.000000Z', true)`,
		deliveryChatID, runChatID, orgID, userID)
	mustExec(`UPDATE chats SET type = 'routine', parent_chat_id = $2 WHERE id = $1`, runChatID, deliveryChatID)

	store := analytics.NewStore(pool)
	visible, visibleCount, _, err := store.ListConversations(ctx, analytics.ConversationFilters{
		OrgID: orgID, Limit: 50,
	})
	if err != nil {
		t.Fatalf("ListConversations(visible): %v", err)
	}
	if visibleCount != 1 || len(visible) != 1 || visible[0].ID != deliveryChatID {
		t.Fatalf("expected only delivery chat without background, got count=%d rows=%+v", visibleCount, visible)
	}

	all, allCount, _, err := store.ListConversations(ctx, analytics.ConversationFilters{
		OrgID: orgID, IncludeBackground: true, Limit: 50,
	})
	if err != nil {
		t.Fatalf("ListConversations(background): %v", err)
	}
	if allCount != 2 || len(all) != 2 {
		t.Fatalf("expected delivery and run chats with background, got count=%d len=%d", allCount, len(all))
	}
	byID := make(map[string]analytics.ActivityConversationRow, len(all))
	for _, row := range all {
		byID[row.ID] = row
	}
	run := byID[runChatID]
	if run.Thread == nil || run.Thread.Type != "routine" || run.Thread.ParentChatID == nil || *run.Thread.ParentChatID != deliveryChatID {
		t.Fatalf("expected routine run thread linked to delivery chat, got %+v", run.Thread)
	}
	if delivery := byID[deliveryChatID]; delivery.Title == nil || *delivery.Title != "Morning digest" {
		t.Fatalf("expected delivery chat row, got %+v", delivery)
	}
}
