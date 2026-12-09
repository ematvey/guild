package push_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"guild.dev/server/internal/auth"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/push"
	"guild.dev/server/internal/testutil"
)

type fakeSender struct {
	mu       sync.Mutex
	sent     []push.Payload
	outcomes map[string]push.SendResult
}

func (f *fakeSender) Send(_ context.Context, sub push.SubscriptionRow, payload push.Payload, _ string) push.SendResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, payload)
	if res, ok := f.outcomes[sub.Endpoint]; ok {
		return res
	}
	return push.SendResult{Outcome: push.OutcomeOK}
}

func (f *fakeSender) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

type fakeReadState struct {
	mu      sync.Mutex
	lastSeq *int64
	readSeq *int64
}

func (r *fakeReadState) LastEventSeq(_ context.Context, _ string) (*int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastSeq, nil
}

func (r *fakeReadState) ReadSeq(_ context.Context, _, _ string) (*int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.readSeq, nil
}

func seedOrgUser(t *testing.T, ctx context.Context, pool db.Querier) (string, *auth.User) {
	t.Helper()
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
	return orgID, &auth.User{ID: userID, OrgID: orgID, Email: "alice@example.com", Role: "member"}
}

func TestVAPIDAndPushRoutes(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	_, user := seedOrgUser(t, ctx, pool)

	keys1, err := push.LoadOrCreateVAPIDKeys(ctx, pool)
	if err != nil {
		t.Fatalf("LoadOrCreateVAPIDKeys: %v", err)
	}
	keys2, err := push.LoadOrCreateVAPIDKeys(ctx, pool)
	if err != nil {
		t.Fatalf("LoadOrCreateVAPIDKeys second call: %v", err)
	}
	if keys1.PublicKey == "" || keys1 != keys2 {
		t.Fatalf("expected stable VAPID keys, got %+v vs %+v", keys1, keys2)
	}

	hdr, err := push.SignVAPIDHeader(keys1, "https://fcm.googleapis.com", push.Subject("https://guild.example.com"), time.Now())
	if err != nil || hdr == "" {
		t.Fatalf("SignVAPIDHeader failed: %v", err)
	}

	store := push.NewStore(pool)
	sender := &fakeSender{outcomes: map[string]push.SendResult{}}
	notifier := push.NewNotifier(store, nil, func(context.Context) (push.Sender, error) { return sender, nil }, push.WithGrace(10*time.Millisecond))
	handler := push.NewHandler(pool, store, notifier)

	mux := http.NewServeMux()
	requireUser := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), user)))
		})
	}
	handler.RegisterRoutes(mux, requireUser)

	// GET /api/v1/push/vapid-key
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/push/vapid-key", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET vapid-key status=%d body=%s", rec.Code, rec.Body.String())
	}
	var keyResp struct {
		PublicKey string `json:"public_key"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &keyResp)
	if keyResp.PublicKey != keys1.PublicKey {
		t.Fatalf("vapid public key mismatch: got %q want %q", keyResp.PublicKey, keys1.PublicKey)
	}

	// POST /api/v1/push/subscriptions
	subBody := map[string]any{
		"device_id": "browser-1",
		"endpoint":  "https://fcm.googleapis.com/fcm/send/example-token-1",
		"keys": map[string]string{
			"p256dh": "BExampleP256DHKey",
			"auth":   "ExampleAuthSecret",
		},
		"platform": "web",
	}
	b, _ := json.Marshal(subBody)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/push/subscriptions", bytes.NewReader(b)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST subscribe status=%d body=%s", rec.Code, rec.Body.String())
	}

	// GET /api/v1/push/subscriptions (endpoint must not leak)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/push/subscriptions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET subscriptions status=%d", rec.Code)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("fcm.googleapis.com")) {
		t.Fatalf("subscriptions response leaked endpoint capability: %s", rec.Body.String())
	}

	// POST /api/v1/push/test
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/push/test", nil))
	if rec.Code != http.StatusOK || sender.count() != 1 {
		t.Fatalf("POST push test status=%d sent=%d", rec.Code, sender.count())
	}

	// DELETE /api/v1/push/subscriptions
	delBody, _ := json.Marshal(map[string]string{"endpoint": "https://fcm.googleapis.com/fcm/send/example-token-1"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/push/subscriptions", bytes.NewReader(delBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE subscription status=%d body=%s", rec.Code, rec.Body.String())
	}
	remaining, err := store.ForUser(ctx, user.ID)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 subscriptions after delete, got %d (err=%v)", len(remaining), err)
	}
}

func TestTurnEndedGracePeriodAndGoneCleanup(t *testing.T) {
	pool, _ := testutil.NewTestDB(t)
	ctx := context.Background()
	if err := db.ApplyAllMigrations(ctx, pool, nil); err != nil {
		t.Fatalf("migrations: %v", err)
	}
	orgID, user := seedOrgUser(t, ctx, pool)
	store := push.NewStore(pool)
	ep := "https://updates.push.services.mozilla.com/wpush/v2/example-sub"
	if _, err := store.Upsert(ctx, orgID, user.ID, push.SubscriptionInput{
		DeviceID: "dev-1",
		Endpoint: ep,
		P256DH:   "p256",
		Auth:     "auth",
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}

	seq10 := int64(10)
	seq5 := int64(5)
	reads := &fakeReadState{lastSeq: &seq10, readSeq: &seq10}
	sender := &fakeSender{outcomes: map[string]push.SendResult{}}
	notifier := push.NewNotifier(
		store, reads,
		func(context.Context) (push.Sender, error) { return sender, nil },
		push.WithGrace(15*time.Millisecond),
		push.WithCoalesceWindow(time.Minute),
	)

	// Already read through endSeq => no push sent.
	notifier.TurnEnded(ctx, push.TurnEndedEvent{
		OrgID: orgID, UserID: user.ID, ChatID: crypto.UUIDv7(), Title: "T1",
	})
	if sender.count() != 0 {
		t.Fatalf("expected 0 pushes when read marker caught up, got %d", sender.count())
	}

	// Unread => push sent; second push for same chat coalesced.
	reads.readSeq = &seq5
	chatID := crypto.UUIDv7()
	notifier.TurnEnded(ctx, push.TurnEndedEvent{OrgID: orgID, UserID: user.ID, ChatID: chatID, Title: "T1"})
	notifier.TurnEnded(ctx, push.TurnEndedEvent{OrgID: orgID, UserID: user.ID, ChatID: chatID, Title: "T1"})
	if sender.count() != 1 {
		t.Fatalf("expected 1 coalesced push, got %d", sender.count())
	}

	// Gone (410) response removes subscription row.
	sender.outcomes[ep] = push.SendResult{Outcome: push.OutcomeGone, Error: "HTTP 410"}
	notifier.TurnEnded(ctx, push.TurnEndedEvent{OrgID: orgID, UserID: user.ID, ChatID: crypto.UUIDv7(), Title: "T2"})
	subs, err := store.ForUser(ctx, user.ID)
	if err != nil || len(subs) != 0 {
		t.Fatalf("expected gone subscription to be deleted, remaining=%d err=%v", len(subs), err)
	}
}
