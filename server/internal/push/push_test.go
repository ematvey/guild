package push_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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

	// GET /api/v1/push/config
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/push/config", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET push/config status=%d body=%s", rec.Code, rec.Body.String())
	}
	var keyResp struct {
		PublicKey string `json:"public_key"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &keyResp)
	if keyResp.PublicKey != keys1.PublicKey {
		t.Fatalf("vapid public key mismatch: got %q want %q", keyResp.PublicKey, keys1.PublicKey)
	}

	// POST /api/v1/push/subscribe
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
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/push/subscribe", bytes.NewReader(b)))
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

	// POST /api/v1/push/unsubscribe
	delBody, _ := json.Marshal(map[string]string{"endpoint": "https://fcm.googleapis.com/fcm/send/example-token-1"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/push/unsubscribe", bytes.NewReader(delBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST unsubscribe status=%d body=%s", rec.Code, rec.Body.String())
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

func decryptRFC8291(t *testing.T, body []byte, uaPriv *ecdh.PrivateKey, authSecret []byte) []byte {
	t.Helper()
	if len(body) < 86+17 {
		t.Fatalf("ciphertext too short: %d bytes", len(body))
	}
	salt := body[0:16]
	rs := binary.BigEndian.Uint32(body[16:20])
	idLen := int(body[20])
	if idLen != 65 {
		t.Fatalf("expected idlen=65, got %d", idLen)
	}
	if rs < 18 {
		t.Fatalf("invalid record size: %d", rs)
	}
	asPubBytes := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	asPub, err := ecdh.P256().NewPublicKey(asPubBytes)
	if err != nil {
		t.Fatalf("parse as_public: %v", err)
	}
	ecdhSecret, err := uaPriv.ECDH(asPub)
	if err != nil {
		t.Fatalf("ecdh: %v", err)
	}

	hmacSHA256 := func(key, data []byte) []byte {
		m := hmac.New(sha256.New, key)
		m.Write(data)
		return m.Sum(nil)
	}

	prkKey := hmacSHA256(authSecret, ecdhSecret)
	keyInfo := append([]byte("WebPush: info\x00"), uaPriv.PublicKey().Bytes()...)
	keyInfo = append(keyInfo, asPubBytes...)
	keyInfo = append(keyInfo, 0x01)
	ikm := hmacSHA256(prkKey, keyInfo)

	prk := hmacSHA256(salt, ikm)
	cek := hmacSHA256(prk, append([]byte("Content-Encoding: aes128gcm\x00"), 0x01))[:16]
	nonce := hmacSHA256(prk, append([]byte("Content-Encoding: nonce\x00"), 0x01))[:12]

	block, err := aes.NewCipher(cek)
	if err != nil {
		t.Fatalf("aes cipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("aes gcm: %v", err)
	}
	padded, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		t.Fatalf("aes-128-gcm decrypt failed: %v", err)
	}

	// Strip trailing 0x00 padding bytes and verify final-record delimiter 0x02 (RFC 8188 Section 2).
	end := len(padded)
	for end > 0 && padded[end-1] == 0x00 {
		end--
	}
	if end == 0 || padded[end-1] != 0x02 {
		t.Fatalf("missing RFC 8188 0x02 record delimiter in decrypted payload: %x", padded)
	}
	return padded[:end-1]
}

func TestHTTPSenderRFC8291EncryptRoundTrip(t *testing.T) {
	uaPriv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate subscriber key: %v", err)
	}
	authSecret := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, authSecret); err != nil {
		t.Fatalf("generate auth secret: %v", err)
	}
	vapidKeys, err := push.GenerateVAPIDKeys()
	if err != nil {
		t.Fatalf("generate vapid keys: %v", err)
	}

	var gotHeaders http.Header
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	sender := &push.HTTPSender{
		Keys:       vapidKeys,
		Subject:    push.Subject("https://guild.example.com"),
		HTTPClient: srv.Client(),
	}
	wantPayload := push.Payload{
		Title:  "Morning Digest",
		Body:   "The answer is ready.",
		URL:    "/thread/01900000-0000-7000-8000-000000000001",
		Tag:    "chat-01900000-0000-7000-8000-000000000001",
		ChatID: "01900000-0000-7000-8000-000000000001",
	}
	sub := push.SubscriptionRow{
		Endpoint: srv.URL + "/push/sub-1",
		P256DH:   base64.RawURLEncoding.EncodeToString(uaPriv.PublicKey().Bytes()),
		Auth:     base64.RawURLEncoding.EncodeToString(authSecret),
	}

	res := sender.Send(context.Background(), sub, wantPayload, "guild-topic-1")
	if res.Outcome != push.OutcomeOK {
		t.Fatalf("HTTPSender.Send failed: %+v", res)
	}

	if got := gotHeaders.Get("Content-Encoding"); got != "aes128gcm" {
		t.Fatalf("Content-Encoding = %q, want aes128gcm", got)
	}
	if got := gotHeaders.Get("Content-Type"); got != "application/octet-stream" {
		t.Fatalf("Content-Type = %q, want application/octet-stream", got)
	}
	if got := gotHeaders.Get("TTL"); got != "60" {
		t.Fatalf("TTL = %q, want 60", got)
	}
	if got := gotHeaders.Get("Topic"); got != "guild-topic-1" {
		t.Fatalf("Topic = %q, want guild-topic-1", got)
	}
	authHdr := gotHeaders.Get("Authorization")
	if !strings.HasPrefix(authHdr, "vapid t=") || !strings.Contains(authHdr, ", k="+vapidKeys.PublicKey) {
		t.Fatalf("unexpected VAPID Authorization header: %q", authHdr)
	}
	if bytes.Contains(gotBody, []byte(wantPayload.Title)) || bytes.Contains(gotBody, []byte(wantPayload.Body)) {
		t.Fatalf("HTTP body leaked plaintext payload!")
	}

	plaintext := decryptRFC8291(t, gotBody, uaPriv, authSecret)
	var decrypted push.Payload
	if err := json.Unmarshal(plaintext, &decrypted); err != nil {
		t.Fatalf("unmarshal decrypted JSON: %v (%q)", err, string(plaintext))
	}
	if decrypted != wantPayload {
		t.Fatalf("decrypted payload mismatch:\n got: %+v\nwant: %+v", decrypted, wantPayload)
	}

	// Invalid subscription keys must fail cleanly without sending plaintext.
	badSub := sub
	badSub.P256DH = "not-a-valid-key"
	badRes := sender.Send(context.Background(), badSub, wantPayload, "guild-topic-1")
	if badRes.Outcome != push.OutcomeError {
		t.Fatalf("expected OutcomeError for invalid p256dh, got %+v", badRes)
	}
}
