package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

func setupTasksFixture(t *testing.T) (store *channels.Store, orgID, aliceID, bobID, carolID, profileID, channelID, otherChannelID string) {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID = crypto.UUIDv7()
	aliceID = crypto.UUIDv7()
	bobID = crypto.UUIDv7()
	carolID = crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID = crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $4, 'alice@example.com', 'hash', 'member', 'Alice'),
		       ($2, $4, 'bob@example.com', 'hash', 'member', 'Bob'),
		       ($3, $4, 'carol@example.com', 'hash', 'member', 'Carol')`,
		aliceID, bobID, carolID, orgID)
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, harnessID, orgID)
	mustExec(`INSERT INTO profiles (id, org_id, slug, label, harness_id)
		VALUES ($1, $2, 'research-agent', 'Research Agent', $3)`, profileID, orgID, harnessID)

	store = channels.NewStore(pool)
	ch, err := store.Create(ctx, orgID, aliceID, "tasks-room", "Task board room", []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &bobID, Level: access.LevelRead},
		{SubjectKind: access.SubjectUser, SubjectID: &carolID, Level: access.LevelEdit},
	})
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}
	other, err := store.Create(ctx, orgID, aliceID, "other-room", "", nil)
	if err != nil {
		t.Fatalf("Create other channel: %v", err)
	}
	return store, orgID, aliceID, bobID, carolID, profileID, ch.ID, other.ID
}

func TestChannelTasksCRUDLinksAndMessagePromotion(t *testing.T) {
	store, orgID, aliceID, bobID, carolID, profileID, channelID, otherChannelID := setupTasksFixture(t)
	ctx := context.Background()

	// Post a message in channelID and another in otherChannelID to test source_message_id validation.
	msg, _, err := store.PostMessage(ctx, orgID, aliceID, false, channelID, "Please audit Q3 invoices", "", "", nil)
	if err != nil {
		t.Fatalf("PostMessage: %v", err)
	}
	otherMsg, _, err := store.PostMessage(ctx, orgID, aliceID, false, otherChannelID, "Unrelated message", "", "", nil)
	if err != nil {
		t.Fatalf("PostMessage other: %v", err)
	}

	// Read-only member (bob) cannot create tasks.
	if _, err := store.CreateTask(ctx, orgID, bobID, false, channelID, channels.CreateTaskInput{Title: "Denied"}); err == nil {
		t.Fatalf("expected bob CreateTask to fail with forbidden")
	}

	// Cross-channel source_message_id is rejected.
	if _, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:           "Bad promotion",
		SourceMessageID: &otherMsg.ID,
	}); err == nil {
		t.Fatalf("expected cross-channel source_message_id to fail")
	}

	// Create task 1 promoted from message and assigned to a Work Profile.
	assigneeType := "profile"
	t1, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:           "Audit Q3 invoices",
		Description:     "Check discrepancies",
		AssigneeType:    &assigneeType,
		AssigneeID:      &profileID,
		SourceMessageID: &msg.ID,
	})
	if err != nil {
		t.Fatalf("CreateTask t1: %v", err)
	}
	if t1.Status != "queued" || t1.Position != 1000 || t1.AssigneeLabel != "Research Agent" || t1.CreatedByLabel != "Alice" {
		t.Fatalf("unexpected t1: %+v", t1)
	}
	if t1.SourceMessageID == nil || *t1.SourceMessageID != msg.ID {
		t.Fatalf("expected source_message_id=%s, got %v", msg.ID, t1.SourceMessageID)
	}

	// Create task 2 as subtask of t1, blocked by t1, assigned to Carol.
	memberType := "member"
	t2, err := store.CreateTask(ctx, orgID, carolID, false, channelID, channels.CreateTaskInput{
		Title:           "Follow up with vendors",
		AssigneeType:    &memberType,
		AssigneeID:      &carolID,
		ParentTaskID:    &t1.ID,
		BlockedByTaskID: &t1.ID,
	})
	if err != nil {
		t.Fatalf("CreateTask t2: %v", err)
	}
	if t2.Position != 2000 || t2.AssigneeLabel != "Carol" {
		t.Fatalf("unexpected t2: %+v", t2)
	}

	// Bob (read-only) can list and get tasks.
	list, err := store.ListTasks(ctx, orgID, bobID, false, channelID)
	if err != nil || len(list) != 2 {
		t.Fatalf("bob ListTasks = (%d, %v), want 2", len(list), err)
	}
	if list[0].ID != t1.ID || list[1].ID != t2.ID {
		t.Fatalf("unexpected task order: %s, %s", list[0].ID, list[1].ID)
	}

	// Update with CAS expected_claim_version.
	staleVersion := int64(99)
	newTitle := "Audit Q3 invoices (updated)"
	if _, err := store.UpdateTask(ctx, orgID, aliceID, false, channelID, t1.ID, channels.UpdateTaskPatch{
		Title:                &newTitle,
		ExpectedClaimVersion: &staleVersion,
	}); err == nil {
		t.Fatalf("expected CAS conflict on stale claim_version")
	} else {
		var apiErr *channels.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
			t.Fatalf("expected 409 conflict, got %v", err)
		}
	}

	okVersion := t1.ClaimVersion
	updated, err := store.UpdateTask(ctx, orgID, aliceID, false, channelID, t1.ID, channels.UpdateTaskPatch{
		Title:                &newTitle,
		ExpectedClaimVersion: &okVersion,
	})
	if err != nil {
		t.Fatalf("UpdateTask with matching version: %v", err)
	}
	if updated.Title != newTitle || updated.ClaimVersion != t1.ClaimVersion+1 {
		t.Fatalf("unexpected updated task: %+v", updated)
	}

	// Delete t2 soft-deletes it from list and get.
	if err := store.DeleteTask(ctx, orgID, aliceID, false, channelID, t2.ID); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	listAfter, err := store.ListTasks(ctx, orgID, aliceID, false, channelID)
	if err != nil || len(listAfter) != 1 || listAfter[0].ID != t1.ID {
		t.Fatalf("ListTasks after delete = (%+v, %v)", listAfter, err)
	}
}

func TestChannelTaskAtomicConcurrentClaim(t *testing.T) {
	store, orgID, aliceID, _, carolID, _, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title: "Race target",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	var succeeded int32
	var conflicts int32
	start := make(chan struct{})

	for i := 0; i < workers; i++ {
		wg.Add(1)
		claimer := aliceID
		if i%2 == 1 {
			claimer = carolID
		}
		go func(uid string) {
			defer wg.Done()
			<-start
			claimed, err := store.ClaimTask(ctx, orgID, uid, false, channelID, task.ID, channels.ClaimTaskInput{})
			if err == nil {
				if claimed.Status != "in_progress" || claimed.ClaimVersion != 1 {
					t.Errorf("unexpected claimed state: %+v", claimed)
				}
				atomic.AddInt32(&succeeded, 1)
				return
			}
			var apiErr *channels.APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
				atomic.AddInt32(&conflicts, 1)
				return
			}
			t.Errorf("unexpected claim error: %v", err)
		}(claimer)
	}

	close(start)
	wg.Wait()

	if succeeded != 1 || conflicts != workers-1 {
		t.Fatalf("concurrent claim results: succeeded=%d conflicts=%d, want 1 and %d", succeeded, conflicts, workers-1)
	}
}

func TestChannelTasksHTTPEndpointsAndRun(t *testing.T) {
	store, orgID, aliceID, _, _, profileID, channelID, _ := setupTasksFixture(t)

	runTriggered := make(chan channels.TaskRunEvent, 1)
	handler := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (channels.Caller, bool) {
			return channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}, true
		},
	).WithTaskRunner(func(ctx context.Context, ev channels.TaskRunEvent) {
		runTriggered <- ev
	})

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode body: %v", err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}

	// 1. POST /tasks -> 201 bare ChannelTask
	rr := doJSON(http.MethodPost, "/api/v1/channels/"+channelID+"/tasks", map[string]any{
		"title":         "Analyze metrics",
		"description":   "Summarize daily active users",
		"assignee_type": "profile",
		"assignee_id":   profileID,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("POST /tasks status=%d body=%s", rr.Code, rr.Body.String())
	}
	var created channels.ChannelTask
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created task: %v", err)
	}
	if created.ID == "" || created.Title != "Analyze metrics" || created.AssigneeLabel != "Research Agent" {
		t.Fatalf("unexpected created task: %+v", created)
	}

	// 2. GET /tasks -> 200 {"tasks": [...]}
	rr = doJSON(http.MethodGet, "/api/v1/channels/"+channelID+"/tasks", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /tasks status=%d body=%s", rr.Code, rr.Body.String())
	}
	var listed struct {
		Tasks []channels.ChannelTask `json:"tasks"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listed); err != nil || len(listed.Tasks) != 1 {
		t.Fatalf("GET /tasks decode=(%+v, %v)", listed, err)
	}

	// 3. POST /tasks/{id}/run -> 202 bare ChannelTask, atomically claimed + async runner invoked
	rr = doJSON(http.MethodPost, "/api/v1/channels/"+channelID+"/tasks/"+created.ID+"/run", nil)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("POST /tasks/run status=%d body=%s", rr.Code, rr.Body.String())
	}
	var running channels.ChannelTask
	if err := json.Unmarshal(rr.Body.Bytes(), &running); err != nil {
		t.Fatalf("decode running task: %v", err)
	}
	if running.Status != "in_progress" || running.ClaimedByType == nil || *running.ClaimedByType != "profile" || running.ClaimVersion != 1 {
		t.Fatalf("unexpected running task: %+v", running)
	}
	select {
	case ev := <-runTriggered:
		if ev.Task.ID != created.ID || ev.Profile.Slug != "research-agent" {
			t.Fatalf("unexpected run event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for TaskRunner invocation")
	}

	// 4. POST /tasks/{id}/claim on already in_progress task -> 409 Conflict
	rr = doJSON(http.MethodPost, "/api/v1/channels/"+channelID+"/tasks/"+created.ID+"/claim", nil)
	if rr.Code != http.StatusConflict {
		t.Fatalf("POST /claim on in_progress status=%d body=%s, want 409", rr.Code, rr.Body.String())
	}

	// 5. PATCH /tasks/{id} -> 200 bare ChannelTask (also test clearing assignee via null)
	rr = doJSON(http.MethodPatch, "/api/v1/channels/"+channelID+"/tasks/"+created.ID, map[string]any{
		"status":      "done",
		"assignee_id": nil,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("PATCH /tasks status=%d body=%s", rr.Code, rr.Body.String())
	}
	var doneTask channels.ChannelTask
	if err := json.Unmarshal(rr.Body.Bytes(), &doneTask); err != nil {
		t.Fatalf("decode patched task: %v", err)
	}
	if doneTask.Status != "done" || doneTask.AssigneeID != nil || doneTask.AssigneeLabel != "" {
		t.Fatalf("unexpected patched task: %+v", doneTask)
	}

	// 6. DELETE /tasks/{id} -> 200 {"ok": true}
	rr = doJSON(http.MethodDelete, "/api/v1/channels/"+channelID+"/tasks/"+created.ID, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("DELETE /tasks status=%d body=%s", rr.Code, rr.Body.String())
	}
}
