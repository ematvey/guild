package threads_test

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
	"testing"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/testutil"
	"guild.dev/server/pkg/threads"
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
			JWTSecret:         "test-secret-0123456789abcdef",
			SelfBaseURL:       "http://127.0.0.1:8080",
			HostedFilesOrigin: "http://127.0.0.1:8080",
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

func TestThreadHistoryLegacyPiCursorPagination(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	legacyChat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(legacy): %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx, `INSERT INTO conversations (id, record) VALUES (9101, '{}')`); err != nil {
		t.Fatalf("insert legacy conversation: %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO chat_conversations (chat_id, conversation_id) VALUES ($1, 9101)`,
		legacyChat.ID,
	); err != nil {
		t.Fatalf("insert legacy chat_conversations: %v", err)
	}
	for _, entry := range []struct {
		id     int64
		kind   string
		record string
	}{
		{1, "pi.user", `{"text":"Alpha topic kickoff"}`},
		{2, "pi.assistant", `{"text":"Unrelated summary one"}`},
		{3, "pi.user", `{"text":"Alpha topic follow-up"}`},
		{4, "pi.assistant", `{"text":"Unrelated summary two","meta":"alpha"}`},
		{5, "pi.user", `{"text":"Alpha topic conclusion"}`},
	} {
		if _, err := f.store.Pool().Exec(ctx,
			`INSERT INTO entries (id, conversation_id, commit_seq, kind, record) VALUES ($1, 9101, $1, $2, $3)`,
			entry.id, entry.kind, entry.record,
		); err != nil {
			t.Fatalf("insert legacy entry %d: %v", entry.id, err)
		}
	}

	assertSeqs := func(label string, res *threads.HistoryResult, wantSeqs []int64, wantNext *int64) {
		t.Helper()
		if len(res.Events) != len(wantSeqs) {
			t.Fatalf("%s: got %d events (%+v), want %d (%v)", label, len(res.Events), res.Events, len(wantSeqs), wantSeqs)
		}
		for i, want := range wantSeqs {
			if res.Events[i].Seq != want {
				t.Fatalf("%s: event[%d].Seq = %d, want %d (events=%+v)", label, i, res.Events[i].Seq, want, res.Events)
			}
		}
		if wantNext == nil {
			if res.NextBeforeSeq != nil {
				t.Fatalf("%s: NextBeforeSeq = %d, want nil", label, *res.NextBeforeSeq)
			}
			return
		}
		if res.NextBeforeSeq == nil || *res.NextBeforeSeq != *wantNext {
			t.Fatalf("%s: NextBeforeSeq = %v, want %d", label, res.NextBeforeSeq, *wantNext)
		}
	}

	// 1. Paginate all legacy entries with Limit: 2 across 3 pages.
	page1, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{Limit: 2})
	if err != nil {
		t.Fatalf("legacy page 1: %v", err)
	}
	wantNext4 := int64(4)
	assertSeqs("legacy page 1", page1, []int64{5, 4}, &wantNext4)
	if page1.Events[0].Type != "user_message" || page1.Events[1].Type != "assistant_message" {
		t.Fatalf("legacy page 1 types: %+v", page1.Events)
	}

	page2, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{
		BeforeSeq: page1.NextBeforeSeq,
		Limit:     2,
	})
	if err != nil {
		t.Fatalf("legacy page 2: %v", err)
	}
	wantNext2 := int64(2)
	assertSeqs("legacy page 2", page2, []int64{3, 2}, &wantNext2)

	page3, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{
		BeforeSeq: page2.NextBeforeSeq,
		Limit:     2,
	})
	if err != nil {
		t.Fatalf("legacy page 3: %v", err)
	}
	assertSeqs("legacy page 3", page3, []int64{1}, nil)

	// 2. Role filter + cursor pagination.
	rolePage1, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{
		Role:  "user",
		Limit: 2,
	})
	if err != nil {
		t.Fatalf("legacy role page 1: %v", err)
	}
	wantNext3 := int64(3)
	assertSeqs("legacy role page 1", rolePage1, []int64{5, 3}, &wantNext3)

	rolePage2, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{
		Role:      "user",
		BeforeSeq: rolePage1.NextBeforeSeq,
		Limit:     2,
	})
	if err != nil {
		t.Fatalf("legacy role page 2: %v", err)
	}
	assertSeqs("legacy role page 2", rolePage2, []int64{1}, nil)

	// 3. Text filter + cursor pagination (including skipping JSON metadata-only hits and deep matches).
	textPage1, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{
		Text:  "alpha",
		Limit: 1,
	})
	if err != nil {
		t.Fatalf("legacy text page 1: %v", err)
	}
	wantNext5 := int64(5)
	assertSeqs("legacy text page 1", textPage1, []int64{5}, &wantNext5)

	textPage2, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{
		Text:      "alpha",
		BeforeSeq: textPage1.NextBeforeSeq,
		Limit:     1,
	})
	if err != nil {
		t.Fatalf("legacy text page 2: %v", err)
	}
	assertSeqs("legacy text page 2", textPage2, []int64{3}, &wantNext3)

	textPage3, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{
		Text:      "alpha",
		BeforeSeq: textPage2.NextBeforeSeq,
		Limit:     1,
	})
	if err != nil {
		t.Fatalf("legacy text page 3: %v", err)
	}
	assertSeqs("legacy text page 3", textPage3, []int64{1}, nil)

	deepText, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, legacyChat.ID, threads.HistoryOptions{
		Text:  "kickoff",
		Limit: 1,
	})
	if err != nil {
		t.Fatalf("legacy deep text filter: %v", err)
	}
	assertSeqs("legacy deep text filter", deepText, []int64{1}, nil)

	// 4. Modern Thread with thread_events AND a chat_conversations row must never fall back to legacy entries
	// when paginating past its oldest thread_events seq (even when legacy entry IDs are < that seq).
	modernChat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(modern): %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx, `INSERT INTO conversations (id, record) VALUES (9102, '{}')`); err != nil {
		t.Fatalf("insert modern conversation: %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO chat_conversations (chat_id, conversation_id) VALUES ($1, 9102)`,
		modernChat.ID,
	); err != nil {
		t.Fatalf("insert modern chat_conversations: %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO entries (id, conversation_id, commit_seq, kind, record) VALUES (6, 9102, 1, 'pi.user', '{"text":"Old legacy row 6"}'), (7, 9102, 2, 'pi.assistant', '{"text":"Old legacy row 7"}')`,
	); err != nil {
		t.Fatalf("insert modern legacy entries: %v", err)
	}
	// Advance thread_events.seq past 7 on an unrelated chat so modernEv.Seq > legacy entry IDs (6, 7).
	noiseChat, err := f.store.CreateChat(ctx, f.orgID, f.bob.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(noise): %v", err)
	}
	for i := 0; i < 8; i++ {
		if _, _, err := f.store.AppendEvent(ctx, noiseChat.ID, crypto.UUIDv7(), "user_message", map[string]any{
			"type": "user_message", "content": "sequence bump", "attachments": []any{},
		}); err != nil {
			t.Fatalf("AppendEvent(noise %d): %v", i, err)
		}
	}
	modernEv, _, err := f.store.AppendEvent(ctx, modernChat.ID, crypto.UUIDv7(), "user_message", map[string]any{
		"type": "user_message", "content": "Modern thread message", "attachments": []any{},
	})
	if err != nil {
		t.Fatalf("AppendEvent(modern): %v", err)
	}
	if modernEv.Seq <= 7 {
		t.Fatalf("expected modernEv.Seq > 7 so legacy IDs 6,7 would match id < BeforeSeq, got %d", modernEv.Seq)
	}

	modernPage1, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, modernChat.ID, threads.HistoryOptions{Limit: 10})
	if err != nil {
		t.Fatalf("modern page 1: %v", err)
	}
	assertSeqs("modern page 1", modernPage1, []int64{modernEv.Seq}, nil)

	modernPastOldest, err := f.store.ThreadHistory(ctx, f.orgID, f.alice.ID, modernChat.ID, threads.HistoryOptions{
		BeforeSeq: &modernEv.Seq,
		Limit:     10,
	})
	if err != nil {
		t.Fatalf("modern past oldest: %v", err)
	}
	assertSeqs("modern past oldest", modernPastOldest, []int64{}, nil)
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

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(f.store.Pool(), b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	readyCtx, cancelReady := context.WithTimeout(ctx, 5*time.Second)
	defer cancelReady()
	if err := notifyHub.WaitReady(readyCtx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}
	type notif struct {
		channel string
		payload string
	}
	notifCh := make(chan notif, 16)
	unsub := notifyHub.Subscribe("guild_context_usage", func(ch, payload string) {
		notifCh <- notif{channel: ch, payload: payload}
	})
	defer unsub()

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
	var gotNotif notif
	select {
	case gotNotif = <-notifCh:
	case <-waitCtx.Done():
		t.Fatalf("timed out waiting for guild_context_usage NOTIFY: %v", waitCtx.Err())
	}
	if gotNotif.channel != "guild_context_usage" || !bytes.Contains([]byte(gotNotif.payload), []byte(`"tokens":4820`)) {
		t.Fatalf("unexpected guild_context_usage notify: ch=%s payload=%s", gotNotif.channel, gotNotif.payload)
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
	if (audience != "guild-control" && audience != "guild-hosted-files") || authHeader != "Bearer valid-actor-jwt" {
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
	mu          sync.Mutex
	submitCalls int
	lastReq     threads.SubmitTurnRequest
	stoppedIDs  []string
	compactFn   func(ctx context.Context, orgID, userID, chatID string) (*threads.CompactionResult, error)
	compStatus  map[string]*threads.CompactionResult
}

func (s *stubTurnRuntime) Submit(_ context.Context, orgID, userID, chatID string, req threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
	s.mu.Lock()
	s.submitCalls++
	s.lastReq = req
	s.mu.Unlock()
	return &threads.TurnCommand{ID: req.MessageID, OrgID: orgID, UserID: userID, ChatID: chatID, Status: "pending"}, nil
}
func (s *stubTurnRuntime) Stop(_ context.Context, _, _, chatID string) error {
	s.mu.Lock()
	s.stoppedIDs = append(s.stoppedIDs, chatID)
	s.mu.Unlock()
	return nil
}
func (s *stubTurnRuntime) StopAndSend(context.Context, string, string, string, string) error {
	return nil
}
func (s *stubTurnRuntime) RecordApproval(context.Context, string, string, bool) error { return nil }
func (s *stubTurnRuntime) ResolveApproval(context.Context, string, string) error      { return nil }
func (s *stubTurnRuntime) AnswerQuestion(context.Context, string, string, [][]string) error {
	return nil
}
func (s *stubTurnRuntime) Compact(ctx context.Context, orgID, userID, chatID string) (*threads.CompactionResult, error) {
	if s.compactFn != nil {
		return s.compactFn(ctx, orgID, userID, chatID)
	}
	return &threads.CompactionResult{OK: true}, nil
}
func (s *stubTurnRuntime) CompactionStatus(_ context.Context, chatID, taskID string) (*threads.CompactionResult, error) {
	if s.compStatus != nil {
		if res, ok := s.compStatus[chatID+":"+taskID]; ok {
			return res, nil
		}
		return nil, threads.ErrNotFound("no such compaction")
	}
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

// TestSnapshotWatermarkAdvancesOnQueueMutations verifies that queue-only mutations
// (AcceptTurnCommand, MarkStopAndSend, WithdrawPending, AdmitNextKagent, RequestStop,
// FinishCommand) strictly advance CaptureThreadState.Seq even when no thread_events row
// is inserted, while preserving thread_events.seq pagination.
func TestSnapshotWatermarkAdvancesOnQueueMutations(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	otherChat, err := f.store.CreateChat(ctx, f.orgID, f.bob.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(other): %v", err)
	}

	ev1, inserted, err := f.store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "user_message", map[string]any{
		"type": "user_message", "content": "first message", "attachments": []any{},
	})
	if err != nil || !inserted {
		t.Fatalf("AppendEvent #1: inserted=%v err=%v", inserted, err)
	}
	// Insert several events on an unrelated chat so global MAX(thread_events.seq) is far ahead.
	for i := 0; i < 5; i++ {
		if _, _, err := f.store.AppendEvent(ctx, otherChat.ID, crypto.UUIDv7(), "user_message", map[string]any{
			"type": "user_message", "content": "other chat noise", "attachments": []any{},
		}); err != nil {
			t.Fatalf("AppendEvent(other): %v", err)
		}
	}

	capture := func(step string) *threads.ThreadStateCapture {
		t.Helper()
		snap, err := f.store.CaptureThreadState(ctx, f.orgID, chat.ID, f.alice, threads.LiveBuffers{}, false)
		if err != nil {
			t.Fatalf("CaptureThreadState(%s): %v", step, err)
		}
		return snap
	}

	s0 := capture("initial")
	if s0.Seq < ev1.Seq {
		t.Fatalf("expected initial seq >= %d, got %d", ev1.Seq, s0.Seq)
	}

	// 1. AcceptTurnCommand (queue-only) must strictly advance snapshot seq.
	msg1 := crypto.UUIDv7()
	if _, err := f.store.AcceptTurnCommand(ctx, msg1, f.orgID, f.alice.ID, chat.ID,
		map[string]any{"content": "queued one"},
		threads.TurnPayload{UserMessage: "queued one", KagentTarget: "kagent/guild-assistant"},
		false,
	); err != nil {
		t.Fatalf("AcceptTurnCommand #1: %v", err)
	}
	s1 := capture("after-accept")
	if s1.Seq <= s0.Seq {
		t.Fatalf("expected watermark to advance after AcceptTurnCommand: prev=%d got=%d", s0.Seq, s1.Seq)
	}
	if len(s1.Queue) != 1 || s1.Queue[0].ID != msg1 || s1.Queue[0].StopAndSend {
		t.Fatalf("unexpected queue after accept: %+v", s1.Queue)
	}

	// 2. MarkStopAndSend (queue-only) must strictly advance snapshot seq.
	if _, err := f.store.MarkStopAndSend(ctx, chat.ID, msg1); err != nil {
		t.Fatalf("MarkStopAndSend: %v", err)
	}
	s2 := capture("after-stop-and-send")
	if s2.Seq <= s1.Seq {
		t.Fatalf("expected watermark to advance after MarkStopAndSend: prev=%d got=%d", s1.Seq, s2.Seq)
	}
	if len(s2.Queue) != 1 || !s2.Queue[0].StopAndSend {
		t.Fatalf("expected stop_and_send=true in queue snapshot, got %+v", s2.Queue)
	}

	// 3. WithdrawPending (queue-only) must strictly advance snapshot seq and empty the queue.
	if err := f.store.WithdrawPending(ctx, chat.ID, msg1); err != nil {
		t.Fatalf("WithdrawPending: %v", err)
	}
	s3 := capture("after-withdraw")
	if s3.Seq <= s2.Seq {
		t.Fatalf("expected watermark to advance after WithdrawPending: prev=%d got=%d", s2.Seq, s3.Seq)
	}
	if len(s3.Queue) != 0 {
		t.Fatalf("expected empty queue after withdraw, got %+v", s3.Queue)
	}

	// 4. Accept -> Admit -> RequestStop -> FinishCommand must each strictly advance seq.
	msg2 := crypto.UUIDv7()
	if _, err := f.store.AcceptTurnCommand(ctx, msg2, f.orgID, f.alice.ID, chat.ID,
		map[string]any{"content": "queued two"},
		threads.TurnPayload{UserMessage: "queued two", KagentTarget: "kagent/guild-assistant"},
		false,
	); err != nil {
		t.Fatalf("AcceptTurnCommand #2: %v", err)
	}
	s4 := capture("after-accept-2")
	if s4.Seq <= s3.Seq {
		t.Fatalf("expected watermark to advance after second accept: prev=%d got=%d", s3.Seq, s4.Seq)
	}

	cmd, err := f.store.AdmitNextKagent(ctx, chat.ID)
	if err != nil || cmd == nil || cmd.ID != msg2 {
		t.Fatalf("AdmitNextKagent: cmd=%v err=%v", cmd, err)
	}
	s5 := capture("after-admit")
	if s5.Seq <= s4.Seq || !s5.Generating {
		t.Fatalf("expected watermark advance + generating=true after admit: prev=%d got=%d gen=%v", s4.Seq, s5.Seq, s5.Generating)
	}

	stopped, err := f.store.RequestStop(ctx, chat.ID)
	if err != nil || stopped == nil || stopped.ID != msg2 {
		t.Fatalf("RequestStop: cmd=%v err=%v", stopped, err)
	}
	s6 := capture("after-request-stop")
	if s6.Seq <= s5.Seq {
		t.Fatalf("expected watermark to advance after RequestStop: prev=%d got=%d", s5.Seq, s6.Seq)
	}

	transitioned, err := f.store.FinishCommand(ctx, chat.ID, f.orgID, f.alice.ID, cmd.ID, cmd.InvocationID, "cancelled")
	if err != nil || !transitioned {
		t.Fatalf("FinishCommand: transitioned=%v err=%v", transitioned, err)
	}
	s7 := capture("after-finish")
	if s7.Seq <= s6.Seq || s7.Generating {
		t.Fatalf("expected watermark advance + generating=false after FinishCommand: prev=%d got=%d gen=%v", s6.Seq, s7.Seq, s7.Generating)
	}

	// 5. Subsequent AppendEvent must advance seq past s7 while preserving thread_events.seq pagination.
	ev2, inserted, err := f.store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "assistant_message", map[string]any{
		"type": "assistant_message", "turn": 1, "step": 0,
		"blocks": []map[string]any{{"type": "text", "text": "done"}},
		"usage":  map[string]any{}, "model": "gpt-5",
	})
	if err != nil || !inserted {
		t.Fatalf("AppendEvent #2: inserted=%v err=%v", inserted, err)
	}
	s8 := capture("after-event-2")
	if s8.Seq <= s7.Seq {
		t.Fatalf("expected watermark to advance after AppendEvent #2: prev=%d got=%d", s7.Seq, s8.Seq)
	}
	if len(s8.Events) != 2 || s8.Events[0].Seq != ev1.Seq || s8.Events[1].Seq != ev2.Seq {
		t.Fatalf("expected thread_events.seq preserved, got %+v", s8.Events)
	}
	page, hasMore, err := f.store.ListEventPage(ctx, f.orgID, chat.ID, &ev2.Seq, 10)
	if err != nil || hasMore || len(page) != 1 || page[0].ID != ev1.ID {
		t.Fatalf("before_seq pagination broken: page=%+v hasMore=%v err=%v", page, hasMore, err)
	}
}

// TestCompactionAckContractAndStatusLookup verifies the normalized compaction response
// contract for compacted, running, and noop outcomes and string/numeric status lookups.
func TestCompactionAckContractAndStatusLookup(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	beforeTok := 48000
	afterTok := 11200
	var nextResult *threads.CompactionResult
	rt := &stubTurnRuntime{
		compactFn: func(context.Context, string, string, string) (*threads.CompactionResult, error) {
			return nextResult, nil
		},
		compStatus: map[string]*threads.CompactionResult{
			chat.ID + ":kagent-task-str": {
				OK:           true,
				Compacted:    true,
				TaskID:       "kagent-task-str",
				BeforeTokens: &beforeTok,
				AfterTokens:  &afterTok,
				Summary:      "Compacted history",
				Seq:          12,
			},
			chat.ID + ":42": {
				OK:        true,
				Compacted: false,
				TaskID:    "42",
				Seq:       13,
			},
		},
	}
	handler := threads.NewHandler(f.store, f.objs, f.cfg, rt, nil)
	mux := http.NewServeMux()
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	handler.RegisterRoutes(mux, requireUser)

	postCompact := func(res *threads.CompactionResult) map[string]any {
		t.Helper()
		nextResult = res
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+chat.ID+"/compact", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("POST compact status=%d body=%s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode compact response: %v", err)
		}
		return body
	}

	// Case 1: Compacted (runtime omits Status; handler normalizes to status="compacted").
	compacted := postCompact(&threads.CompactionResult{
		OK:           true,
		Compacted:    true,
		TaskID:       "kagent-task-str",
		BeforeTokens: &beforeTok,
		AfterTokens:  &afterTok,
		Summary:      "Compacted history",
		Seq:          12,
	})
	if compacted["status"] != "compacted" || compacted["compacted"] != true || compacted["task_id"] != "kagent-task-str" {
		t.Fatalf("unexpected compacted response: %v", compacted)
	}
	if compacted["before_tokens"] != float64(48000) || compacted["after_tokens"] != float64(11200) {
		t.Fatalf("expected token counts in compacted response: %v", compacted)
	}

	// Case 2: Running (async task accepted).
	running := postCompact(&threads.CompactionResult{
		OK:        true,
		Compacted: false,
		TaskID:    "kagent-task-running",
		Seq:       13,
	})
	if running["status"] != "running" || running["compacted"] != false || running["task_id"] != "kagent-task-running" {
		t.Fatalf("unexpected running response: %v", running)
	}

	// Case 3: No-op (even if runtime returned an upstream task ID, task_id is omitted).
	noop := postCompact(&threads.CompactionResult{
		OK:        false,
		Compacted: false,
		TaskID:    "kagent-task-noop",
		Reason:    "context too small to compact",
		Seq:       14,
	})
	if noop["status"] != "noop" || noop["compacted"] != false || noop["reason"] != "context too small to compact" {
		t.Fatalf("unexpected noop response: %v", noop)
	}
	if _, hasTaskID := noop["task_id"]; hasTaskID {
		t.Fatalf("expected task_id omitted for noop compaction, got %v", noop)
	}

	// Case 4: GET /api/v1/threads/{id}/compactions/{taskId} works for both string and numeric taskId.
	for _, tc := range []struct {
		taskID     string
		wantStatus string
	}{
		{"kagent-task-str", "compacted"},
		{"42", "running"},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/threads/"+chat.ID+"/compactions/"+tc.taskID, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET compactions/%s status=%d body=%s", tc.taskID, rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode compaction status: %v", err)
		}
		if body["status"] != tc.wantStatus || body["task_id"] != tc.taskID {
			t.Fatalf("compactions/%s got %v, want status=%s", tc.taskID, body, tc.wantStatus)
		}
	}
}

// TestChatResponsesReturnPinnedAt verifies that pinning a chat returns pinned_at
// as an RFC3339 timestamp on PATCH and GET list responses, and that unpinning
// removes pinned_at. The legacy boolean "pinned" field must not appear.
func TestChatResponsesReturnPinnedAt(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	handler := threads.NewHandler(f.store, f.objs, f.cfg, nil, nil)
	mux := http.NewServeMux()
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	handler.RegisterRoutes(mux, requireUser)

	do := func(method, path, body string) (int, []byte) {
		t.Helper()
		var reader *bytes.Reader
		if body == "" {
			reader = bytes.NewReader(nil)
		} else {
			reader = bytes.NewReader([]byte(body))
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, reader))
		return rec.Code, rec.Body.Bytes()
	}

	patchPinned := func(pinned bool) map[string]any {
		t.Helper()
		body := `{"pinned":` + map[bool]string{true: "true", false: "false"}[pinned] + `}`
		code, raw := do(http.MethodPatch, "/api/v1/threads/"+chat.ID, body)
		if code != http.StatusOK {
			t.Fatalf("PATCH pinned=%v: status=%d body=%s", pinned, code, raw)
		}
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatalf("decode PATCH response: %v", err)
		}
		if _, has := row["pinned"]; has {
			t.Fatalf("PATCH response must not contain legacy pinned field: %s", raw)
		}
		return row
	}

	row := patchPinned(true)
	pinnedAt, ok := row["pinned_at"].(string)
	if !ok || pinnedAt == "" {
		t.Fatalf("PATCH pinned=true must return pinned_at string, got %s", row["pinned_at"])
	}
	parsed, err := time.Parse(time.RFC3339Nano, pinnedAt)
	if err != nil {
		t.Fatalf("pinned_at is not RFC3339: %q: %v", pinnedAt, err)
	}
	if parsed.IsZero() {
		t.Fatalf("pinned_at must be non-zero")
	}

	code, raw := do(http.MethodGet, "/api/v1/threads", "")
	if code != http.StatusOK {
		t.Fatalf("GET threads: status=%d body=%s", code, raw)
	}
	var listBody struct {
		Chats []map[string]any `json:"chats"`
	}
	if err := json.Unmarshal(raw, &listBody); err != nil {
		t.Fatalf("decode GET threads: %v", err)
	}
	found := false
	for _, item := range listBody.Chats {
		if item["id"] != chat.ID {
			continue
		}
		found = true
		if item["pinned_at"] != pinnedAt {
			t.Fatalf("list pinned_at=%v, want %q", item["pinned_at"], pinnedAt)
		}
		if _, has := item["pinned"]; has {
			t.Fatalf("list row must not contain legacy pinned field: %s", raw)
		}
	}
	if !found {
		t.Fatalf("pinned chat missing from GET /api/v1/threads: %s", raw)
	}

	row = patchPinned(false)
	if v, has := row["pinned_at"]; has && v != nil {
		t.Fatalf("PATCH pinned=false must omit or null pinned_at, got %v", v)
	}

	code, raw = do(http.MethodGet, "/api/v1/threads", "")
	if code != http.StatusOK {
		t.Fatalf("GET threads after unpin: status=%d body=%s", code, raw)
	}
	listBody.Chats = nil
	if err := json.Unmarshal(raw, &listBody); err != nil {
		t.Fatalf("decode GET threads after unpin: %v", err)
	}
	for _, item := range listBody.Chats {
		if item["id"] == chat.ID {
			if v, has := item["pinned_at"]; has && v != nil {
				t.Fatalf("list after unpin must omit or null pinned_at, got %v", v)
			}
		}
	}
}

// TestUnifiedSidebarPinOrderIncludesProjects verifies that ReorderPin orders pinned
// chats and pinned projects in one shared pin_rank space, updates both tables atomically,
// and emits guild_workspace with parts ["chats", "projects"].
func TestUnifiedSidebarPinOrderIncludesProjects(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	chatA, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat A: %v", err)
	}
	chatB, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat B: %v", err)
	}
	bobChat, err := f.store.CreateChat(ctx, f.orgID, f.bob.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat Bob: %v", err)
	}

	proj1ID := crypto.UUIDv7()
	proj2ID := crypto.UUIDv7()
	unpinnedProjID := crypto.UUIDv7()
	baseTime := time.Now().UTC().Add(-10 * time.Minute)
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO projects (id, user_id, org_id, name, folder, machine_id, pinned_at, pin_rank)
		 VALUES
		   ($1, $4, $5, 'Project Alpha', '/home/user/alpha', 'WORKSTATION-A', $6, NULL),
		   ($2, $4, $5, 'Project Beta', '/home/user/beta', 'WORKSTATION-A', $7, NULL),
		   ($3, $4, $5, 'Project Unpinned', '/home/user/gamma', 'WORKSTATION-A', NULL, NULL)`,
		proj1ID, proj2ID, unpinnedProjID, f.alice.ID, f.orgID,
		baseTime.Add(1*time.Minute), baseTime.Add(2*time.Minute),
	); err != nil {
		t.Fatalf("insert projects: %v", err)
	}
	// Pin chatA (t+3m), chatB (t+4m), and Bob's chat (rank=7).
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE chats SET pinned_at = $2, pin_rank = NULL WHERE id = $1`, chatA.ID, baseTime.Add(3*time.Minute),
	); err != nil {
		t.Fatalf("pin chatA: %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE chats SET pinned_at = $2, pin_rank = NULL WHERE id = $1`, chatB.ID, baseTime.Add(4*time.Minute),
	); err != nil {
		t.Fatalf("pin chatB: %v", err)
	}
	if _, err := f.store.Pool().Exec(ctx,
		`UPDATE chats SET pinned_at = $2, pin_rank = 7 WHERE id = $1`, bobChat.ID, baseTime.Add(5*time.Minute),
	); err != nil {
		t.Fatalf("pin bobChat: %v", err)
	}

	b, _ := bustest.Start(t)
	t.Cleanup(db.BindBus(f.store.Pool(), b))
	notifyHub := db.NewNotifyHub(ctx, b, nil)
	t.Cleanup(notifyHub.Close)
	readyCtx, cancelReady := context.WithTimeout(ctx, 5*time.Second)
	defer cancelReady()
	if err := notifyHub.WaitReady(readyCtx); err != nil {
		t.Fatalf("notify hub ready: %v", err)
	}
	wsCh := make(chan string, 16)
	unsub := notifyHub.Subscribe("guild_workspace", func(_, payload string) {
		wsCh <- payload
	})
	defer unsub()

	handler := threads.NewHandler(f.store, f.objs, f.cfg, nil, nil)
	mux := http.NewServeMux()
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	handler.RegisterRoutes(mux, requireUser)

	reorder := func(pinID, anchorID string, after bool) int {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"anchor_id": anchorID, "after": after})
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/sidebar/pins/"+pinID+"/order", bytes.NewReader(raw)))
		return rec.Code
	}

	// Initial order (pin_rank NULLS FIRST, pinned_at DESC): [chatB, chatA, proj2, proj1].
	// Move project proj1 BEFORE chatB -> [proj1, chatB, chatA, proj2].
	if code := reorder(proj1ID, chatB.ID, false); code != http.StatusOK {
		t.Fatalf("reorder proj1 before chatB: status=%d", code)
	}

	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var wsPayload string
	select {
	case wsPayload = <-wsCh:
	case <-waitCtx.Done():
		t.Fatalf("timed out waiting for guild_workspace NOTIFY: %v", waitCtx.Err())
	}
	var payload struct {
		OrgID  string   `json:"org_id"`
		UserID string   `json:"user_id"`
		Parts  []string `json:"parts"`
	}
	if err := json.Unmarshal([]byte(wsPayload), &payload); err != nil {
		t.Fatalf("decode workspace notify: %v", err)
	}
	hasChats, hasProjects := false, false
	for _, p := range payload.Parts {
		if p == "chats" {
			hasChats = true
		}
		if p == "projects" {
			hasProjects = true
		}
	}
	if payload.UserID != f.alice.ID || !hasChats || !hasProjects {
		t.Fatalf("expected guild_workspace parts [chats, projects] for alice, got %+v", payload)
	}

	readCombinedOrder := func() []string {
		t.Helper()
		rows, err := f.store.Pool().Query(ctx,
			`SELECT id::text FROM (
			   SELECT id, pin_rank, pinned_at FROM chats
			   WHERE org_id = $1 AND user_id = $2 AND pinned_at IS NOT NULL AND deleted_at IS NULL
			   UNION ALL
			   SELECT id, pin_rank, pinned_at FROM projects
			   WHERE org_id = $1 AND user_id = $2 AND pinned_at IS NOT NULL
			 ) u
			 ORDER BY pin_rank ASC NULLS FIRST, pinned_at DESC, id ASC`,
			f.orgID, f.alice.ID,
		)
		if err != nil {
			t.Fatalf("query combined pin order: %v", err)
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("scan pin id: %v", err)
			}
			ids = append(ids, id)
		}
		return ids
	}

	want1 := []string{proj1ID, chatB.ID, chatA.ID, proj2ID}
	got1 := readCombinedOrder()
	for i := range want1 {
		if len(got1) != len(want1) || got1[i] != want1[i] {
			t.Fatalf("combined pin order after move 1: got=%v want=%v", got1, want1)
		}
	}

	// Move chatB AFTER project proj2 -> [proj1, chatA, proj2, chatB].
	if code := reorder(chatB.ID, proj2ID, true); code != http.StatusOK {
		t.Fatalf("reorder chatB after proj2: status=%d", code)
	}
	want2 := []string{proj1ID, chatA.ID, proj2ID, chatB.ID}
	got2 := readCombinedOrder()
	for i := range want2 {
		if len(got2) != len(want2) || got2[i] != want2[i] {
			t.Fatalf("combined pin order after move 2: got=%v want=%v", got2, want2)
		}
	}

	// Unpinned project cannot be reordered -> 404.
	if code := reorder(unpinnedProjID, chatA.ID, false); code != http.StatusNotFound {
		t.Fatalf("expected 404 for unpinned project reorder, got %d", code)
	}

	// Bob's pinned chat rank must remain untouched.
	var bobRank int
	if err := f.store.Pool().QueryRow(ctx, `SELECT pin_rank FROM chats WHERE id = $1`, bobChat.ID).Scan(&bobRank); err != nil {
		t.Fatalf("query bob pin_rank: %v", err)
	}
	if bobRank != 7 {
		t.Fatalf("expected bob pin_rank=7 untouched, got %d", bobRank)
	}
}

// TestDeleteThreadClosesAndStopsDescendantSubtree verifies that deleting a parent Thread
// recursively closes and soft-deletes all descendant agent-threads/chats, cancels their
// active runs and pending turn commands, leaves unrelated threads intact, and calls
// TurnRuntime.Stop on the root and every descendant Thread.
func TestDeleteThreadClosesAndStopsDescendantSubtree(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	agentID := crypto.UUIDv7()
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO agents (id, org_id, owner_user_id, name, model) VALUES ($1, $2, $3, 'Researcher', 'gpt-5')`,
		agentID, f.orgID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert agent: %v", err)
	}

	rootChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	childChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	grandchildChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	siblingChat, _ := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)

	rootThreadID := crypto.UUIDv7()
	childThreadID := crypto.UUIDv7()
	grandchildThreadID := crypto.UUIDv7()
	siblingThreadID := crypto.UUIDv7()

	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO agent_threads (id, agent_id, chat_id, user_id, parent_thread_id, depth, type)
		 VALUES
		   ($1, $5, $6, $10, NULL, 0, 'user'),
		   ($2, $5, $7, $10, $1,   1, 'subagent'),
		   ($3, $5, $8, $10, $2,   2, 'subagent'),
		   ($4, $5, $9, $10, NULL, 0, 'user')`,
		rootThreadID, childThreadID, grandchildThreadID, siblingThreadID,
		agentID, rootChat.ID, childChat.ID, grandchildChat.ID, siblingChat.ID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert agent_threads: %v", err)
	}

	// Mark all four chats generating=true, add active agent_runs, and queue pending turn_commands.
	for _, cid := range []string{rootChat.ID, childChat.ID, grandchildChat.ID, siblingChat.ID} {
		if err := f.store.SetGenerating(ctx, f.orgID, f.alice.ID, cid, true); err != nil {
			t.Fatalf("SetGenerating(%s): %v", cid, err)
		}
		if _, err := f.store.AcceptTurnCommand(ctx, crypto.UUIDv7(), f.orgID, f.alice.ID, cid,
			map[string]any{"content": "pending work"},
			threads.TurnPayload{UserMessage: "pending work", KagentTarget: "kagent/guild-assistant"},
			false,
		); err != nil {
			t.Fatalf("AcceptTurnCommand(%s): %v", cid, err)
		}
	}
	rootRunID := crypto.UUIDv7()
	childRunID := crypto.UUIDv7()
	grandchildRunID := crypto.UUIDv7()
	siblingRunID := crypto.UUIDv7()
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO agent_runs (id, agent_id, thread_id, user_id, trigger, status)
		 VALUES
		   ($1, $5, $6, $10, 'message', 'running'),
		   ($2, $5, $7, $10, 'delegation', 'running'),
		   ($3, $5, $8, $10, 'delegation', 'queued'),
		   ($4, $5, $9, $10, 'message', 'running')`,
		rootRunID, childRunID, grandchildRunID, siblingRunID,
		agentID, rootThreadID, childThreadID, grandchildThreadID, siblingThreadID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert agent_runs: %v", err)
	}

	// Bob cannot delete Alice's thread.
	if _, _, err := f.store.DeleteChat(ctx, f.orgID, rootChat.ID, f.bob); err == nil {
		t.Fatal("expected DeleteChat by non-owner bob to fail")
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

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/threads/"+rootChat.ID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE thread status=%d body=%s", rec.Code, rec.Body.String())
	}
	var deletedRow threads.ChatRow
	if err := json.Unmarshal(rec.Body.Bytes(), &deletedRow); err != nil {
		t.Fatalf("decode deleted row: %v", err)
	}
	if !deletedRow.Deleted {
		t.Fatalf("expected deleted=true in response, got %+v", deletedRow)
	}

	// Verify root, child, and grandchild chats are soft-deleted and stopped, while sibling is untouched.
	for _, tc := range []struct {
		name        string
		chatID      string
		wantDeleted bool
	}{
		{"root", rootChat.ID, true},
		{"child", childChat.ID, true},
		{"grandchild", grandchildChat.ID, true},
		{"sibling", siblingChat.ID, false},
	} {
		var deleted, generating bool
		if err := f.store.Pool().QueryRow(ctx,
			`SELECT deleted_at IS NOT NULL, generating FROM chats WHERE id = $1`, tc.chatID,
		).Scan(&deleted, &generating); err != nil {
			t.Fatalf("query chat %s: %v", tc.name, err)
		}
		if deleted != tc.wantDeleted {
			t.Fatalf("chat %s: deleted=%v want=%v", tc.name, deleted, tc.wantDeleted)
		}
		if tc.wantDeleted && generating {
			t.Fatalf("chat %s: expected generating=false after delete", tc.name)
		}
		if !tc.wantDeleted && !generating {
			t.Fatalf("chat %s: expected sibling generating=true untouched", tc.name)
		}
	}

	// Verify all subtree agent_threads are closed and sibling remains open.
	for _, tc := range []struct {
		name       string
		threadID   string
		wantClosed bool
	}{
		{"root", rootThreadID, true},
		{"child", childThreadID, true},
		{"grandchild", grandchildThreadID, true},
		{"sibling", siblingThreadID, false},
	} {
		var closed bool
		if err := f.store.Pool().QueryRow(ctx,
			`SELECT closed_at IS NOT NULL FROM agent_threads WHERE id = $1`, tc.threadID,
		).Scan(&closed); err != nil {
			t.Fatalf("query agent_threads %s: %v", tc.name, err)
		}
		if closed != tc.wantClosed {
			t.Fatalf("agent_thread %s: closed=%v want=%v", tc.name, closed, tc.wantClosed)
		}
	}

	// Verify all subtree agent_runs are cancelled while sibling stays running.
	for _, tc := range []struct {
		name       string
		runID      string
		wantStatus string
	}{
		{"root", rootRunID, "cancelled"},
		{"child", childRunID, "cancelled"},
		{"grandchild", grandchildRunID, "cancelled"},
		{"sibling", siblingRunID, "running"},
	} {
		var status string
		if err := f.store.Pool().QueryRow(ctx,
			`SELECT status FROM agent_runs WHERE id = $1`, tc.runID,
		).Scan(&status); err != nil {
			t.Fatalf("query agent_runs %s: %v", tc.name, err)
		}
		if status != tc.wantStatus {
			t.Fatalf("agent_run %s: status=%q want=%q", tc.name, status, tc.wantStatus)
		}
	}

	// Verify pending turn_commands are cancelled across the entire subtree while sibling stays pending.
	for _, tc := range []struct {
		name       string
		chatID     string
		wantStatus string
	}{
		{"root", rootChat.ID, "cancelled"},
		{"child", childChat.ID, "cancelled"},
		{"grandchild", grandchildChat.ID, "cancelled"},
		{"sibling", siblingChat.ID, "pending"},
	} {
		var status string
		if err := f.store.Pool().QueryRow(ctx,
			`SELECT status FROM turn_commands WHERE chat_id = $1`, tc.chatID,
		).Scan(&status); err != nil {
			t.Fatalf("query turn_commands %s: %v", tc.name, err)
		}
		if status != tc.wantStatus {
			t.Fatalf("turn_commands %s: status=%q want=%q", tc.name, status, tc.wantStatus)
		}
	}

	// Verify TurnRuntime.Stop was called for root, child, and grandchild, and NOT sibling.
	stoppedSet := make(map[string]bool)
	for _, id := range rt.stoppedIDs {
		stoppedSet[id] = true
	}
	for _, id := range []string{rootChat.ID, childChat.ID, grandchildChat.ID} {
		if !stoppedSet[id] {
			t.Fatalf("expected runtime.Stop called for %s; got stoppedIDs=%v", id, rt.stoppedIDs)
		}
	}
	if stoppedSet[siblingChat.ID] {
		t.Fatalf("did not expect runtime.Stop called for unrelated sibling %s", siblingChat.ID)
	}
}

func TestAdmitNextKagentSnapshotsMachineBindingAndBlocksSetProject(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	pool := f.store.Pool()

	machineA := "machine-alice-bind-a"
	machineB := "machine-alice-bind-b"
	projectA := crypto.UUIDv7()
	projectB := crypto.UUIDv7()
	folderA := "/home/user/workspace/project-a"
	folderB := "/home/user/workspace/project-b"

	for _, m := range []struct {
		id, label string
	}{
		{machineA, "WORKSTATION-A"},
		{machineB, "WORKSTATION-B"},
	} {
		if _, err := pool.Exec(ctx,
			`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2, $3, $4)`,
			m.id, f.orgID, f.alice.ID, m.label,
		); err != nil {
			t.Fatalf("insert machine %s: %v", m.id, err)
		}
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id)
		 VALUES ($1, $3, $4, 'Project A', $5, $6),
		        ($2, $3, $4, 'Project B', $7, $8)`,
		projectA, projectB, f.orgID, f.alice.ID, folderA, machineA, folderB, machineB,
	); err != nil {
		t.Fatalf("insert projects: %v", err)
	}

	// Create a Thread bound to Project A.
	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, &projectA)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	// Queue a Turn and admit it: AdmitNextKagent must snapshot machine_binding onto turn_commands.payload.
	cmdID := crypto.UUIDv7()
	if _, err := f.store.AcceptTurnCommand(ctx, cmdID, f.orgID, f.alice.ID, chat.ID,
		threads.SubmitTurnRequest{MessageID: cmdID, Content: "write file"},
		threads.TurnPayload{
			UserMessage:  "write file",
			KagentTarget: "kagent/guild-assistant",
		},
		false,
	); err != nil {
		t.Fatalf("AcceptTurnCommand: %v", err)
	}

	admitted, err := f.store.AdmitNextKagent(ctx, chat.ID)
	if err != nil || admitted == nil {
		t.Fatalf("AdmitNextKagent: admitted=%v err=%v", admitted, err)
	}
	if admitted.MachineBinding == nil {
		t.Fatalf("expected admitted.MachineBinding to be populated, got nil")
	}
	if admitted.MachineBinding.ProjectID != projectA ||
		admitted.MachineBinding.MachineID != machineA ||
		admitted.MachineBinding.FolderPath != folderA {
		t.Fatalf("unexpected admitted.MachineBinding: %+v", admitted.MachineBinding)
	}

	// Verify persisted JSON in turn_commands.payload->'machine_binding'.
	var rawBinding []byte
	if err := pool.QueryRow(ctx,
		`SELECT payload->'machine_binding' FROM turn_commands WHERE id = $1`,
		cmdID,
	).Scan(&rawBinding); err != nil {
		t.Fatalf("select machine_binding: %v", err)
	}
	var stored struct {
		ProjectID  string `json:"project_id"`
		MachineID  string `json:"machine_id"`
		FolderPath string `json:"folder_path"`
	}
	if err := json.Unmarshal(rawBinding, &stored); err != nil {
		t.Fatalf("unmarshal stored machine_binding (%s): %v", string(rawBinding), err)
	}
	if stored.ProjectID != projectA || stored.MachineID != machineA || stored.FolderPath != folderA {
		t.Fatalf("unexpected persisted machine_binding: %+v (raw=%s)", stored, string(rawBinding))
	}

	// Verify AppendEvent stamps machine_binding target onto project_write approval_request events.
	taskID := "task-bind-1"
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET kagent_task_id = $2 WHERE id = $1`, cmdID, taskID); err != nil {
		t.Fatalf("set kagent_task_id: %v", err)
	}
	ev, _, err := f.store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "approval_request", map[string]any{
		"type":      "approval_request",
		"call_id":   "kagent:" + taskID + ":call-1",
		"name":      "project_write",
		"arguments": `{"content":"hi","path":"a.txt"}`,
	})
	if err != nil {
		t.Fatalf("AppendEvent approval_request: %v", err)
	}
	var reqEv map[string]any
	if err := json.Unmarshal(ev.Event, &reqEv); err != nil {
		t.Fatalf("unmarshal approval_request: %v", err)
	}
	if reqEv["project_id"] != projectA || reqEv["machine_id"] != machineA || reqEv["folder_path"] != folderA {
		t.Fatalf("expected approval_request stamped with immutable target, got %v", reqEv)
	}

	// SetProject MUST reject with 409 turn_in_progress while the Turn is running (both switch and unbind).
	if _, err := f.store.SetProject(ctx, f.orgID, chat.ID, f.alice, &projectB); err == nil {
		t.Fatalf("expected SetProject(projectB) to fail while turn is running")
	} else {
		var apiErr *threads.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || apiErr.Code != "turn_in_progress" {
			t.Fatalf("expected 409 turn_in_progress on running turn, got %T %v", err, err)
		}
	}
	if _, err := f.store.SetProject(ctx, f.orgID, chat.ID, f.alice, nil); err == nil {
		t.Fatalf("expected SetProject(nil) to fail while turn is running")
	} else {
		var apiErr *threads.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || apiErr.Code != "turn_in_progress" {
			t.Fatalf("expected 409 turn_in_progress on unbind during running turn, got %T %v", err, err)
		}
	}

	// SetProject MUST ALSO reject while a Turn is in 'submitted' status.
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET status = 'submitted' WHERE id = $1`, cmdID); err != nil {
		t.Fatalf("set status=submitted: %v", err)
	}
	if _, err := f.store.SetProject(ctx, f.orgID, chat.ID, f.alice, &projectB); err == nil {
		t.Fatalf("expected SetProject(projectB) to fail while turn is submitted")
	} else {
		var apiErr *threads.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || apiErr.Code != "turn_in_progress" {
			t.Fatalf("expected 409 turn_in_progress on submitted turn, got %T %v", err, err)
		}
	}

	// Finish the Turn -> SetProject MUST now succeed.
	if _, err := pool.Exec(ctx, `UPDATE turn_commands SET status = 'running' WHERE id = $1`, cmdID); err != nil {
		t.Fatalf("restore status=running: %v", err)
	}
	if _, err := f.store.FinishCommand(ctx, chat.ID, f.orgID, f.alice.ID, cmdID, admitted.InvocationID, "completed"); err != nil {
		t.Fatalf("FinishCommand: %v", err)
	}
	updatedChat, err := f.store.SetProject(ctx, f.orgID, chat.ID, f.alice, &projectB)
	if err != nil {
		t.Fatalf("SetProject after turn completion failed: %v", err)
	}
	if updatedChat.ProjectID == nil || *updatedChat.ProjectID != projectB {
		t.Fatalf("expected project_id=%s after completion, got %v", projectB, updatedChat.ProjectID)
	}

	// Unbound chat leaves MachineBinding nil on admission.
	unboundChat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat unbound: %v", err)
	}
	unboundCmdID := crypto.UUIDv7()
	if _, err := f.store.AcceptTurnCommand(ctx, unboundCmdID, f.orgID, f.alice.ID, unboundChat.ID,
		threads.SubmitTurnRequest{MessageID: unboundCmdID, Content: "hello"},
		threads.TurnPayload{UserMessage: "hello", KagentTarget: "kagent/guild-assistant"},
		false,
	); err != nil {
		t.Fatalf("AcceptTurnCommand unbound: %v", err)
	}
	unboundAdmitted, err := f.store.AdmitNextKagent(ctx, unboundChat.ID)
	if err != nil || unboundAdmitted == nil {
		t.Fatalf("AdmitNextKagent unbound: %v %v", unboundAdmitted, err)
	}
	if unboundAdmitted.MachineBinding != nil {
		t.Fatalf("expected nil MachineBinding on unbound chat, got %+v", unboundAdmitted.MachineBinding)
	}
}

func TestUsageEventsTeamAttribution(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	pool := f.store.Pool()

	teamBetaID := crypto.UUIDv7()
	teamAlphaID := crypto.UUIDv7()
	// Insert Team Beta first with a later created_at to verify ordering uses created_at ASC, id ASC.
	if _, err := pool.Exec(ctx,
		`INSERT INTO teams (id, org_id, name, created_at) VALUES
		   ($1, $3, 'Team Beta',  '2026-02-01T00:00:00Z'),
		   ($2, $3, 'Team Alpha', '2026-01-01T00:00:00Z')`,
		teamBetaID, teamAlphaID, f.orgID,
	); err != nil {
		t.Fatalf("insert teams: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO team_members (team_id, user_id) VALUES ($1, $3), ($2, $3)`,
		teamBetaID, teamAlphaID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert team_members: %v", err)
	}

	aliceChat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat alice: %v", err)
	}
	bobChat, err := f.store.CreateChat(ctx, f.orgID, f.bob.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat bob: %v", err)
	}
	inTok := int64(500)
	outTok := int64(120)

	// 1. Nil TeamID for a Member in two Teams resolves to the earliest-created Team.
	if ins, err := f.store.RecordUsageEvent(ctx, threads.UsageEventInput{
		OrgID:        f.orgID,
		UserID:       &f.alice.ID,
		ChatID:       &aliceChat.ID,
		ExecutionKey: "kagent:team-resolve-default",
		Model:        "gpt-5",
		InputTokens:  &inTok,
		OutputTokens: &outTok,
		TokenKnown:   true,
	}); err != nil || !ins {
		t.Fatalf("RecordUsageEvent alice default: ins=%v err=%v", ins, err)
	}

	// 2. RecordUsageEventTx resolves the same earliest-created Team atomically inside a tx.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if ins, err := threads.RecordUsageEventTx(ctx, tx, threads.UsageEventInput{
		OrgID:        f.orgID,
		UserID:       &f.alice.ID,
		ChatID:       &aliceChat.ID,
		ExecutionKey: "kagent:team-resolve-tx",
		Model:        "gpt-5",
		InputTokens:  &inTok,
		OutputTokens: &outTok,
		TokenKnown:   true,
	}); err != nil || !ins {
		_ = tx.Rollback(ctx)
		t.Fatalf("RecordUsageEventTx alice default: ins=%v err=%v", ins, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit tx: %v", err)
	}

	// 3. Explicit TeamID is preserved verbatim.
	if ins, err := f.store.RecordUsageEvent(ctx, threads.UsageEventInput{
		OrgID:        f.orgID,
		UserID:       &f.alice.ID,
		TeamID:       &teamBetaID,
		ChatID:       &aliceChat.ID,
		ExecutionKey: "kagent:team-explicit",
		Model:        "gpt-5",
		InputTokens:  &inTok,
		OutputTokens: &outTok,
		TokenKnown:   true,
	}); err != nil || !ins {
		t.Fatalf("RecordUsageEvent alice explicit: ins=%v err=%v", ins, err)
	}

	// 4. Member belonging to no Team stores NULL team_id.
	if ins, err := f.store.RecordUsageEvent(ctx, threads.UsageEventInput{
		OrgID:        f.orgID,
		UserID:       &f.bob.ID,
		ChatID:       &bobChat.ID,
		ExecutionKey: "kagent:team-none",
		Model:        "gpt-5",
		InputTokens:  &inTok,
		OutputTokens: &outTok,
		TokenKnown:   true,
	}); err != nil || !ins {
		t.Fatalf("RecordUsageEvent bob none: ins=%v err=%v", ins, err)
	}

	checkTeam := func(execKey string, want *string) {
		t.Helper()
		var got *string
		if err := pool.QueryRow(ctx,
			`SELECT team_id::text FROM usage_events WHERE execution_key = $1`,
			execKey,
		).Scan(&got); err != nil {
			t.Fatalf("query usage_events[%s]: %v", execKey, err)
		}
		if want == nil {
			if got != nil {
				t.Fatalf("usage_events[%s] team_id: want nil, got %q", execKey, *got)
			}
			return
		}
		if got == nil || *got != *want {
			t.Fatalf("usage_events[%s] team_id: want %q, got %v", execKey, *want, got)
		}
	}

	checkTeam("kagent:team-resolve-default", &teamAlphaID)
	checkTeam("kagent:team-resolve-tx", &teamAlphaID)
	checkTeam("kagent:team-explicit", &teamBetaID)
	checkTeam("kagent:team-none", nil)
}

func TestChatRowBlockedProjection(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	pool := f.store.Pool()

	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	assertBlocked := func(step string, want bool) {
		t.Helper()
		row, err := f.store.GetChatListRow(ctx, f.orgID, f.alice.ID, chat.ID)
		if err != nil {
			t.Fatalf("%s: GetChatListRow: %v", step, err)
		}
		if row.Blocked != want {
			t.Fatalf("%s: GetChatListRow.Blocked = %v, want %v", step, row.Blocked, want)
		}
		rows, err := f.store.ListChats(ctx, f.orgID, f.alice.ID, false)
		if err != nil {
			t.Fatalf("%s: ListChats: %v", step, err)
		}
		found := false
		for _, r := range rows {
			if r.ID == chat.ID {
				found = true
				if r.Blocked != want {
					t.Fatalf("%s: ListChats[%s].Blocked = %v, want %v", step, chat.ID, r.Blocked, want)
				}
			}
		}
		if !found {
			t.Fatalf("%s: chat %s not found in ListChats", step, chat.ID)
		}
	}

	// 1. Fresh chat is not blocked.
	assertBlocked("fresh chat", false)

	// 2. Pending approval_request blocks the thread.
	if _, _, err := f.store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "approval_request", map[string]any{
		"type":    "approval_request",
		"call_id": "kagent:t1:c1",
		"name":    "project_exec",
	}); err != nil {
		t.Fatalf("append approval_request: %v", err)
	}
	assertBlocked("pending approval_request", true)

	// 3. Matching approval_decision clears the blocked state.
	if _, _, err := f.store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "approval_decision", map[string]any{
		"type":     "approval_decision",
		"call_id":  "kagent:t1:c1",
		"approved": true,
	}); err != nil {
		t.Fatalf("append approval_decision: %v", err)
	}
	assertBlocked("settled approval_decision", false)

	// 4. Stale undecided approval_request (>10 minutes old) does not block.
	staleApprovalID := crypto.UUIDv7()
	if _, _, err := f.store.AppendEvent(ctx, chat.ID, staleApprovalID, "approval_request", map[string]any{
		"type":    "approval_request",
		"call_id": "kagent:t1:stale",
		"name":    "project_exec",
	}); err != nil {
		t.Fatalf("append stale approval_request: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE thread_events SET created_at = now() - interval '15 minutes' WHERE id = $1`,
		staleApprovalID,
	); err != nil {
		t.Fatalf("backdate approval_request: %v", err)
	}
	assertBlocked("expired approval_request", false)

	// 5. Active generating kagent Turn with unanswered question_request blocks the thread.
	turnID := crypto.UUIDv7()
	if _, err := f.store.AcceptTurnCommand(ctx, turnID, f.orgID, f.alice.ID, chat.ID,
		threads.SubmitTurnRequest{MessageID: turnID, Content: "please ask before proceeding"},
		threads.TurnPayload{UserMessage: "please ask before proceeding", KagentTarget: "kagent/guild-assistant"},
		false,
	); err != nil {
		t.Fatalf("AcceptTurnCommand: %v", err)
	}
	cmd, err := f.store.AdmitNextKagent(ctx, chat.ID)
	if err != nil || cmd == nil || cmd.ID != turnID {
		t.Fatalf("AdmitNextKagent: cmd=%v err=%v", cmd, err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE turn_commands SET invocation_id = 'kagent:inv-1' WHERE id = $1`,
		turnID,
	); err != nil {
		t.Fatalf("set invocation_id: %v", err)
	}
	if _, _, err := f.store.AppendEvent(ctx, chat.ID, turnID, "user_message", map[string]any{
		"type":        "user_message",
		"content":     "please ask before proceeding",
		"attachments": []any{},
	}); err != nil {
		t.Fatalf("append user_message: %v", err)
	}
	if _, _, err := f.store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "question_request", map[string]any{
		"type":       "question_request",
		"request_id": "q-1",
		"questions":  []map[string]any{{"question": "Proceed?", "options": []map[string]string{{"label": "Yes"}}}},
	}); err != nil {
		t.Fatalf("append question_request: %v", err)
	}
	assertBlocked("active turn unanswered question_request", true)

	// 6. Answering the question clears the blocked state.
	if _, _, err := f.store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "question_answer", map[string]any{
		"type":       "question_answer",
		"request_id": "q-1",
		"answers":    [][]string{{"Yes"}},
	}); err != nil {
		t.Fatalf("append question_answer: %v", err)
	}
	assertBlocked("answered question_request", false)

	// 7. Finishing the active Turn clears blocked even if a subsequent question was unanswered.
	if _, _, err := f.store.AppendEvent(ctx, chat.ID, crypto.UUIDv7(), "question_request", map[string]any{
		"type":       "question_request",
		"request_id": "q-2",
		"questions":  []map[string]any{{"question": "Confirm?", "options": []map[string]string{{"label": "Yes"}}}},
	}); err != nil {
		t.Fatalf("append second question_request: %v", err)
	}
	assertBlocked("second unanswered question_request", true)

	if _, err := f.store.FinishCommand(ctx, chat.ID, f.orgID, f.alice.ID, turnID, "kagent:inv-1", "completed"); err != nil {
		t.Fatalf("FinishCommand: %v", err)
	}
	assertBlocked("finished turn with unanswered question_request", false)
}

func TestSubmitTurnRejectsAgentOverrideAndStripsUnattended(t *testing.T) {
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

	// 1. Direct JSON decoding into SubmitTurnRequest ignores server-internal fields.
	var decoded threads.SubmitTurnRequest
	if err := json.Unmarshal([]byte(`{"content":"hello","kagent_agent":"kagent/other-agent","unattended":true}`), &decoded); err != nil {
		t.Fatalf("json.Unmarshal SubmitTurnRequest: %v", err)
	}
	if decoded.KagentAgent != "" || decoded.Unattended {
		t.Fatalf("expected KagentAgent and Unattended ignored by JSON decode, got %+v", decoded)
	}

	// 2. Public POST /api/v1/threads/{id}/turns with kagent_agent is rejected with 409 thread_agent_locked.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"kagent_agent", `{"content":"hello","kagent_agent":"kagent/other-agent"}`},
		{"force_kagent_target", `{"content":"hello","force_kagent_target":true}`},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+chat.ID+"/turns", bytes.NewBufferString(tc.body)))
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s: expected 409 Conflict, got %d body=%s", tc.name, rec.Code, rec.Body.String())
		}
		var errResp struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
			t.Fatalf("%s: decode error response: %v", tc.name, err)
		}
		if errResp.Error.Code != "thread_agent_locked" {
			t.Fatalf("%s: expected error code thread_agent_locked, got %q (body=%s)", tc.name, errResp.Error.Code, rec.Body.String())
		}
		if rt.submitCalls != 0 {
			t.Fatalf("%s: expected TurnRuntime.Submit not called, got %d calls", tc.name, rt.submitCalls)
		}
	}

	// 3. Public POST /api/v1/threads/{id}/turns with unattended=true strips Unattended and KagentAgent.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+chat.ID+"/turns", bytes.NewBufferString(`{"content":"hello","unattended":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("unattended body: expected 200 OK, got %d body=%s", rec.Code, rec.Body.String())
	}
	if rt.submitCalls != 1 {
		t.Fatalf("expected 1 Submit call, got %d", rt.submitCalls)
	}
	if rt.lastReq.Unattended || rt.lastReq.KagentAgent != "" || rt.lastReq.Content != "hello" {
		t.Fatalf("expected stripped Unattended/KagentAgent and content='hello', got %+v", rt.lastReq)
	}

	// 4. Normal public POST /api/v1/threads/{id}/turns succeeds as before.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+chat.ID+"/turns", bytes.NewBufferString(`{"content":"hello"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("normal turn: expected 200 OK, got %d body=%s", rec.Code, rec.Body.String())
	}
	var ack map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &ack); err != nil {
		t.Fatalf("decode ack: %v", err)
	}
	if ack["accepted"] != true {
		t.Fatalf("expected accepted=true, got %v", ack)
	}
	if rt.submitCalls != 2 || rt.lastReq.Unattended || rt.lastReq.KagentAgent != "" || rt.lastReq.Content != "hello" {
		t.Fatalf("unexpected normal submit state: calls=%d req=%+v", rt.submitCalls, rt.lastReq)
	}
}

// TestQueuedAttachmentsScopedToThread verifies Finding #71:
//   - Submitting a turn/queued turn with another Member's or another Thread's
//     attachment UUID (or missing/malformed ID) is rejected before command
//     acceptance at both the Store and HTTP entry points.
//   - Even if a queued turn_commands row already holds a foreign attachment UUID
//     in PostgreSQL, CaptureThreadState does NOT leak another Thread's metadata.
//   - Valid attachments belonging to the same Thread (single and duplicate IDs)
//     continue to work normally.
func TestQueuedAttachmentsScopedToThread(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	aliceChat1, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat aliceChat1: %v", err)
	}
	aliceChat2, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat aliceChat2: %v", err)
	}
	bobChat, err := f.store.CreateChat(ctx, f.orgID, f.bob.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat bobChat: %v", err)
	}

	aliceAttID := crypto.UUIDv7()
	aliceAtt, err := f.store.CreateUserAttachment(
		ctx, aliceAttID, f.orgID, aliceChat1.ID, f.alice.ID,
		"alice-notes.txt", "text/plain", 128,
		threads.AttachmentObjectKey(f.orgID, aliceAttID, "alice-notes.txt"),
	)
	if err != nil {
		t.Fatalf("CreateUserAttachment alice: %v", err)
	}

	aliceOtherAttID := crypto.UUIDv7()
	if _, err := f.store.CreateUserAttachment(
		ctx, aliceOtherAttID, f.orgID, aliceChat2.ID, f.alice.ID,
		"alice-other-thread.txt", "text/plain", 64,
		threads.AttachmentObjectKey(f.orgID, aliceOtherAttID, "alice-other-thread.txt"),
	); err != nil {
		t.Fatalf("CreateUserAttachment aliceChat2: %v", err)
	}

	bobAttID := crypto.UUIDv7()
	if _, err := f.store.CreateUserAttachment(
		ctx, bobAttID, f.orgID, bobChat.ID, f.bob.ID,
		"bob-secret-payroll.pdf", "application/pdf", 98765,
		threads.AttachmentObjectKey(f.orgID, bobAttID, "bob-secret-payroll.pdf"),
	); err != nil {
		t.Fatalf("CreateUserAttachment bob: %v", err)
	}

	assertAPIStatus := func(t *testing.T, err error, wantStatus int) {
		t.Helper()
		if err == nil {
			t.Fatalf("expected error with status %d, got nil", wantStatus)
		}
		var apiErr *threads.APIError
		if !errors.As(err, &apiErr) {
			t.Fatalf("expected *threads.APIError(%d), got %T: %v", wantStatus, err, err)
		}
		if apiErr.HTTPStatus() != wantStatus {
			t.Fatalf("expected status %d, got %d (%s)", wantStatus, apiErr.HTTPStatus(), apiErr.Message)
		}
	}

	// 1. Store-level rejection in AcceptTurnCommand before inserting any row.
	rejectCases := []struct {
		name       string
		ids        []string
		wantStatus int
	}{
		{"other_member_attachment", []string{bobAttID}, http.StatusNotFound},
		{"same_member_other_thread", []string{aliceOtherAttID}, http.StatusNotFound},
		{"mix_own_and_foreign", []string{aliceAtt.ID, bobAttID}, http.StatusNotFound},
		{"missing_uuid", []string{crypto.UUIDv7()}, http.StatusNotFound},
		{"malformed_uuid", []string{"not-a-uuid"}, http.StatusBadRequest},
	}
	for _, tc := range rejectCases {
		t.Run("store_"+tc.name, func(t *testing.T) {
			cmdID := crypto.UUIDv7()
			req := threads.SubmitTurnRequest{MessageID: cmdID, Content: "probe", AttachmentIDs: tc.ids}
			_, err := f.store.AcceptTurnCommand(ctx, cmdID, f.orgID, f.alice.ID, aliceChat1.ID, req, threads.TurnPayload{
				UserMessage:   "probe",
				AttachmentIDs: tc.ids,
				KagentTarget:  "kagent/guild-assistant",
			}, false)
			assertAPIStatus(t, err, tc.wantStatus)

			stored, getErr := f.store.GetTurnCommand(ctx, cmdID, aliceChat1.ID)
			if getErr != nil {
				t.Fatalf("GetTurnCommand: %v", getErr)
			}
			if stored != nil {
				t.Fatalf("expected rejected turn command not to be persisted, got %+v", stored)
			}
		})
	}

	// 2. HTTP-level rejection before TurnRuntime.Submit is invoked.
	rt := &stubTurnRuntime{}
	handler := threads.NewHandler(f.store, f.objs, f.cfg, rt, nil)
	mux := http.NewServeMux()
	requireAlice := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	handler.RegisterRoutes(mux, requireAlice)

	for _, tc := range rejectCases {
		t.Run("http_"+tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{
				"content":        "probe",
				"attachment_ids": tc.ids,
			})
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+aliceChat1.ID+"/turns", bytes.NewReader(body)))
			if rec.Code != tc.wantStatus {
				t.Fatalf("expected HTTP %d, got %d body=%s", tc.wantStatus, rec.Code, rec.Body.String())
			}
			if rt.submitCalls != 0 {
				t.Fatalf("expected TurnRuntime.Submit not called on rejected attachment, got %d calls", rt.submitCalls)
			}
		})
	}

	// 3. Valid attachments belonging to the same Thread work (single and duplicate IDs).
	validCases := []struct {
		name    string
		ids     []string
		wantLen int
	}{
		{"single", []string{aliceAtt.ID}, 1},
		{"duplicate_ids", []string{aliceAtt.ID, strings.ToUpper(aliceAtt.ID)}, 2},
	}
	for _, tc := range validCases {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			// HTTP accepts valid attachments.
			prevCalls := rt.submitCalls
			body, _ := json.Marshal(map[string]any{
				"content":        "valid turn",
				"attachment_ids": tc.ids,
			})
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/threads/"+aliceChat1.ID+"/turns", bytes.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("HTTP valid attachment expected 200, got %d body=%s", rec.Code, rec.Body.String())
			}
			if rt.submitCalls != prevCalls+1 {
				t.Fatalf("expected TurnRuntime.Submit called once, got delta=%d", rt.submitCalls-prevCalls)
			}

			// Store accepts valid attachments and CaptureThreadState returns their metadata.
			cmdID := crypto.UUIDv7()
			req := threads.SubmitTurnRequest{MessageID: cmdID, Content: "queued valid", AttachmentIDs: tc.ids}
			if _, err := f.store.AcceptTurnCommand(ctx, cmdID, f.orgID, f.alice.ID, aliceChat1.ID, req, threads.TurnPayload{
				UserMessage:   "queued valid",
				AttachmentIDs: tc.ids,
				KagentTarget:  "kagent/guild-assistant",
			}, false); err != nil {
				t.Fatalf("AcceptTurnCommand valid (%s): %v", tc.name, err)
			}

			snap, err := f.store.CaptureThreadState(ctx, f.orgID, aliceChat1.ID, f.alice, threads.LiveBuffers{}, false)
			if err != nil {
				t.Fatalf("CaptureThreadState: %v", err)
			}
			var found *threads.QueuedInput
			for i := range snap.Queue {
				if snap.Queue[i].ID == cmdID {
					found = &snap.Queue[i]
					break
				}
			}
			if found == nil {
				t.Fatalf("expected queued command %s in snapshot queue", cmdID)
			}
			if len(found.Attachments) != tc.wantLen {
				t.Fatalf("expected %d attachments in snapshot, got %+v", tc.wantLen, found.Attachments)
			}
			for _, a := range found.Attachments {
				if a.ID != aliceAtt.ID || a.Filename != "alice-notes.txt" || a.ContentType != "text/plain" || a.SizeBytes != 128 {
					t.Fatalf("unexpected attachment metadata: %+v", a)
				}
			}
		})
	}

	// 4. Defense-in-depth: even if a queued turn_commands row in PostgreSQL already
	// contains a foreign attachment UUID, CaptureThreadState must NOT disclose its metadata.
	poisonCmdID := crypto.UUIDv7()
	poisonPayload, _ := json.Marshal(threads.TurnPayload{
		UserMessage:   "legacy poisoned row",
		AttachmentIDs: []string{aliceAtt.ID, bobAttID, aliceOtherAttID},
		KagentTarget:  "kagent/guild-assistant",
		SendMode:      "queue",
	})
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, stop_and_send)
		 VALUES ($1, $2, $3, $4, '{}'::jsonb, $5::jsonb, false)`,
		poisonCmdID, f.orgID, f.alice.ID, aliceChat1.ID, string(poisonPayload),
	); err != nil {
		t.Fatalf("insert poisoned turn_command: %v", err)
	}

	snap, err := f.store.CaptureThreadState(ctx, f.orgID, aliceChat1.ID, f.alice, threads.LiveBuffers{}, false)
	if err != nil {
		t.Fatalf("CaptureThreadState poisoned: %v", err)
	}
	var poisoned *threads.QueuedInput
	for i := range snap.Queue {
		if snap.Queue[i].ID == poisonCmdID {
			poisoned = &snap.Queue[i]
			break
		}
	}
	if poisoned == nil {
		t.Fatalf("expected poisoned command %s in snapshot queue", poisonCmdID)
	}
	if len(poisoned.Attachments) != 1 || poisoned.Attachments[0].ID != aliceAtt.ID {
		t.Fatalf("expected only aliceChat1 attachment in snapshot (no foreign leak), got %+v", poisoned.Attachments)
	}
}

func TestV09OccupancyUpgradedChatListDeleteBlockedAndApprovalBinding(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	pool := f.store.Pool()

	harnessID := crypto.UUIDv7()
	profileID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO harnesses (id, slug, label, image_ref) VALUES ($1, 'general', 'General', 'example.com/general:v09')`,
		harnessID,
	); err != nil {
		t.Fatalf("insert harness: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO profiles (id, org_id, slug, label, harness_id) VALUES ($1, $2, 'assistant', 'Assistant', $3)`,
		profileID, f.orgID, harnessID,
	); err != nil {
		t.Fatalf("insert profile: %v", err)
	}

	// 1. Upgraded chat with stale kagent_session_id + active_actor_uid returns live v0.9 occupancy.
	upgradedTitle := "Upgraded Thread"
	upgradedChat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &upgradedTitle, nil)
	if err != nil {
		t.Fatalf("CreateChat(upgraded): %v", err)
	}
	const staleKagentSess = "legacy-kagent-sess-1"
	const activeActorUID = "actor-v09-1"
	if _, err := pool.Exec(ctx,
		`UPDATE chats
		 SET kagent_agent = 'kagent/guild-assistant',
		     kagent_session_id = $2,
		     active_actor_uid = $3,
		     active_actor_name = 'actor-1'
		 WHERE id = $1`,
		upgradedChat.ID, staleKagentSess, activeActorUID,
	); err != nil {
		t.Fatalf("seed upgraded chat session columns: %v", err)
	}
	if ok, err := f.store.UpdateContextOccupancy(ctx, upgradedChat.ID, "unrelated-sess", 5000, 128000, "gpt-5"); err != nil || ok {
		t.Fatalf("expected unrelated session occupancy rejected, ok=%v err=%v", ok, err)
	}
	if ok, err := f.store.UpdateContextOccupancy(ctx, upgradedChat.ID, activeActorUID, 9600, 128000, "gpt-5"); err != nil || !ok {
		t.Fatalf("UpdateContextOccupancy(activeActorUID): ok=%v err=%v", ok, err)
	}
	occ, err := f.store.GetContextOccupancy(ctx, f.orgID, upgradedChat.ID)
	if err != nil || occ.Tokens == nil || *occ.Tokens != 9600 || occ.ContextLimit == nil || *occ.ContextLimit != 128000 || occ.SessionID == nil || *occ.SessionID != activeActorUID {
		t.Fatalf("expected live v0.9 occupancy on upgraded chat with stale kagent_session_id, got %+v err=%v", occ, err)
	}

	// 2. chatBlockedSQL matches runtime:% active turns with unanswered question_request.
	rtCmdID := crypto.UUIDv7()
	if _, err := f.store.AcceptTurnCommand(ctx, rtCmdID, f.orgID, f.alice.ID, upgradedChat.ID,
		threads.SubmitTurnRequest{MessageID: rtCmdID, Content: "ask me"},
		threads.TurnPayload{UserMessage: "ask me"},
		false,
	); err != nil {
		t.Fatalf("AcceptTurnCommand(runtime): %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE turn_commands SET status = 'running', invocation_id = 'runtime:1', runtime_run_id = $2 WHERE id = $1`,
		rtCmdID, rtCmdID,
	); err != nil {
		t.Fatalf("activate runtime turn_command: %v", err)
	}
	if err := f.store.SetGenerating(ctx, f.orgID, f.alice.ID, upgradedChat.ID, true); err != nil {
		t.Fatalf("SetGenerating(true): %v", err)
	}
	if _, _, err := f.store.AppendEvent(ctx, upgradedChat.ID, rtCmdID, "user_message", map[string]any{
		"type": "user_message", "content": "ask me", "attachments": []any{},
	}); err != nil {
		t.Fatalf("append user_message: %v", err)
	}
	if _, _, err := f.store.AppendEvent(ctx, upgradedChat.ID, crypto.UUIDv7(), "question_request", map[string]any{
		"type": "question_request", "request_id": "q-rt-1",
		"questions": []map[string]any{{"question": "Proceed?", "options": []map[string]string{{"label": "Yes"}}}},
	}); err != nil {
		t.Fatalf("append question_request: %v", err)
	}
	blockedRow, err := f.store.GetChatListRow(ctx, f.orgID, f.alice.ID, upgradedChat.ID)
	if err != nil || !blockedRow.Blocked {
		t.Fatalf("expected Blocked=true for runtime:%% turn with unanswered question_request, row=%+v err=%v", blockedRow, err)
	}
	if _, _, err := f.store.AppendEvent(ctx, upgradedChat.ID, crypto.UUIDv7(), "question_answer", map[string]any{
		"type": "question_answer", "request_id": "q-rt-1", "answers": [][]string{{"Yes"}},
	}); err != nil {
		t.Fatalf("append question_answer: %v", err)
	}
	unblockedRow, err := f.store.GetChatListRow(ctx, f.orgID, f.alice.ID, upgradedChat.ID)
	if err != nil || unblockedRow.Blocked {
		t.Fatalf("expected Blocked=false after question_answer, row=%+v err=%v", unblockedRow, err)
	}
	if _, err := f.store.FinishCommand(ctx, upgradedChat.ID, f.orgID, f.alice.ID, rtCmdID, "runtime:1", "completed"); err != nil {
		t.Fatalf("FinishCommand(runtime): %v", err)
	}

	// 2b. Restate native invocation_id (inv_...) also sets Blocked=true on unanswered question_request.
	restateCmdID := crypto.UUIDv7()
	if _, err := f.store.AcceptTurnCommand(ctx, restateCmdID, f.orgID, f.alice.ID, upgradedChat.ID,
		threads.SubmitTurnRequest{MessageID: restateCmdID, Content: "ask restate"},
		threads.TurnPayload{UserMessage: "ask restate"},
		false,
	); err != nil {
		t.Fatalf("AcceptTurnCommand(restate): %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE turn_commands SET status = 'running', invocation_id = 'inv_1restate001', runtime_run_id = $2 WHERE id = $1`,
		restateCmdID, restateCmdID,
	); err != nil {
		t.Fatalf("activate restate turn_command: %v", err)
	}
	if err := f.store.SetGenerating(ctx, f.orgID, f.alice.ID, upgradedChat.ID, true); err != nil {
		t.Fatalf("SetGenerating(true): %v", err)
	}
	if _, _, err := f.store.AppendEvent(ctx, upgradedChat.ID, restateCmdID, "user_message", map[string]any{
		"type": "user_message", "content": "ask restate", "attachments": []any{},
	}); err != nil {
		t.Fatalf("append restate user_message: %v", err)
	}
	if _, _, err := f.store.AppendEvent(ctx, upgradedChat.ID, crypto.UUIDv7(), "question_request", map[string]any{
		"type": "question_request", "request_id": "q-restate-1",
		"questions": []map[string]any{{"question": "Continue?", "choices": []string{"Yes"}}},
	}); err != nil {
		t.Fatalf("append restate question_request: %v", err)
	}
	restateBlocked, err := f.store.GetChatListRow(ctx, f.orgID, f.alice.ID, upgradedChat.ID)
	if err != nil || !restateBlocked.Blocked {
		t.Fatalf("expected Blocked=true for Restate turn with unanswered question_request, row=%+v err=%v", restateBlocked, err)
	}
	if _, _, err := f.store.AppendEvent(ctx, upgradedChat.ID, crypto.UUIDv7(), "question_answer", map[string]any{
		"type": "question_answer", "request_id": "q-restate-1", "answers": [][]string{{"Yes"}},
	}); err != nil {
		t.Fatalf("append restate question_answer: %v", err)
	}
	restateUnblocked, err := f.store.GetChatListRow(ctx, f.orgID, f.alice.ID, upgradedChat.ID)
	if err != nil || restateUnblocked.Blocked {
		t.Fatalf("expected Blocked=false after restate question_answer, row=%+v err=%v", restateUnblocked, err)
	}
	if _, err := f.store.FinishCommand(ctx, upgradedChat.ID, f.orgID, f.alice.ID, restateCmdID, "inv_1restate001", "completed"); err != nil {
		t.Fatalf("FinishCommand(restate): %v", err)
	}

	// 3. bindMachineApprovalTargetTx stamps machine_binding onto approval_request for runtime:<runID>:<call>.
	projID := crypto.UUIDv7()
	const machineID = "mach-v09-approve"
	const folderPath = "/workspace/v09"
	if _, err := pool.Exec(ctx,
		`INSERT INTO machines (machine_id, org_id, user_id, label) VALUES ($1, $2, $3, 'Laptop')`,
		machineID, f.orgID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert machine: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id) VALUES ($1, $2, $3, 'Repo', $4, $5)`,
		projID, f.orgID, f.alice.ID, folderPath, machineID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	bindCmdID := crypto.UUIDv7()
	bindingPayload, _ := json.Marshal(map[string]any{
		"user_message": "edit file",
		"machine_binding": map[string]any{
			"project_id":  projID,
			"machine_id":  machineID,
			"folder_path": folderPath,
		},
	})
	if _, err := pool.Exec(ctx,
		`INSERT INTO turn_commands (id, org_id, user_id, chat_id, request, payload, status, invocation_id, runtime_run_id)
		 VALUES ($1, $2, $3, $4, '{}'::jsonb, $5::jsonb, 'running', 'runtime:9', $6)`,
		bindCmdID, f.orgID, f.alice.ID, upgradedChat.ID, string(bindingPayload), bindCmdID,
	); err != nil {
		t.Fatalf("insert runtime turn_command with machine_binding: %v", err)
	}
	apprEv, _, err := f.store.AppendEvent(ctx, upgradedChat.ID, crypto.UUIDv7(), "approval_request", map[string]any{
		"type":      "approval_request",
		"call_id":   "runtime:" + bindCmdID + ":call-write-1",
		"name":      "project_write",
		"arguments": `{"path":"a.txt","content":"hi"}`,
	})
	if err != nil {
		t.Fatalf("AppendEvent(runtime approval_request): %v", err)
	}
	var stamped map[string]any
	if err := json.Unmarshal(apprEv.Event, &stamped); err != nil {
		t.Fatalf("unmarshal stamped event: %v", err)
	}
	if stamped["project_id"] != projID || stamped["machine_id"] != machineID || stamped["folder_path"] != folderPath {
		t.Fatalf("expected runtime: call_id approval_request stamped with machine_binding, got %v", stamped)
	}
	if _, err := f.store.FinishCommand(ctx, upgradedChat.ID, f.orgID, f.alice.ID, bindCmdID, "runtime:9", "completed"); err != nil {
		t.Fatalf("FinishCommand(bind): %v", err)
	}

	// 4. ListChats excludes v0.9 subagent child chats (active and archived), while DeleteChat cascades them.
	rootTitle := "Parent V09"
	rootChat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &rootTitle, nil)
	if err != nil {
		t.Fatalf("CreateChat(root): %v", err)
	}
	siblingTitle := "Sibling V09"
	siblingChat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &siblingTitle, nil)
	if err != nil {
		t.Fatalf("CreateChat(sibling): %v", err)
	}
	sr1ID := crypto.UUIDv7()
	sr2ID := crypto.UUIDv7()
	child1ID := crypto.UUIDv7()
	child2ID := crypto.UUIDv7()
	archivedChildID := crypto.UUIDv7()

	if _, err := pool.Exec(ctx,
		`INSERT INTO subagent_runs (id, org_id, parent_chat_id, profile_id, role, prompt, mode, depth, status)
		 VALUES
		   ($1, $3, $4, $5, 'Researcher', 'Step 1', 'sync', 1, 'running'),
		   ($2, $3, $4, $5, 'Verifier', 'Step 2', 'sync', 2, 'waiting_approval')`,
		sr1ID, sr2ID, f.orgID, rootChat.ID, profileID,
	); err != nil {
		t.Fatalf("insert subagent_runs: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE subagent_runs SET parent_subagent_id = $2 WHERE id = $1`,
		sr2ID, sr1ID,
	); err != nil {
		t.Fatalf("link sr2 parent_subagent_id: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, profile_id, parent_chat_id, subagent_run_id, generating, type)
		 VALUES
		   ($1, $4, $5, 'Child 1', $6, $7, $8, true, 'subagent'),
		   ($2, $4, $5, 'Child 2', $6, $7, $9, true, 'subagent'),
		   ($3, $4, $5, 'Archived Child', $6, $7, NULL, false, 'subagent')`,
		child1ID, child2ID, archivedChildID, f.orgID, f.alice.ID, profileID, rootChat.ID, sr1ID, sr2ID,
	); err != nil {
		t.Fatalf("insert child chats: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE chats SET archived_at = now() WHERE id = $1`, archivedChildID); err != nil {
		t.Fatalf("archive child chat: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE subagent_runs SET child_chat_id = CASE id WHEN $1::uuid THEN $2::uuid WHEN $3::uuid THEN $4::uuid ELSE child_chat_id END
		 WHERE id IN ($1::uuid, $3::uuid)`,
		sr1ID, child1ID, sr2ID, child2ID,
	); err != nil {
		t.Fatalf("link subagent_runs child_chat_id: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO actor_bindings (actor_uid, atespace, actor_name, org_id, user_id, principal_kind, email, role, chat_id, subagent_run_id, profile_id)
		 VALUES
		   ('sub-uid-1', 'guild', 'sub-1', $1, $2, 'human', 'alice@example.com', 'member', $3, $5, $6),
		   ('sub-uid-2', 'guild', 'sub-2', $1, $2, 'human', 'alice@example.com', 'member', $4, $7, $6)`,
		f.orgID, f.alice.ID, child1ID, child2ID, sr1ID, profileID, sr2ID,
	); err != nil {
		t.Fatalf("insert actor_bindings: %v", err)
	}

	childRow, err := f.store.GetChatListRow(ctx, f.orgID, f.alice.ID, child1ID)
	if err != nil || childRow.Type != "subagent" {
		t.Fatalf("expected child1 ChatRow.Type='subagent', got %+v err=%v", childRow, err)
	}
	routineChatID := crypto.UUIDv7()
	archivedRoutineChatID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, parent_chat_id, generating, type, internal)
		 VALUES
		   ($1, $3, $4, 'Morning digest — 2026-11-01T09:00:00.000000Z', $5, false, 'routine', true),
		   ($2, $3, $4, 'Morning digest — 2026-11-02T09:00:00.000000Z', $5, false, 'routine', true)`,
		routineChatID, archivedRoutineChatID, f.orgID, f.alice.ID, rootChat.ID,
	); err != nil {
		t.Fatalf("insert routine run chats: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE chats SET archived_at = now() WHERE id = $1`, archivedRoutineChatID); err != nil {
		t.Fatalf("archive routine run chat: %v", err)
	}
	routineRow, err := f.store.GetChatListRow(ctx, f.orgID, f.alice.ID, routineChatID)
	if err != nil || routineRow.Type != "routine" {
		t.Fatalf("expected routine ChatRow.Type='routine', got %+v err=%v", routineRow, err)
	}
	if sidebarRoutine, err := f.store.GetSidebarChatRow(ctx, f.orgID, f.alice.ID, routineChatID); err != nil || sidebarRoutine != nil {
		t.Fatalf("expected routine chat excluded from GetSidebarChatRow, got %+v err=%v", sidebarRoutine, err)
	}
	if sidebarChild, err := f.store.GetSidebarChatRow(ctx, f.orgID, f.alice.ID, child1ID); err != nil || sidebarChild != nil {
		t.Fatalf("expected subagent child excluded from GetSidebarChatRow, got %+v err=%v", sidebarChild, err)
	}
	if sidebarRoot, err := f.store.GetSidebarChatRow(ctx, f.orgID, f.alice.ID, rootChat.ID); err != nil || sidebarRoot == nil || sidebarRoot.ID != rootChat.ID {
		t.Fatalf("expected root user chat included in GetSidebarChatRow, got %+v err=%v", sidebarRoot, err)
	}

	activeList, err := f.store.ListChats(ctx, f.orgID, f.alice.ID, false)
	if err != nil {
		t.Fatalf("ListChats(active): %v", err)
	}
	activeIDs := make(map[string]bool, len(activeList))
	for _, r := range activeList {
		activeIDs[r.ID] = true
	}
	if !activeIDs[rootChat.ID] || !activeIDs[siblingChat.ID] {
		t.Fatalf("expected root and sibling in active ListChats, got %+v", activeIDs)
	}
	for _, excluded := range []string{child1ID, child2ID, archivedChildID, routineChatID, archivedRoutineChatID} {
		if activeIDs[excluded] {
			t.Fatalf("internal child chat %s leaked into active ListChats", excluded)
		}
	}
	archivedList, err := f.store.ListChats(ctx, f.orgID, f.alice.ID, true)
	if err != nil {
		t.Fatalf("ListChats(archived): %v", err)
	}
	for _, r := range archivedList {
		if r.ID == archivedChildID || r.ID == archivedRoutineChatID {
			t.Fatalf("archived internal child chat %s leaked into archived ListChats", r.ID)
		}
	}

	// Verify pending turn_commands on children & sibling before deleting rootChat.
	for _, cid := range []string{child1ID, child2ID, siblingChat.ID} {
		if _, err := f.store.AcceptTurnCommand(ctx, crypto.UUIDv7(), f.orgID, f.alice.ID, cid,
			threads.SubmitTurnRequest{MessageID: crypto.UUIDv7(), Content: "queued"},
			threads.TurnPayload{UserMessage: "queued"},
			false,
		); err != nil {
			t.Fatalf("AcceptTurnCommand(%s): %v", cid, err)
		}
	}

	// Test DeleteChat via HTTP handler so TurnRuntime.Stop calls are verified across v0.9 descendants.
	rt := &stubTurnRuntime{}
	handler := threads.NewHandler(f.store, f.objs, f.cfg, rt, nil)
	mux := http.NewServeMux()
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	handler.RegisterRoutes(mux, requireUser)

	// Verify deleting an intermediate depth-1 child chat cascades only to its depth-2 child (leaving root intact).
	midRoot, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat(midRoot): %v", err)
	}
	midSr1 := crypto.UUIDv7()
	midSr2 := crypto.UUIDv7()
	midC1 := crypto.UUIDv7()
	midC2 := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO subagent_runs (id, org_id, parent_chat_id, profile_id, role, prompt, mode, depth, status)
		 VALUES ($1, $3, $4, $5, 'Lead', 'Work', 'sync', 1, 'running'),
		        ($2, $3, $4, $5, 'Leaf', 'Leaf', 'sync', 2, 'running')`,
		midSr1, midSr2, f.orgID, midRoot.ID, profileID,
	); err != nil {
		t.Fatalf("insert mid subagent_runs: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE subagent_runs SET parent_subagent_id = $2 WHERE id = $1`, midSr2, midSr1); err != nil {
		t.Fatalf("link midSr2: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO chats (id, org_id, user_id, title, profile_id, parent_chat_id, subagent_run_id, generating, type)
		 VALUES ($1, $3, $4, 'Mid C1', $5, $6, $7, true, 'subagent'),
		        ($2, $3, $4, 'Mid C2', $5, $6, $8, true, 'subagent')`,
		midC1, midC2, f.orgID, f.alice.ID, profileID, midRoot.ID, midSr1, midSr2,
	); err != nil {
		t.Fatalf("insert mid child chats: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`UPDATE subagent_runs SET child_chat_id = CASE id WHEN $1::uuid THEN $2::uuid WHEN $3::uuid THEN $4::uuid ELSE child_chat_id END
		 WHERE id IN ($1::uuid, $3::uuid)`,
		midSr1, midC1, midSr2, midC2,
	); err != nil {
		t.Fatalf("link mid child_chat_id: %v", err)
	}
	_, midDesc, err := f.store.DeleteChat(ctx, f.orgID, midC1, f.alice)
	if err != nil {
		t.Fatalf("DeleteChat(midC1): %v", err)
	}
	if len(midDesc) != 1 || midDesc[0] != midC2 {
		t.Fatalf("expected DeleteChat(midC1) descendants=[%s], got %v", midC2, midDesc)
	}
	var midRootDel bool
	if err := pool.QueryRow(ctx, `SELECT deleted_at IS NOT NULL FROM chats WHERE id = $1`, midRoot.ID).Scan(&midRootDel); err != nil || midRootDel {
		t.Fatalf("expected midRoot untouched when midC1 deleted, del=%v err=%v", midRootDel, err)
	}

	// Verify guild_subagent_runs is registered in db.DefaultNotifyChannels.
	hasSubRunsCh := false
	for _, ch := range db.DefaultNotifyChannels {
		if ch == "guild_subagent_runs" {
			hasSubRunsCh = true
			break
		}
	}
	if !hasSubRunsCh {
		t.Fatalf("expected db.DefaultNotifyChannels to include guild_subagent_runs, got %v", db.DefaultNotifyChannels)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/threads/"+rootChat.ID, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE root v0.9 thread: status=%d body=%s", rec.Code, rec.Body.String())
	}

	for _, cid := range []string{rootChat.ID, child1ID, child2ID, archivedChildID} {
		var del, gen bool
		if err := pool.QueryRow(ctx, `SELECT deleted_at IS NOT NULL, generating FROM chats WHERE id = $1`, cid).Scan(&del, &gen); err != nil {
			t.Fatalf("query deleted chat %s: %v", cid, err)
		}
		if !del || gen {
			t.Fatalf("expected v0.9 chat %s deleted=true, generating=false; got del=%v gen=%v", cid, del, gen)
		}
	}
	var sibDel bool
	if err := pool.QueryRow(ctx, `SELECT deleted_at IS NOT NULL FROM chats WHERE id = $1`, siblingChat.ID).Scan(&sibDel); err != nil || sibDel {
		t.Fatalf("expected sibling chat untouched, del=%v err=%v", sibDel, err)
	}

	for _, srid := range []string{sr1ID, sr2ID} {
		var st string
		if err := pool.QueryRow(ctx, `SELECT status FROM subagent_runs WHERE id = $1`, srid).Scan(&st); err != nil || st != "cancelled" {
			t.Fatalf("expected subagent_run %s cancelled, got %q err=%v", srid, st, err)
		}
	}
	var unrevoked int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM actor_bindings WHERE chat_id IN ($1, $2) AND revoked_at IS NULL`, child1ID, child2ID).Scan(&unrevoked); err != nil || unrevoked != 0 {
		t.Fatalf("expected actor_bindings revoked for deleted children, unrevoked=%d err=%v", unrevoked, err)
	}
	var siblingPending int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM turn_commands WHERE chat_id = $1 AND status = 'pending'`, siblingChat.ID).Scan(&siblingPending); err != nil || siblingPending != 1 {
		t.Fatalf("expected sibling pending turn untouched, count=%d err=%v", siblingPending, err)
	}

	stopped := make(map[string]bool, len(rt.stoppedIDs))
	for _, id := range rt.stoppedIDs {
		stopped[id] = true
	}
	for _, want := range []string{rootChat.ID, child1ID, child2ID, archivedChildID} {
		if !stopped[want] {
			t.Fatalf("expected runtime.Stop called for v0.9 subtree chat %s; got %v", want, rt.stoppedIDs)
		}
	}
	if stopped[siblingChat.ID] {
		t.Fatalf("did not expect runtime.Stop for unrelated sibling chat %s", siblingChat.ID)
	}
}

type sessionEndSpyRuntime struct {
	stubTurnRuntime
	ended []struct {
		orgID, userID, chatID, reason string
	}
}

func (s *sessionEndSpyRuntime) EndSession(_ context.Context, orgID, userID, chatID, reason string) {
	s.ended = append(s.ended, struct {
		orgID, userID, chatID, reason string
	}{orgID: orgID, userID: userID, chatID: chatID, reason: reason})
}

func TestCaptureThreadStateExcludesCompactionFromQueue(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	turnID := crypto.UUIDv7()
	compactID := crypto.UUIDv7()
	if _, err := f.store.Pool().Exec(ctx,
		`INSERT INTO turn_commands (id, org_id, user_id, chat_id, kind, request, payload, status)
		 VALUES ($1, $3, $4, $5, 'user_message', '{}'::jsonb, '{"user_message":"hello queued"}'::jsonb, 'pending'),
		        ($2, $3, $4, $5, 'compaction', '{}'::jsonb, '{}'::jsonb, 'running')`,
		turnID, compactID, f.orgID, f.alice.ID, chat.ID,
	); err != nil {
		t.Fatalf("insert turn_commands: %v", err)
	}

	state, err := f.store.CaptureThreadState(ctx, f.orgID, chat.ID, f.alice, threads.LiveBuffers{}, false)
	if err != nil {
		t.Fatalf("CaptureThreadState: %v", err)
	}
	if len(state.Queue) != 1 || state.Queue[0].ID != turnID || state.Queue[0].Text != "hello queued" {
		t.Fatalf("expected only normal turn command in queue (excluding compaction), got %+v", state.Queue)
	}
}

func TestPatchArchivedNotifiesSessionEnd(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()

	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}

	rt := &sessionEndSpyRuntime{}
	handler := threads.NewHandler(f.store, f.objs, f.cfg, rt, nil)
	mux := http.NewServeMux()
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	handler.RegisterRoutes(mux, requireUser)

	req := httptest.NewRequest(http.MethodPatch, "/api/v1/threads/"+chat.ID, strings.NewReader(`{"archived":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH archived=true: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(rt.ended) != 1 || rt.ended[0].chatID != chat.ID || rt.ended[0].reason != "thread_archived" {
		t.Fatalf("expected EndSession(thread_archived) on PATCH archived=true, got %+v", rt.ended)
	}
}

func TestCaptureThreadStateOmitsLiveBuffersWhenIdle(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	chat, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, nil, nil)
	if err != nil {
		t.Fatalf("CreateChat: %v", err)
	}
	buffers := threads.LiveBuffers{Text: "stale text", Thinking: "stale thinking", Phase: "working"}

	idle, err := f.store.CaptureThreadState(ctx, f.orgID, chat.ID, f.alice, buffers, false)
	if err != nil {
		t.Fatalf("CaptureThreadState idle: %v", err)
	}
	if idle.Generating || idle.Text != "" || idle.Thinking != "" || idle.Phase != "" {
		t.Fatalf("idle thread state leaked live buffers: %+v", idle)
	}

	if err := f.store.SetGenerating(ctx, f.orgID, f.alice.ID, chat.ID, true); err != nil {
		t.Fatalf("SetGenerating: %v", err)
	}
	running, err := f.store.CaptureThreadState(ctx, f.orgID, chat.ID, f.alice, buffers, false)
	if err != nil {
		t.Fatalf("CaptureThreadState running: %v", err)
	}
	if !running.Generating || running.Text != buffers.Text || running.Thinking != buffers.Thinking || running.Phase != buffers.Phase {
		t.Fatalf("running thread state lost live buffers: %+v", running)
	}
}

func TestSidebarBootstrapAndCursorPagination(t *testing.T) {
	f := setupThreadsTest(t)
	ctx := context.Background()
	pool := f.store.Pool()

	// Create a project for per-project pagination checks.
	projectID := crypto.UUIDv7()
	if _, err := pool.Exec(ctx,
		`INSERT INTO projects (id, org_id, user_id, name, folder, machine_id)
		 VALUES ($1, $2, $3, 'Alpha', '', '')`,
		projectID, f.orgID, f.alice.ID,
	); err != nil {
		t.Fatalf("insert project: %v", err)
	}

	base := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	// Create 5 ungrouped active chats (u0 oldest .. u4 newest); pin u0 (oldest) to verify pinned inclusion.
	ungroupedIDs := make([]string, 5)
	for i := 0; i < 5; i++ {
		title := fmt.Sprintf("Ungrouped %d", i)
		c, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &title, nil)
		if err != nil {
			t.Fatalf("CreateChat u%d: %v", i, err)
		}
		ungroupedIDs[i] = c.ID
		ts := base.Add(time.Duration(i) * time.Minute)
		if _, err := pool.Exec(ctx, `UPDATE chats SET created_at = $2 WHERE id = $1`, c.ID, ts); err != nil {
			t.Fatalf("set created_at u%d: %v", i, err)
		}
	}
	pinned := true
	if _, err := f.store.UpdateChat(ctx, f.orgID, ungroupedIDs[0], f.alice, false, nil, nil, &pinned); err != nil {
		t.Fatalf("pin u0: %v", err)
	}

	// Create 4 project chats (p0 oldest .. p3 newest).
	projectChatIDs := make([]string, 4)
	for i := 0; i < 4; i++ {
		title := fmt.Sprintf("Proj %d", i)
		c, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &title, &projectID)
		if err != nil {
			t.Fatalf("CreateChat p%d: %v", i, err)
		}
		projectChatIDs[i] = c.ID
		ts := base.Add(time.Duration(10+i) * time.Minute)
		if _, err := pool.Exec(ctx, `UPDATE chats SET created_at = $2 WHERE id = $1`, c.ID, ts); err != nil {
			t.Fatalf("set created_at p%d: %v", i, err)
		}
	}

	// Create 3 archived chats (a0 oldest .. a2 newest).
	archivedIDs := make([]string, 3)
	for i := 0; i < 3; i++ {
		title := fmt.Sprintf("Arch %d", i)
		c, err := f.store.CreateChat(ctx, f.orgID, f.alice.ID, &title, nil)
		if err != nil {
			t.Fatalf("CreateChat a%d: %v", i, err)
		}
		archivedIDs[i] = c.ID
		ts := base.Add(time.Duration(20+i) * time.Minute)
		if _, err := pool.Exec(ctx, `UPDATE chats SET created_at = $2, archived_at = $2 WHERE id = $1`, c.ID, ts); err != nil {
			t.Fatalf("set archived a%d: %v", i, err)
		}
	}

	// 1. ListSidebarChats(ungrouped=2, perProject=2):
	//    ungrouped should return u4, u3 (top 2) + u0 (pinned) => 3 of 5 returned => HasMore=true.
	//    project should return p3, p2 (top 2) => 2 of 4 returned => ProjectHasMore=[projectID].
	snap, err := f.store.ListSidebarChats(ctx, f.orgID, f.alice.ID, 2, 2)
	if err != nil {
		t.Fatalf("ListSidebarChats: %v", err)
	}
	if !snap.HasMore {
		t.Fatalf("expected snap.HasMore=true")
	}
	if len(snap.ProjectHasMore) != 1 || snap.ProjectHasMore[0] != projectID {
		t.Fatalf("expected ProjectHasMore=[%s], got %+v", projectID, snap.ProjectHasMore)
	}
	gotIDs := make(map[string]bool, len(snap.Chats))
	for _, r := range snap.Chats {
		gotIDs[r.ID] = true
	}
	for _, want := range []string{ungroupedIDs[4], ungroupedIDs[3], ungroupedIDs[0], projectChatIDs[3], projectChatIDs[2]} {
		if !gotIDs[want] {
			t.Fatalf("missing expected chat %s in sidebar snapshot", want)
		}
	}
	if gotIDs[ungroupedIDs[2]] || gotIDs[ungroupedIDs[1]] || gotIDs[projectChatIDs[1]] || gotIDs[projectChatIDs[0]] {
		t.Fatalf("unexpected overflow chat in sidebar snapshot: %+v", gotIDs)
	}

	// 2. When ungrouped limit covers all remaining unpinned rows (limit=4 + 1 pinned = all 5), HasMore must be false.
	snapFull, err := f.store.ListSidebarChats(ctx, f.orgID, f.alice.ID, 4, 4)
	if err != nil {
		t.Fatalf("ListSidebarChats(4,4): %v", err)
	}
	if snapFull.HasMore {
		t.Fatalf("expected HasMore=false when all ungrouped chats are returned")
	}
	if len(snapFull.ProjectHasMore) != 0 {
		t.Fatalf("expected empty ProjectHasMore, got %+v", snapFull.ProjectHasMore)
	}

	// 3. HTTP cursor pagination on GET /api/v1/threads?project_id=none&limit=2 walks all 5 ungrouped chats with zero skips/dups.
	handler := threads.NewHandler(f.store, f.objs, f.cfg, &stubTurnRuntime{}, nil)
	mux := http.NewServeMux()
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), f.alice)))
		})
	}
	handler.RegisterRoutes(mux, requireUser)

	type listResp struct {
		Chats      []threads.ChatRow       `json:"chats"`
		HasMore    bool                    `json:"has_more"`
		NextCursor *threads.ChatListCursor `json:"next_cursor"`
	}
	getPage := func(rawURL string) listResp {
		req := httptest.NewRequest(http.MethodGet, rawURL, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", rawURL, rec.Code, rec.Body.String())
		}
		var out listResp
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode %s: %v", rawURL, err)
		}
		return out
	}

	var walked []string
	p1 := getPage("/api/v1/threads?project_id=none&limit=2")
	if len(p1.Chats) != 2 || !p1.HasMore || p1.NextCursor == nil {
		t.Fatalf("page 1 unexpected: len=%d has_more=%v cursor=%+v", len(p1.Chats), p1.HasMore, p1.NextCursor)
	}
	for _, c := range p1.Chats {
		walked = append(walked, c.ID)
	}
	p2 := getPage(fmt.Sprintf("/api/v1/threads?project_id=none&limit=2&before_activity=%s&before_id=%s",
		p1.NextCursor.BeforeActivity, p1.NextCursor.BeforeID))
	if len(p2.Chats) != 2 || !p2.HasMore || p2.NextCursor == nil {
		t.Fatalf("page 2 unexpected: len=%d has_more=%v cursor=%+v", len(p2.Chats), p2.HasMore, p2.NextCursor)
	}
	for _, c := range p2.Chats {
		walked = append(walked, c.ID)
	}
	p3 := getPage(fmt.Sprintf("/api/v1/threads?project_id=none&limit=2&before_activity=%s&before_id=%s",
		p2.NextCursor.BeforeActivity, p2.NextCursor.BeforeID))
	if len(p3.Chats) != 1 || p3.HasMore || p3.NextCursor != nil {
		t.Fatalf("page 3 unexpected: len=%d has_more=%v cursor=%+v", len(p3.Chats), p3.HasMore, p3.NextCursor)
	}
	walked = append(walked, p3.Chats[0].ID)

	wantOrder := []string{ungroupedIDs[4], ungroupedIDs[3], ungroupedIDs[2], ungroupedIDs[1], ungroupedIDs[0]}
	for i := range wantOrder {
		if walked[i] != wantOrder[i] {
			t.Fatalf("walked[%d] = %s, want %s (full=%v)", i, walked[i], wantOrder[i], walked)
		}
	}

	// 4. Project-scoped pagination & archived pagination via HTTP.
	projP1 := getPage(fmt.Sprintf("/api/v1/threads?project_id=%s&limit=2", projectID))
	if len(projP1.Chats) != 2 || !projP1.HasMore || projP1.Chats[0].ID != projectChatIDs[3] || projP1.Chats[1].ID != projectChatIDs[2] {
		t.Fatalf("project page 1 unexpected: %+v", projP1)
	}
	projP2 := getPage(fmt.Sprintf("/api/v1/threads?project_id=%s&limit=2&before_activity=%s&before_id=%s",
		projectID, projP1.NextCursor.BeforeActivity, projP1.NextCursor.BeforeID))
	if len(projP2.Chats) != 2 || projP2.HasMore || projP2.Chats[0].ID != projectChatIDs[1] || projP2.Chats[1].ID != projectChatIDs[0] {
		t.Fatalf("project page 2 unexpected: %+v", projP2)
	}

	archP1 := getPage("/api/v1/threads?archived=1&limit=2")
	if len(archP1.Chats) != 2 || !archP1.HasMore || archP1.Chats[0].ID != archivedIDs[2] || archP1.Chats[1].ID != archivedIDs[1] {
		t.Fatalf("archived page 1 unexpected: %+v", archP1)
	}
	archP2 := getPage(fmt.Sprintf("/api/v1/threads?archived=1&limit=2&before_activity=%s&before_id=%s",
		archP1.NextCursor.BeforeActivity, archP1.NextCursor.BeforeID))
	if len(archP2.Chats) != 1 || archP2.HasMore || archP2.Chats[0].ID != archivedIDs[0] {
		t.Fatalf("archived page 2 unexpected: %+v", archP2)
	}

	// 5. Validation errors return 400.
	for _, bad := range []string{
		"/api/v1/threads?limit=0",
		"/api/v1/threads?project_id=not-a-uuid",
		"/api/v1/threads?before_id=" + crypto.UUIDv7(),
		"/api/v1/threads?before_activity=not-a-date",
	} {
		req := httptest.NewRequest(http.MethodGet, bad, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %s: status=%d, want 400", bad, rec.Code)
		}
	}
}
