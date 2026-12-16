package hub

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/crypto"
)

// TicketTTL is the lifetime of a single-use WebSocket upgrade ticket.
const TicketTTL = 30 * time.Second

// TicketIdentity holds the authenticated session metadata bound to a WS upgrade ticket.
type TicketIdentity struct {
	User        *auth.User
	Surface     string // "", "work", or "control"
	SessionHash string
	ExpiresAt   time.Time
}

type ticketPayload struct {
	JTI         string     `json:"jti"`
	User        *auth.User `json:"user"`
	Surface     string     `json:"surface,omitempty"`
	SessionHash string     `json:"session_hash,omitempty"`
	ExpiresAt   time.Time  `json:"expires_at,omitempty"`
	IssuedAt    int64      `json:"issued_at"`
}

// TicketStore mints and validates stateless HMAC-SHA256 WebSocket upgrade tickets
// with local + cross-pod Core NATS single-use JTI replay protection.
type TicketStore struct {
	mu      sync.Mutex
	key     []byte
	ttl     time.Duration
	now     func() time.Time
	bus     *bus.Bus
	usedSub *nats.Subscription
	seenJTI map[string]time.Time
}

// NewTicketStore creates a TicketStore signed with a key derived from signingSecret.
// If signingSecret is empty, a random 32-byte process key is generated.
// If b is non-nil, consumed JTIs are broadcast and tracked across replicas via Core NATS.
func NewTicketStore(signingSecret string, b *bus.Bus) *TicketStore {
	var key []byte
	if signingSecret == "" {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
	} else {
		sum := sha256.Sum256([]byte("guild-ws-ticket-v1:" + signingSecret))
		key = sum[:]
	}

	s := &TicketStore{
		key:     key,
		ttl:     TicketTTL,
		now:     time.Now,
		bus:     b,
		seenJTI: make(map[string]time.Time),
	}
	if b != nil {
		if sub, err := b.Subscribe(bus.WSTicketUsedSubject, func(msg *nats.Msg) {
			jti := strings.TrimSpace(string(msg.Data))
			if jti == "" {
				return
			}
			s.recordUsed(jti)
		}); err == nil {
			s.usedSub = sub
		}
	}
	return s
}

// Close unsubscribes from cross-pod ticket replay notifications. Close is idempotent.
func (s *TicketStore) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	sub := s.usedSub
	s.usedSub = nil
	s.mu.Unlock()
	if sub != nil {
		_ = sub.Unsubscribe()
	}
}

// Mint creates a stateless HMAC-SHA256 WebSocket upgrade ticket formatted as
// `gst_<base64url(payloadJSON)>.<base64url(hmacSHA256)>`.
func (s *TicketStore) Mint(id TicketIdentity) string {
	var userCopy *auth.User
	if id.User != nil {
		cp := *id.User
		userCopy = &cp
	}
	payload := ticketPayload{
		JTI:         crypto.UUIDv7(),
		User:        userCopy,
		Surface:     id.Surface,
		SessionHash: id.SessionHash,
		ExpiresAt:   id.ExpiresAt.UTC(),
		IssuedAt:    s.now().UnixNano(),
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	mac := s.sign(payloadJSON)
	return "gst_" +
		base64.RawURLEncoding.EncodeToString(payloadJSON) +
		"." +
		base64.RawURLEncoding.EncodeToString(mac)
}

// Consume verifies the HMAC signature, TTL, and single-use JTI of ticket,
// returning nil if invalid, expired, or already consumed.
func (s *TicketStore) Consume(ticket string) *TicketIdentity {
	if !strings.HasPrefix(ticket, "gst_") {
		return nil
	}
	rest := strings.TrimPrefix(ticket, "gst_")
	encPayload, encMAC, ok := strings.Cut(rest, ".")
	if !ok || encPayload == "" || encMAC == "" || strings.Contains(encMAC, ".") {
		return nil
	}
	payloadJSON, err := base64.RawURLEncoding.DecodeString(encPayload)
	if err != nil || len(payloadJSON) == 0 {
		return nil
	}
	providedMAC, err := base64.RawURLEncoding.DecodeString(encMAC)
	if err != nil || len(providedMAC) != sha256.Size {
		return nil
	}
	expectedMAC := s.sign(payloadJSON)
	if !hmac.Equal(expectedMAC, providedMAC) {
		return nil
	}

	var payload ticketPayload
	if err := json.Unmarshal(payloadJSON, &payload); err != nil {
		return nil
	}
	if payload.JTI == "" || payload.User == nil || payload.IssuedAt <= 0 {
		return nil
	}

	now := s.now()
	issuedAt := time.Unix(0, payload.IssuedAt)
	if now.Sub(issuedAt) >= s.ttl {
		return nil
	}

	s.mu.Lock()
	s.pruneLocked(now)
	if _, seen := s.seenJTI[payload.JTI]; seen {
		s.mu.Unlock()
		return nil
	}
	s.seenJTI[payload.JTI] = now.Add(s.ttl)
	b := s.bus
	s.mu.Unlock()

	if b != nil {
		_ = b.PublishString(bus.WSTicketUsedSubject, payload.JTI)
	}

	return &TicketIdentity{
		User:        payload.User,
		Surface:     payload.Surface,
		SessionHash: payload.SessionHash,
		ExpiresAt:   payload.ExpiresAt,
	}
}

func (s *TicketStore) sign(payload []byte) []byte {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}

func (s *TicketStore) recordUsed(jti string) {
	now := s.now()
	s.mu.Lock()
	s.pruneLocked(now)
	s.seenJTI[jti] = now.Add(s.ttl)
	s.mu.Unlock()
}

func (s *TicketStore) pruneLocked(now time.Time) {
	for jti, exp := range s.seenJTI {
		if !now.Before(exp) {
			delete(s.seenJTI, jti)
		}
	}
}
