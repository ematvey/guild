package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
)

func setupSwarmsFixture(t *testing.T) (store *channels.Store, orgID, aliceID, leadProfileID, workerProfileID, reviewerProfileID string, execSQL func(string, ...any)) {
	t.Helper()
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID = crypto.UUIDv7()
	aliceID = crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	leadProfileID = crypto.UUIDv7()
	workerProfileID = crypto.UUIDv7()
	reviewerProfileID = crypto.UUIDv7()

	execSQL = func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("exec %q: %v", q, err)
		}
	}

	execSQL(`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID)
	execSQL(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $2, 'alice@example.com', 'hash', 'admin', 'Alice')`, aliceID, orgID)
	execSQL(`INSERT INTO harnesses (id, org_id, slug, label, image_ref)
		VALUES ($1, $2, 'codex', 'Codex', 'guild.example.com/codex:latest')`, harnessID, orgID)
	execSQL(`INSERT INTO profiles (id, org_id, slug, label, description, harness_id, runtime_kind, external_harness, model_route)
		VALUES ($1, $4, 'swarm-lead', 'Swarm Lead', 'Coordinates task execution', $5, 'guild', '', 'gpt-5.2'),
		       ($2, $4, 'pi-worker', 'Pi Worker', 'Runs benchmarks on GPU box', $5, 'external_harness', 'pi', 'claude-sonnet-4-5'),
		       ($3, $4, 'code-reviewer', 'Code Reviewer', 'Audits diffs and tests', $5, 'guild', '', '')`,
		leadProfileID, workerProfileID, reviewerProfileID, orgID, harnessID)

	return channels.NewStore(pool), orgID, aliceID, leadProfileID, workerProfileID, reviewerProfileID, execSQL
}

func TestAgentSwarmsCRUDHydrationAndSlugUniqueness(t *testing.T) {
	store, orgID, aliceID, leadID, workerID, reviewerID, execSQL := setupSwarmsFixture(t)
	ctx := context.Background()

	// Create with auto-generated slug, duplicate participant IDs, machine_pool, and default max_turns.
	created, err := store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Label:                 "Delivery Swarm",
		Description:           "End-to-end implementation and review",
		ParticipantProfileIDs: []string{leadID, workerID, reviewerID, workerID},
		Instructions:          "Split work, verify tests, then summarize.",
		MachinePool:           "gpu-box-1",
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}
	if created.Slug != "delivery-swarm" {
		t.Fatalf("expected auto slug 'delivery-swarm', got %q", created.Slug)
	}
	if created.MachinePool != "gpu-box-1" {
		t.Fatalf("expected machine_pool 'gpu-box-1', got %q", created.MachinePool)
	}
	if created.MaxTurns != 0 {
		t.Fatalf("expected default unbounded max_turns=0, got %d", created.MaxTurns)
	}
	if created.NextInstanceSeq != 0 {
		t.Fatalf("expected next_instance_seq=0, got %d", created.NextInstanceSeq)
	}
	if len(created.ParticipantProfileIDs) != 4 || created.ParticipantProfileIDs[3] != created.ParticipantProfileIDs[1] || created.ParticipantProfileIDs[1] == workerID || created.ParticipantProfileIDs[2] == reviewerID {
		t.Fatalf("expected ordered participant IDs, got %v", created.ParticipantProfileIDs)
	}
	if len(created.Participants) != 4 {
		t.Fatalf("expected 4 hydrated participants, got %d", len(created.Participants))
	}
	if created.Participants[1].Slug != "pi-worker" || created.Participants[1].RuntimeKind != "external_harness" || created.Participants[1].Harness != "pi" || created.Participants[1].ModelRoute != "claude-sonnet-4-5" {
		t.Fatalf("unexpected participant[1]: %+v", created.Participants[1])
	}
	if created.Participants[2].Slug != "code-reviewer" || created.Participants[2].Harness != "codex" {
		t.Fatalf("unexpected participant[2]: %+v", created.Participants[2])
	}

	// Duplicate slug fails with 409 conflict.
	_, err = store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:                  "delivery-swarm",
		Label:                 "Another Delivery Swarm",
		ParticipantProfileIDs: []string{leadID, workerID},
	})
	var apiErr *channels.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("expected 409 conflict on duplicate slug, got %v", err)
	}

	// Creating a swarm without participants fails with 400 bad_request.
	_, err = store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:  "leadless-swarm",
		Label: "Leadless Swarm",
	})
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Code != "bad_request" {
		t.Fatalf("expected 400 bad_request for missing participants, got %v", err)
	}
	_, err = store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:  "leadless-swarm-2",
		Label: "Leadless Swarm 2",
	})
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusBadRequest || apiErr.Code != "bad_request" {
		t.Fatalf("expected 400 bad_request for empty roster, got %v", err)
	}

	// List and GetBySlug.
	listed, err := store.ListAgentSwarms(ctx, orgID)
	if err != nil {
		t.Fatalf("ListAgentSwarms: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != created.ID || len(listed[0].Participants) != 4 {
		t.Fatalf("unexpected ListAgentSwarms: %+v", listed)
	}

	bySlug, err := store.GetAgentSwarmBySlug(ctx, orgID, "delivery-swarm")
	if err != nil {
		t.Fatalf("GetAgentSwarmBySlug: %v", err)
	}
	if bySlug.ID != created.ID {
		t.Fatalf("expected id %s, got %s", created.ID, bySlug.ID)
	}

	execSQL(`UPDATE agent_swarms SET max_turns = 1 WHERE id = $1`, created.ID)
	legacy, err := store.GetAgentSwarm(ctx, orgID, created.ID)
	if err != nil || legacy.MaxTurns != 0 {
		t.Fatalf("expected unbounded swarm despite persisted limit, got %+v, err %v", legacy, err)
	}

	// Update the configuration and ignore a legacy turn limit.
	newLabel := "Core Delivery Swarm"
	newMaxTurns := 45
	newPool := "ml-pool"
	newParticipants := []string{reviewerID, workerID}
	updated, err := store.UpdateAgentSwarm(ctx, orgID, created.ID, channels.UpdateAgentSwarmInput{
		Label:                 &newLabel,
		ParticipantProfileIDs: &newParticipants,
		MaxTurns:              &newMaxTurns,
		MachinePool:           &newPool,
	})
	if err != nil {
		t.Fatalf("UpdateAgentSwarm: %v", err)
	}
	if updated.Label != newLabel || updated.MaxTurns != 0 || updated.MachinePool != "ml-pool" {
		t.Fatalf("unexpected updated swarm: %+v", updated)
	}
	emptyPool := ""
	clearedPool, err := store.UpdateAgentSwarm(ctx, orgID, created.ID, channels.UpdateAgentSwarmInput{
		MachinePool: &emptyPool,
	})
	if err != nil {
		t.Fatalf("UpdateAgentSwarm clear machine_pool: %v", err)
	}
	if clearedPool.MachinePool != "" {
		t.Fatalf("expected cleared machine_pool '', got %q", clearedPool.MachinePool)
	}
	if len(updated.Participants) != 2 || updated.Participants[0].ID == reviewerID || updated.Participants[0].Label != "Code Reviewer" {
		t.Fatalf("unexpected updated participants: %+v", updated.Participants)
	}

	// Verify channel_tasks accepts assignee_type = 'swarm' and swarm_instance_slug.
	taskID := crypto.UUIDv7()
	execSQL(`INSERT INTO channel_tasks (id, org_id, title, assignee_type, assignee_id, assignee_label, swarm_instance_slug)
		VALUES ($1, $2, 'Run swarm task', 'swarm', $3, 'Core Delivery Swarm', 'delivery-swarm-1')`,
		taskID, orgID, created.ID)

	// Delete swarm.
	if err := store.DeleteAgentSwarm(ctx, orgID, created.ID); err != nil {
		t.Fatalf("DeleteAgentSwarm: %v", err)
	}
	if _, err := store.GetAgentSwarm(ctx, orgID, created.ID); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %v", err)
	}
}

func TestNextSwarmInstanceSlug(t *testing.T) {
	store, orgID, aliceID, leadID, workerID, _, _ := setupSwarmsFixture(t)
	ctx := context.Background()

	sw, err := store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Slug:                  "delivery-swarm",
		Label:                 "Delivery Swarm",
		ParticipantProfileIDs: []string{leadID, workerID},
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	want := []string{"delivery-swarm-1", "delivery-swarm-2", "delivery-swarm-3"}
	for i, expected := range want {
		got, err := store.NextSwarmInstanceSlug(ctx, orgID, sw.ID)
		if err != nil {
			t.Fatalf("NextSwarmInstanceSlug #%d: %v", i+1, err)
		}
		if got != expected {
			t.Fatalf("NextSwarmInstanceSlug #%d: got %q, want %q", i+1, got, expected)
		}
	}

	refreshed, err := store.GetAgentSwarm(ctx, orgID, sw.ID)
	if err != nil {
		t.Fatalf("GetAgentSwarm: %v", err)
	}
	if refreshed.NextInstanceSeq != 3 {
		t.Fatalf("expected next_instance_seq=3, got %d", refreshed.NextInstanceSeq)
	}

	// Non-existent swarm returns 404.
	var apiErr *channels.APIError
	if _, err := store.NextSwarmInstanceSlug(ctx, orgID, crypto.UUIDv7()); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown swarm, got %v", err)
	}
}

func TestAgentSwarmsHTTPHandler(t *testing.T) {
	store, orgID, aliceID, leadID, workerID, _, execSQL := setupSwarmsFixture(t)
	team := crypto.UUIDv7()
	execSQL("INSERT INTO teams(id,org_id,name) VALUES($1,$2,'Team')", team, orgID)

	passThrough := func(next http.Handler) http.Handler { return next }
	callerLookup := func(context.Context) (channels.Caller, bool) {
		return channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: true}, true
	}
	handler := channels.NewHandler(store, passThrough, callerLookup)
	mux := http.NewServeMux()
	handler.RegisterSwarmRoutes(mux)

	// POST /api/v1/swarms without participants fails with 400 bad_request.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/swarms", bytes.NewBufferString(`{"label":"No Lead Swarm"}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/v1/swarms without participants: expected 400, got %d body=%s", rec.Code, rec.Body.String())
	}

	// POST /api/v1/swarms
	createBody, _ := json.Marshal(map[string]any{
		"label":                   "QA Swarm",
		"team_id":                 team,
		"participant_profile_ids": []string{leadID, workerID},
		"machine_pool":            "qa-pool",
	})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/swarms", bytes.NewReader(createBody))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/swarms: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Swarm channels.AgentSwarm `json:"swarm"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	swarmID := createResp.Swarm.ID
	if createResp.Swarm.Slug != "qa-swarm" || len(createResp.Swarm.Participants) != 2 || createResp.Swarm.MachinePool != "qa-pool" {
		t.Fatalf("unexpected create response: %+v", createResp.Swarm)
	}

	// GET /api/v1/swarms
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/swarms", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/swarms: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		Swarms []channels.AgentSwarm `json:"swarms"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listResp.Swarms) != 1 || listResp.Swarms[0].ID != swarmID {
		t.Fatalf("unexpected list response: %+v", listResp.Swarms)
	}

	// GET /api/v1/swarms/{swarmID}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/swarms/"+swarmID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/swarms/{id}: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// PATCH /api/v1/swarms/{swarmID} updating label while preserving the roster succeeds.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPatch, "/api/v1/swarms/"+swarmID, bytes.NewBufferString(`{"label":"QA Swarm v2"}`))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v1/swarms/{id}: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var patchResp struct {
		Swarm channels.AgentSwarm `json:"swarm"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &patchResp); err != nil {
		t.Fatalf("decode patch response: %v", err)
	}
	if patchResp.Swarm.Label != "QA Swarm v2" || len(patchResp.Swarm.Participants) != 2 {
		t.Fatalf("unexpected patch response: %+v", patchResp.Swarm)
	}

	// DELETE /api/v1/swarms/{swarmID}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/swarms/"+swarmID, nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/v1/swarms/{id}: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAgentSwarmsHTTPRequiresAdmin(t *testing.T) {
	store, orgID, aliceID, leadID, workerID, _, execSQL := setupSwarmsFixture(t)
	ctx := context.Background()

	bobID := crypto.UUIDv7()
	execSQL(`INSERT INTO users (id, org_id, email, password_hash, role, display_name)
		VALUES ($1, $2, 'bob@example.com', 'hash', 'member', 'Bob')`, bobID, orgID)

	existing, err := store.CreateAgentSwarm(ctx, orgID, aliceID, channels.CreateAgentSwarmInput{
		Label:                 "Org Swarm",
		ParticipantProfileIDs: []string{leadID, workerID},
	})
	if err != nil {
		t.Fatalf("CreateAgentSwarm: %v", err)
	}

	passThrough := func(next http.Handler) http.Handler { return next }
	bobHandler := channels.NewHandler(store, passThrough, func(context.Context) (channels.Caller, bool) {
		return channels.Caller{OrgID: orgID, UserID: bobID, IsAdmin: false}, true
	})
	mux := http.NewServeMux()
	bobHandler.RegisterSwarmRoutes(mux)

	// Unassigned definitions are available only to administrators.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/swarms", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/swarms as member: expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/swarms/"+existing.ID, nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /api/v1/swarms/{id} as member: expected 404, got %d body=%s", rec.Code, rec.Body.String())
	}

	// Write endpoints require org admin (403 Forbidden for non-admin member).
	createBody, _ := json.Marshal(map[string]any{
		"label":                   "Unauthorized Swarm",
		"participant_profile_ids": []string{leadID, workerID},
	})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/swarms", bytes.NewReader(createBody)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("POST /api/v1/swarms as member: expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, "/api/v1/swarms/"+existing.ID, bytes.NewBufferString(`{"instructions":"Injected prompt"}`)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("PATCH /api/v1/swarms/{id} as member: expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/swarms/"+existing.ID, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DELETE /api/v1/swarms/{id} as member: expected 403, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSwarmRequiresTwoInstances(t *testing.T) {
	s, org, user, lead, worker, _, _ := setupSwarmsFixture(t)
	ctx := context.Background()
	in := channels.CreateAgentSwarmInput{Label: "Research"}
	for _, ids := range [][]string{nil, {lead}} {
		in.ParticipantProfileIDs = ids
		if _, err := s.CreateAgentSwarm(ctx, org, user, in); err == nil {
			t.Fatal("accepted a single-agent swarm")
		}
	}
	in.ParticipantProfileIDs = []string{worker, worker}
	sw, err := s.CreateAgentSwarm(ctx, org, user, in)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.UpdateAgentSwarm(ctx, org, sw.ID, channels.UpdateAgentSwarmInput{ParticipantProfileIDs: &[]string{worker}}); err == nil {
		t.Fatal("accepted a single-member roster")
	}
}

func TestDirectSwarmTeamBoundary(t *testing.T) {
	store, org, user, profile, _, _, exec := setupSwarmsFixture(t)
	ctx := context.Background()
	team := crypto.UUIDv7()
	exec("INSERT INTO teams(id,org_id,name) VALUES($1,$2,'Example')", team, org)
	exec("INSERT INTO team_members(team_id,user_id) VALUES($1,$2)", team, user)
	sw, err := store.CreateAgentSwarm(ctx, org, user, channels.CreateAgentSwarmInput{TeamID: team, Label: "Pair", ParticipantProfileIDs: []string{profile, profile}})
	if err != nil {
		t.Fatal(err)
	}
	runner := &recordingSwarmRunner{replyFn: func(call swarmRunCall) channels.HeadlessRunResult {
		return channels.HeadlessRunResult{Status: "completed", FinalText: "Ready"}
	}}
	mux := http.NewServeMux()
	channels.NewHandler(store, func(next http.Handler) http.Handler { return next }, func(context.Context) (channels.Caller, bool) {
		return channels.Caller{OrgID: org, UserID: user, IsAdmin: true}, true
	}).WithSwarmDispatcher(channels.NewAgentDispatcher(store, nil, runner, nil)).RegisterSwarmRoutes(mux)
	post := func(path, body string, code int) string {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/v1/"+path, bytes.NewBufferString(body)))
		if rec.Code != code {
			t.Fatalf("%s %d %s", path, rec.Code, rec.Body.String())
		}
		var r struct{ ID string }
		json.Unmarshal(rec.Body.Bytes(), &r)
		return r.ID
	}
	id := post("swarms/"+sw.ID+"/start", `{"body":"Investigate"}`, 202)
	waitForCount(t, runner, 2)
	wait := func(n int) {
		t.Helper()
		for end := time.Now().Add(4 * time.Second); time.Now().Before(end); {
			list, e := store.VisibleSwarms(ctx, org, user)
			if e != nil {
				t.Fatal(e)
			}
			var found *channels.AgentSwarm
			for i := range list {
				if list[i].ID == sw.ID {
					found = &list[i]
					break
				}
			}
			if found == nil || len(found.Instances) != 1 {
				t.Fatal("missing direct swarm")
			}
			posts := found.Instances[0].Posts
			if len(posts) == n {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("missing posts")
	}
	wait(3)
	post("swarm-instances/"+id+"/messages", `{"body":"@swarm-lead-2 check"}`, 202)
	wait(5)
	if runner.count() != 3 || runner.snapshot()[2].Metadata["swarm_handle"] != "swarm-lead-2" {
		t.Fatal("wrong target")
	}
	liveList, err := store.VisibleSwarms(ctx, org, user)
	if err != nil || len(liveList) != 1 || len(liveList[0].Instances) != 1 {
		t.Fatalf("visible swarms: %+v %v", liveList, err)
	}
	var lead2 *channels.SwarmPeer
	for i := range liveList[0].Instances[0].Peers {
		if liveList[0].Instances[0].Peers[i].Handle == "swarm-lead-2" {
			lead2 = &liveList[0].Instances[0].Peers[i]
		}
	}
	if lead2 == nil || lead2.Status != "idle" || lead2.TurnCount != 2 || lead2.TurnStartedAt != nil || lead2.LastActivityAt == nil {
		t.Fatalf("unexpected direct peer live state: %+v", lead2)
	}
	// A foreign swarm template's private profile cannot be added into this swarm instance.
	otherSw, err := store.CreateAgentSwarm(ctx, org, user, channels.CreateAgentSwarmInput{TeamID: team, Label: "Other Pair", ParticipantProfileIDs: []string{profile, profile}})
	if err != nil {
		t.Fatal(err)
	}
	post("swarm-instances/"+id+"/messages", `{"body":"Review","add_profile_id":"`+otherSw.ParticipantProfileIDs[0]+`"}`, 400)
	add := `{"body":"Review the conversation","add_profile_id":"` + sw.ParticipantProfileIDs[0] + `"}`
	post("swarm-instances/"+id+"/messages", add, 202)
	wait(7)
	if runner.count() != 4 || runner.snapshot()[3].Metadata["swarm_handle"] != "swarm-lead-3" {
		t.Fatal("new participant did not start independently")
	}
	if prompt := runner.snapshot()[3].Prompt; strings.Contains(prompt, "@swarm-lead-2 check") || !strings.Contains(prompt, "Review the conversation") {
		t.Fatalf("new member received wrong audience: %s", prompt)
	}
	original, err := store.GetAgentSwarm(ctx, org, sw.ID)
	if err != nil || len(original.Participants) != 2 {
		t.Fatal("live addition changed the template")
	}
	exec("DELETE FROM team_members WHERE team_id=$1", team)
	post("swarm-instances/"+id+"/messages", add, 403)
	list, e := store.VisibleSwarms(ctx, org, user)
	if e != nil || len(list) != 2 || len(list[0].Instances) != 0 {
		t.Fatal("revoked team conversation visible")
	}
	post("swarm-instances/"+id+"/messages", `{"body":"test"}`, 403)
	post("swarms/"+sw.ID+"/start", `{"body":"test"}`, 403)
}
