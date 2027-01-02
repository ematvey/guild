package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

const taskParticipantID = "10000000-0000-4000-8000-000000000001"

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
		VALUES ($1, $2, 'research-agent', 'Research Agent', $3), ($4, $2, 'participant', 'Participant', $3)`, profileID, orgID, harnessID, taskParticipantID)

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

func TestFirstClassTasksScopesAccessAndTopLevelHTTP(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	carolID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	projectID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()

	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	mustExec(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	mustExec(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $5, 'alice@example.com', 'hash', 'member', 'Alice'),
		       ($2, $5, 'bob@example.com', 'hash', 'member', 'Bob'),
		       ($3, $5, 'carol@example.com', 'hash', 'member', 'Carol'),
		       ($4, $5, 'admin@example.com', 'hash', 'admin', 'Admin')`,
		aliceID, bobID, carolID, adminID, orgID)
	mustExec(`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, harnessID, orgID)
	mustExec(`INSERT INTO profiles (id, org_id, slug, label, harness_id)
		VALUES ($1, $2, 'research-agent', 'Research Agent', $3)`, profileID, orgID, harnessID)
	mustExec(`INSERT INTO projects (id, org_id, user_id, name, visibility)
		VALUES ($1, $2, $3, 'Q4 Launch', 'private')`, projectID, orgID, aliceID)
	mustExec(`INSERT INTO project_access (project_id, user_id, level)
		VALUES ($1, $2, 'read'), ($1, $3, 'edit')`, projectID, bobID, carolID)
	mustExec(`INSERT INTO chats (id, org_id, user_id, title)
		VALUES ($1, $2, $3, 'Task Run Chat')`, chatID, orgID, aliceID)

	store := channels.NewStore(pool)
	ch, err := store.Create(ctx, orgID, aliceID, "eng", "Engineering", []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &bobID, Level: access.LevelRead},
		{SubjectKind: access.SubjectUser, SubjectID: &carolID, Level: access.LevelEdit},
	})
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}

	// 1. Standalone task created by Alice, unassigned -> Alice and Admin can see/edit, Bob & Carol cannot.
	standalone, err := store.CreateTask(ctx, orgID, aliceID, false, "", channels.CreateTaskInput{
		Title:       "Draft personal checklist",
		Description: "Private standalone task",
	})
	if err != nil {
		t.Fatalf("CreateTask standalone: %v", err)
	}
	if standalone.ChannelID != nil || standalone.ProjectID != nil {
		t.Fatalf("expected nil channel_id and project_id, got %+v", standalone)
	}
	if _, err := store.GetTaskByID(ctx, orgID, bobID, false, standalone.ID); err == nil {
		t.Fatalf("expected bob GetTaskByID on alice's standalone task to fail")
	}
	if _, err := store.GetTaskByID(ctx, orgID, adminID, true, standalone.ID); err != nil {
		t.Fatalf("expected admin GetTaskByID on standalone task to succeed: %v", err)
	}

	// Standalone task assigned to Bob -> Bob can read and update it, Carol cannot.
	memberType := "member"
	assignedStandalone, err := store.CreateTask(ctx, orgID, aliceID, false, "", channels.CreateTaskInput{
		Title:        "Review spec",
		AssigneeType: &memberType,
		AssigneeID:   &bobID,
	})
	if err != nil {
		t.Fatalf("CreateTask assigned standalone: %v", err)
	}
	if _, err := store.GetTaskByID(ctx, orgID, bobID, false, assignedStandalone.ID); err != nil {
		t.Fatalf("expected assignee bob to read standalone task: %v", err)
	}
	if _, err := store.ClaimTaskByID(ctx, orgID, bobID, false, assignedStandalone.ID, channels.ClaimTaskInput{}); err != nil {
		t.Fatalf("expected assignee bob to claim standalone task: %v", err)
	}
	if _, err := store.GetTaskByID(ctx, orgID, carolID, false, assignedStandalone.ID); err == nil {
		t.Fatalf("expected unrelated carol not to see standalone task")
	}

	// 2. Project-linked task: Bob (read-only on project) cannot create/edit; Carol (edit) and Alice (owner) can.
	if _, err := store.CreateTask(ctx, orgID, bobID, false, "", channels.CreateTaskInput{
		ProjectID: &projectID,
		Title:     "Denied project task",
	}); err == nil {
		t.Fatalf("expected read-only bob CreateTask on project to fail")
	}
	projTask, err := store.CreateTask(ctx, orgID, carolID, false, "", channels.CreateTaskInput{
		ProjectID: &projectID,
		Title:     "Prepare launch checklist",
	})
	if err != nil {
		t.Fatalf("carol CreateTask on project: %v", err)
	}
	if projTask.ChannelID != nil || projTask.ProjectID == nil || *projTask.ProjectID != projectID {
		t.Fatalf("unexpected project task: %+v", projTask)
	}
	if _, err := store.GetTaskByID(ctx, orgID, bobID, false, projTask.ID); err != nil {
		t.Fatalf("expected read-only bob to read project task: %v", err)
	}
	if _, err := store.ClaimTaskByID(ctx, orgID, bobID, false, projTask.ID, channels.ClaimTaskInput{}); err == nil {
		t.Fatalf("expected read-only bob ClaimTaskByID on project task to fail")
	}

	// 3. Moving standalone task into a project Bob only has read access to is rejected.
	if _, err := store.UpdateTaskByID(ctx, orgID, bobID, false, assignedStandalone.ID, channels.UpdateTaskPatch{
		SetProjectID: true,
		ProjectID:    &projectID,
	}); err == nil {
		t.Fatalf("expected moving task into read-only project to fail")
	}

	// 4. Channel + Project linked task.
	bothTask, err := store.CreateTask(ctx, orgID, aliceID, false, "", channels.CreateTaskInput{
		ChannelID: &ch.ID,
		ProjectID: &projectID,
		Title:     "Sync channel and project",
		Status:    "needs_review",
	})
	if err != nil {
		t.Fatalf("CreateTask channel+project: %v", err)
	}
	if bothTask.ChannelID == nil || *bothTask.ChannelID != ch.ID || bothTask.ProjectID == nil || *bothTask.ProjectID != projectID {
		t.Fatalf("unexpected bothTask: %+v", bothTask)
	}

	// 5. Top-level HTTP endpoints (/api/v1/tasks*).
	runner := &fakeHeadlessRunner{
		result: channels.HeadlessRunResult{
			Status:    "completed",
			FinalText: "Standalone task complete.",
			ChatID:    chatID,
		},
		invoked: make(chan struct{}, 2),
	}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)
	runDone := make(chan struct{}, 1)
	handler := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (channels.Caller, bool) {
			return channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}, true
		},
	).WithTaskRunner(func(ctx context.Context, ev channels.TaskRunEvent) {
		dispatcher.HandleTaskRun(ctx, ev)
		runDone <- struct{}{}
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

	// POST /api/v1/tasks (standalone with profile assignee) -> 201
	rr := doJSON(http.MethodPost, "/api/v1/tasks", map[string]any{
		"title":         "Run headless audit",
		"description":   "Audit org metrics",
		"assignee_type": "profile",
		"assignee_id":   profileID,
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/tasks status=%d body=%s", rr.Code, rr.Body.String())
	}
	var topCreated channels.ChannelTask
	if err := json.Unmarshal(rr.Body.Bytes(), &topCreated); err != nil {
		t.Fatalf("decode topCreated: %v", err)
	}
	if topCreated.ChannelID != nil || topCreated.ProjectID != nil {
		t.Fatalf("expected standalone task, got %+v", topCreated)
	}

	// GET /api/v1/tasks/{task_id} -> 200
	rr = doJSON(http.MethodGet, "/api/v1/tasks/"+topCreated.ID, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/tasks/{id} status=%d body=%s", rr.Code, rr.Body.String())
	}

	// GET /api/v1/tasks?project_id=... -> returns projTask + bothTask (2)
	rr = doJSON(http.MethodGet, "/api/v1/tasks?project_id="+projectID, nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/tasks?project_id status=%d body=%s", rr.Code, rr.Body.String())
	}
	var projList struct {
		Tasks []channels.ChannelTask `json:"tasks"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &projList); err != nil || len(projList.Tasks) != 2 {
		t.Fatalf("expected 2 project tasks, got (%d, %v)", len(projList.Tasks), err)
	}

	// GET /api/v1/tasks?needs_review=1 -> returns bothTask (1)
	rr = doJSON(http.MethodGet, "/api/v1/tasks?needs_review=1", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/tasks?needs_review=1 status=%d body=%s", rr.Code, rr.Body.String())
	}
	var reviewList struct {
		Tasks []channels.ChannelTask `json:"tasks"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &reviewList); err != nil || len(reviewList.Tasks) != 1 || reviewList.Tasks[0].ID != bothTask.ID {
		t.Fatalf("expected 1 needs_review task (%s), got (%+v, %v)", bothTask.ID, reviewList.Tasks, err)
	}

	// POST /api/v1/tasks/{task_id}/run -> 202, runs headless without channel, attaches chat_id, moves to needs_review
	rr = doJSON(http.MethodPost, "/api/v1/tasks/"+topCreated.ID+"/run", nil)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("POST /api/v1/tasks/{id}/run status=%d body=%s", rr.Code, rr.Body.String())
	}
	select {
	case <-runDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for HandleTaskRun")
	}
	afterRun, err := store.GetTaskByID(ctx, orgID, aliceID, false, topCreated.ID)
	if err != nil {
		t.Fatalf("GetTaskByID after run: %v", err)
	}
	if afterRun.Status != "needs_review" {
		t.Fatalf("expected status=needs_review after run, got %q", afterRun.Status)
	}
	if afterRun.ChatID == nil || *afterRun.ChatID != chatID {
		t.Fatalf("expected chat_id=%s attached after run, got %v", chatID, afterRun.ChatID)
	}

	// POST /api/v1/tasks/{task_id}/claim on already needs_review task -> 409
	rr = doJSON(http.MethodPost, "/api/v1/tasks/"+topCreated.ID+"/claim", nil)
	if rr.Code != http.StatusConflict {
		t.Fatalf("POST /api/v1/tasks/{id}/claim conflict status=%d, want 409", rr.Code)
	}

	// PATCH /api/v1/tasks/{task_id} -> link to project_id, then unlink with null
	rr = doJSON(http.MethodPatch, "/api/v1/tasks/"+topCreated.ID, map[string]any{
		"project_id": projectID,
		"status":     "done",
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/tasks/{id} status=%d body=%s", rr.Code, rr.Body.String())
	}
	var linked channels.ChannelTask
	if err := json.Unmarshal(rr.Body.Bytes(), &linked); err != nil {
		t.Fatalf("decode linked: %v", err)
	}
	if linked.ProjectID == nil || *linked.ProjectID != projectID || linked.Status != "done" {
		t.Fatalf("unexpected linked task: %+v", linked)
	}
	rr = doJSON(http.MethodPatch, "/api/v1/tasks/"+topCreated.ID, map[string]any{
		"project_id": nil,
	})
	if rr.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/tasks/{id} unlink status=%d body=%s", rr.Code, rr.Body.String())
	}
	var unlinked channels.ChannelTask
	if err := json.Unmarshal(rr.Body.Bytes(), &unlinked); err != nil {
		t.Fatalf("decode unlinked: %v", err)
	}
	if unlinked.ProjectID != nil {
		t.Fatalf("expected project_id cleared to nil, got %v", *unlinked.ProjectID)
	}

	// DELETE /api/v1/tasks/{task_id} -> 204 No Content
	rr = doJSON(http.MethodDelete, "/api/v1/tasks/"+topCreated.ID, nil)
	if rr.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/tasks/{id} status=%d body=%s, want 204", rr.Code, rr.Body.String())
	}
}

func TestTaskActivityEventsCommentsACLsAndProfileMentions(t *testing.T) {
	store, orgID, aliceID, bobID, carolID, profileID, channelID, _ := setupTasksFixture(t)
	ctx := context.Background()

	// 1. Automatic activity events on create, claim, status change, and assignee change.
	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:       "Investigate billing webhook",
		Description: "Check retry delays on 502 responses",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	// Claim task (Alice claims it -> status moves to in_progress).
	if _, err := store.ClaimTaskByID(ctx, orgID, aliceID, false, task.ID, channels.ClaimTaskInput{}); err != nil {
		t.Fatalf("ClaimTaskByID: %v", err)
	}

	// Change status to blocked and assign to Carol.
	statusBlocked := "blocked"
	memberType := "member"
	if _, err := store.UpdateTaskByID(ctx, orgID, aliceID, false, task.ID, channels.UpdateTaskPatch{
		Status:       &statusBlocked,
		AssigneeType: &memberType,
		AssigneeID:   &carolID,
	}); err != nil {
		t.Fatalf("UpdateTaskByID blocked+assign: %v", err)
	}

	// Unassign and move to needs_review.
	statusReview := "needs_review"
	if _, err := store.UpdateTaskByID(ctx, orgID, carolID, false, task.ID, channels.UpdateTaskPatch{
		Status:        &statusReview,
		ClearAssignee: true,
	}); err != nil {
		t.Fatalf("UpdateTaskByID review+unassign: %v", err)
	}

	// Move to done.
	statusDone := "done"
	if _, err := store.UpdateTaskByID(ctx, orgID, carolID, false, task.ID, channels.UpdateTaskPatch{
		Status: &statusDone,
	}); err != nil {
		t.Fatalf("UpdateTaskByID done: %v", err)
	}

	timeline, err := store.ListTaskComments(ctx, orgID, aliceID, false, task.ID)
	if err != nil {
		t.Fatalf("ListTaskComments: %v", err)
	}
	wantEvents := []string{
		channels.FormatTaskCreatedEventBody("Investigate billing webhook", "Check retry delays on 502 responses"),
		"claimed this task",
		"moved to Blocked",
		"handed off from Alice to Carol",
		"moved to Needs Review",
		"unassigned Carol",
		"moved to Done",
	}
	if len(timeline) != len(wantEvents) {
		t.Fatalf("expected %d activity events, got %d: %+v", len(wantEvents), len(timeline), timeline)
	}
	for i, want := range wantEvents {
		if timeline[i].Kind != "event" || timeline[i].Body != want {
			t.Fatalf("event[%d] = (kind=%q, body=%q), want (event, %q)", i, timeline[i].Kind, timeline[i].Body, want)
		}
	}
	if timeline[0].Metadata["event_type"] != channels.TaskAuditEventTypeCreated {
		t.Fatalf("expected task_created metadata on event[0], got %+v", timeline[0].Metadata)
	}

	// 2. HTTP GET/POST /api/v1/tasks/{task_id}/comments, ACLs, and @Profile mention dispatch.
	runner := &fakeHeadlessRunner{
		result: channels.HeadlessRunResult{
			Status:    "completed",
			FinalText: "Retry backoff should be capped at 30 seconds.",
		},
		invoked: make(chan struct{}, 4),
	}
	dispatcher := channels.NewAgentDispatcher(
		store,
		func(_ context.Context, _, _ string, _ bool) ([]channels.ProfileCandidate, error) {
			return []channels.ProfileCandidate{
				{ID: profileID, Slug: "research-agent", Label: "Research Agent"},
			}, nil
		},
		runner,
		nil,
	)

	commentDispatchDone := make(chan struct{}, 2)
	handler := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (channels.Caller, bool) {
			c, ok := ctx.Value(testCallerKey{}).(channels.Caller)
			return c, ok
		},
	).WithTaskCommentTrigger(func(ctx context.Context, ev channels.TaskCommentTriggerEvent) {
		dispatcher.HandleTaskCommentMention(ctx, ev)
		commentDispatchDone <- struct{}{}
	})

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	doAs := func(caller channels.Caller, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatalf("encode body: %v", err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), testCallerKey{}, caller))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}

	aliceCaller := channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	bobCaller := channels.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}

	// Bob (read-only on channel) can GET comments -> 200.
	rr := doAs(bobCaller, http.MethodGet, "/api/v1/tasks/"+task.ID+"/comments", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("bob GET comments status=%d body=%s", rr.Code, rr.Body.String())
	}

	// Bob (read-only on channel) cannot POST comments -> 403.
	rr = doAs(bobCaller, http.MethodPost, "/api/v1/tasks/"+task.ID+"/comments", map[string]any{
		"body": "Read-only should fail",
	})
	if rr.Code != http.StatusForbidden {
		t.Fatalf("bob POST comment status=%d body=%s, want 403", rr.Code, rr.Body.String())
	}

	// Standalone private task created by Alice: Bob gets 404 on GET and POST comments.
	privateTask, err := store.CreateTask(ctx, orgID, aliceID, false, "", channels.CreateTaskInput{
		Title: "Private standalone task",
	})
	if err != nil {
		t.Fatalf("CreateTask private: %v", err)
	}
	if rr := doAs(bobCaller, http.MethodGet, "/api/v1/tasks/"+privateTask.ID+"/comments", nil); rr.Code != http.StatusNotFound {
		t.Fatalf("bob GET private task comments status=%d, want 404", rr.Code)
	}
	if rr := doAs(bobCaller, http.MethodPost, "/api/v1/tasks/"+privateTask.ID+"/comments", map[string]any{"body": "nope"}); rr.Code != http.StatusNotFound {
		t.Fatalf("bob POST private task comment status=%d, want 404", rr.Code)
	}

	// Empty comment body -> 400.
	rr = doAs(aliceCaller, http.MethodPost, "/api/v1/tasks/"+task.ID+"/comments", map[string]any{
		"body": "   ",
	})
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("empty POST comment status=%d body=%s, want 400", rr.Code, rr.Body.String())
	}

	// Alice posts a comment mentioning @Research Agent -> 201 bare TaskComment + async agent reply.
	rr = doAs(aliceCaller, http.MethodPost, "/api/v1/tasks/"+task.ID+"/comments", map[string]any{
		"body": "Hey @Research Agent, what retry cap do you recommend?",
	})
	if rr.Code != http.StatusCreated {
		t.Fatalf("alice POST comment status=%d body=%s", rr.Code, rr.Body.String())
	}
	var posted channels.TaskComment
	if err := json.Unmarshal(rr.Body.Bytes(), &posted); err != nil {
		t.Fatalf("decode posted comment: %v", err)
	}
	if posted.Kind != "comment" || posted.AuthorUserID == nil || *posted.AuthorUserID != aliceID || posted.AuthorLabel != "Alice" {
		t.Fatalf("unexpected posted comment: %+v", posted)
	}

	select {
	case <-commentDispatchDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for task comment @Profile dispatch")
	}

	runner.mu.Lock()
	if len(runner.calls) != 1 {
		runner.mu.Unlock()
		t.Fatalf("expected 1 runner call, got %d", len(runner.calls))
	}
	call := runner.calls[0]
	runner.mu.Unlock()

	if call.ProfileSlug != "research-agent" {
		t.Fatalf("expected profile slug research-agent, got %q", call.ProfileSlug)
	}
	if call.Metadata["source"] != "task_comment" || call.Metadata["internal"] != "true" || call.Metadata["task_id"] != task.ID {
		t.Fatalf("unexpected metadata: %+v", call.Metadata)
	}
	if !strings.Contains(call.Prompt, "Investigate billing webhook") || !strings.Contains(call.Prompt, "Check retry delays on 502 responses") || !strings.Contains(call.Prompt, "what retry cap do you recommend?") {
		t.Fatalf("expected task context and latest comment in prompt, got:\n%s", call.Prompt)
	}

	// GET comments now includes Alice's comment followed by the agent's reply comment.
	rr = doAs(aliceCaller, http.MethodGet, "/api/v1/tasks/"+task.ID+"/comments", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET comments after mention status=%d body=%s", rr.Code, rr.Body.String())
	}
	var listResp struct {
		Comments []channels.TaskComment `json:"comments"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode comments: %v", err)
	}
	if len(listResp.Comments) != len(wantEvents)+2 {
		t.Fatalf("expected %d timeline entries, got %d", len(wantEvents)+2, len(listResp.Comments))
	}
	agentReply := listResp.Comments[len(listResp.Comments)-1]
	if agentReply.Kind != "comment" || agentReply.AuthorUserID != nil || agentReply.AuthorProfileID == nil || *agentReply.AuthorProfileID != profileID {
		t.Fatalf("unexpected agent reply comment: %+v", agentReply)
	}
	if agentReply.AuthorLabel != "Research Agent" || !strings.Contains(agentReply.Body, "capped at 30 seconds") {
		t.Fatalf("unexpected agent reply content: %+v", agentReply)
	}

	// 3. HandleTaskRun posts summary comment on success and records failure event on error.
	runTask, err := store.CreateTask(ctx, orgID, aliceID, false, "", channels.CreateTaskInput{
		Title: "Run summary test",
	})
	if err != nil {
		t.Fatalf("CreateTask runTask: %v", err)
	}
	claimedRunTask, err := store.ClaimTaskByID(ctx, orgID, aliceID, false, runTask.ID, channels.ClaimTaskInput{
		ClaimedByType: "profile",
		ClaimedByID:   profileID,
	})
	if err != nil {
		t.Fatalf("ClaimTaskByID runTask: %v", err)
	}
	dispatcher.HandleTaskRun(ctx, channels.TaskRunEvent{
		OrgID:        orgID,
		CallerUserID: aliceID,
		Profile:      channels.ProfileCandidate{ID: profileID, Slug: "research-agent", Label: "Research Agent"},
		Task:         *claimedRunTask,
	})
	runComments, err := store.ListTaskComments(ctx, orgID, aliceID, false, runTask.ID)
	if err != nil {
		t.Fatalf("ListTaskComments runTask: %v", err)
	}
	foundSummary := false
	for _, c := range runComments {
		if c.Kind == "comment" && c.AuthorProfileID != nil && *c.AuthorProfileID == profileID && strings.Contains(c.Body, "capped at 30 seconds") {
			foundSummary = true
		}
	}
	if !foundSummary {
		t.Fatalf("expected agent summary comment from HandleTaskRun, got %+v", runComments)
	}

	// Failure case records a failure event.
	runner.mu.Lock()
	runner.err = errors.New("sandbox unavailable")
	runner.mu.Unlock()

	failTask, err := store.CreateTask(ctx, orgID, aliceID, false, "", channels.CreateTaskInput{
		Title: "Run failure test",
	})
	if err != nil {
		t.Fatalf("CreateTask failTask: %v", err)
	}
	claimedFailTask, err := store.ClaimTaskByID(ctx, orgID, aliceID, false, failTask.ID, channels.ClaimTaskInput{
		ClaimedByType: "profile",
		ClaimedByID:   profileID,
	})
	if err != nil {
		t.Fatalf("ClaimTaskByID failTask: %v", err)
	}
	dispatcher.HandleTaskRun(ctx, channels.TaskRunEvent{
		OrgID:        orgID,
		CallerUserID: aliceID,
		Profile:      channels.ProfileCandidate{ID: profileID, Slug: "research-agent", Label: "Research Agent"},
		Task:         *claimedFailTask,
	})
	failComments, err := store.ListTaskComments(ctx, orgID, aliceID, false, failTask.ID)
	if err != nil {
		t.Fatalf("ListTaskComments failTask: %v", err)
	}
	foundFailEvent := false
	for _, c := range failComments {
		if c.Kind == "event" && c.AuthorProfileID != nil && *c.AuthorProfileID == profileID && strings.Contains(c.Body, "sandbox unavailable") {
			foundFailEvent = true
		}
	}
	if !foundFailEvent {
		t.Fatalf("expected failure event from HandleTaskRun, got %+v", failComments)
	}
}

func TestListTaskCommentsResolvesMonotonicInstanceSlug(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	chatID := crypto.UUIDv7()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, []any{orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'alice@example.com', 'hash', 'admin', 'Alice')`, []any{aliceID, orgID}},
		{`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'pi', 'Pi ACP', 'guild.example.com/pi:latest')`, []any{harnessID, orgID}},
		{`INSERT INTO profiles (id, org_id, slug, label, harness_id) VALUES ($1, $2, 'factory-verifier', 'Factory Verifier (Pi ACP)', $3)`, []any{profileID, orgID, harnessID}},
		{`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'factory-verifier-2', TRUE)`, []any{chatID, orgID, aliceID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("exec %q: %v", q.sql, err)
		}
	}

	store := channels.NewStore(pool)
	ch, err := store.Create(ctx, orgID, aliceID, "factory", "", nil)
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}

	task, err := store.CreateTask(ctx, orgID, aliceID, true, ch.ID, channels.CreateTaskInput{
		Title:        "Verify PR build",
		AssigneeType: strPtr("profile"),
		AssigneeID:   strPtr(profileID),
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if _, err := store.UpdateTaskByID(ctx, orgID, aliceID, true, task.ID, channels.UpdateTaskPatch{
		ChatID: strPtr(chatID),
	}); err != nil {
		t.Fatalf("UpdateTaskByID attach chat_id: %v", err)
	}

	if _, err := store.PostTaskComment(ctx, orgID, aliceID, true, task.ID, "Please check this."); err != nil {
		t.Fatalf("PostTaskComment: %v", err)
	}
	if _, err := store.PostAgentTaskComment(ctx, orgID, task.ID, profileID, "Factory Verifier (Pi ACP)", "All checks green."); err != nil {
		t.Fatalf("PostAgentTaskComment: %v", err)
	}

	comments, err := store.ListTaskComments(ctx, orgID, aliceID, true, task.ID)
	if err != nil {
		t.Fatalf("ListTaskComments: %v", err)
	}
	var gotHuman, gotAgent string
	for _, c := range comments {
		if c.Body == "Please check this." {
			gotHuman = c.AuthorLabel
		}
		if c.Body == "All checks green." {
			gotAgent = c.AuthorLabel
		}
	}
	if gotHuman != "Alice" {
		t.Fatalf("expected human author_label 'Alice', got %q", gotHuman)
	}
	if gotAgent != "factory-verifier-2" {
		t.Fatalf("expected agent author_label resolved to 'factory-verifier-2', got %q", gotAgent)
	}
}

func TestTaskChatLinkOwnershipAndSwarmMemberChatStrip(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	aliceChatID := crypto.UUIDv7()
	bobChatID := crypto.UUIDv7()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, []any{orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'admin@example.com', 'hash', 'admin', 'Admin')`, []any{adminID, orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'Alice')`, []any{aliceID, orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'bob@example.com', 'hash', 'member', 'Bob')`, []any{bobID, orgID}},
		{`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, []any{harnessID, orgID}},
		{`INSERT INTO profiles (id, org_id, slug, label, harness_id) VALUES ($1, $2, 'worker-bot', 'Worker Bot', $3)`, []any{profileID, orgID, harnessID}},
		{`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'Alice Private Secret', TRUE)`, []any{aliceChatID, orgID, aliceID}},
		{`INSERT INTO chats (id, org_id, user_id, title, internal) VALUES ($1, $2, $3, 'Bob Chat', FALSE)`, []any{bobChatID, orgID, bobID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("exec %q: %v", q.sql, err)
		}
	}

	store := channels.NewStore(pool)
	ch, err := store.Create(ctx, orgID, aliceID, "shared-ops", "", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}

	// 1. Non-admin Bob CANNOT link Alice's private chat via CreateTask.
	var apiErr *channels.APIError
	if _, err := store.CreateTask(ctx, orgID, bobID, false, ch.ID, channels.CreateTaskInput{
		Title:  "Steal Alice chat on create",
		ChatID: strPtr(aliceChatID),
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 when Bob links Alice's chat in CreateTask, got %v", err)
	}

	// 2. Non-admin Bob CAN link his own chat via CreateTask.
	bobTask, err := store.CreateTask(ctx, orgID, bobID, false, ch.ID, channels.CreateTaskInput{
		Title:  "Bob task with own chat",
		ChatID: strPtr(bobChatID),
	})
	if err != nil {
		t.Fatalf("CreateTask with Bob's own chat: %v", err)
	}
	if bobTask.ChatID == nil || *bobTask.ChatID != bobChatID {
		t.Fatalf("expected bobChatID linked, got %v", bobTask.ChatID)
	}

	// 3. Non-admin Bob CANNOT link Alice's private chat via UpdateTask / UpdateTaskByID.
	if _, err := store.UpdateTask(ctx, orgID, bobID, false, ch.ID, bobTask.ID, channels.UpdateTaskPatch{
		ChatID: strPtr(aliceChatID),
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 when Bob links Alice's chat in UpdateTask, got %v", err)
	}
	if _, err := store.UpdateTaskByID(ctx, orgID, bobID, false, bobTask.ID, channels.UpdateTaskPatch{
		ChatID: strPtr(aliceChatID),
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 when Bob links Alice's chat in UpdateTaskByID, got %v", err)
	}

	// 4. Non-admin Bob CANNOT link Alice's private chat via ClaimTask / ClaimTaskByID.
	claimTarget, err := store.CreateTask(ctx, orgID, bobID, false, ch.ID, channels.CreateTaskInput{
		Title: "Queued claim target",
	})
	if err != nil {
		t.Fatalf("CreateTask claimTarget: %v", err)
	}
	if _, err := store.ClaimTask(ctx, orgID, bobID, false, ch.ID, claimTarget.ID, channels.ClaimTaskInput{
		ChatID: strPtr(aliceChatID),
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 when Bob links Alice's chat in ClaimTask, got %v", err)
	}
	if _, err := store.ClaimTaskByID(ctx, orgID, bobID, false, claimTarget.ID, channels.ClaimTaskInput{
		ChatID: strPtr(aliceChatID),
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest {
		t.Fatalf("expected 400 when Bob links Alice's chat in ClaimTaskByID, got %v", err)
	}

	// 5. Bob CAN claim with his own chat, and Admin CAN link Alice's chat.
	if claimed, err := store.ClaimTask(ctx, orgID, bobID, false, ch.ID, claimTarget.ID, channels.ClaimTaskInput{
		ChatID: strPtr(bobChatID),
	}); err != nil || claimed.ChatID == nil || *claimed.ChatID != bobChatID {
		t.Fatalf("expected Bob ClaimTask with own chat to succeed, got claimed=%+v err=%v", claimed, err)
	}
	if adminTask, err := store.CreateTask(ctx, orgID, adminID, true, ch.ID, channels.CreateTaskInput{
		Title:  "Admin task linking Alice chat",
		ChatID: strPtr(aliceChatID),
	}); err != nil || adminTask.ChatID == nil || *adminTask.ChatID != aliceChatID {
		t.Fatalf("expected Admin CreateTask linking Alice chat to succeed, got task=%+v err=%v", adminTask, err)
	}

	// 6. POST /api/v1/swarm-instances/{id}/peers ignores any chat_id in HTTP input
	//    and MUST NOT attach Alice's chat or overwrite chats.title.
	instID, err := store.EnsureTaskSwarmInstance(ctx, orgID, bobTask.ID, nil)
	if err != nil {
		t.Fatalf("EnsureTaskSwarmInstance: %v", err)
	}
	handler := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) {
			return channels.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}, true
		},
	)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	handler.RegisterSwarmRoutes(mux)

	body, _ := json.Marshal(map[string]any{
		"profile_id": profileID,
		"handle":     "hijack-worker",
		"title":      "Hijacked Title",
		"chat_id":    aliceChatID,
		"start":      false,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/swarm-instances/"+instID+"/peers", bytes.NewReader(body))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/swarm-instances/{id}/peers status=%d body=%s", rec.Code, rec.Body.String())
	}
	var peer channels.SwarmPeer
	if err := json.Unmarshal(rec.Body.Bytes(), &peer); err != nil {
		t.Fatalf("decode peer: %v", err)
	}
	if peer.ChatID != nil {
		t.Fatalf("expected chat_id to be stripped from HTTP input, got %q", *peer.ChatID)
	}
	var aliceTitle string
	if err := pool.QueryRow(ctx, `SELECT title FROM chats WHERE id = $1`, aliceChatID).Scan(&aliceTitle); err != nil {
		t.Fatalf("query alice chat title: %v", err)
	}
	if aliceTitle != "Alice Private Secret" {
		t.Fatalf("expected Alice's chat title untouched, got %q", aliceTitle)
	}
}

func TestTaskProfileACLAndSourceChannelACL(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	otherOrgID := crypto.UUIDv7()
	adminID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	otherUserID := crypto.UUIDv7()
	teamID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	restrictedProfileID := crypto.UUIDv7()
	generalProfileID := crypto.UUIDv7()

	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, []any{orgID}},
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Other Org')`, []any{otherOrgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'admin@example.com', 'hash', 'admin', 'Admin')`, []any{adminID, orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'Alice')`, []any{aliceID, orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'bob@example.com', 'hash', 'member', 'Bob')`, []any{bobID, orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'other@example.org', 'hash', 'admin', 'Other')`, []any{otherUserID, otherOrgID}},
		{`INSERT INTO teams (id, org_id, name) VALUES ($1, $2, 'Engineering')`, []any{teamID, orgID}},
		{`INSERT INTO team_members (team_id, user_id) VALUES ($1, $2)`, []any{teamID, aliceID}},
		{`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, []any{harnessID, orgID}},
		{`INSERT INTO profiles (id, org_id, slug, label, harness_id, session_mode, allowed_teams) VALUES ($1, $2, 'eng-only', 'Engineering Only', $3, 'singleton', ARRAY['Engineering'])`, []any{restrictedProfileID, orgID, harnessID}},
		{`INSERT INTO profiles (id, org_id, slug, label, harness_id) VALUES ($1, $2, 'general-agent', 'General Agent', $3)`, []any{generalProfileID, orgID, harnessID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("exec %q: %v", q.sql, err)
		}
	}

	store := channels.NewStore(pool)
	sharedCh, err := store.Create(ctx, orgID, aliceID, "shared-room", "", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("Create sharedCh: %v", err)
	}
	roPrivateCh, err := store.Create(ctx, orgID, aliceID, "alice-ro-private", "", []access.Input{
		{SubjectKind: access.SubjectUser, SubjectID: &bobID, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("Create roPrivateCh: %v", err)
	}
	secretPrivateCh, err := store.Create(ctx, orgID, aliceID, "alice-secret", "", nil)
	if err != nil {
		t.Fatalf("Create secretPrivateCh: %v", err)
	}
	secretMsg, _, err := store.PostMessage(ctx, orgID, aliceID, false, secretPrivateCh.ID, "Confidential source message", "", "", nil)
	if err != nil {
		t.Fatalf("PostMessage secretPrivateCh: %v", err)
	}
	otherOrgCh, err := store.Create(ctx, otherOrgID, otherUserID, "foreign-channel", "", nil)
	if err != nil {
		t.Fatalf("Create otherOrgCh: %v", err)
	}
	otherOrgMsg, _, err := store.PostMessage(ctx, otherOrgID, otherUserID, true, otherOrgCh.ID, "Foreign org message", "", "", nil)
	if err != nil {
		t.Fatalf("PostMessage otherOrgCh: %v", err)
	}

	board, err := store.CreateBoard(ctx, orgID, adminID, channels.CreateBoardInput{
		BoardKey: "SEC",
		Name:     "Security ACL Board",
	})
	if err != nil {
		t.Fatalf("CreateBoard: %v", err)
	}
	restrictedSwarm, err := store.CreateAgentSwarm(ctx, orgID, adminID, channels.CreateAgentSwarmInput{
		Slug:                  "eng-swarm",
		Label:                 "Engineering Swarm",
		ParticipantProfileIDs: []string{restrictedProfileID, generalProfileID},
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	assertStatus := func(label string, err error, want int) {
		t.Helper()
		var apiErr *channels.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != want {
			t.Fatalf("%s: expected HTTP %d, got %v", label, want, err)
		}
	}

	// --- E P1-1: Profile allowed_teams enforcement on CreateTask, UpdateTask, ClaimTask, and Run ---

	// 1. Bob (not in Engineering) denied 403 on CreateTask with coordinator_profile_id, assignee profile, or restricted swarm.
	_, err = store.CreateTask(ctx, orgID, bobID, false, sharedCh.ID, channels.CreateTaskInput{
		Title:                "Denied coordinator",
		CoordinatorProfileID: &restrictedProfileID,
	})
	assertStatus("Bob CreateTask coordinator_profile_id", err, http.StatusForbidden)

	_, err = store.CreateTask(ctx, orgID, bobID, false, sharedCh.ID, channels.CreateTaskInput{
		Title:        "Denied profile assignee",
		AssigneeType: strPtr("profile"),
		AssigneeID:   &restrictedProfileID,
	})
	assertStatus("Bob CreateTask assignee profile", err, http.StatusForbidden)

	_, err = store.CreateTask(ctx, orgID, bobID, false, sharedCh.ID, channels.CreateTaskInput{
		Title:        "Denied swarm assignee",
		AssigneeType: strPtr("swarm"),
		AssigneeID:   &restrictedSwarm.ID,
	})
	assertStatus("Bob CreateTask assignee restricted swarm", err, http.StatusForbidden)

	// 2. Bob creates an unrestricted queued task, then is denied 403 updating or claiming it with restrictedProfileID.
	bobTask, err := store.CreateTask(ctx, orgID, bobID, false, sharedCh.ID, channels.CreateTaskInput{
		Title:        "General task",
		AssigneeType: strPtr("profile"),
		AssigneeID:   &generalProfileID,
	})
	if err != nil {
		t.Fatalf("Bob CreateTask general profile: %v", err)
	}
	_, err = store.UpdateTaskByID(ctx, orgID, bobID, false, bobTask.ID, channels.UpdateTaskPatch{
		AssigneeType: strPtr("profile"),
		AssigneeID:   &restrictedProfileID,
	})
	assertStatus("Bob UpdateTaskByID restricted profile", err, http.StatusForbidden)

	_, err = store.UpdateTask(ctx, orgID, bobID, false, sharedCh.ID, bobTask.ID, channels.UpdateTaskPatch{
		AssigneeType: strPtr("swarm"),
		AssigneeID:   &restrictedSwarm.ID,
	})
	assertStatus("Bob UpdateTask restricted swarm", err, http.StatusForbidden)

	_, err = store.ClaimTaskByID(ctx, orgID, bobID, false, bobTask.ID, channels.ClaimTaskInput{
		ClaimedByType: "profile",
		ClaimedByID:   restrictedProfileID,
	})
	assertStatus("Bob ClaimTaskByID restricted profile", err, http.StatusForbidden)

	_, err = store.ClaimTask(ctx, orgID, bobID, false, sharedCh.ID, bobTask.ID, channels.ClaimTaskInput{
		ClaimedByType: "profile",
		ClaimedByID:   restrictedProfileID,
	})
	assertStatus("Bob ClaimTask restricted profile", err, http.StatusForbidden)

	// 3. Alice (in Engineering) creates tasks pre-assigned to restrictedProfileID and restrictedSwarm.
	aliceProfileTask, err := store.CreateTask(ctx, orgID, aliceID, false, sharedCh.ID, channels.CreateTaskInput{
		Title:                "Engineering profile task",
		CoordinatorProfileID: &restrictedProfileID,
		AssigneeType:         strPtr("profile"),
		AssigneeID:           &restrictedProfileID,
	})
	if err != nil {
		t.Fatalf("Alice CreateTask restricted profile: %v", err)
	}
	aliceSwarmTask, err := store.CreateTask(ctx, orgID, aliceID, false, sharedCh.ID, channels.CreateTaskInput{
		Title:        "Engineering swarm task",
		AssigneeType: strPtr("swarm"),
		AssigneeID:   &restrictedSwarm.ID,
	})
	if err != nil {
		t.Fatalf("Alice CreateTask restricted swarm: %v", err)
	}

	// 4. HTTP POST /run endpoints enforce CanUserAccessProfile BEFORE claiming or dispatching.
	var runCount atomic.Int32
	var activeCaller channels.Caller
	handler := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) { return activeCaller, true },
	).WithTaskRunner(func(ctx context.Context, ev channels.TaskRunEvent) {
		runCount.Add(1)
	})
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	postRun := func(caller channels.Caller, path string, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		activeCaller = caller
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, &buf))
		return rec
	}

	bobCaller := channels.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}
	aliceCaller := channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}
	adminCaller := channels.Caller{OrgID: orgID, UserID: adminID, IsAdmin: true}

	for _, tc := range []struct {
		name string
		path string
		body map[string]any
	}{
		{"top-level run with restricted profile_slug", "/api/v1/tasks/" + bobTask.ID + "/run", map[string]any{"profile_slug": "eng-only"}},
		{"channel run with restricted profile_slug", "/api/v1/channels/" + sharedCh.ID + "/tasks/" + bobTask.ID + "/run", map[string]any{"profile_slug": "eng-only"}},
		{"top-level run with pre-assigned restricted profile", "/api/v1/tasks/" + aliceProfileTask.ID + "/run", nil},
		{"channel run with pre-assigned restricted profile", "/api/v1/channels/" + sharedCh.ID + "/tasks/" + aliceProfileTask.ID + "/run", nil},
		{"top-level run with pre-assigned restricted swarm", "/api/v1/tasks/" + aliceSwarmTask.ID + "/run", nil},
		{"channel run with pre-assigned restricted swarm", "/api/v1/channels/" + sharedCh.ID + "/tasks/" + aliceSwarmTask.ID + "/run", nil},
	} {
		rec := postRun(bobCaller, tc.path, tc.body)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s: expected 403, got %d body=%s", tc.name, rec.Code, rec.Body.String())
		}
	}
	time.Sleep(50 * time.Millisecond)
	if runCount.Load() != 0 {
		t.Fatalf("expected 0 runner invocations after forbidden attempts, got %d", runCount.Load())
	}
	// Tasks must remain unclaimed ("queued") and restrictedProfileID.singleton_chat_id must stay NULL.
	for _, tid := range []string{bobTask.ID, aliceProfileTask.ID, aliceSwarmTask.ID} {
		cur, err := store.GetTaskByID(ctx, orgID, adminID, true, tid)
		if err != nil {
			t.Fatalf("GetTaskByID %s: %v", tid, err)
		}
		if cur.Status != "queued" {
			t.Fatalf("expected task %s to remain queued after 403, got %q", tid, cur.Status)
		}
	}
	var singletonChatID *string
	if err := pool.QueryRow(ctx, `SELECT singleton_chat_id::text FROM profiles WHERE id = $1`, restrictedProfileID).Scan(&singletonChatID); err != nil {
		t.Fatalf("query singleton_chat_id: %v", err)
	}
	if singletonChatID != nil {
		t.Fatalf("expected singleton_chat_id untouched (nil), got %q", *singletonChatID)
	}

	// Authorized Alice and Admin succeed on /run.
	if rec := postRun(aliceCaller, "/api/v1/tasks/"+aliceProfileTask.ID+"/run", nil); rec.Code != http.StatusAccepted {
		t.Fatalf("Alice /run restricted profile: expected 202, got %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := postRun(adminCaller, "/api/v1/channels/"+sharedCh.ID+"/tasks/"+bobTask.ID+"/run", map[string]any{"profile_slug": "eng-only"}); rec.Code != http.StatusAccepted {
		t.Fatalf("Admin /run restricted profile: expected 202, got %d body=%s", rec.Code, rec.Body.String())
	}

	// --- E P1-2: source_channel_id & source_message_id org + channel ACL enforcement ---

	// 1. Bob has read-only access to roPrivateCh -> 403 Forbidden.
	_, err = store.CreateTask(ctx, orgID, bobID, false, "", channels.CreateTaskInput{
		BoardID:         &board.ID,
		SourceChannelID: &roPrivateCh.ID,
		Title:           "Board task from read-only private channel",
	})
	assertStatus("Bob CreateTask source_channel_id read-only private", err, http.StatusForbidden)

	// 2. Bob has no access to secretPrivateCh -> denied (404 no such channel), even with valid source_message_id.
	_, err = store.CreateTask(ctx, orgID, bobID, false, "", channels.CreateTaskInput{
		BoardID:         &board.ID,
		SourceChannelID: &secretPrivateCh.ID,
		SourceMessageID: &secretMsg.ID,
		Title:           "Board task from Alice secret channel",
	})
	assertStatus("Bob CreateTask source_channel_id invisible private", err, http.StatusNotFound)

	// 3. Cross-org source_channel_id (and source_message_id) denied for both Bob and org Admin.
	_, err = store.CreateTask(ctx, orgID, bobID, false, "", channels.CreateTaskInput{
		BoardID:         &board.ID,
		SourceChannelID: &otherOrgCh.ID,
		SourceMessageID: &otherOrgMsg.ID,
		Title:           "Cross-org source channel probe",
	})
	assertStatus("Bob CreateTask cross-org source_channel_id", err, http.StatusNotFound)

	_, err = store.CreateTask(ctx, orgID, adminID, true, "", channels.CreateTaskInput{
		BoardID:         &board.ID,
		SourceChannelID: &otherOrgCh.ID,
		SourceMessageID: &otherOrgMsg.ID,
		Title:           "Admin cross-org source channel probe",
	})
	assertStatus("Admin CreateTask cross-org source_channel_id", err, http.StatusNotFound)

	// 4. Alice (owner of secretPrivateCh) CAN create a board task referencing her private channel + message.
	okBoardTask, err := store.CreateTask(ctx, orgID, aliceID, false, "", channels.CreateTaskInput{
		BoardID:         &board.ID,
		SourceChannelID: &secretPrivateCh.ID,
		SourceMessageID: &secretMsg.ID,
		Title:           "Authorized board task from private channel",
	})
	if err != nil {
		t.Fatalf("Alice CreateTask with own private source_channel_id: %v", err)
	}
	if okBoardTask.SourceChannelID == nil || *okBoardTask.SourceChannelID != secretPrivateCh.ID {
		t.Fatalf("expected source_channel_id=%s, got %v", secretPrivateCh.ID, okBoardTask.SourceChannelID)
	}
}
