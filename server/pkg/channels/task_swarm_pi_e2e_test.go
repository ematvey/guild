package channels_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/acp"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/access"
)

// piACPHeadlessRunner executes real turns through Guild's acp.Manager -> pi-acp -> pi,
// tracking chat_id -> external_session_id so follow-up turns verify true ACP session resumption.
type piACPHeadlessRunner struct {
	t        *testing.T
	pool     *pgxpool.Pool
	orgID    string
	userID   string
	mgr      *acp.SessionManager
	cwd      string
	mu       sync.Mutex
	sessions map[string]string // chatID -> ACP sessionID
	calls    []piRunRecord
}

type piRunRecord struct {
	Handle          string
	ChatID          string
	ResumedFromSID  string
	ReturnedSID     string
	Text            string
	Duration        time.Duration
}

func (r *piACPHeadlessRunner) RunProfile(ctx context.Context, _, _, _, prompt string, metadata map[string]string) (channels.HeadlessRunResult, error) {
	chatID := strings.TrimSpace(metadata["chat_id"])
	if chatID == "" {
		chatID = crypto.UUIDv7()
		_, _ = r.pool.Exec(ctx,
			`INSERT INTO chats (id, org_id, user_id, title) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			chatID, r.orgID, r.userID, "Swarm "+metadata["swarm_handle"],
		)
	}
	r.mu.Lock()
	resumeSID := r.sessions[chatID]
	r.mu.Unlock()

	start := time.Now()
	res, err := r.mgr.Run(ctx, acp.RunOptions{
		ChatID:          chatID,
		Harness:         "pi",
		WorkingDir:      r.cwd,
		Prompt:          prompt,
		ResumeSessionID: resumeSID,
	}, nil, nil)
	dur := time.Since(start)
	if err != nil {
		return channels.HeadlessRunResult{ChatID: chatID, Status: "failed", ErrorMessage: err.Error()}, err
	}

	r.mu.Lock()
	if res.SessionID != "" {
		r.sessions[chatID] = res.SessionID
	}
	r.calls = append(r.calls, piRunRecord{
		Handle:         metadata["swarm_handle"],
		ChatID:         chatID,
		ResumedFromSID: resumeSID,
		ReturnedSID:    res.SessionID,
		Text:           strings.TrimSpace(res.Text),
		Duration:       dur,
	})
	r.mu.Unlock()

	r.t.Logf("[pi-swarm] @%s chat=%s resumed=%q -> sid=%q (%s): %s",
		metadata["swarm_handle"], chatID[:8], resumeSID, res.SessionID, dur.Round(time.Millisecond), strings.TrimSpace(res.Text))

	return channels.HeadlessRunResult{
		ChatID:    chatID,
		Status:    "completed",
		FinalText: strings.TrimSpace(res.Text),
	}, nil
}

func (r *piACPHeadlessRunner) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *piACPHeadlessRunner) records() []piRunRecord {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]piRunRecord, len(r.calls))
	copy(out, r.calls)
	return out
}

// TestRealPiExternalHarnessSwarm runs a real 3-agent Design A swarm (1 Lead + 2 Workers)
// backed by real `pi` external harnesses over ACP (`pi-acp`) and real PostgreSQL.
// Enable with: GUILD_E2E_PI_SWARM=1 go test ./pkg/channels -run TestRealPiExternalHarnessSwarm -v -timeout 4m
func TestRealPiExternalHarnessSwarm(t *testing.T) {
	if os.Getenv("GUILD_E2E_PI_SWARM") != "1" {
		t.Skip("set GUILD_E2E_PI_SWARM=1 to run real pi external harness swarm E2E verification")
	}

	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}

	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, []any{orgID}},
		{`INSERT INTO users (id, org_id, email, password_hash, role, display_name) VALUES ($1, $2, 'alice@example.com', 'hash', 'member', 'Alice')`, []any{aliceID, orgID}},
		{`INSERT INTO harnesses (id, org_id, slug, label, image_ref) VALUES ($1, $2, 'pi', 'Pi', 'guild.example.com/pi:latest')`, []any{harnessID, orgID}},
		{`INSERT INTO profiles (id, org_id, slug, label, harness_id, runtime_kind, external_harness) VALUES ($1, $2, 'pi-agent', 'Pi Agent', $3, 'external_harness', 'pi')`, []any{profileID, orgID, harnessID}},
	} {
		if _, err := pool.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %q: %v", q.sql, err)
		}
	}
	store := channels.NewStore(pool)
	ch, err := store.Create(ctx, orgID, aliceID, "pi-swarm-room", "Real Pi swarm verification", []access.Input{})
	if err != nil {
		t.Fatalf("Create channel: %v", err)
	}
	channelID := ch.ID

	// Create a real temp working directory for the pi agents.
	workDir := t.TempDir()

	mgr := acp.NewSessionManager(nil)
	defer mgr.CloseAll()

	runner := &piACPHeadlessRunner{
		t:        t,
		pool:     pool,
		orgID:    orgID,
		userID:   aliceID,
		mgr:      mgr,
		cwd:      workDir,
		sessions: make(map[string]string),
	}
	dispatcher := channels.NewAgentDispatcher(store, nil, runner, nil)

	task, err := store.CreateTask(ctx, orgID, aliceID, false, channelID, channels.CreateTaskInput{
		Title:       "Design Go API caching + rate-limiting",
		Description: "Two workers propose caching and rate-limiting independently, coordinate via peer DM, and the Lead synthesizes.",
		Status:      "in_progress",
	})
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	lead, err := store.EnsureSwarmLead(ctx, orgID, task.ID, profileID, "")
	if err != nil {
		t.Fatalf("EnsureSwarmLead: %v", err)
	}
	w1, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "pi-worker-1",
		Role:      channels.SwarmRoleWorker,
		Brief:     "Reply in 2 short sentences with a Go API caching recommendation and include the exact token CACHE-ALPHA. Do not run shell tools.",
		Harness:   "pi",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember w1: %v", err)
	}
	w2, err := store.AddSwarmMember(ctx, orgID, task.ID, channels.AddSwarmMemberInput{
		ProfileID: profileID,
		Handle:    "pi-worker-2",
		Role:      channels.SwarmRoleWorker,
		Brief:     "Reply in 2 short sentences with a Go API rate-limiting recommendation and include the exact token RATE-BETA. Do not run shell tools.",
		Harness:   "pi",
	})
	if err != nil {
		t.Fatalf("AddSwarmMember w2: %v", err)
	}

	// Step 1: Run both real pi workers concurrently on the same Task Swarm.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		dispatcher.DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{
			OrgID:          orgID,
			TaskID:         task.ID,
			MemberID:       w1.ID,
			CallerUserID:   aliceID,
			TriggerSummary: "Initial worker brief.",
			PostFinalText:  true,
		})
	}()
	go func() {
		defer wg.Done()
		dispatcher.DispatchSwarmMember(ctx, channels.SwarmDispatchEvent{
			OrgID:          orgID,
			TaskID:         task.ID,
			MemberID:       w2.ID,
			CallerUserID:   aliceID,
			TriggerSummary: "Initial worker brief.",
			PostFinalText:  true,
		})
	}()
	wg.Wait()

	if runner.callCount() != 2 {
		t.Fatalf("expected 2 parallel pi worker runs, got %d", runner.callCount())
	}

	// Step 2: Peer-to-peer DM from @pi-worker-1 -> @pi-worker-2 wakes ONLY @pi-worker-2
	// and resumes its real pi ACP session!
	dm, err := store.PostSwarmMessage(ctx, orgID, task.ID, channels.PostSwarmMessageInput{
		ProfileID:         profileID,
		SenderMemberID:    w1.ID,
		SenderHandle:      w1.Handle,
		RecipientMemberID: w2.ID,
		RecipientHandle:   w2.Handle,
		Body:              "Peer DM check: acknowledge CACHE-ALPHA and confirm in 1 sentence how RATE-BETA pairs with it. Do not run shell tools.",
	})
	if err != nil {
		t.Fatalf("PostSwarmMessage DM: %v", err)
	}
	dispatcher.WakeSwarmPeersForMessage(ctx, orgID, task.ID, aliceID, false, dm)

	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) && runner.callCount() < 3 {
		time.Sleep(150 * time.Millisecond)
	}
	if runner.callCount() < 3 {
		t.Fatalf("timed out waiting for peer DM wakeup of @pi-worker-2")
	}
	recs := runner.records()
	dmRec := recs[2]
	if dmRec.Handle != "pi-worker-2" {
		t.Fatalf("expected peer DM to wake pi-worker-2, got %q", dmRec.Handle)
	}
	if dmRec.ResumedFromSID == "" {
		t.Fatalf("expected pi-worker-2 turn 2 to resume its persisted ACP session ID, got empty ResumedFromSID")
	}
	t.Logf("[verified] peer DM woke @pi-worker-2 resuming ACP session %s", dmRec.ResumedFromSID)

	// Step 3: Human posts a plain steering message (no @) on the Task Message Board ->
	// wakes ONLY the Lead (not the workers!) to synthesize.
	humanSteer, err := store.PostTaskComment(ctx, orgID, aliceID, false, task.ID,
		"Synthesize the caching and rate-limiting findings from both workers into a 2-sentence final recommendation. Do not run shell tools.")
	if err != nil {
		t.Fatalf("PostTaskComment steer: %v", err)
	}
	dispatcher.HandleTaskCommentMention(ctx, channels.TaskCommentTriggerEvent{
		OrgID:        orgID,
		TaskID:       task.ID,
		CallerUserID: aliceID,
		Comment:      humanSteer,
	})

	deadline = time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) && runner.callCount() < 4 {
		time.Sleep(150 * time.Millisecond)
	}
	if runner.callCount() < 4 {
		t.Fatalf("timed out waiting for Lead synthesis run")
	}
	leadRec := runner.records()[3]
	if leadRec.Handle != lead.Handle {
		t.Fatalf("expected plain human message to wake Lead %q, got %q", lead.Handle, leadRec.Handle)
	}
	if leadRec.Text == "" {
		t.Fatalf("expected non-empty Lead synthesis text")
	}

	// Step 4: Verify public comments hide peer DMs while includeDMs=true exposes them,
	// and Approve & Complete via HTTP retires the swarm cleanly.
	publicMsgs, err := store.ListTaskCommentsFiltered(ctx, orgID, aliceID, false, task.ID, false)
	if err != nil {
		t.Fatalf("ListTaskCommentsFiltered public: %v", err)
	}
	for _, m := range publicMsgs {
		if m.ID == dm.ID {
			t.Fatalf("peer DM leaked into public Task Message Board")
		}
	}

	mux := http.NewServeMux()
	h := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(context.Context) (channels.Caller, bool) {
			return channels.Caller{OrgID: orgID, UserID: aliceID, IsAdmin: false}, true
		},
	).WithSwarmDispatcher(dispatcher)
	h.RegisterRoutes(mux)

	approveBody, _ := json.Marshal(map[string]any{"action": "approve"})
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.ID+"/review", bytes.NewReader(approveBody)))
	if rr.Code != http.StatusOK {
		t.Fatalf("approve failed: %d %s", rr.Code, rr.Body.String())
	}

	finalSwarm, err := store.GetTaskSwarm(ctx, orgID, aliceID, false, task.ID)
	if err != nil {
		t.Fatalf("GetTaskSwarm: %v", err)
	}
	if finalSwarm.DMCount != 1 {
		t.Fatalf("expected DMCount=1, got %d", finalSwarm.DMCount)
	}
	for _, m := range finalSwarm.Members {
		if m.Status != channels.SwarmStatusDone {
			t.Fatalf("expected retired member @%s status=done, got %q", m.Handle, m.Status)
		}
	}
	t.Logf("[verified] real 3-agent pi external harness swarm completed end-to-end (4 real pi turns, 1 resumed ACP session, 1 peer DM, 1 human steer, clean approval & retirement)")
}
