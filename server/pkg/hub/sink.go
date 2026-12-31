package hub

import (
	"sync"
)

// SocketHighWater is the maximum queued outbound frames before a slow socket is dropped.
const SocketHighWater = 4096

// OutputKind classifies an item placed into SocketSink.
type OutputKind int

const (
	OutputMessage OutputKind = iota
	OutputSyncStart
	OutputSyncMessage
)

// SocketOutput is one queued unit consumed by a WebSocket writer loop.
type SocketOutput struct {
	Kind  OutputKind
	Frame ServerFrame
}

// SocketGate holds DEFERRED_UNTIL_SYNC frames while one or more sync_begin..sync_done
// brackets are open, releasing them in exact order immediately after sync_done.
type SocketGate struct {
	syncDepth int
	deferred  []ServerFrame
}

// Push processes one SocketOutput and returns the ServerFrames ready to be written now.
func (g *SocketGate) Push(out SocketOutput) []ServerFrame {
	if out.Kind == OutputSyncStart {
		g.syncDepth++
		return nil
	}
	frame := out.Frame
	if out.Kind != OutputSyncMessage && g.syncDepth > 0 && IsDeferredUntilSync(frame.Type) {
		g.deferred = append(g.deferred, frame)
		return nil
	}
	ready := []ServerFrame{frame}
	if frame.Type == "sync_done" {
		if g.syncDepth > 0 {
			g.syncDepth--
		}
		if g.syncDepth == 0 && len(g.deferred) > 0 {
			ready = append(ready, g.deferred...)
			g.deferred = nil
		}
	}
	return ready
}

var surfaceFrames = map[string]map[string]bool{
	"machine": {
		"hello": true, "pong": true, "auth_required": true, "displaced": true, "error": true,
		"machine_request": true, "tool_dispatch": true, "tool_cancel": true, "harness_control": true,
	},
	"work": {
		"hello": true, "pong": true, "auth_required": true, "displaced": true, "error": true,
		"workspace_identity": true, "member_profile": true,
		"agent_list": true, "agent_run": true, "agent_threads": true, "agent_routines": true,
		"routine_list": true, "skill_catalog": true, "app_list": true, "space_list": true, "space_event": true, "channel_list": true, "channel_state": true, "channel_messages": true, "channel_tasks": true, "channel_mentions": true, "workspace_sync": true, "member_connections": true, "mcp_server_clients": true, "profiles": true, "admin_profiles": true, "admin_llm_config": true, "harnesses": true, "org_event": true,
		"thread_list": true, "chat_status": true, "thread_events": true, "sync_begin": true,
		"thread_state": true, "sync_done": true, "live_frame": true, "subagent_tree": true,
		"machine_status": true, "archived_thread_list": true, "project_list": true,
		"machine_list": true, "chat_tree": true, "chat_row": true, "chat_deleted": true, "context_usage": true,
	},
	"control": {
		"hello": true, "pong": true, "auth_required": true, "displaced": true, "error": true,
		"workspace_identity": true, "member_profile": true,
		"agent_list": true, "agent_run": true, "agent_threads": true,
		"agent_routines": true, "routine_list": true,
		"activity_run": true, "activity_run_unavailable": true, "activity_conversation": true,
		"activity_list": true, "activity_list_unavailable": true, "skill_catalog": true,
		"app_list": true, "space_list": true, "space_event": true, "harnesses": true, "admin_profiles": true, "admin_integrations": true, "admin_compliance": true, "admin_llm_config": true, "admin_identity": true, "org_event": true,
	},
}

// SocketSink is the thread-safe outbound queue feeding one WebSocket connection's writer goroutine.
type SocketSink struct {
	mu                 sync.Mutex
	surface            string
	features           map[string]bool
	viewSet            bool
	viewChatID         string
	viewChannelID      string
	activityListQuery  *ActivityListQuery
	activityChatID     string
	activityRunID      string
	activityRunChatID  string
	queue              []SocketOutput
	overloaded         bool
	authRequired       bool
	authRequiredReason string
	shutdown           bool
	dead               bool
	wake               chan struct{}
	onViewChange       func()
}

// NewSocketSink creates a SocketSink scoped to optional surface ("", "work", "control").
func NewSocketSink(surface string, features []string) *SocketSink {
	feat := make(map[string]bool, len(features))
	for _, f := range features {
		if f != "" {
			feat[f] = true
		}
	}
	return &SocketSink{
		surface:  surface,
		features: feat,
		wake:     make(chan struct{}, 1),
	}
}

// Surface returns the client surface scope ("", "work", or "control").
func (s *SocketSink) Surface() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.surface
}

// SetOnViewChange attaches a callback invoked whenever SetView updates the viewed chat.
func (s *SocketSink) SetOnViewChange(fn func()) {
	s.mu.Lock()
	s.onViewChange = fn
	s.mu.Unlock()
}

// SetView updates the chat ID this member socket is currently viewing ("" means no chat).
func (s *SocketSink) SetView(chatID string) {
	s.mu.Lock()
	changed := !s.viewSet || s.viewChatID != chatID
	s.viewSet = true
	s.viewChatID = chatID
	cb := s.onViewChange
	s.mu.Unlock()
	if changed && cb != nil {
		cb()
	}
}

// MatchesChat reports whether per-chat frames for chatID should be sent to this socket.
// Returns false whenever the socket has not synced a chat or has no open chat.
func (s *SocketSink) MatchesChat(chatID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.viewSet || s.viewChatID == "" || chatID == "" {
		return false
	}
	return s.viewChatID == chatID
}

// CurrentView returns the chat ID currently synced on this socket (if any).
func (s *SocketSink) CurrentView() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewChatID, s.viewSet
}

// SetChannelView updates the channel ID this member socket is currently viewing ("" means no channel).
func (s *SocketSink) SetChannelView(channelID string) {
	s.mu.Lock()
	s.viewChannelID = channelID
	s.mu.Unlock()
}

// MatchesChannel reports whether per-channel frames for channelID should be sent to this socket.
func (s *SocketSink) MatchesChannel(channelID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.viewChannelID == "" || channelID == "" {
		return false
	}
	return s.viewChannelID == channelID
}

// CurrentChannelView returns the channel ID currently synced on this socket ("" if none).
func (s *SocketSink) CurrentChannelView() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewChannelID
}

// SetActivityList sets or clears the socket's active Activity conversation list subscription.
func (s *SocketSink) SetActivityList(q *ActivityListQuery) {
	s.mu.Lock()
	if q == nil {
		s.activityListQuery = nil
	} else {
		cp := *q
		s.activityListQuery = &cp
	}
	s.mu.Unlock()
}

// ActivityListQuery returns a copy of the socket's active Activity list query, or nil if unsubscribed.
func (s *SocketSink) ActivityListQuery() *ActivityListQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activityListQuery == nil {
		return nil
	}
	cp := *s.activityListQuery
	return &cp
}

// SetActivityChat sets or clears the Activity conversation chat ID this socket is watching.
func (s *SocketSink) SetActivityChat(chatID string) {
	s.mu.Lock()
	s.activityChatID = chatID
	s.mu.Unlock()
}

// ActivityChatID returns the Activity conversation chat ID currently watched by this socket.
func (s *SocketSink) ActivityChatID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activityChatID
}

// SetActivityRun sets or clears the Activity run ID this socket is watching.
func (s *SocketSink) SetActivityRun(runID string) {
	s.mu.Lock()
	s.activityRunID = runID
	if runID == "" {
		s.activityRunChatID = ""
	}
	s.mu.Unlock()
}

// ActivityRunID returns the Activity run ID currently watched by this socket.
func (s *SocketSink) ActivityRunID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activityRunID
}

// SetActivityRunChat records the backing chat ID for the currently watched Activity run.
func (s *SocketSink) SetActivityRunChat(chatID string) {
	s.mu.Lock()
	s.activityRunChatID = chatID
	s.mu.Unlock()
}

// ActivityRunChatID returns the backing chat ID for the currently watched Activity run.
func (s *SocketSink) ActivityRunChatID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activityRunChatID
}

// Send enqueues a normal live ServerFrame.
func (s *SocketSink) Send(frame ServerFrame) bool {
	if frame.Type == "auth_required" {
		s.mu.Lock()
		if s.dead {
			s.mu.Unlock()
			return false
		}
		s.authRequired = true
		if frame.Reason != "" {
			s.authRequiredReason = frame.Reason
		}
		s.mu.Unlock()
		s.signal()
		return true
	}
	return s.enqueue(SocketOutput{Kind: OutputMessage, Frame: frame})
}

// StartSync opens a sync_begin..sync_done bracket on this socket's writer gate.
func (s *SocketSink) StartSync() bool {
	return s.enqueue(SocketOutput{Kind: OutputSyncStart})
}

// SendSync enqueues a bracket frame that bypasses DEFERRED_UNTIL_SYNC holding.
func (s *SocketSink) SendSync(frame ServerFrame) bool {
	return s.enqueue(SocketOutput{Kind: OutputSyncMessage, Frame: frame})
}

// Displace enqueues the terminal displaced notice and marks shutdown.
func (s *SocketSink) Displace() bool {
	ok := s.enqueue(SocketOutput{Kind: OutputMessage, Frame: ServerFrame{Type: "displaced"}})
	s.SignalShutdown()
	return ok
}

// SignalShutdown requests the writer loop to flush pending notices and close.
func (s *SocketSink) SignalShutdown() {
	s.mu.Lock()
	s.shutdown = true
	s.mu.Unlock()
	s.signal()
}

// Close marks the sink dead so further sends fail and the writer exits.
func (s *SocketSink) Close() {
	s.mu.Lock()
	s.dead = true
	s.mu.Unlock()
	s.signal()
}

// Wake returns the notification channel signaled whenever work or state changes arrive.
func (s *SocketSink) Wake() <-chan struct{} {
	return s.wake
}

// Drain returns all queued outputs and current terminal latches atomically.
func (s *SocketSink) Drain() (items []SocketOutput, authRequired bool, authReason string, overloaded, shutdown, dead bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) > 0 {
		items = s.queue
		s.queue = nil
	}
	return items, s.authRequired, s.authRequiredReason, s.overloaded, s.shutdown, s.dead
}

func (s *SocketSink) enqueue(out SocketOutput) bool {
	s.mu.Lock()
	if s.dead {
		s.mu.Unlock()
		return false
	}
	if (out.Kind == OutputMessage || out.Kind == OutputSyncMessage) && s.surface != "" {
		if allowed := surfaceFrames[s.surface]; allowed != nil && !allowed[out.Frame.Type] {
			s.mu.Unlock()
			return true
		}
	}
	s.queue = append(s.queue, out)
	if len(s.queue) > SocketHighWater {
		s.overloaded = true
	}
	s.mu.Unlock()
	s.signal()
	return true
}

func (s *SocketSink) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
