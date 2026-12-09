package db

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const BarrierChannel = "guild_notify_barrier"

// DefaultNotifyChannels lists every PostgreSQL LISTEN/NOTIFY channel used by Guild.
var DefaultNotifyChannels = []string{
	"guild_thread_committed",
	"guild_turn_queue",
	"guild_chat_status",
	"guild_workspace",
	"guild_workspace_identity",
	"guild_events",
	"guild_compaction",
	"guild_activity_conversation",
	"guild_activity_list",
	"guild_subagent_tree",
	"guild_agents",
	"guild_agent_runs",
	"guild_routines",
	"guild_agent_threads",
	"guild_skills",
	"guild_apps",
	BarrierChannel,
}

// Notify sends a PostgreSQL NOTIFY on channel with payload using exec (pool, conn, or tx).
func Notify(ctx context.Context, exec Querier, channel, payload string) error {
	_, err := exec.Exec(ctx, "SELECT pg_notify($1, $2)", channel, payload)
	return err
}

// NotifyHandler receives a channel name and notification payload.
type NotifyHandler func(channel, payload string)

// ReconnectHandler is called after the LISTEN connection recovers from a disconnect.
type ReconnectHandler func()

// NotifyHub holds one dedicated PostgreSQL LISTEN connection with automatic reconnect
// and fans out notifications to in-process subscribers.
type NotifyHub struct {
	connString string
	logger     *slog.Logger

	mu                sync.RWMutex
	nextID            int
	allHandlers       map[int]NotifyHandler
	channelHandlers   map[string]map[int]NotifyHandler
	reconnectHandlers map[int]ReconnectHandler
	barriers          map[string]chan struct{}
	channels          map[string]struct{}

	listenMu   sync.Mutex
	listenConn *pgx.Conn
	ready      chan struct{}
	readyOnce  sync.Once

	cancel context.CancelFunc
	done   chan struct{}
}

// NewNotifyHub creates and starts a NotifyHub connected to connString.
func NewNotifyHub(ctx context.Context, connString string, logger *slog.Logger) *NotifyHub {
	if logger == nil {
		logger = slog.Default()
	}
	runCtx, cancel := context.WithCancel(ctx)
	h := &NotifyHub{
		connString:        connString,
		logger:            logger,
		allHandlers:       make(map[int]NotifyHandler),
		channelHandlers:   make(map[string]map[int]NotifyHandler),
		reconnectHandlers: make(map[int]ReconnectHandler),
		barriers:          make(map[string]chan struct{}),
		channels:          make(map[string]struct{}, len(DefaultNotifyChannels)),
		ready:             make(chan struct{}),
		cancel:            cancel,
		done:              make(chan struct{}),
	}
	for _, ch := range DefaultNotifyChannels {
		h.channels[ch] = struct{}{}
	}
	go h.loop(runCtx)
	return h
}

// WaitReady waits until the initial LISTEN connection is established or ctx expires.
func (h *NotifyHub) WaitReady(ctx context.Context) error {
	select {
	case <-h.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Subscribe registers a handler for a specific NOTIFY channel and returns an unsubscribe func.
func (h *NotifyHub) Subscribe(channel string, fn NotifyHandler) func() {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	if h.channelHandlers[channel] == nil {
		h.channelHandlers[channel] = make(map[int]NotifyHandler)
	}
	h.channelHandlers[channel][id] = fn
	_, alreadyListening := h.channels[channel]
	h.channels[channel] = struct{}{}
	h.mu.Unlock()

	if !alreadyListening {
		h.listenMu.Lock()
		if h.listenConn != nil {
			_, _ = h.listenConn.Exec(context.Background(), "LISTEN "+pgx.Identifier{channel}.Sanitize())
		}
		h.listenMu.Unlock()
	}

	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if m := h.channelHandlers[channel]; m != nil {
			delete(m, id)
		}
	}
}

// SubscribeAll registers a handler for every non-barrier NOTIFY channel.
func (h *NotifyHub) SubscribeAll(fn NotifyHandler) func() {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	h.allHandlers[id] = fn
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.allHandlers, id)
	}
}

// OnReconnect registers a callback invoked after the LISTEN connection reconnects.
func (h *NotifyHub) OnReconnect(fn ReconnectHandler) func() {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	h.reconnectHandlers[id] = fn
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.reconnectHandlers, id)
	}
}

// Barrier sends a barrier notification on the LISTEN connection and blocks until it is
// received back, ensuring every earlier committed NOTIFY has been dispatched.
func (h *NotifyHub) Barrier(ctx context.Context) error {
	if err := h.WaitReady(ctx); err != nil {
		return err
	}
	token := uuid.NewString()
	ch := make(chan struct{})
	h.mu.Lock()
	h.barriers[token] = ch
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.barriers, token)
		h.mu.Unlock()
	}()

	conn, err := pgx.Connect(ctx, h.connString)
	if err != nil {
		return fmt.Errorf("barrier connect: %w", err)
	}
	_, err = conn.Exec(ctx, "SELECT pg_notify($1, $2)", BarrierChannel, token)
	_ = conn.Close(ctx)
	if err != nil {
		return fmt.Errorf("barrier notify: %w", err)
	}

	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops the LISTEN loop and closes the dedicated PostgreSQL connection.
func (h *NotifyHub) Close() {
	h.cancel()
	<-h.done
}

func (h *NotifyHub) loop(ctx context.Context) {
	defer close(h.done)
	backoff := 250 * time.Millisecond
	listened := false

	for {
		if ctx.Err() != nil {
			return
		}
		conn, err := pgx.Connect(ctx, h.connString)
		if err != nil {
			h.logger.Warn("notify hub could not connect", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 5*time.Second)
			continue
		}

		if err := h.listenAll(ctx, conn); err != nil {
			_ = conn.Close(context.Background())
			h.logger.Warn("notify hub LISTEN failed", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 5*time.Second)
			continue
		}

		h.listenMu.Lock()
		h.listenConn = conn
		h.listenMu.Unlock()

		backoff = 250 * time.Millisecond
		h.readyOnce.Do(func() { close(h.ready) })

		if listened {
			h.logger.Info("notify connection restored; subscribers resync")
			h.fireReconnect()
		}
		listened = true

		for {
			notification, err := conn.WaitForNotification(ctx)
			if err != nil {
				if ctx.Err() == nil {
					h.logger.Warn("notify connection lost", "err", err)
				}
				break
			}
			h.dispatch(notification.Channel, notification.Payload)
		}

		h.listenMu.Lock()
		if h.listenConn == conn {
			h.listenConn = nil
		}
		h.listenMu.Unlock()
		_ = conn.Close(context.Background())
	}
}

func (h *NotifyHub) listenAll(ctx context.Context, conn *pgx.Conn) error {
	h.mu.RLock()
	chans := make([]string, 0, len(h.channels))
	for ch := range h.channels {
		chans = append(chans, ch)
	}
	h.mu.RUnlock()

	for _, ch := range chans {
		if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{ch}.Sanitize()); err != nil {
			return err
		}
	}
	return nil
}

func (h *NotifyHub) dispatch(channel, payload string) {
	if channel == BarrierChannel {
		h.mu.Lock()
		if ch, ok := h.barriers[payload]; ok {
			close(ch)
			delete(h.barriers, payload)
		}
		h.mu.Unlock()
		return
	}

	h.mu.RLock()
	var targets []NotifyHandler
	for _, fn := range h.allHandlers {
		targets = append(targets, fn)
	}
	if chMap := h.channelHandlers[channel]; chMap != nil {
		for _, fn := range chMap {
			targets = append(targets, fn)
		}
	}
	h.mu.RUnlock()

	for _, fn := range targets {
		fn(channel, payload)
	}
}

func (h *NotifyHub) fireReconnect() {
	h.mu.RLock()
	handlers := make([]ReconnectHandler, 0, len(h.reconnectHandlers))
	for _, fn := range h.reconnectHandlers {
		handlers = append(handlers, fn)
	}
	h.mu.RUnlock()
	for _, fn := range handlers {
		fn()
	}
}
