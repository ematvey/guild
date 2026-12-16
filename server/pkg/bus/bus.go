package bus

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
)

const (
	defaultConnectTimeout = 5 * time.Second
	defaultReconnectWait  = 250 * time.Millisecond
	initialRetryInterval  = 100 * time.Millisecond
	closeFlushTimeout     = 500 * time.Millisecond
)

// Bus wraps a Core NATS connection with process identity and reconnect fan-out.
type Bus struct {
	nc     *nats.Conn
	url    string
	logger *slog.Logger
	podID  string

	mu                sync.RWMutex
	reconnectHandlers map[int]func()
	nextID            int

	closeOnce sync.Once
}

// Connect establishes a Core NATS connection to natsURL and verifies connectivity before returning.
// Once connected, the underlying NATS client automatically reconnects indefinitely and notifies
// all callbacks registered via OnReconnect.
func Connect(ctx context.Context, natsURL string, logger *slog.Logger) (*Bus, error) {
	natsURL = strings.TrimSpace(natsURL)
	if natsURL == "" {
		return nil, errors.New("nats url is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}

	b := &Bus{
		url:               natsURL,
		logger:            logger,
		podID:             newPodID(),
		reconnectHandlers: make(map[int]func()),
	}

	_, hasDeadline := ctx.Deadline()
	var (
		nc  *nats.Conn
		err error
	)
	for {
		timeout := defaultConnectTimeout
		if deadline, ok := ctx.Deadline(); ok {
			rem := time.Until(deadline)
			if rem <= 0 {
				if err != nil {
					return nil, fmt.Errorf("connect nats %q: %w", natsURL, err)
				}
				return nil, ctx.Err()
			}
			if rem < timeout {
				timeout = rem
			}
		}

		opts := []nats.Option{
			nats.Name("guild-" + b.podID),
			nats.MaxReconnects(-1),
			nats.ReconnectWait(defaultReconnectWait),
			nats.Timeout(timeout),
			nats.ReconnectHandler(func(c *nats.Conn) {
				b.logger.Info("nats reconnected", "url", c.ConnectedUrl(), "pod_id", b.podID)
				b.fireReconnect()
			}),
			nats.DisconnectErrHandler(func(_ *nats.Conn, discErr error) {
				if discErr != nil {
					b.logger.Warn("nats disconnected", "err", discErr, "pod_id", b.podID)
				}
			}),
			nats.ErrorHandler(func(_ *nats.Conn, sub *nats.Subscription, asyncErr error) {
				subject := ""
				if sub != nil {
					subject = sub.Subject
				}
				b.logger.Warn("nats async error", "subject", subject, "err", asyncErr, "pod_id", b.podID)
			}),
			nats.ClosedHandler(func(_ *nats.Conn) {
				b.logger.Debug("nats connection closed", "pod_id", b.podID)
			}),
		}

		nc, err = nats.Connect(natsURL, opts...)
		if err == nil {
			break
		}
		if !hasDeadline || ctx.Err() != nil {
			return nil, fmt.Errorf("connect nats %q: %w", natsURL, err)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connect nats %q: %w", natsURL, err)
		case <-time.After(initialRetryInterval):
		}
	}

	if !nc.IsConnected() {
		nc.Close()
		return nil, fmt.Errorf("connect nats %q: connection not established", natsURL)
	}
	flushCtx, cancelFlush := ensureDeadline(ctx, defaultConnectTimeout)
	err = nc.FlushWithContext(flushCtx)
	cancelFlush()
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("flush nats %q: %w", natsURL, err)
	}

	b.nc = nc
	return b, nil
}

func newPodID() string {
	if id, err := uuid.NewV7(); err == nil {
		return id.String()
	}
	return uuid.NewString()
}

// Conn returns the underlying *nats.Conn.
func (b *Bus) Conn() *nats.Conn {
	return b.nc
}

// PodID returns the unique identifier for this Bus process instance.
func (b *Bus) PodID() string {
	return b.podID
}

// URL returns the currently connected NATS server URL, falling back to the configured URL.
func (b *Bus) URL() string {
	if b.nc != nil {
		if connected := b.nc.ConnectedUrl(); connected != "" {
			return connected
		}
	}
	return b.url
}

// Publish sends a raw payload to subject.
func (b *Bus) Publish(subject string, data []byte) error {
	return b.nc.Publish(subject, data)
}

// PublishString sends a string payload to subject.
func (b *Bus) PublishString(subject, payload string) error {
	return b.nc.Publish(subject, []byte(payload))
}

// Request sends a synchronous Core NATS request-reply message respecting ctx.
func (b *Bus) Request(ctx context.Context, subject string, data []byte) (*nats.Msg, error) {
	return b.nc.RequestWithContext(ctx, subject, data)
}

// Subscribe creates an asynchronous subscription on subject.
func (b *Bus) Subscribe(subject string, handler nats.MsgHandler) (*nats.Subscription, error) {
	return b.nc.Subscribe(subject, handler)
}

// Flush waits until all buffered commands have been processed by the NATS server.
func (b *Bus) Flush(ctx context.Context) error {
	flushCtx, cancel := ensureDeadline(ctx, defaultConnectTimeout)
	defer cancel()
	return b.nc.FlushWithContext(flushCtx)
}

func ensureDeadline(ctx context.Context, fallback time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		return context.WithTimeout(context.Background(), fallback)
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, fallback)
}

// OnReconnect registers a callback invoked asynchronously whenever the NATS connection recovers.
// Calling the returned function unregisters the callback.
func (b *Bus) OnReconnect(fn func()) (unsub func()) {
	if fn == nil {
		return func() {}
	}
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	b.reconnectHandlers[id] = fn
	b.mu.Unlock()

	return func() {
		b.mu.Lock()
		delete(b.reconnectHandlers, id)
		b.mu.Unlock()
	}
}

// IsConnected reports whether the underlying NATS connection is currently active.
func (b *Bus) IsConnected() bool {
	return b != nil && b.nc != nil && b.nc.IsConnected()
}

// Close flushes pending outbound messages briefly and closes the NATS connection.
// Close is idempotent.
func (b *Bus) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		if b.nc == nil {
			return
		}
		if b.nc.IsConnected() {
			_ = b.nc.FlushTimeout(closeFlushTimeout)
		}
		b.nc.Close()
	})
}

func (b *Bus) fireReconnect() {
	b.mu.RLock()
	handlers := make([]func(), 0, len(b.reconnectHandlers))
	for _, fn := range b.reconnectHandlers {
		handlers = append(handlers, fn)
	}
	b.mu.RUnlock()

	for _, fn := range handlers {
		go fn()
	}
}
