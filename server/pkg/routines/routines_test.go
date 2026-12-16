package routines_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/threads"
)

type callerKey struct{}

type recordingRunner struct {
	mu       sync.Mutex
	requests []routines.TaskRequest
	onRun    func(ctx context.Context, req routines.TaskRequest)
	failNext atomic.Bool
	failErr  error
}

func (r *recordingRunner) RunRoutineTask(ctx context.Context, req routines.TaskRequest) (routines.TaskResult, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	onRun := r.onRun
	r.mu.Unlock()
	if onRun != nil {
		onRun(ctx, req)
	}
	if r.failNext.Load() {
		err := r.failErr
		if err == nil {
			err = errors.New("task execution failed")
		}
		return routines.TaskResult{}, err
	}
	return routines.TaskResult{
		TaskID:  "task-" + req.OccurrenceID,
		Summary: "ok",
	}, nil
}

func (r *recordingRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.requests)
}

func (r *recordingRunner) last() routines.TaskRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests[len(r.requests)-1]
}

type stubNativeDisabler struct {
	mu       sync.Mutex
	disabled []string
	fail     bool
}

func (d *stubNativeDisabler) DisableNativeSchedule(_ context.Context, _ string, nativeID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail {
		return errors.New("upstream kagent unreachable")
	}
	d.disabled = append(d.disabled, nativeID)
	return nil
}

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
	runner := &recordingRunner{}
	sched := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/guild-assistant",
	})

	mux := http.NewServeMux()
	h := routines.NewHandler(
		store,
		sched,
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
	sched.Wait()
	if runner.count() != 1 {
		t.Fatalf("expected 1 run, got %d", runner.count())
	}
	lastReq := runner.last()
	if !lastReq.Unattended || lastReq.Scheduled || lastReq.DeliveryChatID != *r.DeliveryChatID {
		t.Fatalf("unexpected TaskRequest: %+v", lastReq)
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
	if len(runsResp.Runs) != 1 || runsResp.Runs[0].Status != "succeeded" {
		t.Fatalf("unexpected runs list: %+v", runsResp.Runs)
	}
	rec = doReq(http.MethodDelete, "/api/v1/routines/"+r.ID, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
}

func TestSchedulerConcurrentDoubleClaimAndRestartIdempotency(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	baseTime := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	store := routines.NewStore(pool)
	store.SetClock(func() time.Time { return baseTime })

	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Hourly Check",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Check health",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}

	// Override target kagent agent via Control Center org_kv (G08).
	if _, err := pool.Exec(ctx,
		`INSERT INTO org_kv (org_id, key, value) VALUES ($1, $2, 'kagent/routine-runner')`,
		orgID, org.KVRoutineKagentAgent,
	); err != nil {
		t.Fatalf("set routine_kagent_agent: %v", err)
	}

	dueTime := time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC)
	runner := &recordingRunner{}

	// Launch 8 concurrent scheduler replicas ticking at the exact same fire instant.
	const replicas = 8
	var wg sync.WaitGroup
	var totalDispatched atomic.Int64
	for i := 0; i < replicas; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sc := routines.NewScheduler(routines.SchedulerConfig{
				Pool:               pool,
				Store:              store,
				Runner:             runner,
				DefaultKagentAgent: "kagent/fallback",
				Now:                func() time.Time { return dueTime },
			})
			n, err := sc.Tick(ctx, dueTime)
			if err != nil {
				t.Errorf("tick error: %v", err)
				return
			}
			sc.Wait()
			totalDispatched.Add(int64(n))
		}()
	}
	wg.Wait()

	if totalDispatched.Load() != 1 || runner.count() != 1 {
		t.Fatalf("expected exactly 1 dispatch across %d replicas, got dispatched=%d runner=%d",
			replicas, totalDispatched.Load(), runner.count())
	}
	if got := runner.last().KagentAgent; got != "kagent/routine-runner" {
		t.Fatalf("expected Control Center routine_kagent_agent kagent/routine-runner, got %q", got)
	}
	if !runner.last().Unattended {
		t.Fatalf("expected Unattended=true on scheduled task")
	}

	// Simulate restart attempting to claim the exact same occurrence again: MUST NOT re-dispatch!
	restarted := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/fallback",
		Now:                func() time.Time { return dueTime },
	})
	occ, won, err := restarted.ClaimDueForRoutine(ctx, created.ID, dueTime)
	if err != nil {
		t.Fatalf("restarted claim: %v", err)
	}
	if won || occ != nil {
		t.Fatalf("restart must not double-claim already executed occurrence: won=%v occ=%+v", won, occ)
	}
	if runner.count() != 1 {
		t.Fatalf("expected runner count to stay 1 after restart, got %d", runner.count())
	}
}

func TestSchedulerAutoPauseAfterThreeFailuresAndReset(t *testing.T) {
	pool, connStr, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	listenConn, err := pgx.Connect(ctx, connStr)
	if err != nil {
		t.Fatalf("listen connect: %v", err)
	}
	defer listenConn.Close(ctx)
	if _, err := listenConn.Exec(ctx, "LISTEN "+routines.NotifyChannelRoutines); err != nil {
		t.Fatalf("listen routines: %v", err)
	}

	baseTime := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	store := routines.NewStore(pool)
	store.SetClock(func() time.Time { return baseTime })

	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Flaky Job",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Run check",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}

	runner := &recordingRunner{failErr: errors.New("upstream 503")}
	runner.failNext.Store(true)

	sc := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/guild-assistant",
	})

	// Failure 1 at 10:00
	if n, err := sc.Tick(ctx, baseTime.Add(1*time.Hour)); err != nil || n != 1 {
		t.Fatalf("tick 1: n=%d err=%v", n, err)
	}
	sc.Wait()
	// Failure 2 at 11:00
	if n, err := sc.Tick(ctx, baseTime.Add(2*time.Hour)); err != nil || n != 1 {
		t.Fatalf("tick 2: n=%d err=%v", n, err)
	}
	sc.Wait()
	r2, _ := store.GetByID(ctx, created.ID)
	if r2.ConsecutiveFailures != 2 || r2.Paused || r2.AutoPausedAt != nil {
		t.Fatalf("after 2 failures expected active with count=2, got %+v", r2)
	}

	// Failure 3 at 12:00 -> MUST auto-pause BEFORE any 4th run!
	if n, err := sc.Tick(ctx, baseTime.Add(3*time.Hour)); err != nil || n != 1 {
		t.Fatalf("tick 3: n=%d err=%v", n, err)
	}
	sc.Wait()
	r3, _ := store.GetByID(ctx, created.ID)
	if r3.ConsecutiveFailures != 3 || !r3.Paused || r3.Enabled || r3.AutoPausedAt == nil {
		t.Fatalf("after 3 failures expected auto-paused, got %+v", r3)
	}

	// Tick 4 at 13:00 MUST NOT dispatch!
	if n, err := sc.Tick(ctx, baseTime.Add(4*time.Hour)); err != nil || n != 0 {
		t.Fatalf("expected 0 dispatches after auto-pause, got n=%d err=%v", n, err)
	}
	sc.Wait()
	if runner.count() != 3 {
		t.Fatalf("expected runner count 3, got %d", runner.count())
	}

	// Delivery Thread must contain exactly 3 failure notices (one per failed scheduled run).
	var noticeCount int
	if err := pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'system_message'`,
		*created.DeliveryChatID,
	).Scan(&noticeCount); err != nil {
		t.Fatalf("count notices: %v", err)
	}
	if noticeCount != 3 {
		t.Fatalf("expected 3 failure notices in delivery thread, got %d", noticeCount)
	}

	// Resume resets consecutive_failures=0 and clears auto_paused_at.
	resumed, err := store.Resume(ctx, orgID, userID, created.ID)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if resumed.Paused || !resumed.Enabled || resumed.ConsecutiveFailures != 0 || resumed.AutoPausedAt != nil {
		t.Fatalf("resume did not reset failure state: %+v", resumed)
	}

	// One failure followed by a success resets consecutive_failures back to 0.
	if _, err := sc.Tick(ctx, baseTime.Add(5*time.Hour)); err != nil {
		t.Fatalf("tick after resume: %v", err)
	}
	sc.Wait()
	runner.failNext.Store(false)
	if _, err := sc.Tick(ctx, baseTime.Add(6*time.Hour)); err != nil {
		t.Fatalf("tick success: %v", err)
	}
	sc.Wait()
	rFinal, _ := store.GetByID(ctx, created.ID)
	if rFinal.ConsecutiveFailures != 0 || rFinal.Paused {
		t.Fatalf("expected success to reset consecutive_failures to 0, got %+v", rFinal)
	}

	// Verify guild_routines NOTIFY received auto_paused event.
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	sawAutoPaused := false
	for i := 0; i < 10; i++ {
		n, err := listenConn.WaitForNotification(waitCtx)
		if err != nil {
			break
		}
		if strings.Contains(n.Payload, `"auto_paused"`) {
			sawAutoPaused = true
			break
		}
	}
	if !sawAutoPaused {
		t.Fatalf("expected guild_routines notification with action=auto_paused")
	}
}

func TestMissingAgentConfigPreservesRoutineAndHistory(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	store := routines.NewStore(pool)
	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Config Guard",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Test",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	sc := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             &recordingRunner{},
		DefaultKagentAgent: "", // missing both org_kv and fallback!
	})
	occ, err := sc.RunNow(ctx, orgID, userID, created.ID)
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	if occ.Status != "failed" || occ.ErrorText == nil || !strings.Contains(*occ.ErrorText, "routine_kagent_agent") {
		t.Fatalf("expected actionable config error, got status=%s err=%v", occ.Status, occ.ErrorText)
	}
	// Routine and delivery Thread are preserved.
	preserved, err := store.Get(ctx, orgID, userID, created.ID)
	if err != nil || preserved.DeliveryChatID == nil {
		t.Fatalf("routine or delivery thread lost: %v %+v", err, preserved)
	}
}

func TestNativeScheduleCutoverDisablesUpstreamFirst(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	store := routines.NewStore(pool)
	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Legacy Native Routine",
		Schedule: "0 8 * * *",
		Timezone: "UTC",
		Prompt:   "Daily report",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	nativeID := crypto.UUIDv7()
	// Simulate an existing routine still attached to a legacy native kagent schedule.
	if _, err := pool.Exec(ctx,
		`UPDATE agent_routines SET kagent_schedule_id = $2::uuid, next_run_at = NULL WHERE id = $1::uuid`,
		created.ID, nativeID,
	); err != nil {
		t.Fatalf("set kagent_schedule_id: %v", err)
	}
	// Add a historical occurrence to confirm history is preserved across cutover.
	if _, err := pool.Exec(ctx,
		`INSERT INTO routine_occurrences (id, routine_id, occurrence_key, scheduled_for, status, settled_at)
		 VALUES ($1, $2, 'legacy:1', now() - interval '1 day', 'succeeded', now() - interval '1 day')`,
		crypto.UUIDv7(), created.ID,
	); err != nil {
		t.Fatalf("insert historical occurrence: %v", err)
	}

	// 1. If upstream disable fails, cutover MUST abort without clearing kagent_schedule_id or activating Guild scheduling.
	failingDisabler := &stubNativeDisabler{fail: true}
	if _, err := store.CutoverNativeSchedule(ctx, created.ID, failingDisabler); err == nil {
		t.Fatalf("expected cutover error when upstream disable fails")
	}
	stillNative, _ := store.GetByID(ctx, created.ID)
	if stillNative.KagentScheduleID == nil || *stillNative.KagentScheduleID != nativeID || stillNative.NextRunAt != nil {
		t.Fatalf("failed cutover mutated routine state: %+v", stillNative)
	}

	// 2. When upstream disable succeeds, kagent_schedule_id moves to retired_native_schedule_id and Guild next_run_at activates.
	okDisabler := &stubNativeDisabler{}
	cut, err := store.CutoverNativeSchedule(ctx, created.ID, okDisabler)
	if err != nil {
		t.Fatalf("cutover succeeded path: %v", err)
	}
	if len(okDisabler.disabled) != 1 || okDisabler.disabled[0] != nativeID {
		t.Fatalf("expected upstream disable called for %s, got %v", nativeID, okDisabler.disabled)
	}
	if cut.KagentScheduleID != nil {
		t.Fatalf("expected kagent_schedule_id cleared, got %v", *cut.KagentScheduleID)
	}
	if cut.RetiredNativeScheduleID == nil || *cut.RetiredNativeScheduleID != nativeID {
		t.Fatalf("expected retired_native_schedule_id=%s, got %v", nativeID, cut.RetiredNativeScheduleID)
	}
	if cut.NextRunAt == nil {
		t.Fatalf("expected Guild next_run_at activated after cutover")
	}

	// 3. Historical occurrence preserved intact.
	runs, err := store.ListOccurrences(ctx, created.ID, 10, nil)
	if err != nil || len(runs) != 1 || runs[0].OccurrenceKey != "legacy:1" {
		t.Fatalf("historical occurrence not preserved: %v %+v", err, runs)
	}
}

func TestDeliveryNewChatCreatesFreshThreadPerOccurrence(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	baseTime := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	store := routines.NewStore(pool)
	store.SetClock(func() time.Time { return baseTime })

	newChatRoutine, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Fresh Thread Digest",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Summarize updates",
		Delivery: "new_chat",
	})
	if err != nil {
		t.Fatalf("create new_chat routine: %v", err)
	}
	initialChatID := ""
	if newChatRoutine.DeliveryChatID != nil {
		initialChatID = *newChatRoutine.DeliveryChatID
	}

	sameChatRoutine, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Same Thread Digest",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Summarize updates",
		Delivery: "thread",
	})
	if err != nil {
		t.Fatalf("create thread routine: %v", err)
	}

	runner := &recordingRunner{}
	sc := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/guild-assistant",
	})

	// Run 2 scheduled ticks + 1 manual RunNow.
	if n, err := sc.Tick(ctx, baseTime.Add(1*time.Hour)); err != nil || n != 2 {
		t.Fatalf("tick 1: n=%d err=%v", n, err)
	}
	sc.Wait()
	if n, err := sc.Tick(ctx, baseTime.Add(2*time.Hour)); err != nil || n != 2 {
		t.Fatalf("tick 2: n=%d err=%v", n, err)
	}
	sc.Wait()
	manualOcc, err := sc.RunNow(ctx, orgID, userID, newChatRoutine.ID)
	if err != nil {
		t.Fatalf("RunNow new_chat: %v", err)
	}
	if manualOcc.DeliveryChatID == nil || *manualOcc.DeliveryChatID == "" || *manualOcc.DeliveryChatID == initialChatID {
		t.Fatalf("expected fresh DeliveryChatID on manual RunNow, got %v (initial=%q)", manualOcc.DeliveryChatID, initialChatID)
	}
	sc.Wait()

	runner.mu.Lock()
	reqs := append([]routines.TaskRequest(nil), runner.requests...)
	runner.mu.Unlock()

	newChatIDs := map[string]bool{}
	var sameChatIDs []string
	for _, req := range reqs {
		if req.RoutineID == newChatRoutine.ID {
			if req.DeliveryChatID == "" {
				t.Fatalf("new_chat occurrence missing DeliveryChatID")
			}
			if req.DeliveryChatID == initialChatID {
				t.Fatalf("new_chat occurrence reused routine's initial DeliveryChatID %q", initialChatID)
			}
			if newChatIDs[req.DeliveryChatID] {
				t.Fatalf("new_chat occurrence reused previous run's chat %q", req.DeliveryChatID)
			}
			newChatIDs[req.DeliveryChatID] = true

			var ownerID string
			if err := pool.QueryRow(ctx, `SELECT user_id::text FROM chats WHERE id = $1::uuid AND org_id = $2::uuid`, req.DeliveryChatID, orgID).Scan(&ownerID); err != nil {
				t.Fatalf("fresh delivery chat %s missing from chats: %v", req.DeliveryChatID, err)
			}
			if ownerID != userID {
				t.Fatalf("fresh delivery chat owned by %s, want %s", ownerID, userID)
			}
		} else if req.RoutineID == sameChatRoutine.ID {
			sameChatIDs = append(sameChatIDs, req.DeliveryChatID)
		}
	}
	if len(newChatIDs) != 3 {
		t.Fatalf("expected 3 distinct delivery threads for new_chat routine, got %d", len(newChatIDs))
	}
	if len(sameChatIDs) != 2 || sameChatIDs[0] != *sameChatRoutine.DeliveryChatID || sameChatIDs[1] != *sameChatRoutine.DeliveryChatID {
		t.Fatalf("expected thread-mode routine to reuse %q, got %v", *sameChatRoutine.DeliveryChatID, sameChatIDs)
	}
}

type funcRunner struct {
	fn func(ctx context.Context, req routines.TaskRequest) (routines.TaskResult, error)
}

func (f funcRunner) RunRoutineTask(ctx context.Context, req routines.TaskRequest) (routines.TaskResult, error) {
	return f.fn(ctx, req)
}

func TestSchedulerConcurrentBoundedWorkersAndRunTimeout(t *testing.T) {
	pool, _, orgID, aliceID := setupRoutineEnv(t)
	ctx := context.Background()

	bobID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'bob@example.com', '', 'member')`,
		bobID, orgID,
	); err != nil {
		t.Fatalf("insert bob: %v", err)
	}

	baseTime := time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)
	store := routines.NewStore(pool)
	store.SetClock(func() time.Time { return baseTime })

	slowRoutine, err := store.Create(ctx, orgID, aliceID, routines.CreateInput{
		Name:     "Alice Slow",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Slow job",
	})
	if err != nil {
		t.Fatalf("create slow routine: %v", err)
	}
	fastRoutine, err := store.Create(ctx, orgID, bobID, routines.CreateInput{
		Name:     "Bob Fast",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Fast job",
	})
	if err != nil {
		t.Fatalf("create fast routine: %v", err)
	}

	// Part 1: Slow routine MUST NOT block Tick or delay Bob's routine!
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})
	fastDone := make(chan struct{})
	runner := funcRunner{fn: func(runCtx context.Context, req routines.TaskRequest) (routines.TaskResult, error) {
		if req.RoutineID == slowRoutine.ID {
			close(slowStarted)
			select {
			case <-releaseSlow:
				return routines.TaskResult{TaskID: "slow-ok"}, nil
			case <-runCtx.Done():
				return routines.TaskResult{}, runCtx.Err()
			}
		}
		if req.RoutineID == fastRoutine.ID {
			defer close(fastDone)
		}
		return routines.TaskResult{TaskID: "fast-ok"}, nil
	}}

	sc := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/guild-assistant",
		MaxConcurrency:     4,
		RunTimeout:         5 * time.Second,
	})

	tickStart := time.Now()
	n, err := sc.Tick(ctx, baseTime.Add(1*time.Hour))
	if err != nil || n != 2 {
		t.Fatalf("tick: n=%d err=%v", n, err)
	}
	if time.Since(tickStart) > time.Second {
		t.Fatalf("Tick blocked on slow routine: took %v", time.Since(tickStart))
	}
	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("slow routine did not start")
	}
	// Bob's routine MUST finish while Alice's is still blocked!
	select {
	case <-fastDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("fast routine was delayed by slow routine")
	}
	close(releaseSlow)
	sc.Wait()

	// Part 2: Bounded maxConcurrency=2 across 5 concurrent routines.
	var active atomic.Int32
	var peak atomic.Int32
	var completed atomic.Int32
	boundedStore := routines.NewStore(pool)
	boundedBase := time.Date(2026, 8, 2, 9, 0, 0, 0, time.UTC)
	boundedStore.SetClock(func() time.Time { return boundedBase })
	for i := 0; i < 5; i++ {
		if _, err := boundedStore.Create(ctx, orgID, bobID, routines.CreateInput{
			Name:     "Batch Job",
			Schedule: "0 * * * *",
			Timezone: "UTC",
			Prompt:   "Work",
		}); err != nil {
			t.Fatalf("create batch routine %d: %v", i, err)
		}
	}
	boundedSC := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              boundedStore,
		DefaultKagentAgent: "kagent/guild-assistant",
		MaxConcurrency:     2,
		RunTimeout:         5 * time.Second,
		Runner: funcRunner{fn: func(_ context.Context, _ routines.TaskRequest) (routines.TaskResult, error) {
			cur := active.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond)
			active.Add(-1)
			completed.Add(1)
			return routines.TaskResult{TaskID: "ok"}, nil
		}},
	})
	n, err = boundedSC.Tick(ctx, boundedBase.Add(1*time.Hour))
	if err != nil || n < 5 {
		t.Fatalf("bounded tick: n=%d err=%v", n, err)
	}
	boundedSC.Wait()
	if peak.Load() > 2 {
		t.Fatalf("concurrency exceeded MaxConcurrency=2: peak=%d", peak.Load())
	}
	if completed.Load() < 5 {
		t.Fatalf("expected at least 5 completed runs, got %d", completed.Load())
	}

	// Part 3: Per-run RunTimeout cancels stuck routine and settles it to failed.
	timeoutBase := time.Date(2026, 8, 3, 9, 0, 0, 0, time.UTC)
	store.SetClock(func() time.Time { return timeoutBase })
	stuckRoutine, err := store.Create(ctx, orgID, aliceID, routines.CreateInput{
		Name:     "Stuck Job",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Hang forever",
	})
	if err != nil {
		t.Fatalf("create stuck routine: %v", err)
	}
	timeoutSC := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		DefaultKagentAgent: "kagent/guild-assistant",
		MaxConcurrency:     2,
		RunTimeout:         80 * time.Millisecond,
		Runner: funcRunner{fn: func(runCtx context.Context, _ routines.TaskRequest) (routines.TaskResult, error) {
			<-runCtx.Done()
			return routines.TaskResult{}, runCtx.Err()
		}},
	})
	if n, err := timeoutSC.Tick(ctx, timeoutBase.Add(1*time.Hour)); err != nil || n == 0 {
		t.Fatalf("timeout tick: n=%d err=%v", n, err)
	}
	timeoutSC.Wait()
	runs, err := store.ListOccurrences(ctx, stuckRoutine.ID, 5, nil)
	if err != nil || len(runs) != 1 {
		t.Fatalf("list stuck runs: len=%d err=%v", len(runs), err)
	}
	if runs[0].Status != "failed" || runs[0].ErrorText == nil || !strings.Contains(*runs[0].ErrorText, "deadline exceeded") {
		t.Fatalf("expected timed-out occurrence settled to failed with deadline exceeded, got status=%s err=%v", runs[0].Status, runs[0].ErrorText)
	}
}

func TestSchedulerRecoversExpiredPreDispatchClaims(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	baseTime := time.Date(2026, 9, 1, 9, 0, 0, 0, time.UTC)
	store := routines.NewStore(pool)
	store.SetClock(func() time.Time { return baseTime })

	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Crash Recovery Job",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Must not be skipped",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}

	dueTime := baseTime.Add(1 * time.Hour) // 10:00
	// Simulate Worker A claiming the 10:00 occurrence (advancing next_run_at to 11:00)
	// and crashing BEFORE dispatching to kagent.
	crashedWorker := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		DefaultKagentAgent: "kagent/guild-assistant",
		WorkerID:           "worker-crashed",
		LeaseDuration:      2 * time.Minute,
		Now:                func() time.Time { return dueTime },
	})
	occ, won, err := crashedWorker.ClaimDueForRoutine(ctx, created.ID, dueTime)
	if err != nil || !won || occ == nil {
		t.Fatalf("crashed worker claim: won=%v occ=%+v err=%v", won, occ, err)
	}
	// Confirm next_run_at already advanced to 11:00 so normal due-claim will not see 10:00!
	afterClaim, _ := store.GetByID(ctx, created.ID)
	if afterClaim.NextRunAt == nil || !strings.Contains(*afterClaim.NextRunAt, "11:00:00") {
		t.Fatalf("expected next_run_at advanced to 11:00, got %v", afterClaim.NextRunAt)
	}

	// Also insert an already-dispatched row (kagent_task_id IS NOT NULL) with expired lease
	// to prove recovery NEVER re-dispatches already-dispatched occurrences!
	dispatchedID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO routine_occurrences
		   (id, routine_id, occurrence_key, scheduled_for, status, kagent_task_id, claimed_by, lease_until)
		 VALUES ($1, $2, 'already-dispatched', $3, 'claimed', 'task-existing', 'worker-old', $4)`,
		dispatchedID, created.ID, baseTime, dueTime,
	); err != nil {
		t.Fatalf("insert already-dispatched occurrence: %v", err)
	}

	// 4 concurrent healthy replicas tick after lease expiry (10:05 < 11:00 next_run_at).
	recoveryTime := dueTime.Add(5 * time.Minute)
	runner := &recordingRunner{}
	const replicas = 4
	var wg sync.WaitGroup
	var totalRecovered atomic.Int64
	for i := 0; i < replicas; i++ {
		wg.Add(1)
		workerName := "worker-healthy-" + string(rune('a'+i))
		go func(wid string) {
			defer wg.Done()
			sc := routines.NewScheduler(routines.SchedulerConfig{
				Pool:               pool,
				Store:              store,
				Runner:             runner,
				DefaultKagentAgent: "kagent/guild-assistant",
				WorkerID:           wid,
				LeaseDuration:      2 * time.Minute,
				Now:                func() time.Time { return recoveryTime },
			})
			n, err := sc.Tick(ctx, recoveryTime)
			if err != nil {
				t.Errorf("recovery tick (%s): %v", wid, err)
				return
			}
			sc.Wait()
			totalRecovered.Add(int64(n))
		}(workerName)
	}
	wg.Wait()

	if totalRecovered.Load() != 1 || runner.count() != 1 {
		t.Fatalf("expected exactly 1 recovered execution across %d replicas, got recovered=%d runner=%d",
			replicas, totalRecovered.Load(), runner.count())
	}
	req := runner.last()
	if req.OccurrenceID != occ.ID {
		t.Fatalf("expected recovered occurrence %s, got %s", occ.ID, req.OccurrenceID)
	}

	// Verify DB row settled to succeeded and claimed_by updated to a healthy worker.
	var status, claimedBy string
	if err := pool.QueryRow(ctx,
		`SELECT status, claimed_by FROM routine_occurrences WHERE id = $1::uuid`, occ.ID,
	).Scan(&status, &claimedBy); err != nil {
		t.Fatalf("query recovered occurrence: %v", err)
	}
	if status != "succeeded" {
		t.Fatalf("expected recovered occurrence status=succeeded, got %q", status)
	}
	if !strings.HasPrefix(claimedBy, "worker-healthy-") {
		t.Fatalf("expected claimed_by updated to healthy worker, got %q", claimedBy)
	}
}

func TestRoutineRunsReturnNavigableAgentRunRecords(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	store := routines.NewStore(pool)
	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Daily Digest",
		Schedule: "0 9 * * *",
		Timezone: "UTC",
		Prompt:   "Summarize updates",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}

	// Link an Agent and agent_thread + agent_runs rows to test joined AgentRun records.
	agentID := crypto.UUIDv7()
	threadID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, model, visibility)
		 VALUES ($1, $2, $3, 'Digest Runner', 'gpt-5', 'org')`,
		agentID, orgID, userID,
	); err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE agent_routines SET agent_id = $2 WHERE id = $1`,
		created.ID, agentID,
	); err != nil {
		t.Fatalf("link routine agent: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, title, type)
		 VALUES ($1, $2, $3, $4, 'Daily Digest', 'user')`,
		threadID, agentID, *created.DeliveryChatID, userID,
	); err != nil {
		t.Fatalf("insert agent_thread: %v", err)
	}

	succeededRunID := crypto.UUIDv7()
	cancelledRunID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, routine_id, trigger, status, summary, tokens, started_at, finished_at)
		 VALUES ($1, $2, $3, $4, $5, 'manual', 'succeeded', 'All systems healthy.', 420, now() - interval '2 minutes', now() - interval '1 minute')`,
		succeededRunID, agentID, userID, threadID, created.ID,
	); err != nil {
		t.Fatalf("insert succeeded run: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO agent_runs (id, agent_id, user_id, thread_id, routine_id, trigger, status, error_message, tokens, started_at, finished_at)
		 VALUES ($1, $2, $3, $4, $5, 'routine', 'cancelled', 'deadline exceeded', 55, now() - interval '1 minute', now())`,
		cancelledRunID, agentID, userID, threadID, created.ID,
	); err != nil {
		t.Fatalf("insert cancelled run: %v", err)
	}

	occ1 := crypto.UUIDv7()
	occ2 := crypto.UUIDv7()
	occQueued := crypto.UUIDv7()
	t1 := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 6, 2, 9, 0, 0, 0, time.UTC)
	t3 := time.Date(2026, 6, 3, 9, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx,
		`INSERT INTO routine_occurrences (id, routine_id, occurrence_key, scheduled_for, status, run_id, settled_at)
		 VALUES
		   ($1, $4, 'manual:m1', $5, 'succeeded', $8, now()),
		   ($2, $4, 'sched:s2', $6, 'failed', $9, now()),
		   ($3, $4, 'sched:s3', $7, 'claimed', NULL, NULL)`,
		occ1, occ2, occQueued, created.ID, t1, t2, t3, succeededRunID, cancelledRunID,
	); err != nil {
		t.Fatalf("insert occurrences: %v", err)
	}

	mux := http.NewServeMux()
	h := routines.NewHandler(
		store,
		nil,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (routines.Caller, bool) {
			c, ok := ctx.Value(callerKey{}).(routines.Caller)
			return c, ok
		},
	)
	h.RegisterRoutes(mux)

	alice := routines.Caller{OrgID: orgID, UserID: userID}
	for _, path := range []string{
		"/api/v1/routines/" + created.ID + "/runs",
		"/api/v1/agents/" + agentID + "/routines/" + created.ID + "/runs",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(context.WithValue(req.Context(), callerKey{}, alice))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		var resp struct {
			Runs []routines.RoutineRun `json:"runs"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		if len(resp.Runs) != 3 {
			t.Fatalf("GET %s: expected 3 runs, got %d", path, len(resp.Runs))
		}
		// Ordered newest first: t3 (queued/unlinked), t2 (cancelled), t1 (succeeded).
		rQueued := resp.Runs[0]
		if rQueued.ID != occQueued || rQueued.OccurrenceID != occQueued || rQueued.Status != "queued" || rQueued.Trigger != "routine" {
			t.Fatalf("GET %s: unexpected queued run: %+v", path, rQueued)
		}
		if rQueued.ChatID == nil || *rQueued.ChatID != *created.DeliveryChatID || rQueued.ScheduledFor == "" {
			t.Fatalf("GET %s: expected delivery chat_id and scheduled_for on queued run: %+v", path, rQueued)
		}

		rCancelled := resp.Runs[1]
		if rCancelled.ID != cancelledRunID || rCancelled.OccurrenceID != occ2 || rCancelled.Status != "cancelled" || rCancelled.Trigger != "routine" {
			t.Fatalf("GET %s: unexpected cancelled run: %+v", path, rCancelled)
		}
		if rCancelled.ErrorMessage == nil || *rCancelled.ErrorMessage != "deadline exceeded" || rCancelled.Tokens != 55 {
			t.Fatalf("GET %s: expected error_message & tokens on cancelled run: %+v", path, rCancelled)
		}

		rOK := resp.Runs[2]
		if rOK.ID != succeededRunID || rOK.OccurrenceID != occ1 || rOK.Status != "succeeded" || rOK.Trigger != "manual" {
			t.Fatalf("GET %s: unexpected succeeded run: %+v", path, rOK)
		}
		if rOK.AgentID == nil || *rOK.AgentID != agentID || rOK.ChatID == nil || *rOK.ChatID != *created.DeliveryChatID {
			t.Fatalf("GET %s: expected agent_id and chat_id on succeeded run: %+v", path, rOK)
		}
		if rOK.Summary == nil || *rOK.Summary != "All systems healthy." || rOK.Tokens != 420 || rOK.StartedAt == nil || rOK.FinishedAt == nil {
			t.Fatalf("GET %s: expected summary/tokens/timestamps on succeeded run: %+v", path, rOK)
		}
	}
}

func TestSchedulerReplacesArchivedAndDeletedDeliveryThreads(t *testing.T) {
	pool, connStr, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	listenConn, err := pgx.Connect(ctx, connStr)
	if err != nil {
		t.Fatalf("listen connect: %v", err)
	}
	defer listenConn.Close(ctx)
	if _, err := listenConn.Exec(ctx, "LISTEN "+routines.NotifyChannelRoutines); err != nil {
		t.Fatalf("listen routines: %v", err)
	}
	if _, err := listenConn.Exec(ctx, "LISTEN "+routines.NotifyChannelWorkspace); err != nil {
		t.Fatalf("listen workspace: %v", err)
	}

	baseTime := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	store := routines.NewStore(pool)
	store.SetClock(func() time.Time { return baseTime })

	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Morning Briefing",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Send daily briefing",
		Delivery: "thread",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}
	if created.DeliveryChatID == nil || *created.DeliveryChatID == "" {
		t.Fatalf("expected initial delivery_chat_id")
	}
	initialChatID := *created.DeliveryChatID

	runner := &recordingRunner{}
	sc := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/routine-runner",
	})

	// Drain initial "created" notification.
	drainCtx, drainCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	for {
		if _, err := listenConn.WaitForNotification(drainCtx); err != nil {
			break
		}
	}
	drainCancel()

	// 1. Archive the delivery Thread -> scheduled Tick must create & persist an active replacement Thread.
	if _, err := pool.Exec(ctx, `UPDATE chats SET archived_at = now() WHERE id = $1::uuid`, initialChatID); err != nil {
		t.Fatalf("archive delivery chat: %v", err)
	}

	n, err := sc.Tick(ctx, baseTime.Add(1*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("tick after archive: n=%d err=%v", n, err)
	}
	sc.Wait()

	if runner.count() != 1 {
		t.Fatalf("expected 1 run after archive, got %d", runner.count())
	}
	archivedReplacementID := runner.last().DeliveryChatID
	if archivedReplacementID == "" || archivedReplacementID == initialChatID {
		t.Fatalf("expected fresh replacement delivery_chat_id after archive, got %q (initial=%q)", archivedReplacementID, initialChatID)
	}

	afterArchive, err := store.GetByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("get routine after archive: %v", err)
	}
	if afterArchive.DeliveryChatID == nil || *afterArchive.DeliveryChatID != archivedReplacementID {
		t.Fatalf("expected persisted delivery_chat_id=%q after archive, got %v", archivedReplacementID, afterArchive.DeliveryChatID)
	}
	if afterArchive.ConsecutiveFailures != 0 || afterArchive.Paused {
		t.Fatalf("expected routine active with 0 failures after archive replacement, got %+v", afterArchive)
	}

	var isActive bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM chats
		   WHERE id = $1::uuid AND org_id = $2::uuid AND user_id = $3::uuid
		     AND archived_at IS NULL AND deleted_at IS NULL
		 )`,
		archivedReplacementID, orgID, userID,
	).Scan(&isActive); err != nil || !isActive {
		t.Fatalf("expected active replacement chat %s in DB: active=%v err=%v", archivedReplacementID, isActive, err)
	}

	// Verify both guild_routines (updated) and guild_workspace (chats) notifications arrived.
	sawRoutineUpdated := false
	sawWorkspaceChats := false
	waitNotifCtx, waitNotifCancel := context.WithTimeout(ctx, 2*time.Second)
	for !(sawRoutineUpdated && sawWorkspaceChats) {
		notif, err := listenConn.WaitForNotification(waitNotifCtx)
		if err != nil {
			break
		}
		if notif.Channel == routines.NotifyChannelRoutines && strings.Contains(notif.Payload, `"updated"`) {
			sawRoutineUpdated = true
		}
		if notif.Channel == routines.NotifyChannelWorkspace && strings.Contains(notif.Payload, `"chats"`) {
			sawWorkspaceChats = true
		}
	}
	waitNotifCancel()
	if !sawRoutineUpdated {
		t.Fatalf("expected guild_routines notification with action=updated on replacement")
	}
	if !sawWorkspaceChats {
		t.Fatalf("expected guild_workspace notification with parts=chats on replacement")
	}

	// 2. Delete the replacement delivery Thread -> manual RunNow must create & persist another active replacement Thread.
	if _, err := pool.Exec(ctx, `UPDATE chats SET deleted_at = now() WHERE id = $1::uuid`, archivedReplacementID); err != nil {
		t.Fatalf("delete delivery chat: %v", err)
	}

	occ, err := sc.RunNow(ctx, orgID, userID, created.ID)
	if err != nil {
		t.Fatalf("RunNow after delete: %v", err)
	}
	if occ.Status != "running" {
		t.Fatalf("expected running occurrence receipt from RunNow, got status=%s err=%v", occ.Status, occ.ErrorText)
	}
	sc.Wait()
	if runner.count() != 2 {
		t.Fatalf("expected 2 runs total, got %d", runner.count())
	}
	settledRuns, err := store.ListOccurrences(ctx, created.ID, 5, nil)
	if err != nil || len(settledRuns) == 0 || settledRuns[0].ID != occ.ID || settledRuns[0].Status != "succeeded" {
		t.Fatalf("expected settled succeeded occurrence after delete replacement, got err=%v runs=%+v", err, settledRuns)
	}
	deletedReplacementID := runner.last().DeliveryChatID
	if deletedReplacementID == "" || deletedReplacementID == archivedReplacementID || deletedReplacementID == initialChatID {
		t.Fatalf("expected fresh replacement delivery_chat_id after delete, got %q", deletedReplacementID)
	}
	if occ.DeliveryChatID == nil || *occ.DeliveryChatID != deletedReplacementID {
		t.Fatalf("expected occurrence delivery_chat_id=%q, got %v", deletedReplacementID, occ.DeliveryChatID)
	}

	afterDelete, err := store.GetByID(ctx, created.ID)
	if err != nil {
		t.Fatalf("get routine after delete: %v", err)
	}
	if afterDelete.DeliveryChatID == nil || *afterDelete.DeliveryChatID != deletedReplacementID {
		t.Fatalf("expected persisted delivery_chat_id=%q after delete, got %v", deletedReplacementID, afterDelete.DeliveryChatID)
	}

	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (
		   SELECT 1 FROM chats
		   WHERE id = $1::uuid AND org_id = $2::uuid AND user_id = $3::uuid
		     AND archived_at IS NULL AND deleted_at IS NULL
		 )`,
		deletedReplacementID, orgID, userID,
	).Scan(&isActive); err != nil || !isActive {
		t.Fatalf("expected active replacement chat %s in DB after delete: active=%v err=%v", deletedReplacementID, isActive, err)
	}
}

func TestRoutineSchedulerRecoversAndReconcilesRunningOccurrences(t *testing.T) {
	t.Run("crash before dispatch with expired or null lease reclaims and executes", func(t *testing.T) {
		pool, _, orgID, userID := setupRoutineEnv(t)
		ctx := context.Background()

		baseTime := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
		store := routines.NewStore(pool)
		store.SetClock(func() time.Time { return baseTime })

		created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
			Name:     "Pre-Dispatch Running Crash",
			Schedule: "0 * * * *",
			Timezone: "UTC",
			Prompt:   "Run check",
		})
		if err != nil {
			t.Fatalf("create routine: %v", err)
		}
		// Advance next_run_at past recoveryTime so only reconciliation touches these rows.
		if _, err := pool.Exec(ctx,
			`UPDATE agent_routines SET next_run_at = $2 WHERE id = $1::uuid`,
			created.ID, baseTime.Add(2*time.Hour),
		); err != nil {
			t.Fatalf("advance next_run_at: %v", err)
		}

		dueTime := baseTime.Add(1 * time.Hour)
		expiredOccID := crypto.UUIDv7()
		nullLeaseOccID := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			`INSERT INTO routine_occurrences
			   (id, routine_id, occurrence_key, scheduled_for, status, claimed_by, lease_until)
			 VALUES
			   ($1, $3, 'sched:expired-running', $4, 'running', 'dead-worker', $5),
			   ($2, $3, 'sched:null-lease-running', $4, 'running', 'dead-worker', NULL)`,
			expiredOccID, nullLeaseOccID, created.ID, dueTime, dueTime.Add(2*time.Minute),
		); err != nil {
			t.Fatalf("insert stranded running occurrences: %v", err)
		}

		recoveryTime := dueTime.Add(5 * time.Minute)
		runner := &recordingRunner{}
		sc := routines.NewScheduler(routines.SchedulerConfig{
			Pool:               pool,
			Store:              store,
			Runner:             runner,
			DefaultKagentAgent: "kagent/guild-assistant",
			WorkerID:           "worker-recover",
			LeaseDuration:      2 * time.Minute,
			Now:                func() time.Time { return recoveryTime },
		})

		n, err := sc.Tick(ctx, recoveryTime)
		if err != nil {
			t.Fatalf("Tick: %v", err)
		}
		sc.Wait()

		if n != 2 || runner.count() != 2 {
			t.Fatalf("expected 2 reclaimed executions, got n=%d runner=%d", n, runner.count())
		}
		for _, occID := range []string{expiredOccID, nullLeaseOccID} {
			var status, claimedBy string
			var leaseUntil *time.Time
			if err := pool.QueryRow(ctx,
				`SELECT status, claimed_by, lease_until FROM routine_occurrences WHERE id = $1::uuid`,
				occID,
			).Scan(&status, &claimedBy, &leaseUntil); err != nil {
				t.Fatalf("query %s: %v", occID, err)
			}
			if status != "succeeded" || claimedBy != "worker-recover" || leaseUntil != nil {
				t.Fatalf("occ %s: want status=succeeded claimed_by=worker-recover lease_until=nil, got status=%q claimed_by=%q lease_until=%v",
					occID, status, claimedBy, leaseUntil)
			}
		}
	})

	t.Run("crash after dispatch with completed turn settles succeeded without re-dispatch", func(t *testing.T) {
		pool, _, orgID, userID := setupRoutineEnv(t)
		ctx := context.Background()

		baseTime := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
		store := routines.NewStore(pool)
		store.SetClock(func() time.Time { return baseTime })

		created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
			Name:     "Post-Dispatch Completed",
			Schedule: "0 * * * *",
			Timezone: "UTC",
			Prompt:   "Summarize",
		})
		if err != nil {
			t.Fatalf("create routine: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`UPDATE agent_routines SET next_run_at = $2 WHERE id = $1::uuid`,
			created.ID, baseTime.Add(2*time.Hour),
		); err != nil {
			t.Fatalf("advance next_run_at: %v", err)
		}

		dueTime := baseTime.Add(1 * time.Hour)
		occID := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			`INSERT INTO routine_occurrences
			   (id, routine_id, occurrence_key, scheduled_for, status, claimed_by, lease_until)
			 VALUES ($1, $2, 'sched:post-completed', $3, 'running', 'dead-worker', $4)`,
			occID, created.ID, dueTime, dueTime.Add(1*time.Minute),
		); err != nil {
			t.Fatalf("insert running occurrence: %v", err)
		}
		runChatID := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			`INSERT INTO chats (id, org_id, user_id, title, type, internal, parent_chat_id)
			 VALUES ($1, $2, $3, 'Post-Dispatch Completed — 2026-11-02T09:00:00.000000Z', 'routine', true, $4)`,
			runChatID, orgID, userID, *created.DeliveryChatID,
		); err != nil {
			t.Fatalf("insert run chat: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO thread_events (id, chat_id, type, payload)
			 VALUES ($1, $2::uuid, 'assistant_message', '{"blocks":[{"type":"reasoning","text":"hidden"},{"type":"text","text":"Recovered result"}]}'::jsonb)`,
			crypto.UUIDv7(), runChatID,
		); err != nil {
			t.Fatalf("insert run event: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO turn_commands
			   (id, org_id, user_id, chat_id, request, payload, status, kagent_task_id, finished_at)
			 VALUES ($1, $2, $3, $4, '{}'::jsonb, '{}'::jsonb, 'completed', 'task-recovered', now())`,
			occID, orgID, userID, runChatID,
		); err != nil {
			t.Fatalf("insert completed turn_command: %v", err)
		}

		recoveryTime := dueTime.Add(5 * time.Minute)
		runner := &recordingRunner{}
		sc := routines.NewScheduler(routines.SchedulerConfig{
			Pool:               pool,
			Store:              store,
			Runner:             runner,
			DefaultKagentAgent: "kagent/guild-assistant",
			WorkerID:           "worker-reconcile",
			LeaseDuration:      2 * time.Minute,
			Now:                func() time.Time { return recoveryTime },
		})

		n, err := sc.Tick(ctx, recoveryTime)
		if err != nil {
			t.Fatalf("Tick: %v", err)
		}
		sc.Wait()

		if n != 0 || runner.count() != 0 {
			t.Fatalf("expected 0 duplicate dispatches, got n=%d runner=%d", n, runner.count())
		}
		var status string
		var taskID *string
		var leaseUntil, settledAt *time.Time
		if err := pool.QueryRow(ctx,
			`SELECT status, kagent_task_id, lease_until, settled_at FROM routine_occurrences WHERE id = $1::uuid`,
			occID,
		).Scan(&status, &taskID, &leaseUntil, &settledAt); err != nil {
			t.Fatalf("query occurrence: %v", err)
		}
		if status != "succeeded" || taskID == nil || *taskID != "task-recovered" || leaseUntil != nil || settledAt == nil {
			t.Fatalf("unexpected reconciled state: status=%q task_id=%v lease=%v settled=%v", status, taskID, leaseUntil, settledAt)
		}
		var storedRunChatID *string
		if err := pool.QueryRow(ctx,
			`SELECT run_chat_id::text FROM routine_occurrences WHERE id = $1::uuid`, occID,
		).Scan(&storedRunChatID); err != nil {
			t.Fatalf("query occurrence run_chat_id: %v", err)
		}
		if storedRunChatID == nil || *storedRunChatID != runChatID {
			t.Fatalf("occurrence run_chat_id=%v want %q", storedRunChatID, runChatID)
		}
		var userMessages, postedMessages int
		if err := pool.QueryRow(ctx,
			`SELECT COUNT(*) FILTER (WHERE type = 'user_message'),
			        COUNT(*) FILTER (WHERE type = 'assistant_message' AND payload->>'posted' = 'true')
			 FROM thread_events WHERE chat_id = $1::uuid`,
			*created.DeliveryChatID,
		).Scan(&userMessages, &postedMessages); err != nil {
			t.Fatalf("count delivery events: %v", err)
		}
		if userMessages != 0 || postedMessages != 1 {
			t.Fatalf("delivery chat recovery: user_messages=%d posted=%d, want 0 and 1", userMessages, postedMessages)
		}
	})

	t.Run("crash after dispatch with failed turn settles failed without re-dispatch", func(t *testing.T) {
		pool, _, orgID, userID := setupRoutineEnv(t)
		ctx := context.Background()

		baseTime := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
		store := routines.NewStore(pool)
		store.SetClock(func() time.Time { return baseTime })

		created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
			Name:     "Post-Dispatch Failed",
			Schedule: "0 * * * *",
			Timezone: "UTC",
			Prompt:   "Run check",
		})
		if err != nil {
			t.Fatalf("create routine: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`UPDATE agent_routines SET next_run_at = $2 WHERE id = $1::uuid`,
			created.ID, baseTime.Add(2*time.Hour),
		); err != nil {
			t.Fatalf("advance next_run_at: %v", err)
		}

		dueTime := baseTime.Add(1 * time.Hour)
		occID := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			`INSERT INTO routine_occurrences
			   (id, routine_id, occurrence_key, scheduled_for, status, claimed_by, lease_until)
			 VALUES ($1, $2, 'sched:post-failed', $3, 'running', 'dead-worker', $4)`,
			occID, created.ID, dueTime, dueTime.Add(1*time.Minute),
		); err != nil {
			t.Fatalf("insert running occurrence: %v", err)
		}
		runChatID := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			`INSERT INTO chats (id, org_id, user_id, title, type, internal, parent_chat_id)
			 VALUES ($1, $2, $3, 'Post-Dispatch Failed — 2026-11-03T09:00:00.000000Z', 'routine', true, $4)`,
			runChatID, orgID, userID, *created.DeliveryChatID,
		); err != nil {
			t.Fatalf("insert run chat: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO thread_events (id, chat_id, type, payload)
			 VALUES ($1, $2::uuid, 'assistant_message', '{"blocks":[{"type":"text","text":"Incomplete output"}]}'::jsonb)`,
			crypto.UUIDv7(), runChatID,
		); err != nil {
			t.Fatalf("insert run event: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO turn_commands
			   (id, org_id, user_id, chat_id, request, payload, status, kagent_task_id, finished_at)
			 VALUES ($1, $2, $3, $4, '{}'::jsonb, '{}'::jsonb, 'failed', 'task-failed-1', now())`,
			occID, orgID, userID, runChatID,
		); err != nil {
			t.Fatalf("insert failed turn_command: %v", err)
		}

		recoveryTime := dueTime.Add(5 * time.Minute)
		runner := &recordingRunner{}
		sc := routines.NewScheduler(routines.SchedulerConfig{
			Pool:               pool,
			Store:              store,
			Runner:             runner,
			DefaultKagentAgent: "kagent/guild-assistant",
			WorkerID:           "worker-reconcile",
			LeaseDuration:      2 * time.Minute,
			Now:                func() time.Time { return recoveryTime },
		})

		n, err := sc.Tick(ctx, recoveryTime)
		if err != nil {
			t.Fatalf("Tick: %v", err)
		}
		sc.Wait()

		if n != 0 || runner.count() != 0 {
			t.Fatalf("expected 0 duplicate dispatches, got n=%d runner=%d", n, runner.count())
		}
		var status string
		var errText, taskID *string
		var leaseUntil *time.Time
		if err := pool.QueryRow(ctx,
			`SELECT status, kagent_task_id, error_text, lease_until FROM routine_occurrences WHERE id = $1::uuid`,
			occID,
		).Scan(&status, &taskID, &errText, &leaseUntil); err != nil {
			t.Fatalf("query occurrence: %v", err)
		}
		if status != "failed" || taskID == nil || *taskID != "task-failed-1" || errText == nil || !strings.Contains(*errText, "failed") || leaseUntil != nil {
			t.Fatalf("unexpected failed reconciled state: status=%q task=%v err=%v lease=%v", status, taskID, errText, leaseUntil)
		}
		var storedRunChatID *string
		if err := pool.QueryRow(ctx,
			`SELECT run_chat_id::text FROM routine_occurrences WHERE id = $1::uuid`, occID,
		).Scan(&storedRunChatID); err != nil {
			t.Fatalf("query occurrence run_chat_id: %v", err)
		}
		if storedRunChatID == nil || *storedRunChatID != runChatID {
			t.Fatalf("occurrence run_chat_id=%v want %q", storedRunChatID, runChatID)
		}
		var postedMessages, failureNotices int
		if err := pool.QueryRow(ctx,
			`SELECT COUNT(*) FILTER (WHERE type = 'assistant_message' AND payload->>'posted' = 'true'),
			        COUNT(*) FILTER (WHERE type = 'system_message' AND payload->>'routine_id' = $2)
			 FROM thread_events WHERE chat_id = $1::uuid`,
			*created.DeliveryChatID, created.ID,
		).Scan(&postedMessages, &failureNotices); err != nil {
			t.Fatalf("count delivery events: %v", err)
		}
		if postedMessages != 0 || failureNotices != 1 {
			t.Fatalf("failed recovery delivery: posted=%d notices=%d, want 0 and 1", postedMessages, failureNotices)
		}
		updatedRoutine, err := store.GetByID(ctx, created.ID)
		if err != nil || updatedRoutine.ConsecutiveFailures != 1 {
			t.Fatalf("expected consecutive_failures=1 after reconciled scheduled failure, got %+v err=%v", updatedRoutine, err)
		}
	})

	t.Run("crash after dispatch with active running turn waits and settles once completed", func(t *testing.T) {
		pool, _, orgID, userID := setupRoutineEnv(t)
		ctx := context.Background()

		baseTime := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)
		store := routines.NewStore(pool)
		store.SetClock(func() time.Time { return baseTime })

		created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
			Name:     "Post-Dispatch Still Running",
			Schedule: "0 * * * *",
			Timezone: "UTC",
			Prompt:   "Long check",
		})
		if err != nil {
			t.Fatalf("create routine: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`UPDATE agent_routines SET next_run_at = $2 WHERE id = $1::uuid`,
			created.ID, baseTime.Add(2*time.Hour),
		); err != nil {
			t.Fatalf("advance next_run_at: %v", err)
		}

		dueTime := baseTime.Add(1 * time.Hour)
		occID := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			`INSERT INTO routine_occurrences
			   (id, routine_id, occurrence_key, scheduled_for, status, claimed_by, lease_until)
			 VALUES ($1, $2, 'sched:post-running', $3, 'running', 'dead-worker', $4)`,
			occID, created.ID, dueTime, dueTime.Add(1*time.Minute),
		); err != nil {
			t.Fatalf("insert running occurrence: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO turn_commands
			   (id, org_id, user_id, chat_id, request, payload, status, kagent_task_id)
			 VALUES ($1, $2, $3, $4, '{}'::jsonb, '{}'::jsonb, 'running', 'task-active-1')`,
			occID, orgID, userID, *created.DeliveryChatID,
		); err != nil {
			t.Fatalf("insert running turn_command: %v", err)
		}

		tick1 := dueTime.Add(5 * time.Minute)
		runner := &recordingRunner{}
		sc := routines.NewScheduler(routines.SchedulerConfig{
			Pool:               pool,
			Store:              store,
			Runner:             runner,
			DefaultKagentAgent: "kagent/guild-assistant",
			WorkerID:           "worker-reconcile",
			LeaseDuration:      2 * time.Minute,
			Now:                func() time.Time { return tick1 },
		})

		// First tick: turn_commands is still running -> must NOT re-dispatch, keep running, refresh lease & task_id.
		n, err := sc.Tick(ctx, tick1)
		if err != nil {
			t.Fatalf("Tick 1: %v", err)
		}
		sc.Wait()
		if n != 0 || runner.count() != 0 {
			t.Fatalf("expected 0 dispatches while turn is still running, got n=%d runner=%d", n, runner.count())
		}
		var status string
		var taskID *string
		var leaseUntil *time.Time
		if err := pool.QueryRow(ctx,
			`SELECT status, kagent_task_id, lease_until FROM routine_occurrences WHERE id = $1::uuid`,
			occID,
		).Scan(&status, &taskID, &leaseUntil); err != nil {
			t.Fatalf("query occurrence after tick 1: %v", err)
		}
		if status != "running" || taskID == nil || *taskID != "task-active-1" || leaseUntil == nil || !leaseUntil.After(tick1) {
			t.Fatalf("expected running occurrence with refreshed lease and task_id, got status=%q task=%v lease=%v", status, taskID, leaseUntil)
		}

		// Runtime finishes the Turn -> subsequent tick settles occurrence succeeded without re-dispatching.
		if _, err := pool.Exec(ctx,
			`UPDATE turn_commands SET status = 'completed', finished_at = now() WHERE id = $1::uuid`,
			occID,
		); err != nil {
			t.Fatalf("complete turn_command: %v", err)
		}
		tick2 := tick1.Add(3 * time.Minute)
		n, err = sc.Tick(ctx, tick2)
		if err != nil {
			t.Fatalf("Tick 2: %v", err)
		}
		sc.Wait()
		if n != 0 || runner.count() != 0 {
			t.Fatalf("expected 0 duplicate dispatches on tick 2, got n=%d runner=%d", n, runner.count())
		}
		if err := pool.QueryRow(ctx,
			`SELECT status, kagent_task_id, lease_until FROM routine_occurrences WHERE id = $1::uuid`,
			occID,
		).Scan(&status, &taskID, &leaseUntil); err != nil {
			t.Fatalf("query occurrence after tick 2: %v", err)
		}
		if status != "succeeded" || taskID == nil || *taskID != "task-active-1" || leaseUntil != nil {
			t.Fatalf("expected succeeded after turn completed, got status=%q task=%v lease=%v", status, taskID, leaseUntil)
		}
	})

	t.Run("live lease heartbeat prevents slow active job from being stolen", func(t *testing.T) {
		pool, _, orgID, userID := setupRoutineEnv(t)
		ctx := context.Background()

		now := time.Now().UTC()
		store := routines.NewStore(pool)
		store.SetClock(func() time.Time { return now.Add(-2 * time.Hour) })

		created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
			Name:     "Slow Heartbeat Job",
			Schedule: "0 * * * *",
			Timezone: "UTC",
			Prompt:   "Take longer than lease duration",
		})
		if err != nil {
			t.Fatalf("create routine: %v", err)
		}
		// Ensure only one scheduled fire is due now and next_run_at jumps well into the future.
		if _, err := pool.Exec(ctx,
			`UPDATE agent_routines SET next_run_at = $2 WHERE id = $1::uuid`,
			created.ID, now.Add(-1*time.Minute),
		); err != nil {
			t.Fatalf("set next_run_at: %v", err)
		}

		started := make(chan string, 2)
		release := make(chan struct{})
		var calls atomic.Int32
		slowRunner := funcRunner{fn: func(runCtx context.Context, req routines.TaskRequest) (routines.TaskResult, error) {
			calls.Add(1)
			started <- req.OccurrenceID
			select {
			case <-release:
				return routines.TaskResult{TaskID: "task-slow-hb"}, nil
			case <-runCtx.Done():
				return routines.TaskResult{}, runCtx.Err()
			}
		}}

		worker1 := routines.NewScheduler(routines.SchedulerConfig{
			Pool:               pool,
			Store:              store,
			Runner:             slowRunner,
			DefaultKagentAgent: "kagent/guild-assistant",
			WorkerID:           "worker-live-1",
			LeaseDuration:      120 * time.Millisecond,
			RunTimeout:         5 * time.Second,
		})
		worker2 := routines.NewScheduler(routines.SchedulerConfig{
			Pool:               pool,
			Store:              store,
			Runner:             slowRunner,
			DefaultKagentAgent: "kagent/guild-assistant",
			WorkerID:           "worker-rival-2",
			LeaseDuration:      120 * time.Millisecond,
			RunTimeout:         5 * time.Second,
		})

		n1, err := worker1.Tick(ctx, time.Now().UTC())
		if err != nil || n1 != 1 {
			t.Fatalf("worker1 tick: n=%d err=%v", n1, err)
		}
		var occID string
		select {
		case occID = <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("worker1 did not start slow job")
		}

		// Wait > 2.5x LeaseDuration while worker1 is running; rival worker ticks repeatedly and MUST NOT steal!
		for i := 0; i < 4; i++ {
			time.Sleep(90 * time.Millisecond)
			n2, err := worker2.Tick(ctx, time.Now().UTC())
			if err != nil {
				t.Fatalf("worker2 tick %d: %v", i, err)
			}
			if n2 != 0 {
				t.Fatalf("rival worker stole active heartbeated job on tick %d (n=%d)", i, n2)
			}
		}

		close(release)
		worker1.Wait()
		worker2.Wait()

		if calls.Load() != 1 {
			t.Fatalf("expected exactly 1 execution across slow heartbeated run, got %d", calls.Load())
		}
		var status, claimedBy string
		var leaseUntil *time.Time
		if err := pool.QueryRow(ctx,
			`SELECT status, claimed_by, lease_until FROM routine_occurrences WHERE id = $1::uuid`,
			occID,
		).Scan(&status, &claimedBy, &leaseUntil); err != nil {
			t.Fatalf("query heartbeated occurrence: %v", err)
		}
		if status != "succeeded" || claimedBy != "worker-live-1" || leaseUntil != nil {
			t.Fatalf("unexpected final occurrence state: status=%q claimed_by=%q lease_until=%v", status, claimedBy, leaseUntil)
		}
	})
}

func TestClaimDueForRoutineRevalidatesLockedScheduleAndDueTime(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	baseTime := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	origDue := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	notYetDue := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	newDue := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	afterNewDue := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

	store := routines.NewStore(pool)
	store.SetClock(func() time.Time { return baseTime })

	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Schedule Update Race",
		Schedule: "0 10 * * *",
		Timezone: "UTC",
		Prompt:   "Send update",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}
	if created.NextRunAt == nil {
		t.Fatalf("expected initial next_run_at")
	}
	if parsed, err := time.Parse(time.RFC3339Nano, *created.NextRunAt); err != nil || !parsed.Equal(origDue) {
		t.Fatalf("expected initial next_run_at=%s, got %q (err=%v)", origDue.Format(time.RFC3339), *created.NextRunAt, err)
	}

	var clockMu sync.Mutex
	curNow := origDue
	setClock := func(ts time.Time) {
		clockMu.Lock()
		curNow = ts
		clockMu.Unlock()
	}
	getClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	sc := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             &recordingRunner{},
		DefaultKagentAgent: "kagent/guild-assistant",
		Now:                getClock,
	})

	countOccurrences := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT COUNT(*) FROM routine_occurrences WHERE routine_id = $1::uuid`,
			created.ID,
		).Scan(&n); err != nil {
			t.Fatalf("count routine_occurrences: %v", err)
		}
		return n
	}

	assertNextRunAt := func(want time.Time) {
		t.Helper()
		cur, err := store.GetByID(ctx, created.ID)
		if err != nil {
			t.Fatalf("get routine: %v", err)
		}
		if cur.NextRunAt == nil {
			t.Fatalf("expected next_run_at=%s, got nil", want.Format(time.RFC3339))
		}
		got, err := time.Parse(time.RFC3339Nano, *cur.NextRunAt)
		if err != nil {
			t.Fatalf("parse next_run_at %q: %v", *cur.NextRunAt, err)
		}
		if !got.Equal(want) {
			t.Fatalf("expected next_run_at=%s, got %s", want.Format(time.RFC3339), got.Format(time.RFC3339))
		}
	}

	// 1. Member updates schedule and timezone (07:00 America/New_York in EST == 12:00Z)
	// before the worker acquires the Routine row lock for the previously selected 10:00Z candidate.
	newSched := "0 7 * * *"
	newTZ := "America/New_York"
	updated, err := store.Update(ctx, orgID, userID, created.ID, routines.UpdateInput{
		Schedule: &newSched,
		Timezone: &newTZ,
	})
	if err != nil {
		t.Fatalf("update routine schedule/timezone: %v", err)
	}
	if updated.NextRunAt == nil {
		t.Fatalf("expected updated next_run_at")
	}
	assertNextRunAt(newDue)

	occ, won, err := sc.ClaimDueForRoutine(ctx, created.ID, origDue)
	if err != nil {
		t.Fatalf("claim stale candidate: %v", err)
	}
	if won || occ != nil {
		t.Fatalf("expected stale candidate claim rejected, got won=%v occ=%+v", won, occ)
	}
	if got := countOccurrences(); got != 0 {
		t.Fatalf("expected 0 occurrences after stale candidate rejection, got %d", got)
	}
	assertNextRunAt(newDue)

	// 2. With next_run_at=12:00Z and scheduler clock at 11:00Z (not yet due), claim must be rejected.
	setClock(notYetDue)
	occ, won, err = sc.ClaimDueForRoutine(ctx, created.ID, newDue)
	if err != nil {
		t.Fatalf("claim not-yet-due candidate: %v", err)
	}
	if won || occ != nil {
		t.Fatalf("expected not-yet-due claim rejected, got won=%v occ=%+v", won, occ)
	}
	if got := countOccurrences(); got != 0 {
		t.Fatalf("expected 0 occurrences before due time, got %d", got)
	}
	assertNextRunAt(newDue)

	// 3. Advance scheduler clock to 12:00Z: stale 10:00Z candidate still rejected, 12:00Z succeeds
	// and advances next_run_at to the following day's 12:00Z.
	setClock(newDue)
	occ, won, err = sc.ClaimDueForRoutine(ctx, created.ID, origDue)
	if err != nil {
		t.Fatalf("claim stale candidate at newDue: %v", err)
	}
	if won || occ != nil {
		t.Fatalf("expected stale candidate still rejected at newDue, got won=%v occ=%+v", won, occ)
	}
	if got := countOccurrences(); got != 0 {
		t.Fatalf("expected 0 occurrences after second stale rejection, got %d", got)
	}
	assertNextRunAt(newDue)

	occ, won, err = sc.ClaimDueForRoutine(ctx, created.ID, newDue)
	if err != nil {
		t.Fatalf("claim due candidate: %v", err)
	}
	if !won || occ == nil {
		t.Fatalf("expected claim to succeed at due time, got won=%v occ=%+v", won, occ)
	}
	gotSched, err := time.Parse(time.RFC3339Nano, occ.ScheduledFor)
	if err != nil || !gotSched.Equal(newDue) {
		t.Fatalf("expected occurrence scheduled_for=%s, got %q (err=%v)", newDue.Format(time.RFC3339), occ.ScheduledFor, err)
	}
	if got := countOccurrences(); got != 1 {
		t.Fatalf("expected 1 occurrence after valid claim, got %d", got)
	}
	assertNextRunAt(afterNewDue)
}

func TestUpdatePreservesDueNextRunAtOnNonTimingEdits(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	createTime := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	dueTime := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	editTime := time.Date(2026, 12, 1, 9, 0, 1, 0, time.UTC) // 1s past due, before next 5s scheduler tick
	tickTime := time.Date(2026, 12, 1, 9, 0, 5, 0, time.UTC)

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

	// Move clock 1 second past the 09:00 due time before the scheduler has claimed it.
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

	// Verify the next scheduler tick still claims and runs the preserved 09:00 occurrence.
	runner := &recordingRunner{}
	sc := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/guild-assistant",
	})
	n, err := sc.Tick(ctx, tickTime)
	if err != nil || n != 1 {
		t.Fatalf("expected preserved due occurrence to be claimed, got n=%d err=%v", n, err)
	}
	sc.Wait()
	if runner.count() != 1 {
		t.Fatalf("expected 1 execution after tick, got %d", runner.count())
	}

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

func TestRoutineFailureNoticeAdvancesThreadWatermark(t *testing.T) {
	pool, connStr, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()

	listenConn, err := pgx.Connect(ctx, connStr)
	if err != nil {
		t.Fatalf("connect listener: %v", err)
	}
	defer listenConn.Close(ctx)
	if _, err := listenConn.Exec(ctx, "LISTEN guild_thread_committed"); err != nil {
		t.Fatalf("LISTEN guild_thread_committed: %v", err)
	}

	baseTime := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	store := routines.NewStore(pool)
	store.SetClock(func() time.Time { return baseTime })

	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Watermark Routine",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Check service health",
		Delivery: "thread",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}
	chatID := *created.DeliveryChatID

	// Push chats.state_seq well ahead of the global thread_events sequence, as
	// happens after queue/status updates such as FinishCommand in an open Thread.
	const initialWatermark int64 = 10000
	if _, err := pool.Exec(ctx, `UPDATE chats SET state_seq = $2 WHERE id = $1::uuid`, chatID, initialWatermark); err != nil {
		t.Fatalf("advance chats.state_seq: %v", err)
	}

	runner := &recordingRunner{failErr: errors.New("upstream timeout")}
	runner.failNext.Store(true)
	sc := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/guild-assistant",
	})
	threadStore := threads.NewStore(pool, nil)

	prevWatermark := initialWatermark
	for attempt := 1; attempt <= routines.AutoPauseFailureThreshold; attempt++ {
		if n, err := sc.Tick(ctx, baseTime.Add(time.Duration(attempt)*time.Hour)); err != nil || n != 1 {
			t.Fatalf("tick %d: n=%d err=%v", attempt, n, err)
		}
		sc.Wait()

		var curStateSeq int64
		if err := pool.QueryRow(ctx, `SELECT state_seq FROM chats WHERE id = $1::uuid`, chatID).Scan(&curStateSeq); err != nil {
			t.Fatalf("query chats.state_seq after failure %d: %v", attempt, err)
		}
		var maxEventSeq int64
		if err := pool.QueryRow(ctx,
			`SELECT COALESCE(MAX(seq), 0) FROM thread_events WHERE chat_id = $1::uuid AND type = 'system_message'`,
			chatID,
		).Scan(&maxEventSeq); err != nil {
			t.Fatalf("query max event seq after failure %d: %v", attempt, err)
		}
		if maxEventSeq >= initialWatermark {
			t.Fatalf("test precondition failed: expected thread_events.seq (%d) < initial state_seq (%d)", maxEventSeq, initialWatermark)
		}
		if curStateSeq <= prevWatermark {
			t.Fatalf("failure %d: expected chats.state_seq strictly > %d, got %d (event seq=%d)",
				attempt, prevWatermark, curStateSeq, maxEventSeq)
		}

		snap, err := threadStore.CaptureThreadState(ctx, orgID, chatID, nil, threads.LiveBuffers{}, false)
		if err != nil {
			t.Fatalf("CaptureThreadState after failure %d: %v", attempt, err)
		}
		if snap.Seq != curStateSeq || snap.Seq <= prevWatermark {
			t.Fatalf("failure %d: expected snapshot seq=%d (> %d), got %d", attempt, curStateSeq, prevWatermark, snap.Seq)
		}
		if len(snap.Events) != attempt {
			t.Fatalf("failure %d: expected %d system_message notices in snapshot, got %d", attempt, attempt, len(snap.Events))
		}
		var notice struct {
			Type                string `json:"type"`
			AutoPaused          bool   `json:"auto_paused"`
			ConsecutiveFailures int    `json:"consecutive_failures"`
		}
		if err := json.Unmarshal(snap.Events[len(snap.Events)-1].Event, &notice); err != nil {
			t.Fatalf("failure %d: unmarshal notice event: %v", attempt, err)
		}
		wantAutoPaused := attempt == routines.AutoPauseFailureThreshold
		if notice.Type != "system_message" || notice.ConsecutiveFailures != attempt || notice.AutoPaused != wantAutoPaused {
			t.Fatalf("failure %d: unexpected notice payload %+v (want auto_paused=%v failures=%d)",
				attempt, notice, wantAutoPaused, attempt)
		}

		waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		notif, err := listenConn.WaitForNotification(waitCtx)
		cancel()
		if err != nil {
			t.Fatalf("failure %d: expected guild_thread_committed notification: %v", attempt, err)
		}
		if notif.Payload != chatID {
			t.Fatalf("failure %d: expected guild_thread_committed payload=%q, got %q", attempt, chatID, notif.Payload)
		}

		prevWatermark = curStateSeq
	}
}

type blockingRunner struct {
	started chan routines.TaskRequest
	release chan struct{}
	exited  chan error

	mu     sync.Mutex
	runCtx context.Context
}

func newBlockingRunner() *blockingRunner {
	return &blockingRunner{
		started: make(chan routines.TaskRequest, 4),
		release: make(chan struct{}),
		exited:  make(chan error, 4),
	}
}

func (b *blockingRunner) RunRoutineTask(ctx context.Context, req routines.TaskRequest) (routines.TaskResult, error) {
	b.mu.Lock()
	b.runCtx = ctx
	b.mu.Unlock()
	b.started <- req
	select {
	case <-b.release:
		b.exited <- nil
		return routines.TaskResult{
			TaskID:  "task-" + req.OccurrenceID,
			Summary: "completed detached",
		}, nil
	case <-ctx.Done():
		err := ctx.Err()
		b.exited <- err
		return routines.TaskResult{}, err
	}
}

func TestScheduledRoutineShutdownLeavesOccurrenceForRecovery(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()
	baseTime := time.Now().UTC().Truncate(time.Second)

	store := routines.NewStore(pool)
	store.SetClock(func() time.Time { return baseTime })
	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Shutdown Recovery Routine",
		Schedule: "0 * * * *",
		Timezone: "UTC",
		Prompt:   "Run across restart",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE agent_routines SET next_run_at = $2 WHERE id = $1::uuid`,
		created.ID, baseTime,
	); err != nil {
		t.Fatalf("set next_run_at: %v", err)
	}

	runner1 := newBlockingRunner()
	sc1 := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner1,
		DefaultKagentAgent: "kagent/guild-assistant",
		WorkerID:           "worker-before-restart",
		Now:                func() time.Time { return baseTime },
		PollInterval:       time.Hour,
	})
	startCtx, cancelStart := context.WithCancel(context.Background())
	startDone := make(chan struct{})
	go func() {
		defer close(startDone)
		sc1.Start(startCtx)
	}()

	var startedReq routines.TaskRequest
	select {
	case startedReq = <-runner1.started:
	case <-time.After(3 * time.Second):
		cancelStart()
		t.Fatal("timed out waiting for scheduled routine task to start")
	}

	cancelStart()

	select {
	case err := <-runner1.exited:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on scheduler shutdown, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for task runner to observe scheduler shutdown")
	}
	select {
	case <-startDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for scheduler shutdown")
	}

	occs, err := store.ListOccurrences(ctx, created.ID, 5, nil)
	if err != nil || len(occs) != 1 {
		t.Fatalf("list occurrences after shutdown: err=%v occs=%+v", err, occs)
	}
	if occs[0].ID != startedReq.OccurrenceID || occs[0].Status != "running" {
		t.Fatalf("expected running occurrence %s after shutdown, got %+v", startedReq.OccurrenceID, occs[0])
	}
	var leaseHeld bool
	if err := pool.QueryRow(ctx,
		`SELECT lease_until IS NOT NULL AND lease_until > now() + interval '1 second' FROM routine_occurrences WHERE id = $1::uuid`,
		startedReq.OccurrenceID,
	).Scan(&leaseHeld); err != nil {
		t.Fatalf("check occurrence lease: %v", err)
	}
	if leaseHeld {
		t.Fatalf("expected shutdown to release occurrence lease, got %v", occs[0].LeaseUntil)
	}
	var failureNotices int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'system_message'`,
		*created.DeliveryChatID,
	).Scan(&failureNotices); err != nil {
		t.Fatalf("count delivery notices: %v", err)
	}
	if failureNotices != 0 {
		t.Fatalf("expected no failure notice on shutdown, got %d", failureNotices)
	}
	gotRoutine, err := store.Get(ctx, orgID, userID, created.ID)
	if err != nil {
		t.Fatalf("load routine after shutdown: %v", err)
	}
	if gotRoutine.ConsecutiveFailures != 0 {
		t.Fatalf("expected consecutive failures to stay zero, got %d", gotRoutine.ConsecutiveFailures)
	}

	runner2 := &recordingRunner{}
	recoveryTime := baseTime.Add(time.Second)
	sc2 := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner2,
		DefaultKagentAgent: "kagent/guild-assistant",
		WorkerID:           "worker-after-restart",
		Now:                func() time.Time { return recoveryTime },
	})
	n, err := sc2.Tick(ctx, recoveryTime)
	if err != nil {
		t.Fatalf("recovery Tick: %v", err)
	}
	sc2.Wait()
	if n != 1 || runner2.count() != 1 {
		t.Fatalf("expected one recovered execution, got n=%d runner=%d", n, runner2.count())
	}
	recoveredReq := runner2.last()
	if recoveredReq.OccurrenceID != startedReq.OccurrenceID {
		t.Fatalf("expected same occurrence %s to recover, got %s", startedReq.OccurrenceID, recoveredReq.OccurrenceID)
	}
	if recoveredReq.RunChatID != startedReq.RunChatID {
		t.Fatalf("expected same run thread %q, got %q", startedReq.RunChatID, recoveredReq.RunChatID)
	}

	occs, err = store.ListOccurrences(ctx, created.ID, 5, nil)
	if err != nil || len(occs) != 1 || occs[0].ID != startedReq.OccurrenceID || occs[0].Status != "succeeded" {
		t.Fatalf("expected occurrence to succeed after recovery, got err=%v occs=%+v", err, occs)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'system_message'`,
		*created.DeliveryChatID,
	).Scan(&failureNotices); err != nil {
		t.Fatalf("count delivery notices after recovery: %v", err)
	}
	if failureNotices != 0 {
		t.Fatalf("expected no failure notice after recovery, got %d", failureNotices)
	}
	gotRoutine, err = store.Get(ctx, orgID, userID, created.ID)
	if err != nil {
		t.Fatalf("load routine after recovery: %v", err)
	}
	if gotRoutine.ConsecutiveFailures != 0 {
		t.Fatalf("expected consecutive failures to stay zero after recovery, got %d", gotRoutine.ConsecutiveFailures)
	}
}

func TestRunNowDetachedFromRequestContextAndDrainedOnShutdown(t *testing.T) {
	t.Run("http_prompt_receipt_and_survives_request_cancel", func(t *testing.T) {
		pool, _, orgID, userID := setupRoutineEnv(t)
		ctx := context.Background()

		store := routines.NewStore(pool)
		created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
			Name:     "Detached Manual Routine",
			Schedule: "0 9 * * *",
			Timezone: "UTC",
			Prompt:   "Run detached",
		})
		if err != nil {
			t.Fatalf("create routine: %v", err)
		}

		runner := newBlockingRunner()
		sc := routines.NewScheduler(routines.SchedulerConfig{
			Pool:               pool,
			Store:              store,
			Runner:             runner,
			DefaultKagentAgent: "kagent/guild-assistant",
		})
		defer sc.Close()

		mux := http.NewServeMux()
		h := routines.NewHandler(
			store,
			sc,
			func(next http.Handler) http.Handler { return next },
			func(ctx context.Context) (routines.Caller, bool) {
				c, ok := ctx.Value(callerKey{}).(routines.Caller)
				return c, ok
			},
		)
		h.RegisterRoutes(mux)

		reqCtx, cancelReq := context.WithCancel(context.Background())
		req := httptest.NewRequest(http.MethodPost, "/api/v1/routines/"+created.ID+"/run", nil)
		req = req.WithContext(context.WithValue(reqCtx, callerKey{}, routines.Caller{OrgID: orgID, UserID: userID}))
		rec := httptest.NewRecorder()

		// POST /routines/{id}/run must return promptly while runner is still blocked.
		doneHTTP := make(chan struct{})
		go func() {
			defer close(doneHTTP)
			mux.ServeHTTP(rec, req)
		}()

		select {
		case <-doneHTTP:
		case <-time.After(3 * time.Second):
			t.Fatal("POST /routines/{id}/run blocked waiting for task execution instead of returning promptly")
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 from POST /routines/{id}/run, got %d: %s", rec.Code, rec.Body.String())
		}

		var resp struct {
			Run    routines.RoutineRun `json:"run"`
			ChatID *string             `json:"chat_id"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode run now response: %v", err)
		}
		if resp.Run.Status != "running" {
			t.Fatalf("expected running receipt status while task executes, got %q (%+v)", resp.Run.Status, resp.Run)
		}
		if resp.ChatID == nil || *resp.ChatID != *created.DeliveryChatID {
			t.Fatalf("expected top-level chat_id=%q, got %v", *created.DeliveryChatID, resp.ChatID)
		}
		if resp.Run.ChatID == nil || *resp.Run.ChatID != *created.DeliveryChatID {
			t.Fatalf("expected run.chat_id=%q, got %v", *created.DeliveryChatID, resp.Run.ChatID)
		}
		if !crypto.IsUUID(resp.Run.ID) || resp.Run.OccurrenceID != resp.Run.ID {
			t.Fatalf("expected valid occurrence receipt id, got id=%q occurrence_id=%q", resp.Run.ID, resp.Run.OccurrenceID)
		}

		// Wait for the detached task to start, then cancel the initiating HTTP request context.
		var startedReq routines.TaskRequest
		select {
		case startedReq = <-runner.started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for detached manual routine task to start")
		}
		if startedReq.OccurrenceID != resp.Run.OccurrenceID || startedReq.DeliveryChatID != *created.DeliveryChatID {
			t.Fatalf("unexpected detached TaskRequest: %+v", startedReq)
		}

		cancelReq()

		// Cancelling the HTTP request context must NOT cancel the executing task.
		select {
		case err := <-runner.exited:
			t.Fatalf("detached manual task exited prematurely after request ctx cancel: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		runner.mu.Lock()
		gotRunCtxErr := runner.runCtx.Err()
		runner.mu.Unlock()
		if gotRunCtxErr != nil {
			t.Fatalf("expected task lifecycle context to remain active after request cancel, got %v", gotRunCtxErr)
		}

		// Allow the detached task to complete and confirm it settles to succeeded.
		close(runner.release)
		select {
		case err := <-runner.exited:
			if err != nil {
				t.Fatalf("expected detached task to finish cleanly, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for detached task completion")
		}
		sc.Wait()

		occs, err := store.ListOccurrences(ctx, created.ID, 5, nil)
		if err != nil || len(occs) != 1 || occs[0].ID != resp.Run.OccurrenceID || occs[0].Status != "succeeded" {
			t.Fatalf("expected settled succeeded occurrence, got err=%v occs=%+v", err, occs)
		}
	})

	t.Run("start_context_cancel_drains_in_flight_manual_run", func(t *testing.T) {
		pool, _, orgID, userID := setupRoutineEnv(t)
		ctx := context.Background()

		store := routines.NewStore(pool)
		created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
			Name:     "Shutdown Drained Routine",
			Schedule: "0 9 * * *",
			Timezone: "UTC",
			Prompt:   "Run until shutdown",
		})
		if err != nil {
			t.Fatalf("create routine: %v", err)
		}

		runner := newBlockingRunner()
		sc := routines.NewScheduler(routines.SchedulerConfig{
			Pool:               pool,
			Store:              store,
			Runner:             runner,
			DefaultKagentAgent: "kagent/guild-assistant",
			PollInterval:       time.Hour,
		})

		startCtx, cancelStart := context.WithCancel(context.Background())
		startDone := make(chan struct{})
		go func() {
			defer close(startDone)
			sc.Start(startCtx)
		}()

		reqCtx, cancelReq := context.WithCancel(context.Background())
		occ, err := sc.RunNow(reqCtx, orgID, userID, created.ID)
		if err != nil {
			cancelStart()
			t.Fatalf("RunNow: %v", err)
		}
		cancelReq()

		if occ.Status != "running" || occ.DeliveryChatID == nil || *occ.DeliveryChatID != *created.DeliveryChatID {
			cancelStart()
			t.Fatalf("unexpected running occurrence receipt: %+v", occ)
		}

		select {
		case <-runner.started:
		case <-time.After(3 * time.Second):
			cancelStart()
			t.Fatal("timed out waiting for manual run to start")
		}

		// Cancelling Start's lifecycle context must cancel the detached run and wait for it to drain.
		cancelStart()

		select {
		case err := <-runner.exited:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled on scheduler shutdown, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for detached run to observe scheduler shutdown")
		}

		select {
		case <-startDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Scheduler.Start to drain in-flight manual run")
		}

		occs, err := store.ListOccurrences(ctx, created.ID, 5, nil)
		if err != nil || len(occs) != 1 || occs[0].ID != occ.ID || occs[0].Status != "running" {
			t.Fatalf("expected manual run to stay running for recovery, got err=%v occs=%+v", err, occs)
		}
		var leaseHeld bool
		if err := pool.QueryRow(ctx,
			`SELECT lease_until IS NOT NULL AND lease_until > now() + interval '1 second' FROM routine_occurrences WHERE id = $1::uuid`,
			occ.ID,
		).Scan(&leaseHeld); err != nil {
			t.Fatalf("check occurrence lease: %v", err)
		}
		if leaseHeld {
			t.Fatalf("expected shutdown to release occurrence lease for recovery, got lease=%v", occs[0].LeaseUntil)
		}
		if occs[0].SettledAt != nil || occs[0].ErrorText != nil {
			t.Fatalf("expected non-terminal occurrence without failure text, got %+v", occs[0])
		}
		gotRoutine, err := store.Get(ctx, orgID, userID, created.ID)
		if err != nil {
			t.Fatalf("load routine: %v", err)
		}
		if gotRoutine.ConsecutiveFailures != 0 {
			t.Fatalf("expected consecutive failures to stay zero, got %d", gotRoutine.ConsecutiveFailures)
		}
		var failureNotices int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'system_message'`,
			*created.DeliveryChatID,
		).Scan(&failureNotices); err != nil {
			t.Fatalf("count delivery notices: %v", err)
		}
		if failureNotices != 0 {
			t.Fatalf("expected no failure notice on graceful shutdown, got %d", failureNotices)
		}

		// Subsequent RunNow calls after shutdown must be rejected cleanly.
		if _, err := sc.RunNow(context.Background(), orgID, userID, created.ID); err == nil {
			t.Fatal("expected error from RunNow after scheduler shutdown")
		}
	})

	t.Run("close_cancels_and_drains_without_start", func(t *testing.T) {
		pool, _, orgID, userID := setupRoutineEnv(t)
		ctx := context.Background()

		store := routines.NewStore(pool)
		created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
			Name:     "Close Drained Routine",
			Schedule: "0 9 * * *",
			Timezone: "UTC",
			Prompt:   "Run until Close",
		})
		if err != nil {
			t.Fatalf("create routine: %v", err)
		}

		runner := newBlockingRunner()
		sc := routines.NewScheduler(routines.SchedulerConfig{
			Pool:               pool,
			Store:              store,
			Runner:             runner,
			DefaultKagentAgent: "kagent/guild-assistant",
		})

		reqCtx, cancelReq := context.WithCancel(context.Background())
		occ, err := sc.RunNow(reqCtx, orgID, userID, created.ID)
		if err != nil {
			t.Fatalf("RunNow: %v", err)
		}
		cancelReq()

		select {
		case <-runner.started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for manual run to start")
		}

		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			sc.Close()
		}()

		select {
		case err := <-runner.exited:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled on Close, got %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for manual run to cancel on Close")
		}
		select {
		case <-closeDone:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Close to drain in-flight manual run")
		}

		occs, err := store.ListOccurrences(ctx, created.ID, 5, nil)
		if err != nil || len(occs) != 1 || occs[0].ID != occ.ID || occs[0].Status != "running" {
			t.Fatalf("expected running occurrence after Close, got err=%v occs=%+v", err, occs)
		}
		var leaseHeld bool
		if err := pool.QueryRow(ctx,
			`SELECT lease_until IS NOT NULL AND lease_until > now() + interval '1 second' FROM routine_occurrences WHERE id = $1::uuid`,
			occ.ID,
		).Scan(&leaseHeld); err != nil {
			t.Fatalf("check occurrence lease: %v", err)
		}
		if leaseHeld {
			t.Fatalf("expected Close to release occurrence lease for recovery, got lease=%v", occs[0].LeaseUntil)
		}
		var failureNotices int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'system_message'`,
			*created.DeliveryChatID,
		).Scan(&failureNotices); err != nil {
			t.Fatalf("count delivery notices: %v", err)
		}
		if failureNotices != 0 {
			t.Fatalf("expected no failure notice on Close, got %d", failureNotices)
		}
	})
}

type watchingTestRunner struct {
	runCalls   atomic.Int32
	watchCalls atomic.Int32
	watchFn    func(ctx context.Context, req routines.TaskRequest, commandID string) (routines.TaskResult, error)
}

func (w *watchingTestRunner) RunRoutineTask(_ context.Context, _ routines.TaskRequest) (routines.TaskResult, error) {
	w.runCalls.Add(1)
	return routines.TaskResult{}, errors.New("RunRoutineTask must not be called for already-dispatched recovered occurrence")
}

func (w *watchingTestRunner) WatchRoutineTask(ctx context.Context, req routines.TaskRequest, commandID string) (routines.TaskResult, error) {
	w.watchCalls.Add(1)
	return w.watchFn(ctx, req, commandID)
}

func TestRoutineSchedulerRestoresExecutionDeadlinesOnRecovery(t *testing.T) {
	seedDispatched := func(t *testing.T, deadlineOffset time.Duration) (
		*pgxpool.Pool, *routines.Store, string, string, string, string, string,
	) {
		t.Helper()
		pool, _, orgID, userID := setupRoutineEnv(t)
		ctx := context.Background()

		store := routines.NewStore(pool)
		created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
			Name:     "Recovered Deadline Routine",
			Schedule: "0 * * * *",
			Timezone: "UTC",
			Prompt:   "Check status",
		})
		if err != nil {
			t.Fatalf("create routine: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`UPDATE agent_routines SET next_run_at = now() + interval '2 hours' WHERE id = $1::uuid`,
			created.ID,
		); err != nil {
			t.Fatalf("advance next_run_at: %v", err)
		}

		chatID := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1::uuid, $2::uuid, $3::uuid, 'Routine Delivery')`,
			chatID, orgID, userID,
		); err != nil {
			t.Fatalf("insert chat: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`UPDATE agent_routines SET delivery_chat_id = $2::uuid WHERE id = $1::uuid`,
			created.ID, chatID,
		); err != nil {
			t.Fatalf("bind delivery chat: %v", err)
		}

		occID := crypto.UUIDv7()
		now := time.Now().UTC()
		deadline := now.Add(deadlineOffset)
		if _, err := pool.Exec(ctx,
			`INSERT INTO routine_occurrences
			   (id, routine_id, occurrence_key, scheduled_for, status, claimed_by, lease_until, execution_deadline_at)
			 VALUES ($1::uuid, $2::uuid, $3, $4, 'running', 'dead-worker', $5, $6)`,
			occID, created.ID, "sched:recovered-"+occID, now.Add(-1*time.Minute), now.Add(-30*time.Second), deadline,
		); err != nil {
			t.Fatalf("insert occurrence: %v", err)
		}
		runChatID := crypto.UUIDv7()
		if _, err := pool.Exec(ctx,
			`INSERT INTO chats (id, org_id, user_id, title, type, internal, parent_chat_id)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, 'Recovered Deadline Routine — 2026-11-01T09:00:00.000000Z', 'routine', true, $4::uuid)`,
			runChatID, orgID, userID, chatID,
		); err != nil {
			t.Fatalf("insert run chat: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, kind)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, '{"content":"Check status"}'::jsonb, '{}'::jsonb, 'running', $5, 'user_message')`,
			occID, orgID, userID, runChatID, crypto.UUIDv7(),
		); err != nil {
			t.Fatalf("insert running turn_command: %v", err)
		}
		return pool, store, orgID, userID, created.ID, occID, runChatID
	}

	t.Run("remaining_deadline_elapses_cancels_without_resubmit_and_deduplicates", func(t *testing.T) {
		pool, store, _, _, routineID, occID, runChatID := seedDispatched(t, 150*time.Millisecond)
		ctx := context.Background()

		watchStarted := make(chan struct{})
		var startOnce sync.Once
		runner := &watchingTestRunner{
			watchFn: func(wCtx context.Context, req routines.TaskRequest, commandID string) (routines.TaskResult, error) {
				if req.RunChatID != runChatID {
					t.Errorf("watch RunChatID=%q, want %q", req.RunChatID, runChatID)
				}
				startOnce.Do(func() { close(watchStarted) })
				<-wCtx.Done()
				return routines.TaskResult{RunID: commandID}, fmt.Errorf("routine turn cancelled after %w", wCtx.Err())
			},
		}
		sc := routines.NewScheduler(routines.SchedulerConfig{
			Pool:          pool,
			Store:         store,
			Runner:        runner,
			WorkerID:      "worker-recover-remaining",
			LeaseDuration: 2 * time.Minute,
			RunTimeout:    15 * time.Minute,
		})
		t.Cleanup(sc.Close)

		if _, err := sc.Tick(ctx, time.Now().UTC()); err != nil {
			t.Fatalf("Tick(1): %v", err)
		}
		select {
		case <-watchStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for recovered deadline watcher to start")
		}

		// Force lease_until back into the past and Tick again -> deduplication MUST prevent a 2nd watcher!
		_, _ = pool.Exec(ctx, `UPDATE routine_occurrences SET lease_until = now() - interval '1 minute' WHERE id = $1::uuid`, occID)
		if _, err := sc.Tick(ctx, time.Now().UTC()); err != nil {
			t.Fatalf("Tick(2): %v", err)
		}
		sc.Wait()

		if runner.runCalls.Load() != 0 {
			t.Fatalf("expected 0 RunRoutineTask re-submissions, got %d", runner.runCalls.Load())
		}
		if runner.watchCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 deduplicated WatchRoutineTask call, got %d", runner.watchCalls.Load())
		}
		occs, err := store.ListOccurrences(ctx, routineID, 5, nil)
		if err != nil || len(occs) != 1 || occs[0].Status != "failed" {
			t.Fatalf("expected occurrence settled as failed after deadline elapsed, got err=%v occs=%+v", err, occs)
		}
		if occs[0].RunChatID == nil || *occs[0].RunChatID != runChatID {
			t.Fatalf("expected recovered occurrence run_chat_id=%q, got %v", runChatID, occs[0].RunChatID)
		}
	})

	t.Run("already_past_deadline_cancels_immediately", func(t *testing.T) {
		pool, store, _, _, routineID, _, _ := seedDispatched(t, -2*time.Minute)
		ctx := context.Background()

		var sawImmediateExpired atomic.Bool
		runner := &watchingTestRunner{
			watchFn: func(wCtx context.Context, _ routines.TaskRequest, commandID string) (routines.TaskResult, error) {
				if errors.Is(wCtx.Err(), context.DeadlineExceeded) {
					sawImmediateExpired.Store(true)
				}
				<-wCtx.Done()
				return routines.TaskResult{RunID: commandID}, fmt.Errorf("routine turn cancelled after %w", wCtx.Err())
			},
		}
		sc := routines.NewScheduler(routines.SchedulerConfig{
			Pool:          pool,
			Store:         store,
			Runner:        runner,
			WorkerID:      "worker-recover-past",
			LeaseDuration: 2 * time.Minute,
			RunTimeout:    15 * time.Minute,
		})
		t.Cleanup(sc.Close)

		start := time.Now()
		if _, err := sc.Tick(ctx, time.Now().UTC()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		sc.Wait()

		if time.Since(start) > 2*time.Second {
			t.Fatalf("expected past-deadline occurrence to cancel immediately, took %v", time.Since(start))
		}
		if !sawImmediateExpired.Load() {
			t.Fatal("expected watchCtx to be immediately DeadlineExceeded for past-deadline occurrence")
		}
		if runner.runCalls.Load() != 0 || runner.watchCalls.Load() != 1 {
			t.Fatalf("expected runCalls=0 watchCalls=1, got %d / %d", runner.runCalls.Load(), runner.watchCalls.Load())
		}
		occs, err := store.ListOccurrences(ctx, routineID, 5, nil)
		if err != nil || len(occs) != 1 || occs[0].Status != "failed" {
			t.Fatalf("expected failed occurrence for past-deadline run, got err=%v occs=%+v", err, occs)
		}
	})

	t.Run("finishes_before_deadline_settles_succeeded_and_cleans_up", func(t *testing.T) {
		pool, store, _, _, routineID, _, _ := seedDispatched(t, 5*time.Second)
		ctx := context.Background()

		runner := &watchingTestRunner{
			watchFn: func(wCtx context.Context, _ routines.TaskRequest, commandID string) (routines.TaskResult, error) {
				if wCtx.Err() != nil {
					return routines.TaskResult{RunID: commandID}, wCtx.Err()
				}
				return routines.TaskResult{RunID: commandID, TaskID: "task-ok"}, nil
			},
		}
		sc := routines.NewScheduler(routines.SchedulerConfig{
			Pool:          pool,
			Store:         store,
			Runner:        runner,
			WorkerID:      "worker-recover-ok",
			LeaseDuration: 2 * time.Minute,
			RunTimeout:    15 * time.Minute,
		})
		t.Cleanup(sc.Close)

		if _, err := sc.Tick(ctx, time.Now().UTC()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		sc.Wait()

		if runner.runCalls.Load() != 0 || runner.watchCalls.Load() != 1 {
			t.Fatalf("expected runCalls=0 watchCalls=1, got %d / %d", runner.runCalls.Load(), runner.watchCalls.Load())
		}
		occs, err := store.ListOccurrences(ctx, routineID, 5, nil)
		if err != nil || len(occs) != 1 || occs[0].Status != "succeeded" {
			t.Fatalf("expected succeeded occurrence when recovered run completes before deadline, got err=%v occs=%+v", err, occs)
		}
	})
}

type postingRunner struct {
	pool     *pgxpool.Pool
	mu       sync.Mutex
	requests []routines.TaskRequest
}

func (r *postingRunner) RunRoutineTask(ctx context.Context, req routines.TaskRequest) (routines.TaskResult, error) {
	r.mu.Lock()
	r.requests = append(r.requests, req)
	r.mu.Unlock()
	payload := `{"type":"assistant_message","blocks":[{"type":"reasoning","text":"hidden"},{"type":"tool_use","id":"call-1","name":"tool","arguments":{}},{"type":"text","text":"Routine result"}]}`
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2::uuid, 'assistant_message', $3::jsonb)`,
		crypto.UUIDv7(), req.RunChatID, payload,
	); err != nil {
		return routines.TaskResult{}, err
	}
	return routines.TaskResult{TaskID: "task-" + req.OccurrenceID}, nil
}

func (r *postingRunner) last() routines.TaskRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests[len(r.requests)-1]
}

func TestRoutineRunsUseInternalRunThreadAndPostResultToDeliveryChat(t *testing.T) {
	for _, delivery := range []string{"thread", "new_chat"} {
		t.Run(delivery, func(t *testing.T) {
			pool, _, orgID, userID := setupRoutineEnv(t)
			ctx := context.Background()
			store := routines.NewStore(pool)
			created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
				Name:     "Run Thread Routine",
				Schedule: "0 9 * * *",
				Timezone: "UTC",
				Prompt:   "Routine prompt must stay in the run thread",
				Delivery: delivery,
			})
			if err != nil {
				t.Fatalf("create routine: %v", err)
			}
			var projectID, machineID string
			if delivery == "thread" && created.DeliveryChatID != nil {
				machineID = "machine-run-thread-binding"
				projectID = crypto.UUIDv7()
				if _, err := pool.Exec(ctx,
					`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2, $3, 'WORKSTATION-A')`,
					machineID, orgID, userID,
				); err != nil {
					t.Fatalf("insert machine: %v", err)
				}
				if _, err := pool.Exec(ctx,
					`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'run-thread-project', '/workspace/project', $4)`,
					projectID, orgID, userID, machineID,
				); err != nil {
					t.Fatalf("insert project: %v", err)
				}
				if _, err := pool.Exec(ctx,
					`UPDATE chats SET project_id = $2, machine_id = $3, machine_label = 'WORKSTATION-A', approval = '{"default":"ask"}'::jsonb WHERE id = $1::uuid`,
					*created.DeliveryChatID, projectID, machineID,
				); err != nil {
					t.Fatalf("bind delivery chat: %v", err)
				}
			}

			runner := &postingRunner{pool: pool}
			sc := routines.NewScheduler(routines.SchedulerConfig{
				Pool:               pool,
				Store:              store,
				Runner:             runner,
				DefaultKagentAgent: "kagent/guild-assistant",
			})
			t.Cleanup(sc.Close)

			occ, err := sc.RunNow(ctx, orgID, userID, created.ID)
			if err != nil {
				t.Fatalf("RunNow: %v", err)
			}
			sc.Wait()
			req := runner.last()
			if req.RunChatID == "" || req.RunChatID == req.DeliveryChatID {
				t.Fatalf("expected a separate run thread, got run=%q delivery=%q", req.RunChatID, req.DeliveryChatID)
			}
			if delivery == "thread" && req.DeliveryChatID != *created.DeliveryChatID {
				t.Fatalf("thread delivery chat changed: got %q want %q", req.DeliveryChatID, *created.DeliveryChatID)
			}
			if delivery == "new_chat" && req.DeliveryChatID == *created.DeliveryChatID {
				t.Fatalf("new_chat run reused the initial delivery chat %q", req.DeliveryChatID)
			}

			var chatType string
			var internal bool
			var parentID *string
			if err := pool.QueryRow(ctx,
				`SELECT type, internal, parent_chat_id::text FROM chats WHERE id = $1::uuid`,
				req.RunChatID,
			).Scan(&chatType, &internal, &parentID); err != nil {
				t.Fatalf("read run chat: %v", err)
			}
			if chatType != "routine" || !internal || parentID == nil || *parentID != req.DeliveryChatID {
				t.Fatalf("run chat relation: type=%q internal=%v parent=%v want parent=%q", chatType, internal, parentID, req.DeliveryChatID)
			}
			if delivery == "thread" {
				var gotProject, gotMachine, gotLabel, gotApproval *string
				if err := pool.QueryRow(ctx,
					`SELECT project_id::text, machine_id, machine_label, approval->>'default' FROM chats WHERE id = $1::uuid`,
					req.RunChatID,
				).Scan(&gotProject, &gotMachine, &gotLabel, &gotApproval); err != nil {
					t.Fatalf("read run chat binding: %v", err)
				}
				if gotProject == nil || *gotProject != projectID || gotMachine == nil || *gotMachine != machineID || gotLabel == nil || *gotLabel != "WORKSTATION-A" || gotApproval == nil || *gotApproval != "ask" {
					t.Fatalf("run chat binding project=%v machine=%v label=%v approval=%v, want %q/%q/WORKSTATION-A/ask", gotProject, gotMachine, gotLabel, gotApproval, projectID, machineID)
				}
			}

			var storedRunChatID *string
			if err := pool.QueryRow(ctx,
				`SELECT run_chat_id::text FROM routine_occurrences WHERE id = $1::uuid`,
				occ.ID,
			).Scan(&storedRunChatID); err != nil {
				t.Fatalf("read occurrence: %v", err)
			}
			if storedRunChatID == nil || *storedRunChatID != req.RunChatID {
				t.Fatalf("occurrence run_chat_id=%v want %q", storedRunChatID, req.RunChatID)
			}
			runs, err := store.ListRuns(ctx, created.ID, 10, nil)
			if err != nil || len(runs) != 1 {
				t.Fatalf("ListRuns: len=%d err=%v", len(runs), err)
			}
			if runs[0].ChatID == nil || *runs[0].ChatID != req.RunChatID {
				t.Fatalf("run history chat_id=%v, want run thread %q", runs[0].ChatID, req.RunChatID)
			}

			var userMessages, postedMessages int
			if err := pool.QueryRow(ctx,
				`SELECT COUNT(*) FILTER (WHERE type = 'user_message'),
				        COUNT(*) FILTER (WHERE type = 'assistant_message' AND payload->>'posted' = 'true')
				 FROM thread_events WHERE chat_id = $1::uuid`,
				req.DeliveryChatID,
			).Scan(&userMessages, &postedMessages); err != nil {
				t.Fatalf("count delivery events: %v", err)
			}
			if userMessages != 0 {
				t.Fatalf("delivery chat must not receive the routine prompt, got %d user messages", userMessages)
			}
			if postedMessages != 1 {
				t.Fatalf("expected 1 posted result in delivery chat, got %d", postedMessages)
			}
			var payload []byte
			if err := pool.QueryRow(ctx,
				`SELECT payload FROM thread_events WHERE chat_id = $1::uuid AND payload->>'posted' = 'true' LIMIT 1`,
				req.DeliveryChatID,
			).Scan(&payload); err != nil {
				t.Fatalf("read posted payload: %v", err)
			}
			var parsed struct {
				Blocks []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"blocks"`
			}
			if err := json.Unmarshal(payload, &parsed); err != nil {
				t.Fatalf("parse posted payload: %v", err)
			}
			if len(parsed.Blocks) != 1 || parsed.Blocks[0].Type != "text" || parsed.Blocks[0].Text != "Routine result" {
				t.Fatalf("expected only final text in delivery, got %+v", parsed.Blocks)
			}
		})
	}
}

type attachmentOnlyRunner struct {
	pool *pgxpool.Pool
}

func (r *attachmentOnlyRunner) RunRoutineTask(ctx context.Context, req routines.TaskRequest) (routines.TaskResult, error) {
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2::uuid, 'assistant_message', $3::jsonb)`,
		crypto.UUIDv7(), req.RunChatID,
		`{"type":"assistant_message","blocks":[{"type":"text","text":"intermediate commentary"}]}`,
	); err != nil {
		return routines.TaskResult{}, err
	}
	if _, err := r.pool.Exec(ctx,
		`INSERT INTO thread_events (id, chat_id, type, payload) VALUES ($1, $2::uuid, 'assistant_message', $3::jsonb)`,
		crypto.UUIDv7(), req.RunChatID,
		`{"type":"assistant_message","blocks":[{"type":"reasoning","text":"hidden"}],"attachments":[{"id":"att-1","filename":"report.csv","content_type":"text/csv","size_bytes":12,"modality":"file"}]}`,
	); err != nil {
		return routines.TaskResult{}, err
	}
	return routines.TaskResult{TaskID: "task-" + req.OccurrenceID}, nil
}

func TestRoutineRunResultPostsTerminalAttachmentsOnly(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()
	store := routines.NewStore(pool)
	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Attachment Routine",
		Schedule: "0 9 * * *",
		Timezone: "UTC",
		Prompt:   "Return only an attachment",
		Delivery: "thread",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}
	runner := &attachmentOnlyRunner{pool: pool}
	sc := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/guild-assistant",
	})
	t.Cleanup(sc.Close)

	if _, err := sc.RunNow(ctx, orgID, userID, created.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	sc.Wait()

	var payload []byte
	if err := pool.QueryRow(ctx,
		`SELECT payload FROM thread_events WHERE chat_id = $1::uuid AND type = 'assistant_message' AND payload->>'posted' = 'true' ORDER BY seq DESC LIMIT 1`,
		*created.DeliveryChatID,
	).Scan(&payload); err != nil {
		t.Fatalf("read posted payload: %v", err)
	}
	var parsed struct {
		Blocks []struct {
			Text string `json:"text"`
		} `json:"blocks"`
		Attachments []struct {
			Filename string `json:"filename"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal(payload, &parsed); err != nil {
		t.Fatalf("parse posted payload: %v", err)
	}
	if len(parsed.Blocks) != 0 {
		t.Fatalf("terminal result has no text, got blocks %+v", parsed.Blocks)
	}
	if len(parsed.Attachments) != 1 || parsed.Attachments[0].Filename != "report.csv" {
		t.Fatalf("expected terminal attachment in delivery, got %+v", parsed.Attachments)
	}
	var commentary int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM thread_events WHERE chat_id = $1::uuid AND payload::text LIKE '%intermediate commentary%'`,
		*created.DeliveryChatID,
	).Scan(&commentary); err != nil {
		t.Fatalf("count commentary: %v", err)
	}
	if commentary != 0 {
		t.Fatalf("delivery must not receive intermediate commentary, got %d", commentary)
	}
}

func TestSchedulerNotifiesRoutineCompletionAfterDeliveryCommit(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()
	store := routines.NewStore(pool)

	runner := &recordingRunner{}
	runner.onRun = func(ctx context.Context, req routines.TaskRequest) {
		if req.RunChatID == "" {
			t.Errorf("expected run chat id")
			return
		}
		err := db.WithTx(ctx, pool, func(tx pgx.Tx) error {
			_, _, err := threads.AppendEventTx(ctx, tx, req.RunChatID, crypto.UUIDv7(), "assistant_message", []byte(`{"type":"assistant_message","blocks":[{"type":"text","text":"digest result"}]}`))
			return err
		})
		if err != nil {
			t.Errorf("append run result: %v", err)
		}
	}
	type notification struct {
		chatID      string
		title       string
		failed      bool
		postedCount int
	}
	notifications := make(chan notification, 1)
	sched := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/routine-runner",
		OnTurnEnded: func(ctx context.Context, orgID, userID, chatID, title string, failed bool) {
			var posted int
			_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM thread_events WHERE chat_id = $1::uuid AND type = 'assistant_message' AND payload->>'posted' = 'true'`, chatID).Scan(&posted)
			notifications <- notification{chatID: chatID, title: title, failed: failed, postedCount: posted}
		},
	})
	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Delivery Commit Digest",
		Schedule: "0 9 * * *",
		Timezone: "UTC",
		Prompt:   "Summarize updates",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}
	if _, err := sched.RunNow(ctx, orgID, userID, created.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	sched.Wait()

	select {
	case n := <-notifications:
		if n.chatID != *created.DeliveryChatID {
			t.Fatalf("notification chatID = %q, want delivery chat %q", n.chatID, *created.DeliveryChatID)
		}
		if n.title != "Delivery Commit Digest" {
			t.Fatalf("notification title = %q", n.title)
		}
		if n.failed {
			t.Fatal("unexpected failed notification")
		}
		if n.postedCount != 1 {
			t.Fatalf("delivery posted events at notification time = %d, want 1", n.postedCount)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for routine completion notification")
	}
}

func TestSchedulerMovesRoutineOutputAttachmentsIntoDeliveryThread(t *testing.T) {
	pool, _, orgID, userID := setupRoutineEnv(t)
	ctx := context.Background()
	store := routines.NewStore(pool)

	var attachmentID string
	runner := &recordingRunner{}
	runner.onRun = func(ctx context.Context, req routines.TaskRequest) {
		attachmentID = crypto.UUIDv7()
		objectKey := threads.AttachmentObjectKey(orgID, attachmentID, "report.txt")
		if _, err := pool.Exec(ctx,
			`INSERT INTO attachments
			   (id, org_id, chat_id, filename, content_type, size_bytes, object_key, author_kind, author_id)
			 VALUES ($1, $2, $3, 'report.txt', 'text/plain', 5, $4, 'agent', $5::uuid)`,
			attachmentID, orgID, req.RunChatID, objectKey, userID,
		); err != nil {
			t.Errorf("insert run attachment: %v", err)
			return
		}
		payload := fmt.Sprintf(`{"type":"assistant_message","blocks":[],"attachments":[{"id":%q,"filename":"report.txt","content_type":"text/plain","size_bytes":5,"modality":"document"}]}`, attachmentID)
		if err := db.WithTx(ctx, pool, func(tx pgx.Tx) error {
			_, _, err := threads.AppendEventTx(ctx, tx, req.RunChatID, crypto.UUIDv7(), "assistant_message", []byte(payload))
			return err
		}); err != nil {
			t.Errorf("append run result: %v", err)
		}
	}
	sched := routines.NewScheduler(routines.SchedulerConfig{
		Pool:               pool,
		Store:              store,
		Runner:             runner,
		DefaultKagentAgent: "kagent/routine-runner",
	})
	created, err := store.Create(ctx, orgID, userID, routines.CreateInput{
		Name:     "Attachment Digest",
		Schedule: "0 9 * * *",
		Timezone: "UTC",
		Prompt:   "Produce a report",
	})
	if err != nil {
		t.Fatalf("create routine: %v", err)
	}
	if _, err := sched.RunNow(ctx, orgID, userID, created.ID); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	sched.Wait()

	var chatID string
	var eventID *string
	if err := pool.QueryRow(ctx, `SELECT chat_id::text, event_id::text FROM attachments WHERE id = $1::uuid`, attachmentID).Scan(&chatID, &eventID); err != nil {
		t.Fatalf("load delivered attachment: %v", err)
	}
	if chatID != *created.DeliveryChatID {
		t.Fatalf("delivered attachment chat_id = %q, want %q", chatID, *created.DeliveryChatID)
	}
	if eventID == nil || *eventID == "" {
		t.Fatal("delivered attachment is not bound to the posted delivery event")
	}
	var posted bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM thread_events
		  WHERE id = $1::uuid AND chat_id = $2::uuid AND type = 'assistant_message'
		    AND payload->>'posted' = 'true'
		    AND payload->'attachments' @> jsonb_build_array(jsonb_build_object('id', $3::text))
		)
	`, *eventID, *created.DeliveryChatID, attachmentID).Scan(&posted); err != nil {
		t.Fatalf("check posted delivery event: %v", err)
	}
	if !posted {
		t.Fatal("delivery event does not carry the moved attachment chip")
	}
}
