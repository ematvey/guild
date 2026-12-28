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
	"testing"
	"time"

	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/crypto"
)

type fakeHeadlessRunner struct {
	mu      sync.Mutex
	calls   []fakeRunCall
	result  channels.HeadlessRunResult
	err     error
	invoked chan struct{}
}

type fakeRunCall struct {
	OrgID        string
	CallerUserID string
	ProfileSlug  string
	Prompt       string
	Metadata     map[string]string
}

func (f *fakeHeadlessRunner) RunProfile(_ context.Context, orgID, callerUserID, profileSlug, prompt string, metadata map[string]string) (channels.HeadlessRunResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeRunCall{
		OrgID:        orgID,
		CallerUserID: callerUserID,
		ProfileSlug:  profileSlug,
		Prompt:       prompt,
		Metadata:     metadata,
	})
	res, err := f.result, f.err
	f.mu.Unlock()
	if f.invoked != nil {
		select {
		case f.invoked <- struct{}{}:
		default:
		}
	}
	return res, err
}

func TestChannelMentionsLifecycleAndHTTP(t *testing.T) {
	store, _, orgID, aliceID, bobID, _, _, _ := setupChannelsFixture(t)
	ctx := context.Background()

	// Create an org-visible channel owned by Alice.
	ch, err := store.Create(ctx, orgID, aliceID, "engineering", "Backend work", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}

	var mu sync.Mutex
	notified := make([]string, 0)
	notifiedDone := make(chan struct{}, 1)

	handler := channels.NewHandler(
		store,
		func(next http.Handler) http.Handler { return next },
		func(ctx context.Context) (channels.Caller, bool) {
			c, ok := ctx.Value(testCallerKey{}).(channels.Caller)
			return c, ok
		},
	).WithMentionNotifier(func(_ context.Context, userIDs []string, channelID, channelName string, msg channels.ChannelMessage) {
		mu.Lock()
		notified = append(notified, userIDs...)
		mu.Unlock()
		select {
		case notifiedDone <- struct{}{}:
		default:
		}
	})

	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	// Alice posts a message mentioning @Bob and herself (@Alice) plus an email address.
	bodyBytes, _ := json.Marshal(map[string]any{
		"body": "Hey @Bob, please check alice@example.com and @Alice will follow up",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/channels/"+ch.ID+"/messages", bytes.NewReader(bodyBytes))
	req = req.WithContext(context.WithValue(req.Context(), testCallerKey{}, channels.Caller{OrgID: orgID, UserID: aliceID}))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("post message status=%d body=%s", rec.Code, rec.Body.String())
	}

	select {
	case <-notifiedDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mention notifier")
	}

	mu.Lock()
	gotNotified := append([]string(nil), notified...)
	mu.Unlock()
	if len(gotNotified) != 1 || gotNotified[0] != bobID {
		t.Fatalf("expected only Bob (%s) to be notified, got %v", bobID, gotNotified)
	}

	// GET /api/v1/channels/mentions for Bob returns 1 unread mention.
	req = httptest.NewRequest(http.MethodGet, "/api/v1/channels/mentions", nil)
	req = req.WithContext(context.WithValue(req.Context(), testCallerKey{}, channels.Caller{OrgID: orgID, UserID: bobID}))
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET mentions status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Mentions []channels.ChannelMention `json:"mentions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode mentions: %v", err)
	}
	if len(resp.Mentions) != 1 {
		t.Fatalf("expected 1 unread mention for Bob, got %d", len(resp.Mentions))
	}
	if resp.Mentions[0].ChannelID != ch.ID || resp.Mentions[0].ChannelName != "engineering" {
		t.Fatalf("unexpected mention channel: %+v", resp.Mentions[0])
	}

	// MarkRead automatically clears Bob's unread mentions in that channel.
	if err := store.MarkRead(ctx, orgID, bobID, false, ch.ID, 1); err != nil {
		t.Fatalf("mark read: %v", err)
	}
	remaining, err := store.ListUnreadMentions(ctx, orgID, bobID)
	if err != nil {
		t.Fatalf("list unread mentions after mark read: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("expected 0 unread mentions after MarkRead, got %d", len(remaining))
	}
}

func TestChannelAgentDispatchTopLevelAndFailure(t *testing.T) {
	store, _, orgID, aliceID, _, _, _, _ := setupChannelsFixture(t)
	ctx := context.Background()

	ch, err := store.Create(ctx, orgID, aliceID, "ops", "Incident triage", []access.Input{
		{SubjectKind: access.SubjectOrg, Level: access.LevelRead},
	})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}

	// Post a prior context message.
	if _, _, err := store.PostMessage(ctx, orgID, aliceID, false, ch.ID, "API latency spiked to 800ms.", "", "", nil); err != nil {
		t.Fatalf("post context message: %v", err)
	}

	// Use an empty profile ID? No, test with NULL-able or real profile row?
	// Note: author_profile_id has FK to profiles(id), so let's pass "" (nil) or seed a profile.
	// Let's test MatchMentionedProfiles + PostAgentMessage with empty profileID vs real profileID.
	runner := &fakeHeadlessRunner{
		result: channels.HeadlessRunResult{
			Status:    "completed",
			FinalText: "Latency spike correlates with connection pool saturation.",
		},
		invoked: make(chan struct{}, 2),
	}

	profID := "" // empty string stores NULL; FK-backed UUID is tested when profiles table has a row.
	dispatcher := channels.NewAgentDispatcher(
		store,
		func(_ context.Context, _, _ string, _ bool) ([]channels.ProfileCandidate, error) {
			return []channels.ProfileCandidate{
				{ID: profID, Slug: "researcher", Label: "Researcher"},
			}, nil
		},
		runner,
		nil,
	)

	msg, created, err := store.PostMessage(ctx, orgID, aliceID, false, ch.ID, "Hey @Researcher can you summarize what happened?", "", "", nil)
	if err != nil || !created {
		t.Fatalf("post mention msg: err=%v created=%v", err, created)
	}

	dispatcher.HandleMessage(ctx, channels.AgentTriggerEvent{
		OrgID:         orgID,
		ChannelID:     ch.ID,
		CallerUserID:  aliceID,
		CallerIsAdmin: false,
		Message:       *msg,
	})

	runner.mu.Lock()
	if len(runner.calls) != 1 {
		runner.mu.Unlock()
		t.Fatalf("expected 1 runner call, got %d", len(runner.calls))
	}
	call := runner.calls[0]
	runner.mu.Unlock()

	if call.ProfileSlug != "researcher" {
		t.Fatalf("expected profile slug researcher, got %q", call.ProfileSlug)
	}
	if !strings.Contains(call.Prompt, "[Alice]: API latency spiked to 800ms.") {
		t.Fatalf("expected speaker-attributed transcript in prompt, got:\n%s", call.Prompt)
	}

	// Verify agent reply was posted in-thread under msg.ID.
	replies, _, _, err := store.ListThreadReplies(ctx, orgID, aliceID, false, ch.ID, msg.ID, 0, 20)
	if err != nil {
		t.Fatalf("list thread replies: %v", err)
	}
	if len(replies) != 1 {
		t.Fatalf("expected 1 agent thread reply, got %d", len(replies))
	}
	if replies[0].AuthorUserID != nil {
		t.Fatalf("expected agent reply author_user_id to be nil, got %v", *replies[0].AuthorUserID)
	}
	if replies[0].AuthorLabel != "Researcher" {
		t.Fatalf("expected author_label Researcher, got %q", replies[0].AuthorLabel)
	}
	if !strings.Contains(replies[0].Body, "connection pool saturation") {
		t.Fatalf("unexpected agent reply body: %q", replies[0].Body)
	}

	// Failure case: runner returns error -> concise error posted in-thread.
	runner.mu.Lock()
	runner.err = errors.New("upstream gateway timeout")
	runner.mu.Unlock()

	followUp, _, err := store.PostMessage(ctx, orgID, aliceID, false, ch.ID, "@researcher try again", "", msg.ID, nil)
	if err != nil {
		t.Fatalf("post followup: %v", err)
	}
	dispatcher.HandleMessage(ctx, channels.AgentTriggerEvent{
		OrgID:        orgID,
		ChannelID:    ch.ID,
		CallerUserID: aliceID,
		Message:      *followUp,
	})

	replies, _, _, err = store.ListThreadReplies(ctx, orgID, aliceID, false, ch.ID, msg.ID, 0, 20)
	if err != nil {
		t.Fatalf("list replies after failure: %v", err)
	}
	if len(replies) != 3 {
		t.Fatalf("expected 3 thread replies (agent + followup + error), got %d", len(replies))
	}
	last := replies[len(replies)-1]
	if !strings.Contains(last.Body, "upstream gateway timeout") {
		t.Fatalf("expected concise error reply in thread, got %q", last.Body)
	}
}

func TestMatchMentionedProfiles(t *testing.T) {
	profiles := []channels.ProfileCandidate{
		{ID: crypto.UUIDv7(), Slug: "code-reviewer", Label: "Code Reviewer"},
		{ID: crypto.UUIDv7(), Slug: "ops", Label: "Ops"},
	}

	matched := channels.MatchMentionedProfiles("Please ask @Code Reviewer and ops@example.com", profiles)
	if len(matched) != 1 || matched[0].Slug != "code-reviewer" {
		t.Fatalf("expected only code-reviewer to match, got %+v", matched)
	}

	matched = channels.MatchMentionedProfiles("Ping @ops-team", profiles)
	if len(matched) != 0 {
		t.Fatalf("expected @ops-team not to match @ops, got %+v", matched)
	}

	matched = channels.MatchMentionedProfiles("Ping @ops!", profiles)
	if len(matched) != 1 || matched[0].Slug != "ops" {
		t.Fatalf("expected @ops! to match ops, got %+v", matched)
	}
}

type testCallerKey struct{}
