package hub

import (
	"context"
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

const (
	wsTicketClaimTimeout = 2 * time.Second
	wsTicketFlushTimeout = 250 * time.Millisecond
	maxIssuedTickets     = 65536
)

// TicketIdentity holds the authenticated session metadata bound to a WS upgrade ticket.
type TicketIdentity struct {
	MachineID   string
	User        *auth.User
	Surface     string // "", "work", or "control"
	SessionHash string
	ExpiresAt   time.Time
}

type ticketPayload struct {
	MachineID   string     `json:"machine_id,omitempty"`
	JTI         string     `json:"jti"`
	IssuerPod   string     `json:"issuer_pod,omitempty"`
	User        *auth.User `json:"user"`
	Surface     string     `json:"surface,omitempty"`
	SessionHash string     `json:"session_hash,omitempty"`
	ExpiresAt   time.Time  `json:"expires_at,omitempty"`
	IssuedAt    int64      `json:"issued_at"`
}

// TicketStore mints and validates HMAC-SHA256 WebSocket upgrade tickets with
// atomic single-use consumption enforced locally or via Core NATS Request-Reply
// against the issuing replica.
type TicketStore struct {
	mu       sync.Mutex
	key      []byte
	ttl      time.Duration
	now      func() time.Time
	bus      *bus.Bus
	claimSub *nats.Subscription
	issued   map[string]time.Time
}

// NewTicketStore creates a TicketStore signed with a key derived from signingSecret.
// If signingSecret is empty, a random 32-byte process key is generated.
// If b is non-nil, the store subscribes on bus.WSTicketClaimSubject(b.PodID()) to
// serve atomic single-use claims for tickets minted by this replica.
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
		key:    key,
		ttl:    TicketTTL,
		now:    time.Now,
		bus:    b,
		issued: make(map[string]time.Time),
	}
	if b != nil {
		if sub, err := b.Subscribe(bus.WSTicketClaimSubject(b.PodID()), func(msg *nats.Msg) {
			jti := strings.TrimSpace(string(msg.Data))
			if jti != "" && s.claimLocal(jti) {
				_ = msg.Respond([]byte("1"))
				return
			}
			_ = msg.Respond([]byte("0"))
		}); err == nil {
			s.claimSub = sub
			flushCtx, cancel := context.WithTimeout(context.Background(), wsTicketFlushTimeout)
			_ = b.Flush(flushCtx)
			cancel()
		}
	}
	return s
}

// Close unsubscribes from cross-pod ticket claim requests. Close is idempotent.
func (s *TicketStore) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	sub := s.claimSub
	s.claimSub = nil
	b := s.bus
	s.mu.Unlock()
	if sub != nil {
		_ = sub.Unsubscribe()
		if b != nil && b.IsConnected() {
			flushCtx, cancel := context.WithTimeout(context.Background(), wsTicketFlushTimeout)
			_ = b.Flush(flushCtx)
			cancel()
		}
	}
}

// Mint creates an HMAC-SHA256 WebSocket upgrade ticket formatted as
// `gst_<base64url(payloadJSON)>.<base64url(hmacSHA256)>` and records its JTI
// locally for atomic single-use claiming.
func (s *TicketStore) Mint(id TicketIdentity) string {
	var userCopy *auth.User
	if id.User != nil {
		cp := *id.User
		userCopy = &cp
	}
	now := s.now()
	jti := crypto.UUIDv7()
	issuerPod := ""
	if s.bus != nil {
		issuerPod = s.bus.PodID()
	}
	payload := ticketPayload{
		JTI:         jti,
		MachineID:   id.MachineID,
		IssuerPod:   issuerPod,
		User:        userCopy,
		Surface:     id.Surface,
		SessionHash: id.SessionHash,
		ExpiresAt:   id.ExpiresAt.UTC(),
		IssuedAt:    now.UnixNano(),
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	mac := s.sign(payloadJSON)

	s.mu.Lock()
	s.pruneLocked(now)
	if len(s.issued) >= maxIssuedTickets {
		s.evictOldestLocked()
	}
	s.issued[jti] = now.Add(s.ttl)
	s.mu.Unlock()

	return "gst_" +
		base64.RawURLEncoding.EncodeToString(payloadJSON) +
		"." +
		base64.RawURLEncoding.EncodeToString(mac)
}

// Consume verifies the HMAC signature, TTL, and atomically claims the single-use JTI
// (locally when issued by this replica, or via synchronous Core NATS Request-Reply
// to the issuing replica), returning nil if invalid, expired, already consumed, or
// if the issuing replica is unreachable.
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

	b := s.bus
	if payload.IssuerPod == "" || (b != nil && payload.IssuerPod == b.PodID()) {
		if !s.claimLocal(payload.JTI) {
			return nil
		}
	} else {
		if b == nil {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), wsTicketClaimTimeout)
		msg, err := b.Request(ctx, bus.WSTicketClaimSubject(payload.IssuerPod), []byte(payload.JTI))
		cancel()
		if err != nil || msg == nil || string(msg.Data) != "1" {
			return nil
		}
	}

	return &TicketIdentity{
		User:        payload.User,
		MachineID:   payload.MachineID,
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

func (s *TicketStore) claimLocal(jti string) bool {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked(now)
	exp, ok := s.issued[jti]
	if !ok {
		return false
	}
	delete(s.issued, jti)
	return now.Before(exp)
}

func (s *TicketStore) pruneLocked(now time.Time) {
	for jti, exp := range s.issued {
		if !now.Before(exp) {
			delete(s.issued, jti)
		}
	}
}

func (s *TicketStore) evictOldestLocked() {
	var (
		oldestJTI string
		oldestExp time.Time
		found     bool
	)
	for jti, exp := range s.issued {
		if !found || exp.Before(oldestExp) {
			oldestJTI = jti
			oldestExp = exp
			found = true
		}
	}
	if found {
		delete(s.issued, oldestJTI)
	}
}

// ConnectorCredential delegates a session to a single Machine. Session expiry,
// revocation and ownership are checked on each use.
type ConnectorCredential struct {
	MachineID   string `json:"machine_id"`
	SessionHash string `json:"session_hash"`
	Scope       string `json:"scope"`
}

func (s *TicketStore) SignConnector(c ConnectorCredential) (string, error) {
	return crypto.SignHS256JWT(string(s.sign([]byte("guild.connector.v1"))), c)
}

func (s *TicketStore) VerifyConnector(raw string) (ConnectorCredential, error) {
	var c ConnectorCredential
	err := crypto.VerifyHS256JWT(string(s.sign([]byte("guild.connector.v1"))), raw, 0, &c)
	return c, err
}
