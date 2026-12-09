package hub

import (
	"strings"
	"sync"
	"time"

	"guild.dev/server/internal/auth"
	"guild.dev/server/internal/crypto"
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

type storedTicket struct {
	identity TicketIdentity
	issuedAt time.Time
}

// TicketStore manages single-use, short-TTL in-memory WebSocket upgrade tickets.
type TicketStore struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	tickets map[string]storedTicket
}

// NewTicketStore creates a TicketStore with the default 30-second TTL.
func NewTicketStore() *TicketStore {
	return &TicketStore{
		ttl:     TicketTTL,
		now:     time.Now,
		tickets: make(map[string]storedTicket),
	}
}

// Mint creates and stores a single-use ticket formatted as `gst_<uuidv7hex>`.
func (s *TicketStore) Mint(id TicketIdentity) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneLocked()
	ticket := "gst_" + strings.ReplaceAll(crypto.UUIDv7(), "-", "")
	s.tickets[ticket] = storedTicket{
		identity: id,
		issuedAt: s.now(),
	}
	return ticket
}

// Consume atomically validates and deletes a ticket, returning nil if missing or expired.
func (s *TicketStore) Consume(ticket string) *TicketIdentity {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.tickets[ticket]
	if !ok {
		return nil
	}
	delete(s.tickets, ticket)
	if s.now().Sub(stored.issuedAt) >= s.ttl {
		return nil
	}
	id := stored.identity
	return &id
}

func (s *TicketStore) pruneLocked() {
	cutoff := s.now().Add(-s.ttl)
	for k, v := range s.tickets {
		if v.issuedAt.Before(cutoff) {
			delete(s.tickets, k)
		}
	}
}
