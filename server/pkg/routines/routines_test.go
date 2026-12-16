package routines_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/testutil"
)

type callerKey struct{}

func setupRoutineEnv(t *testing.T) (*pgxpool.Pool, string, string, string) {
	t.Helper()
	pool, connStr := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	orgID := crypto.UUIDv7()
	userID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member')`,
		userID, orgID,
	); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	return pool, connStr, orgID, userID
}

func TestRoutinesCRUDAndOneTimeRejection(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	store := routines.NewStore(pool)

	orch := &recordingOrchestrator{}
	mux := http.NewServeMux()
	h := routines.NewHandler(
		store,
		orch,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (routines.Caller, bool) {
			c, ok := ctx.Value(callerKey{}).(routines.Caller)
			return c, ok
		},
	)
	h.RegisterRoutes(mux)

	alice := routines.Caller{OrgID: orgID, UserID: userID}
	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req = req.WithContext(context.WithValue(req.Context(), callerKey{}, alice))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// Reject one-time reminders with 400 (G07).
	rec := doReq(http.MethodPost, "/api/v1/routines", map[string]any{
		"name":   "One shot",
		"kind":   "once",
		"run_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"prompt": "remind me",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for kind=once, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodPost, "/api/v1/routines", map[string]any{
		"name":     "RunAt rejected",
		"schedule": "0 9 * * *",
		"run_at":   time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		"prompt":   "remind me",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when run_at is set, got %d: %s", rec.Code, rec.Body.String())
	}

	// Create recurring Member-owned Routine without any legacy Agent (G08).
	rec = doReq(http.MethodPost, "/api/v1/routines", map[string]any{
		"name":     "Morning Digest",
		"schedule": "every 15m",
		"timezone": "America/New_York",
		"prompt":   "Summarize overnight updates.",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("create routine: %d %s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Routine routines.Routine `json:"routine"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode create: %v", err)
	}
	r := createResp.Routine
	if r.AgentID != nil {
		t.Fatalf("expected nil legacy agent_id, got %v", *r.AgentID)
	}
	if r.DeliveryChatID == nil || *r.DeliveryChatID == "" {
		t.Fatalf("expected auto-created delivery_chat_id")
	}
	if r.Schedule != "*/15 * * * *" || r.Timezone != "America/New_York" || r.Paused {
		t.Fatalf("unexpected routine fields: %+v", r)
	}

	// Run Now returns promptly with running receipt and forwards Unattended=true (G09).
	rec = doReq(http.MethodPost, "/api/v1/routines/"+r.ID+"/run", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("run now: %d %s", rec.Code, rec.Body.String())
	}
	var runNowResp struct {
		Run    routines.RoutineRun `json:"run"`
		ChatID *string             `json:"chat_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &runNowResp); err != nil {
		t.Fatalf("decode run now: %v", err)
	}
	if runNowResp.ChatID == nil || *runNowResp.ChatID != *r.DeliveryChatID {
		t.Fatalf("expected run now chat_id=%q, got %v", *r.DeliveryChatID, runNowResp.ChatID)
	}
	if !crypto.IsUUID(runNowResp.Run.ID) || runNowResp.Run.OccurrenceID == "" {
		t.Fatalf("expected valid run receipt ids, got %+v", runNowResp.Run)
	}
	if runNowResp.Run.Status != "queued" || orch.runRoutine != r.ID || orch.runRequest != runNowResp.Run.OccurrenceID {
		t.Fatalf("unexpected RunNow dispatch: %+v, %+v", orch, runNowResp.Run)
	}
	// Pause -> Resume -> List Runs -> Delete.
	rec = doReq(http.MethodPost, "/api/v1/routines/"+r.ID+"/pause", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("pause: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodPost, "/api/v1/routines/"+r.ID+"/resume", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("resume: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(http.MethodGet, "/api/v1/routines/"+r.ID+"/runs", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list runs: %d %s", rec.Code, rec.Body.String())
	}
	var runsResp struct {
		Runs []routines.Occurrence `json:"runs"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &runsResp)
	if len(runsResp.Runs) != 0 {
		t.Fatalf("unexpected runs list: %+v", runsResp.Runs)
	}
	rec = doReq(http.MethodDelete, "/api/v1/routines/"+r.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if len(orch.synced) != 3 || orch.synced[0].Paused || !orch.synced[1].Paused || orch.synced[2].Paused || orch.deleted != r.ID {
		t.Fatalf("unexpected routine lifecycle: %+v", orch)
	}
}

type recordingOrchestrator struct {
	synced     []routines.Routine
	runRoutine string
	runRequest string
	deleted    string
}

func (o *recordingOrchestrator) SyncRoutine(_ context.Context, r routines.Routine) error {
	o.synced = append(o.synced, r)
	return nil
}
func (o *recordingOrchestrator) RunRoutineNow(_ context.Context, routineID, requestID string) (string, error) {
	o.runRoutine, o.runRequest = routineID, requestID
	return requestID, nil
}
func (o *recordingOrchestrator) DeleteRoutine(_ context.Context, routineID string) error {
	o.deleted = routineID
	return nil
}

func TestUpdatePreservesDueNextRunAtOnNonTimingEdits(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	createTime := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	dueTime := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	editTime := time.Date(2026, 12, 1, 9, 0, 1, 0, time.UTC)

	now := createTime
	store := routines.NewStore(pool)
	store.SetClock(func() time.Time { return now })

	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Morning Digest",
		Schedule: "0 9 * * *",
		Timezone: "UTC",
		Prompt:   "Summarize overnight activity",
		Delivery: "thread",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}

	assertNextRunAt := func(r *routines.Routine, want *time.Time) {
		t.Helper()
		if want == nil {
			if r.NextRunAt != nil {
				t.Fatalf("expected next_run_at=nil, got %q", *r.NextRunAt)
			}
			return
		}
		if r.NextRunAt == nil {
			t.Fatalf("expected next_run_at=%s, got nil", want.Format(time.RFC3339))
		}
		got, err := time.Parse(time.RFC3339Nano, *r.NextRunAt)
		if err != nil {
			t.Fatalf("parse next_run_at %q: %v", *r.NextRunAt, err)
		}
		if !got.Equal(*want) {
			t.Fatalf("expected next_run_at=%s, got %s", want.Format(time.RFC3339), got.Format(time.RFC3339))
		}
	}
	assertNextRunAt(created, &dueTime)

	// Move clock 1 second past the 09:00 due time while the occurrence is due.
	now = editTime

	// 1. Renaming only must preserve the stored due next_run_at (not push it to tomorrow).
	newName := "Morning Digest (Renamed)"
	updated, err := store.Update(ctx, orgID, userID, created.ID, routines.UpdateInput{
		Name: &newName,
	})
	if err != nil {
		t.Fatalf("rename routine: %v", err)
	}
	assertNextRunAt(updated, &dueTime)

	// 2. Editing prompt, delivery mode, and delivery_chat_id must preserve next_run_at.
	altChatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, 'Alt Delivery')`,
		altChatID, orgID, userID,
	); err != nil {
		t.Fatalf("insert alt chat: %v", err)
	}
	newPrompt := "Summarize overnight activity with action items"
	newDelivery := "new_chat"
	updated, err = store.Update(ctx, orgID, userID, created.ID, routines.UpdateInput{
		Prompt:         &newPrompt,
		Delivery:       &newDelivery,
		DeliveryChatID: &altChatID,
	})
	if err != nil {
		t.Fatalf("update prompt/delivery: %v", err)
	}
	assertNextRunAt(updated, &dueTime)

	// 3. Full-form edit passing unchanged schedule, timezone, and enabled=true must also preserve next_run_at.
	sameSched := "0 9 * * *"
	sameTZ := "UTC"
	stillEnabled := true
	finalName := "Morning Digest Final"
	updated, err = store.Update(ctx, orgID, userID, created.ID, routines.UpdateInput{
		Name:     &finalName,
		Schedule: &sameSched,
		Timezone: &sameTZ,
		Enabled:  &stillEnabled,
	})
	if err != nil {
		t.Fatalf("full-form non-timing update: %v", err)
	}
	assertNextRunAt(updated, &dueTime)

	// 4. Editing schedule recomputes next_run_at strictly after now (09:00:01Z -> 10:00:00Z).
	tenAM := "0 10 * * *"
	wantTenAM := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	updated, err = store.Update(ctx, orgID, userID, created.ID, routines.UpdateInput{
		Schedule: &tenAM,
	})
	if err != nil {
		t.Fatalf("update schedule: %v", err)
	}
	assertNextRunAt(updated, &wantTenAM)

	// 5. Editing timezone recomputes next_run_at (10:00 America/New_York in EST == 15:00Z).
	nyTZ := "America/New_York"
	wantTenAMNY := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	updated, err = store.Update(ctx, orgID, userID, created.ID, routines.UpdateInput{
		Timezone: &nyTZ,
	})
	if err != nil {
		t.Fatalf("update timezone: %v", err)
	}
	assertNextRunAt(updated, &wantTenAMNY)

	// 6. Disabling clears next_run_at; re-enabling recomputes next_run_at from current clock.
	disabled := false
	updated, err = store.Update(ctx, orgID, userID, created.ID, routines.UpdateInput{
		Enabled: &disabled,
	})
	if err != nil {
		t.Fatalf("disable routine: %v", err)
	}
	assertNextRunAt(updated, nil)

	reEnabled := true
	updated, err = store.Update(ctx, orgID, userID, created.ID, routines.UpdateInput{
		Enabled: &reEnabled,
	})
	if err != nil {
		t.Fatalf("re-enable routine: %v", err)
	}
	assertNextRunAt(updated, &wantTenAMNY)

	// 7. If an enabled routine somehow has next_run_at IS NULL, a non-timing edit repairs it.
	if _, err := pool.Exec(ctx, `UPDATE agent_routines SET next_run_at = NULL WHERE id = $1::uuid`, created.ID); err != nil {
		t.Fatalf("clear next_run_at: %v", err)
	}
	repairedName := "Morning Digest Repaired"
	updated, err = store.Update(ctx, orgID, userID, created.ID, routines.UpdateInput{
		Name: &repairedName,
	})
	if err != nil {
		t.Fatalf("update with nil next_run_at: %v", err)
	}
	assertNextRunAt(updated, &wantTenAMNY)
}

func TestRunNowDeliveryChatConsistency(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()
	store := routines.NewStore(pool)
	orch := &recordingOrchestrator{}
	mux := http.NewServeMux()
	h := routines.NewHandler(
		store,
		orch,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (routines.Caller, bool) {
			c, ok := ctx.Value(callerKey{}).(routines.Caller)
			return c, ok
		},
	)
	h.RegisterRoutes(mux)

	alice := routines.Caller{OrgID: orgID, UserID: userID}
	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req = req.WithContext(context.WithValue(req.Context(), callerKey{}, alice))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. new_chat delivery MUST NOT return the stale routine.DeliveryChatID on RunNow.
	newChatRoutine, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Fresh Thread Digest",
		Schedule: "0 9 * * *",
		Timezone: "UTC",
		Prompt:   "Summarize.",
		Delivery: "new_chat",
	})
	if err != nil {
		t.Fatalf("create new_chat routine: %v", err)
	}
	rec := doReq(http.MethodPost, "/api/v1/routines/"+newChatRoutine.ID+"/run", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("run now new_chat: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Run    routines.RoutineRun `json:"run"`
		ChatID *string             `json:"chat_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode run now: %v", err)
	}
	if resp.ChatID != nil || resp.Run.ChatID != nil {
		t.Fatalf("expected nil chat_id for new_chat routine, got chat_id=%v run.chat_id=%v", resp.ChatID, resp.Run.ChatID)
	}

	// 2. thread delivery whose delivery_chat_id was archived MUST NOT return the archived chat_id.
	threadRoutine, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Archived Thread Digest",
		Schedule: "0 9 * * *",
		Timezone: "UTC",
		Prompt:   "Summarize.",
		Delivery: "thread",
	})
	if err != nil {
		t.Fatalf("create thread routine: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE chats SET archived_at = now() WHERE id = $1::uuid`, *threadRoutine.DeliveryChatID); err != nil {
		t.Fatalf("archive delivery chat: %v", err)
	}
	rec = doReq(http.MethodPost, "/api/v1/routines/"+threadRoutine.ID+"/run", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("run now archived thread: %d %s", rec.Code, rec.Body.String())
	}
	resp.ChatID = nil
	resp.Run = routines.RoutineRun{}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode run now archived: %v", err)
	}
	if resp.ChatID != nil || resp.Run.ChatID != nil {
		t.Fatalf("expected nil chat_id when delivery chat is archived, got chat_id=%v run.chat_id=%v", resp.ChatID, resp.Run.ChatID)
	}
}
