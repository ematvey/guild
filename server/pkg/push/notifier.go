package push

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultReadGrace is the delay after turn end before checking the read marker.
	DefaultReadGrace = 4 * time.Second
	// DefaultCoalesceWindow limits push frequency per (user, chat).
	DefaultCoalesceWindow = 20 * time.Second
)

// SendOutcome classifies the push service response.
type SendOutcome string

const (
	OutcomeOK    SendOutcome = "ok"
	OutcomeGone  SendOutcome = "gone"
	OutcomeError SendOutcome = "error"
)

// SendResult reports the outcome of one push delivery attempt.
type SendResult struct {
	Outcome SendOutcome
	Error   string
}

// Payload is the JSON notification body sent to a browser push endpoint.
type Payload struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url"`
	Tag    string `json:"tag,omitempty"`
	ChatID string `json:"chat_id,omitempty"`
}

// Sender delivers one Web Push notification to a registered subscription.
type Sender interface {
	Send(ctx context.Context, sub SubscriptionRow, payload Payload, topic string) SendResult
}

// HTTPSender delivers VAPID-signed push requests over HTTP.
type HTTPSender struct {
	Keys       VAPIDKeys
	Subject    string
	HTTPClient *http.Client
}

// Send signs a VAPID header and POSTs the notification payload to sub.Endpoint.
func (s *HTTPSender) Send(ctx context.Context, sub SubscriptionRow, payload Payload, topic string) SendResult {
	u, err := url.Parse(sub.Endpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return SendResult{Outcome: OutcomeError, Error: "invalid push endpoint"}
	}
	audience := u.Scheme + "://" + u.Host
	authHeader, err := SignVAPIDHeader(s.Keys, audience, s.Subject, time.Now().UTC())
	if err != nil {
		return SendResult{Outcome: OutcomeError, Error: err.Error()}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return SendResult{Outcome: OutcomeError, Error: err.Error()}
	}
	encrypted, err := EncryptPayload(raw, sub.P256DH, sub.Auth)
	if err != nil {
		return SendResult{Outcome: OutcomeError, Error: err.Error()}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(encrypted))
	if err != nil {
		return SendResult{Outcome: OutcomeError, Error: err.Error()}
	}
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("TTL", "60")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	if topic != "" {
		req.Header.Set("Topic", topic)
	}
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return SendResult{Outcome: OutcomeError, Error: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return SendResult{Outcome: OutcomeOK}
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return SendResult{Outcome: OutcomeGone, Error: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return SendResult{Outcome: OutcomeError, Error: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, string(body))}
}

// TurnEndedEvent carries metadata about a completed Turn for push evaluation.
type TurnEndedEvent struct {
	OrgID  string
	UserID string
	ChatID string
	Title  string
	Failed bool
	Body   string
}

// ReadState queries a thread's latest event sequence and a user's read marker.
type ReadState interface {
	LastEventSeq(ctx context.Context, chatID string) (*int64, error)
	ReadSeq(ctx context.Context, userID, chatID string) (*int64, error)
}

// Notifier decides when to send Web Push notifications after a turn ends.
type Notifier struct {
	store          *Store
	reads          ReadState
	senderFn       func(context.Context) (Sender, error)
	grace          time.Duration
	coalesceWindow time.Duration
	logger         *slog.Logger

	mu     sync.Mutex
	sentAt map[string]time.Time
}

// NotifierOption customizes Notifier timings or logger.
type NotifierOption func(*Notifier)

// WithGrace sets the read-grace period before deciding whether to push.
func WithGrace(d time.Duration) NotifierOption {
	return func(n *Notifier) { n.grace = d }
}

// WithCoalesceWindow sets the per-(user, chat) push coalescing window.
func WithCoalesceWindow(d time.Duration) NotifierOption {
	return func(n *Notifier) { n.coalesceWindow = d }
}

// WithLogger sets the structured logger used by Notifier.
func WithLogger(l *slog.Logger) NotifierOption {
	return func(n *Notifier) { n.logger = l }
}

// NewNotifier constructs a turn-end push Notifier.
func NewNotifier(
	store *Store,
	reads ReadState,
	senderFn func(context.Context) (Sender, error),
	opts ...NotifierOption,
) *Notifier {
	n := &Notifier{
		store:          store,
		reads:          reads,
		senderFn:       senderFn,
		grace:          DefaultReadGrace,
		coalesceWindow: DefaultCoalesceWindow,
		logger:         slog.Default(),
		sentAt:         make(map[string]time.Time),
	}
	for _, opt := range opts {
		opt(n)
	}
	return n
}

// TurnEnded waits the configured grace period, skips if the user already read
// through the turn's final event, and otherwise delivers one push notification.
func (n *Notifier) TurnEnded(ctx context.Context, ev TurnEndedEvent) {
	var endSeq *int64
	if n.reads != nil {
		seq, err := n.reads.LastEventSeq(ctx, ev.ChatID)
		if err != nil {
			n.logger.Warn("push turnEnded lastEventSeq failed", "chat_id", ev.ChatID, "err", err)
			return
		}
		endSeq = seq
	}

	if n.grace > 0 {
		timer := time.NewTimer(n.grace)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	if endSeq != nil && n.reads != nil {
		readSeq, err := n.reads.ReadSeq(ctx, ev.UserID, ev.ChatID)
		if err != nil {
			n.logger.Warn("push turnEnded readSeq failed", "chat_id", ev.ChatID, "err", err)
			return
		}
		if readSeq != nil && *readSeq >= *endSeq {
			return
		}
	}

	if err := n.notify(ctx, ev.UserID, ev.ChatID, TurnEndedPayload(ev), PushTopic(ev.ChatID)); err != nil {
		n.logger.Warn("push turnEnded notify failed", "chat_id", ev.ChatID, "err", err)
	}
}

// Test sends an immediate test notification to every subscription of userID
// and returns the number accepted by push services.
func (n *Notifier) Test(ctx context.Context, userID string) (int, error) {
	subs, err := n.store.ForUser(ctx, userID)
	if err != nil {
		return 0, err
	}
	if len(subs) == 0 {
		return 0, nil
	}
	sender, err := n.senderFn(ctx)
	if err != nil {
		return 0, err
	}
	delivered := 0
	for _, sub := range subs {
		res := sender.Send(ctx, sub, Payload{
			Title: "Guild notifications are on",
			Body:  "This is a test notification.",
			URL:   "/chats",
		}, "guild-test")
		n.record(ctx, sub, res)
		if res.Outcome == OutcomeOK {
			delivered++
		}
	}
	return delivered, nil
}

// NotifyMention sends a Web Push notification to userID when they are @mentioned in a Channel.
func (n *Notifier) NotifyMention(ctx context.Context, userID, channelID, parentMessageID, channelName, authorLabel, excerpt string) {
	if n == nil || userID == "" {
		return
	}
	title := fmt.Sprintf("%s mentioned you in #%s", authorLabel, channelName)
	if strings.TrimSpace(authorLabel) == "" {
		title = fmt.Sprintf("You were mentioned in #%s", channelName)
	}
	body := strings.TrimSpace(excerpt)
	if body == "" {
		body = "Open channel to view message."
	}
	if len(body) > 200 {
		body = body[:200]
	}
	targetURL := "/channels/" + channelID
	if strings.TrimSpace(parentMessageID) != "" {
		targetURL = "/channels/" + channelID + "/t/" + strings.TrimSpace(parentMessageID)
	}
	payload := Payload{
		Title: title,
		Body:  body,
		URL:   targetURL,
		Tag:   "channel-mention-" + channelID,
	}
	if err := n.notify(ctx, userID, "channel:"+channelID, payload, PushTopic("channel:"+channelID)); err != nil {
		n.logger.Warn("push channel mention notify failed", "channel_id", channelID, "user_id", userID, "err", err)
	}
}

func (n *Notifier) notify(ctx context.Context, userID, chatID string, payload Payload, topic string) error {
	key := userID + ":" + chatID
	now := time.Now()

	n.mu.Lock()
	if last, ok := n.sentAt[key]; ok && now.Sub(last) < n.coalesceWindow {
		n.mu.Unlock()
		return nil
	}
	n.mu.Unlock()

	subs, err := n.store.ForUser(ctx, userID)
	if err != nil {
		return err
	}
	if len(subs) == 0 {
		return nil
	}

	n.mu.Lock()
	n.sentAt[key] = now
	for k, at := range n.sentAt {
		if now.Sub(at) > n.coalesceWindow {
			delete(n.sentAt, k)
		}
	}
	n.mu.Unlock()

	sender, err := n.senderFn(ctx)
	if err != nil {
		return err
	}
	for _, sub := range subs {
		res := sender.Send(ctx, sub, payload, topic)
		n.record(ctx, sub, res)
	}
	return nil
}

func (n *Notifier) record(ctx context.Context, sub SubscriptionRow, res SendResult) {
	if res.Outcome == OutcomeOK {
		_ = n.store.MarkSeen(ctx, sub.Endpoint)
		return
	}
	_ = n.store.RecordFailure(ctx, sub.Endpoint, res.Error, res.Outcome == OutcomeGone)
	if res.Outcome != OutcomeGone {
		n.logger.Warn("push delivery failed", "device_id", sub.DeviceID, "err", res.Error)
	}
}

// PushTopic hashes chatID into a stable 32-character URL-safe Web Push Topic.
func PushTopic(chatID string) string {
	sum := sha256.Sum256([]byte(chatID))
	encoded := base64.RawURLEncoding.EncodeToString(sum[:])
	if len(encoded) > 31 {
		encoded = encoded[:31]
	}
	return "c" + encoded
}

// TurnEndedPayload builds the generic notification payload for a completed turn.
func TurnEndedPayload(ev TurnEndedEvent) Payload {
	title := ev.Title
	if title == "" {
		title = "Guild"
	}
	body := ev.Body
	if ev.Failed {
		body = "The run failed."
	} else if body == "" {
		body = "The answer is ready."
	}
	return Payload{
		Title:  title,
		Body:   body,
		URL:    "/thread/" + ev.ChatID,
		Tag:    "chat-" + ev.ChatID,
		ChatID: ev.ChatID,
	}
}
