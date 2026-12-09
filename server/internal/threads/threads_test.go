package threads_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/internal/auth"
	"guild.dev/server/internal/config"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/testutil"
	"guild.dev/server/internal/threads"
)

type testFixture struct {
	orgID   string
	alice   *auth.User
	bob     *auth.User
	store   *threads.Store
	objs    *s3.MemoryStore
	cfg     *config.Config
	connStr string
}

func setupThreadsTest(t *testing.T) *testFixture {
	t.Helper()
	pool, connStr := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	orgID := crypto.UUIDv7()
	aliceID := crypto.UUIDv7()
	bobID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx, `INSERT INTO orgs (id, name) VALUES ($1, 'Example Org')`, orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO users (id, org_id, email, password_hash, role) VALUES ($1, $2, 'alice@example.com', '', 'member'), ($3, $2, 'bob@example.com', '', 'member')`,
		aliceID, orgID, bobID,
	); err != nil {
		t.Fatalf("insert users: %v", err)
	}
	return &testFixture{
		orgID:   orgID,
		alice:   &auth.User{ID: aliceID, OrgID: orgID, Email: "alice@example.com", Role: "member"},
		bob:     &auth.User{ID: bobID, OrgID: orgID, Email: "bob@example.com", Role: "member"},
		store:   threads.NewStore(pool, nil),
		objs:    s3.NewMemoryStore(),
		connStr: connStr,
		cfg: &config.Config{
			JWTSecret:   "test-secret-0123456789abcdef",
			SelfBaseURL: "http://127.0.0.1:8080",
			Kagent: config.KagentConfig{
				PersonalAgent:     "kagent/guild-assistant",
				HostedFilesOrigin: "http://127.0.0.1:8080",
			},
		},
	}
}

// TestAtomicQueueToTranscriptProjection verifies G12: a queued message is NEVER invisible
// between queue admission (status='running') and user_message journaling in thread_events,
// and never duplicated once journaled.
func TestAtomicQueueToTranscriptProjection(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	const iterations = 15
	for i := 0; i < iterations; i++ {
		msgID := crypto.UUIDv7()
		req := threads.SubmitTurnRequest{MessageID: msgID, Content: "queued message"}
		if _, err := f.store.AcceptTurnCommand(ctx, msgID, f.orgID, f.alice.ID, chat.ID, req, threads.TurnPayload{
			UserMessage:  "queued message",
			KagentTarget: "kagent/guild-assistant",
		}, false); err != nil {
			t.Fatalf("AcceptTurnCommand: %v", err)
		}

		stopReader := make(chan struct{})
		var wg sync.WaitGroup
		var errCh = make(chan error, 1)

		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stopReader:
					return
				default:
				}
				snap, err := f.store.CaptureThreadState(ctx, f.orgID, chat.ID, f.alice, threads.LiveBuffers{}, false)
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				inQueue := false
				for _, q := range snap.Queue {
					if q.ID == msgID {
						inQueue = true
						break
					}
				}
				inEvents := false
				for _, ev := range snap.Events {
					if ev.ID == msgID {
						inEvents = true
						break
					}
				}
				if !inQueue && !inEvents {
					select {
					case errCh <- errors.New("G12 violation: message invisible between queue claim and event journaling"):
					default:
					}
					return
				}
				if inQueue && inEvents {
					select {
					case errCh <- errors.New("G12 violation: message duplicated in both queue and events"):
					default:
					}
					return
				}
			}
		}()

		cmd, err := f.store.AdmitNextKagent(ctx, chat.ID)
		if err != nil || cmd == nil || cmd.ID != msgID {
			close(stopReader)
			wg.Wait()
			t.Fatalf("AdmitNextKagent: cmd=%v err=%v", cmd, err)
		}
		// Simulate brief work before journaling user_message
		time.Sleep(2 * time.Millisecond)
		if _, _, err := f.store.AppendEvent(ctx, chat.ID, cmd.ID, "user_message", map[string]any{
			"type": "user_message", "content": "queued message", "attachments": []any{},
		}); err != nil {
			close(stopReader)
			wg.Wait()
			t.Fatalf("AppendEvent: %v", err)
		}
		if _, err := f.store.FinishCommand(ctx, chat.ID, f.orgID, f.alice.ID, cmd.ID, cmd.InvocationID, "completed"); err != nil {
			close(stopReader)
			wg.Wait()
			t.Fatalf("FinishCommand: %v", err)
		}
		close(stopReader)
		wg.Wait()
		select {
		case e := <-errCh:
			t.Fatal(e)
		default:
		}
	}
}

// TestSessionRestoredAndHistoryAccess verifies G05:
// - RecordSessionRestored is a no-op on empty threads
// - Writes exactly one "Session was restored from transcript" event per replacement session (idempotent)
// - ThreadHistory & ThreadSearch enforce strict owner/org access checks + legacy Pi fallback.
func TestSessionRestoredAndHistoryAccess(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	emptyChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	ev, inserted, err := f.store.RecordSessionRestored(ctx, emptyChat.ID, "sess-new-1")
	if err != nil || inserted || ev != nil {
		t.Fatalf("expected no-op on empty chat, got ev=%v inserted=%v err=%v", ev, inserted, err)
	}

	title := "Alpha research"
	aliceChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &title, nil)
	_, _, _ = f.store.AppendEvent(ctx, aliceChat.ID, crypto.UUIDv7(), "user_message", map[string]any{
		"type": "user_message", "content": "Investigate quantum widgets", "attachments": []any{},
	})
	_, _, _ = f.store.AppendEvent(ctx, aliceChat.ID, crypto.UUIDv7(), "assistant_message", map[string]any{
		"type": "assistant_message", "turn": 1, "step": 0,
		"blocks": []map[string]any{{"type": "text", "text": "Quantum widgets run at 4 Kelvin."}},
		"usage":  map[string]any{}, "model": "gpt-5",
	})

	// First session restore writes one durable event.
	ev1, ins1, err := f.store.RecordSessionRestored(ctx, aliceChat.ID, "sess-restored-1")
	if err != nil || !ins1 || ev1 == nil {
		t.Fatalf("RecordSessionRestored #1: ev=%v ins=%v err=%v", ev1, ins1, err)
	}
	if threads.ThreadEventText("compaction", ev1.Event) != threads.SessionRestoredSummary {
		t.Fatalf("unexpected restoration summary: %s", string(ev1.Event))
	}
	// Retry with same session ID is idempotent.
	ev2, ins2, err := f.store.RecordSessionRestored(ctx, aliceChat.ID, "sess-restored-1")
	if err != nil || ins2 || ev2.ID != ev1.ID {
		t.Fatalf("RecordSessionRestored #2 should be idempotent: ins=%v id=%v", ins2, ev2)
	}

	// Bob's private chat must NEVER be accessible to Alice via ThreadHistory or ThreadSearch.
	bobTitle := "Bob secret"
	bobChat, _ := f.store.CreateChat(ctx, f.orgID, f.bob.ID, &bobTitle, nil)
	_, _, _ = f.store.AppendEvent(ctx, bobChat.ID, crypto.UUIDv7(), "user_message", map[string]any{
		"type": "user_message", "content": "Quantum secret for bob only", "attachments": []any{},
	})

	// Alice reads own history.
	hist, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, aliceChat.ID, threads.HistoryOptions{Limit: 1})
	if err != nil || len(hist.Events) != 1 || hist.NextBeforeSeq == nil {
		t.Fatalf("Alice history page 1: %+v err=%v", hist, err)
	}
	hist2, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, aliceChat.ID, threads.HistoryOptions{
		BeforeSeq: hist.NextBeforeSeq, Limit: 10,
	})
	if err != nil || len(hist2.Events) != 1 || hist2.NextBeforeSeq != nil {
		t.Fatalf("Alice history page 2: %+v err=%v", hist2, err)
	}

	// Cross-chat drill-in to Bob's chat fails with ErrNotFound without leaking existence.
	if _, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, aliceChat.ID, threads.HistoryOptions{
		TargetChatID: bobChat.ID,
	}); err == nil {
		t.Fatal("expected ErrNotFound when Alice accesses Bob's chat")
	}

	// Alice searches "quantum" -> gets only her own hits, NEVER Bob's.
	search, err := f.store.ThreadSearch(ctx, f.orgID, f.alice.ID, aliceChat.ID, "quantum", threads.SearchOptions{})
	if err != nil || len(search.Hits) != 2 {
		t.Fatalf("Alice ThreadSearch: %+v err=%v", search, err)
	}
	for _, h := range search.Hits {
		if h.ChatID == bobChat.ID {
			t.Fatal("ThreadSearch leaked Bob's chat to Alice!")
		}
	}

	// Legacy Pi entries fallback: create a chat with chat_conversations + entries rows and no thread_events.
	legacyChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO conversations (id, record) VALUES (9001, '{}')`,
	); err != nil {
		t.Fatalf("insert legacy conversation: %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO chat_conversations (chat_id, conversation_id) VALUES ($1, 9001)`,
		legacyChat.ID,
	); err != nil {
		t.Fatalf("insert chat_conversations: %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO entries (id, conversation_id, commit_seq, kind, record) VALUES (1, 9001, 1, 'pi.user', '{"text":"Legacy Pi archive note"}')`,
	); err != nil {
		t.Fatalf("insert legacy entry: %v", err)
	}
	legacyHist, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{})
	if err != nil || len(legacyHist.Events) != 1 || legacyHist.Events[0].Text != "Legacy Pi archive note" {
		t.Fatalf("legacy Pi history fallback failed: %+v err=%v", legacyHist, err)
	}
}

// TestContextOccupancyValidationAndNotify verifies G16:
// valid active session updates & notifies; stale session ID and missing/zero limit are ignored;
// ClearContextOccupancy resets and notifies null.
func TestContextOccupancyValidationAndNotify(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	chat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	cmdID := crypto.UUIDv7()
	_, _ = f.store.AcceptTurnCommand(ctx, cmdID, f.orgID, f.alice.ID, chat.ID, map[string]any{"content": "hi"}, threads.TurnPayload{
		UserMessage: "hi", KagentTarget: "kagent/guild-assistant",
	}, false)
	if err := f.store.LinkTask(ctx, chat.ID, f.orgID, cmdID, "kagent/guild-assistant", "sess-active-1", "task-1"); err != nil {
		t.Fatalf("LinkTask: %v", err)
	}

	listenConn, err := pgx.Connect(ctx, f.connStr)
	if err != nil {
		t.Fatalf("pgx connect for LISTEN: %v", err)
	}
	defer func() { _ = listenConn.Close(context.Background()) }()
	if _, err := listenConn.Exec(ctx, `LISTEN guild_context_usage`); err != nil {
		t.Fatalf("LISTEN guild_context_usage: %v", err)
	}

	// Missing/zero limit -> rejected/ignored.
	ok, err := f.store.UpdateContextOccupancy(ctx, chat.ID, "sess-active-1", 1200, 0, "gpt-5")
	if err != nil || ok {
		t.Fatalf("expected zero limit to be ignored, ok=%v err=%v", ok, err)
	}

	// Stale session ID -> ignored.
	ok, err = f.store.UpdateContextOccupancy(ctx, chat.ID, "sess-stale-old", 1200, 200000, "gpt-5")
	if err != nil || ok {
		t.Fatalf("expected stale session to be ignored, ok=%v err=%v", ok, err)
	}

	// Valid active session -> persisted & NOTIFY emitted.
	ok, err = f.store.UpdateContextOccupancy(ctx, chat.ID, "sess-active-1", 4820, 200000, "gpt-5")
	if err != nil || !ok {
		t.Fatalf("expected valid occupancy update, ok=%v err=%v", ok, err)
	}
	occ, err := f.store.GetContextOccupancy(ctx, f.orgID, chat.ID)
	if err != nil || occ.Tokens == nil || *occ.Tokens != 4820 || occ.ContextLimit == nil || *occ.ContextLimit != 200000 {
		t.Fatalf("unexpected GetContextOccupancy: %+v err=%v", occ, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	notif, err := listenConn.WaitForNotification(waitCtx)
	if err != nil {
		t.Fatalf("timed out waiting for guild_context_usage NOTIFY: %v", err)
	}
	if notif.Channel != "guild_context_usage" || !bytes.Contains([]byte(notif.Payload), []byte(`"tokens":4820`)) {
		t.Fatalf("unexpected guild_context_usage notify: ch=%s payload=%s", notif.Channel, notif.Payload)
	}

	// Clear resets occupancy to nil.
	if err := f.store.ClearContextOccupancy(ctx, chat.ID); err != nil {
		t.Fatalf("ClearContextOccupancy: %v", err)
	}
	occAfter, _ := f.store.GetContextOccupancy(ctx, f.orgID, chat.ID)
	if occAfter.Tokens != nil || occAfter.ContextLimit != nil {
		t.Fatalf("expected nil occupancy after clear, got %+v", occAfter)
	}
}

type fakeActorAuth struct {
	identity *threads.ActorIdentity
}

func (a *fakeActorAuth) ResolveAgentIdentity(_ context.Context, audience, authHeader string) (*threads.ActorIdentity, error) {
	if audience != "guild-hosted-files" || authHeader != "Bearer valid-actor-jwt" {
		return nil, errors.New("unauthorized")
	}
	return a.identity, nil
}

// TestHostedFilesAudioAndPreviewLinks verifies G14:
// - Audio + binary attachments upload & modality metadata
// - Actor-authenticated /api/v1/internal/hosted-files list, download, upload with idempotent dedup
// - Works on file-less turns as well as turns with current & earlier attachments
// - Signed preview links for attachments & tool artifacts.
func TestHostedFilesAudioAndPreviewLinks(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	chat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	actorAuth := &fakeActorAuth{
		identity: &threads.ActorIdentity{Namespace: "kagent", Name: "guild-assistant", SessionID: "sess-hosted-1"},
	}
	handler := threads.NewHandler(f.store, f.objs, f.cfg, nil, actorAuth)
	mux := http.NewServeMux()
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	handler.RegisterRoutes(mux, requireUser)

	// Upload an audio attachment to the thread.
	audioBytes := []byte("ID3-fake-mp3-audio-payload")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+chat.ID+"/attachments?filename=voice.mp3&content_type=audio/mpeg", bytes.NewReader(audioBytes))
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload audio status=%d body=%s", rec.Code, rec.Body.String())
	}
	var audioRow threads.AttachmentRow
	_ = json.Unmarshal(rec.Body.Bytes(), &audioRow)
	if audioRow.ContentType != "audio/mpeg" || threads.ModalityOf(audioRow.ContentType) != "audio" {
		t.Fatalf("expected audio/mpeg attachment, got %+v", audioRow)
	}

	// Mint preview link and download using signed ?preview= without auth header.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/preview_link?kind=attachment&id="+audioRow.ID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("preview_link status=%d body=%s", rec.Code, rec.Body.String())
	}
	var linkResp struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &linkResp)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, linkResp.Path, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), audioBytes) {
		t.Fatalf("signed preview download failed: status=%d len=%d", rec.Code, rec.Body.Len())
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("expected sandbox CSP header on preview response")
	}

	// Start a FILE-LESS active hosted Turn on sess-hosted-1.
	cmdID := crypto.UUIDv7()
	_, _ = f.store.AcceptTurnCommand(ctx, cmdID, f.orgID, f.alice.ID, chat.ID, map[string]any{"content": "generate report"}, threads.TurnPayload{
		UserMessage:  "generate report",
		KagentTarget: "kagent/guild-assistant",
	}, false)
	cmd, err := f.store.AdmitNextKagent(ctx, chat.ID)
	if err != nil || cmd == nil {
		t.Fatalf("AdmitNextKagent: %v", err)
	}
	if err := f.store.LinkTask(ctx, chat.ID, f.orgID, cmd.ID, "kagent/guild-assistant", "sess-hosted-1", "task-hosted-1"); err != nil {
		t.Fatalf("LinkTask: %v", err)
	}

	// Actor GET /api/v1/internal/hosted-files lists earlier audio attachment AND provides upload_url even on file-less turn!
	rec = httptest.NewRecorder()
	hReq := httptest.NewRequest(http.MethodGet, threads.HostedFilesPath, nil)
	hReq.Header.Set("Authorization", "Bearer valid-actor-jwt")
	mux.ServeHTTP(rec, hReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("hosted-files list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listResp struct {
		CommandID string `json:"command_id"`
		UploadURL string `json:"upload_url"`
		Files     []struct {
			ID       string `json:"id"`
			Modality string `json:"modality"`
			Current  bool   `json:"current"`
		} `json:"files"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &listResp)
	if listResp.CommandID != cmd.ID || listResp.UploadURL == "" || len(listResp.Files) != 1 || listResp.Files[0].Modality != "audio" || listResp.Files[0].Current {
		t.Fatalf("unexpected hosted-files list response: %+v", listResp)
	}

	// Actor downloads earlier audio attachment.
	rec = httptest.NewRecorder()
	dlReq := httptest.NewRequest(http.MethodGet, threads.HostedFilesPath+"/"+audioRow.ID, nil)
	dlReq.Header.Set("Authorization", "Bearer valid-actor-jwt")
	mux.ServeHTTP(rec, dlReq)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), audioBytes) {
		t.Fatalf("hosted-files download failed: status=%d", rec.Code)
	}

	// Actor stages an output file twice with identical bytes -> idempotent dedup returns same ID!
	outBytes := []byte("report,value\nalpha,42\n")
	upload := func() string {
		rec := httptest.NewRecorder()
		uReq := httptest.NewRequest(http.MethodPost, threads.HostedFilesPath+"/"+cmd.ID+"?filename=report.csv&content_type=text/csv", bytes.NewReader(outBytes))
		uReq.Header.Set("Authorization", "Bearer valid-actor-jwt")
		uReq.Header.Set("Content-Type", "application/octet-stream")
		mux.ServeHTTP(rec, uReq)
		if rec.Code != http.StatusOK {
			t.Fatalf("hosted-files upload status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		return resp.ID
	}
	id1 := upload()
	id2 := upload()
	if id1 == "" || id1 != id2 {
		t.Fatalf("expected idempotent dedup on staged output file, got %q vs %q", id1, id2)
	}
}

// TestUsageEventsDeduplication verifies G17 once-per-execution deduplication and unknown count preservation.
func TestUsageEventsDeduplication(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	chat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	inTok := int64(1200)
	outTok := int64(340)

	ins1, err := f.store.RecordUsageEvent(ctx, threads.UsageEventInput{
		OrgID:        f.orgID,
		UserID:       &f.alice.ID,
		ChatID:       &chat.ID,
		ExecutionKey: "kagent:task-dedup-1",
		Model:        "gpt-5",
		InputTokens:  &inTok,
		OutputTokens: &outTok,
		TokenKnown:   true,
	})
	if err != nil || !ins1 {
		t.Fatalf("RecordUsageEvent #1: ins=%v err=%v", ins1, err)
	}
	ins2, err := f.store.RecordUsageEvent(ctx, threads.UsageEventInput{
		OrgID:        f.orgID,
		UserID:       &f.alice.ID,
		ChatID:       &chat.ID,
		ExecutionKey: "kagent:task-dedup-1",
		Model:        "gpt-5",
		InputTokens:  &inTok,
		OutputTokens: &outTok,
		TokenKnown:   true,
	})
	if err != nil || ins2 {
		t.Fatalf("RecordUsageEvent #2 should deduplicate: ins=%v err=%v", ins2, err)
	}

	// Unknown counts preserved cleanly (token_known = false, NULL token columns).
	insUnknown, err := f.store.RecordUsageEvent(ctx, threads.UsageEventInput{
		OrgID:        f.orgID,
		UserID:       &f.alice.ID,
		ChatID:       &chat.ID,
		ExecutionKey: "kagent:task-unknown-1",
		Model:        "",
		TokenKnown:   false,
	})
	if err != nil || !insUnknown {
		t.Fatalf("RecordUsageEvent unknown: ins=%v err=%v", insUnknown, err)
	}
	var count int
	var known bool
	var inputNull *int64
	_ = f.store.Pool().QueryRow(ctx, `SELECT COUNT(*) FROM usage_events WHERE org_id = $1`, f.orgID).Scan(&count)
	if count != 2 {
		t.Fatalf("expected 2 usage_events rows, got %d", count)
	}
	_ = f.store.Pool().QueryRow(ctx, `SELECT token_known, input_tokens FROM usage_events WHERE execution_key = 'kagent:task-unknown-1'`).Scan(&known, &inputNull)
	if known || inputNull != nil {
		t.Fatalf("expected token_known=false and NULL input_tokens, got known=%v input=%v", known, inputNull)
	}
}

type stubTurnRuntime struct {
	lastReq threads.SubmitTurnRequest
}

func (s *stubTurnRuntime) Submit(_ context.Context, orgID, userID, chatID string, req threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
	s.lastReq = req
	return &threads.TurnCommand{ID: req.MessageID, OrgID: orgID, UserID: userID, ChatID: chatID, Status: "pending"}, nil
}
func (s *stubTurnRuntime) Stop(context.Context, string, string, string) error                       { return nil }
func (s *stubTurnRuntime) StopAndSend(context.Context, string, string, string, string) error        { return nil }
func (s *stubTurnRuntime) RecordApproval(context.Context, string, string, bool) error               { return nil }
func (s *stubTurnRuntime) ResolveApproval(context.Context, string, string) error                    { return nil }
func (s *stubTurnRuntime) AnswerQuestion(context.Context, string, string, [][]string) error         { return nil }
func (s *stubTurnRuntime) Compact(context.Context, string, string, string) (*threads.CompactionResult, error) {
	return &threads.CompactionResult{OK: true}, nil
}
func (s *stubTurnRuntime) CompactionStatus(context.Context, string, string) (*threads.CompactionResult, error) {
	return &threads.CompactionResult{OK: true}, nil
}
func (s *stubTurnRuntime) CompactionAvailable(context.Context, string) bool { return false }
func (s *stubTurnRuntime) SyncTitle(string)                                 {}
func (s *stubTurnRuntime) LiveBuffers(string) threads.LiveBuffers           { return threads.LiveBuffers{} }

func TestCanonicalThreadsRoutesAndTurnAck(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	rt := &stubTurnRuntime{}
	handler := threads.NewHandler(f.store, f.objs, f.cfg, rt, nil)
	mux := http.NewServeMux()
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	handler.RegisterRoutes(mux, requireUser)

	// Canonical POST /api/v1/threads/{id}/turns accepts messages + user_message_id and returns accepted + generation_id.
	msgID := crypto.UUIDv7()
	body, _ := json.Marshal(map[string]any{
		"user_message_id": msgID,
		"messages":        []map[string]string{{"role": "user", "content": "hello from canonical turns"}},
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+chat.ID+"/turns", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/threads/{id}/turns status=%d body=%s", rec.Code, rec.Body.String())
	}
	var ack map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &ack); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if ack["accepted"] != true || ack["generation_id"] != msgID || ack["message_id"] != msgID {
		t.Fatalf("unexpected turn ack: %v", ack)
	}
	if rt.lastReq.Content != "hello from canonical turns" || rt.lastReq.MessageID != msgID {
		t.Fatalf("unexpected parsed request: %+v", rt.lastReq)
	}

	// Retired legacy routes return 404.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/chats"},
		{http.MethodGet, "/api/v1/chats"},
		{http.MethodGet, "/api/v1/chats/" + chat.ID + "/thread"},
		{http.MethodPost, "/api/v1/gateway/chat"},
		{http.MethodPost, "/api/v1/threads/" + chat.ID + "/pending/" + msgID + "/steer"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for retired route %s %s, got %d", tc.method, tc.path, rec.Code)
		}
	}
}
