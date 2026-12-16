package restateexec

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/bus"
)

const liveFlushTimeout = 500 * time.Millisecond

type DirectLivePublisher func(context.Context, agentloop.LiveChunk) error

func (p DirectLivePublisher) Publish(ctx context.Context, c agentloop.LiveChunk) error {
	return p(ctx, c)
}

// NATSLivePublisher publishes live streaming frames over Core NATS and serves
// in-flight step snapshots via Core NATS Request-Reply.
type NATSLivePublisher struct {
	bus *bus.Bus
}

// NewNATSLivePublisher constructs a Core NATS live publisher backed by b.
func NewNATSLivePublisher(b *bus.Bus) *NATSLivePublisher {
	return &NATSLivePublisher{bus: b}
}

// Publish marshals chunk to JSON and publishes it on bus.LiveSubject(chunk.ChatID).
// It is nil-safe when p or its underlying bus is nil.
func (p *NATSLivePublisher) Publish(_ context.Context, chunk agentloop.LiveChunk) error {
	if p == nil || p.bus == nil || chunk.ChatID == "" {
		return nil
	}
	raw, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	return p.bus.Publish(bus.LiveSubject(chunk.ChatID), raw)
}

type natsStepSink struct {
	bus     *bus.Bus
	subject string
}

func (s *natsStepSink) Publish(_ context.Context, chunk agentloop.LiveChunk) error {
	if s == nil || s.bus == nil {
		return nil
	}
	subject := s.subject
	if subject == "" && chunk.ChatID != "" {
		subject = bus.LiveSubject(chunk.ChatID)
	}
	if subject == "" {
		return nil
	}
	raw, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	return s.bus.Publish(subject, raw)
}

// NewStepPublisher opens a batched Core NATS live feed for one model step and
// registers a Core NATS Request-Reply responder on bus.LiveSnapshotSubject(chatID).
// The returned cleanup function flushes pending deltas and unsubscribes the
// snapshot responder.
func (p *NATSLivePublisher) NewStepPublisher(chatID, turnID string, step int) (agentloop.LivePublisher, func()) {
	var b *bus.Bus
	if p != nil {
		b = p.bus
	}
	subject := ""
	if chatID != "" {
		subject = bus.LiveSubject(chatID)
	}
	sink := &natsStepSink{bus: b, subject: subject}
	batch := agentloop.NewBatchingLivePublisher(sink, 40*time.Millisecond).SetStep(chatID, turnID, step)

	var (
		sub            *nats.Subscription
		unsubReconnect func()
		reconnectMu    sync.Mutex
		closed         bool
	)
	if b != nil && chatID != "" {
		if s, err := b.Subscribe(bus.LiveSnapshotSubject(chatID), func(msg *nats.Msg) {
			snap := batch.CurrentSnapshot()
			raw, err := json.Marshal(snap)
			if err != nil {
				return
			}
			_ = msg.Respond(raw)
		}); err == nil {
			sub = s
			if b.IsConnected() {
				flushCtx, cancel := context.WithTimeout(context.Background(), liveFlushTimeout)
				_ = b.Flush(flushCtx)
				cancel()
			}
		}
		unsubReconnect = b.OnReconnect(func() {
			reconnectMu.Lock()
			defer reconnectMu.Unlock()
			if closed {
				return
			}
			_ = batch.Snapshot(context.Background())
		})
	}

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			reconnectMu.Lock()
			closed = true
			reconnectMu.Unlock()
			if unsubReconnect != nil {
				unsubReconnect()
			}
			_ = batch.Flush(context.Background())
			if sub != nil {
				_ = sub.Unsubscribe()
			}
			if b != nil && b.IsConnected() {
				flushCtx, cancel := context.WithTimeout(context.Background(), liveFlushTimeout)
				_ = b.Flush(flushCtx)
				cancel()
			}
		})
	}
	return batch, cleanup
}

func newStepPublisher(sink LivePublisher, chatID, turnID string, step int) (agentloop.LivePublisher, func()) {
	if transport, ok := sink.(*NATSLivePublisher); ok {
		return transport.NewStepPublisher(chatID, turnID, step)
	}
	batch := agentloop.NewBatchingLivePublisher(sink, 40*time.Millisecond).SetStep(chatID, turnID, step)
	return batch, func() { _ = batch.Flush(context.Background()) }
}

type stopEntry struct {
	ch        chan struct{}
	stopped   bool
	users     int
	expiresAt time.Time
}

type StopRegistry struct {
	mu      sync.Mutex
	entries map[string]*stopEntry
}

func NewStopRegistry() *StopRegistry { return &StopRegistry{entries: make(map[string]*stopEntry)} }

func (r *StopRegistry) entry(id string) *stopEntry {
	if r.entries == nil {
		r.entries = make(map[string]*stopEntry)
	}
	now := time.Now()
	for key, e := range r.entries {
		if e.users == 0 && !e.expiresAt.IsZero() && now.After(e.expiresAt) {
			delete(r.entries, key)
		}
	}
	entry := r.entries[id]
	if entry == nil {
		entry = &stopEntry{ch: make(chan struct{})}
		r.entries[id] = entry
	}
	return entry
}

func (r *StopRegistry) Watch(id string) (<-chan struct{}, func()) {
	r.mu.Lock()
	entry := r.entry(id)
	entry.users++
	r.mu.Unlock()
	return entry.ch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		entry.users--
		if entry.users == 0 && !entry.stopped {
			delete(r.entries, id)
		}
	}
}

func (r *StopRegistry) Stop(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.entry(id)
	if !entry.stopped {
		close(entry.ch)
		entry.stopped = true
	}
	entry.expiresAt = time.Now().Add(time.Minute)
	return nil
}

// NATSStopPublisher broadcasts cooperative turn-stop requests over Core NATS.
type NATSStopPublisher struct {
	bus *bus.Bus
}

// NewNATSStopPublisher constructs a Core NATS turn-stop publisher backed by b.
func NewNATSStopPublisher(b *bus.Bus) *NATSStopPublisher {
	return &NATSStopPublisher{bus: b}
}

// Stop publishes turnID on bus.TurnStopSubject(turnID).
func (p *NATSStopPublisher) Stop(_ context.Context, turnID string) error {
	if p == nil || p.bus == nil || turnID == "" {
		return nil
	}
	return p.bus.PublishString(bus.TurnStopSubject(turnID), turnID)
}

// SubscribeTurnStops subscribes to bus.TurnStopWildcard and forwards every stop
// signal to stops.
func SubscribeTurnStops(b *bus.Bus, stops *StopRegistry) (*nats.Subscription, error) {
	if b == nil {
		return nil, errors.New("nats bus is required")
	}
	if stops == nil {
		return nil, errors.New("stop registry is required")
	}
	sub, err := b.Subscribe(bus.TurnStopWildcard, func(msg *nats.Msg) {
		turnID := strings.TrimSpace(string(msg.Data))
		if turnID == "" {
			turnID = strings.TrimPrefix(msg.Subject, "guild.stop.")
		}
		if turnID == "" {
			return
		}
		_ = stops.Stop(context.Background(), turnID)
	})
	if err != nil {
		return nil, err
	}
	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.Flush(flushCtx); err != nil {
		_ = sub.Unsubscribe()
		return nil, err
	}
	return sub, nil
}
