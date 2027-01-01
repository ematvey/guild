package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"guild.dev/server/pkg/bus"
)

const BarrierChannel = "guild_notify_barrier"

// DefaultNotifyChannels lists every notification channel used by Guild.
var DefaultNotifyChannels = []string{
	"guild_chats",
	"guild_thread_events",
	"guild_thread_committed",
	"guild_turn_queue",
	"guild_chat_status",
	"guild_compaction",
	"guild_context_usage",
	"guild_workspace",
	"guild_workspace_identity",
	"guild_member_profile",
	"guild_events",
	"guild_org_events",
	"guild_activity_conversation",
	"guild_activity_list",
	"guild_subagent_tree",
	"guild_subagent_runs",
	"guild_agents",
	"guild_agent_runs",
	"guild_agent_threads",
	"guild_routines",
	"guild_agent_routines",
	"guild_skills",
	"guild_apps",
	"guild_spaces",
	"guild_channels",
	"guild_channel_messages",
	"guild_channel_tasks",
	"guild_channel_mentions",
	"guild_workspace_sync",
	"guild_member_connections",
	"guild_mcp_server_clients",
	"guild_admin_integrations",
	"guild_admin_compliance",
	"guild_admin_llm_config",
	"guild_admin_identity",
	"guild_execution_profiles",
	"guild_harnesses",
	"guild_projects",
	"guild_machines",
	"guild_machine_status",
	BarrierChannel,
}

// Publisher is the minimal publishing interface satisfied by *bus.Bus.
type Publisher interface {
	PublishString(subject, payload string) error
}

var (
	busRegistryMu sync.RWMutex
	poolBuses     = make(map[*pgxpool.Pool]*bus.Bus)
	defaultBus    *bus.Bus
)

// BindBus associates pool with b so Notify, Publish, and post-commit WithTx flushes
// route through b. Call the returned unbind function when the pool is closed.
func BindBus(pool *pgxpool.Pool, b *bus.Bus) (unbind func()) {
	if pool == nil {
		return func() {}
	}
	busRegistryMu.Lock()
	if b == nil {
		delete(poolBuses, pool)
		busRegistryMu.Unlock()
		return func() {}
	}
	poolBuses[pool] = b
	busRegistryMu.Unlock()

	return func() {
		busRegistryMu.Lock()
		if poolBuses[pool] == b {
			delete(poolBuses, pool)
		}
		busRegistryMu.Unlock()
	}
}

// SetDefaultBus registers a fallback *bus.Bus used when Notify is called with a
// non-pool Querier (such as a raw pgx.Tx or *pgxpool.Conn) or an unbound pool.
// Prefer BindBus so parallel tests remain isolated.
func SetDefaultBus(b *bus.Bus) (reset func()) {
	busRegistryMu.Lock()
	prev := defaultBus
	defaultBus = b
	busRegistryMu.Unlock()

	return func() {
		busRegistryMu.Lock()
		if defaultBus == b {
			defaultBus = prev
		}
		busRegistryMu.Unlock()
	}
}

func busForPool(pool *pgxpool.Pool) *bus.Bus {
	busRegistryMu.RLock()
	defer busRegistryMu.RUnlock()
	if pool != nil {
		if b, ok := poolBuses[pool]; ok {
			return b
		}
	}
	return defaultBus
}

func defaultBusOrNil() *bus.Bus {
	busRegistryMu.RLock()
	b := defaultBus
	busRegistryMu.RUnlock()
	return b
}

// Notify publishes a notification on channel with payload over Core NATS.
// When exec is a transaction created by WithTx, the notification is buffered and
// published in FIFO order only after the transaction commits.
// When no bus is bound for exec, Notify returns nil without executing SQL.
func Notify(_ context.Context, exec Querier, channel, payload string) error {
	switch v := exec.(type) {
	case *txWithNotify:
		v.enqueue(channel, payload)
		return nil
	case *pgxpool.Pool:
		b := busForPool(v)
		if b == nil {
			return nil
		}
		return b.PublishString(bus.NotifySubject(channel), payload)
	default:
		b := defaultBusOrNil()
		if b == nil {
			return nil
		}
		return b.PublishString(bus.NotifySubject(channel), payload)
	}
}

// Publish directly publishes a notification on channel with payload using the bus
// bound to pool. Callers that already committed their transaction can use Publish
// directly. When no bus is bound, Publish returns nil.
func Publish(pool *pgxpool.Pool, channel, payload string) error {
	b := busForPool(pool)
	if b == nil {
		return nil
	}
	return b.PublishString(bus.NotifySubject(channel), payload)
}

// FlushBus flushes pending Core NATS publications on the bus bound to pool.
// When no bus is bound, FlushBus returns nil.
func FlushBus(ctx context.Context, pool *pgxpool.Pool) error {
	b := busForPool(pool)
	if b == nil {
		return nil
	}
	return b.Flush(ctx)
}

// NotifyHandler receives a channel name and notification payload.
type NotifyHandler func(channel, payload string)

// ReconnectHandler is called after the underlying bus connection recovers from a disconnect.
type ReconnectHandler func()

// NotifyHub subscribes to Core NATS notifications under guild.notify.> and fans
// them out to in-process subscribers.
type NotifyHub struct {
	bus    *bus.Bus
	logger *slog.Logger

	mu                sync.RWMutex
	nextID            int
	allHandlers       map[int]NotifyHandler
	channelHandlers   map[string]map[int]NotifyHandler
	reconnectHandlers map[int]ReconnectHandler
	barriers          map[string]chan struct{}

	unsubReconnect func()

	ready     chan struct{}
	readyOnce sync.Once

	cancel context.CancelFunc
	done   chan struct{}
}

// NewNotifyHub creates and starts a NotifyHub backed by b.
func NewNotifyHub(ctx context.Context, b *bus.Bus, logger *slog.Logger) *NotifyHub {
	if logger == nil {
		logger = slog.Default()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithCancel(ctx)
	h := &NotifyHub{
		bus:               b,
		logger:            logger,
		allHandlers:       make(map[int]NotifyHandler),
		channelHandlers:   make(map[string]map[int]NotifyHandler),
		reconnectHandlers: make(map[int]ReconnectHandler),
		barriers:          make(map[string]chan struct{}),
		ready:             make(chan struct{}),
		cancel:            cancel,
		done:              make(chan struct{}),
	}
	if b != nil {
		h.unsubReconnect = b.OnReconnect(h.fireReconnect)
	}
	go h.run(runCtx)
	return h
}

// WaitReady waits until the wildcard NATS subscription is active and flushed, or ctx expires.
func (h *NotifyHub) WaitReady(ctx context.Context) error {
	select {
	case <-h.ready:
		return nil
	default:
	}
	select {
	case <-h.ready:
		return nil
	case <-h.done:
		return errors.New("notify hub closed before ready")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Subscribe registers a handler for a specific notification channel and returns an unsubscribe func.
func (h *NotifyHub) Subscribe(channel string, fn NotifyHandler) func() {
	h.mu.Lock()
	h.nextID++
	id := h.nextID
	if h.channelHandlers[channel] == nil {
		h.channelHandlers[channel] = make(map[int]NotifyHandler)
	}
	h.channelHandlers[channel][id] = fn
	h.mu.Unlock()

	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if m := h.channelHandlers[channel]; m != nil {
			delete(m, id)
		}
	}
}

// SubscribeAll registers a handler for every non-barrier notification channel.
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

// OnReconnect registers a callback invoked after the NATS bus connection reconnects.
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

// Barrier publishes a barrier notification and blocks until it is received by the
// subscription, ensuring every earlier notification published on the same bus has
// been dispatched.
func (h *NotifyHub) Barrier(ctx context.Context) error {
	if err := h.WaitReady(ctx); err != nil {
		return err
	}
	if h.bus == nil {
		return errors.New("notify hub has no bus")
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

	if err := h.bus.PublishString(bus.NotifySubject(BarrierChannel), token); err != nil {
		return fmt.Errorf("barrier publish: %w", err)
	}
	if err := h.bus.Flush(ctx); err != nil {
		return fmt.Errorf("barrier flush: %w", err)
	}

	select {
	case <-ch:
		// The token passed the wildcard handler. Also drain earlier task snapshots.
		drained := make(chan struct{})
		if err := h.bus.Conn().Barrier(func() { close(drained) }); err != nil {
			return err
		}
		select {
		case <-drained:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-h.done:
			return errors.New("notify hub closed")
		}
	case <-h.done:
		return errors.New("notify hub closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close unsubscribes from Core NATS and stops the NotifyHub.
func (h *NotifyHub) Close() {
	h.cancel()
	<-h.done
}

func (h *NotifyHub) run(ctx context.Context) {
	defer close(h.done)
	if h.bus == nil {
		return
	}

	var sub, tasks *nats.Subscription
	defer func() {
		if h.unsubReconnect != nil {
			h.unsubReconnect()
		}
		if tasks != nil {
			_ = tasks.Unsubscribe()
		}
		if sub != nil {
			_ = sub.Unsubscribe()
		}
	}()

	backoff := 100 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return
		}
		var err error
		// Task snapshots must not wait behind unrelated transcript hydration.
		// NATS serializes callbacks per subscription, preserving task commit order.
		taskSubject := bus.NotifySubject("guild_channel_tasks")
		tasks, err = h.bus.Subscribe(taskSubject, h.handleMsg)
		if err == nil {
			sub, err = h.bus.Subscribe(bus.NotifyWildcard, func(msg *nats.Msg) {
				if msg.Subject != taskSubject {
					h.handleMsg(msg)
				}
			})
		}
		if err != nil {
			if tasks != nil {
				_ = tasks.Unsubscribe()
				tasks = nil
			}
			h.logger.Warn("notify hub subscribe failed", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 2*time.Second)
			continue
		}
		if err := h.bus.Flush(ctx); err != nil {
			_ = tasks.Unsubscribe()
			tasks = nil
			_ = sub.Unsubscribe()
			sub = nil
			if ctx.Err() != nil {
				return
			}
			h.logger.Warn("notify hub flush failed", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 2*time.Second)
			continue
		}
		h.readyOnce.Do(func() { close(h.ready) })
		break
	}

	<-ctx.Done()
}

func (h *NotifyHub) handleMsg(msg *nats.Msg) {
	channel := strings.TrimPrefix(msg.Subject, bus.NotifyPrefix)
	h.dispatch(channel, string(msg.Data))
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
	h.logger.Info("notify connection restored; subscribers resync")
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
