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
	"work": {
		"hello": true, "pong": true, "auth_required": true, "displaced": true, "error": true,
		"workspace_identity": true, "member_profile": true, "model_list": true,
		"agent_list": true, "agent_run": true, "agent_threads": true, "agent_routines": true,
		"routine_list": true, "skill_catalog": true, "app_list": true, "org_event": true,
		"thread_list": true, "chat_status": true, "thread_events": true, "sync_begin": true,
		"thread_state": true, "sync_done": true, "live_frame": true, "subagent_tree": true,
		"machine_status": true, "archived_thread_list": true, "project_list": true,
		"machine_list": true, "chat_tree": true, "chat_row": true, "context_usage": true,
	},
	"control": {
		"hello": true, "pong": true, "auth_required": true, "displaced": true, "error": true,
		"workspace_identity": true, "member_profile": true, "model_list": true,
		"agent_list": true, "integration_access": true, "agent_run": true, "agent_threads": true,
		"agent_routines": true, "routine_list": true, "agent_coordination": true,
		"activity_run": true, "activity_run_unavailable": true, "activity_conversation": true,
		"activity_list": true, "activity_list_unavailable": true, "skill_catalog": true,
		"app_list": true, "org_event": true,
	},
}

// SocketSink is the thread-safe outbound queue feeding one WebSocket connection's writer goroutine.
type SocketSink struct {
	mu           sync.Mutex
	surface      string
	features     map[string]bool
	viewSet      bool
	viewChatID   string
	queue        []SocketOutput
	overloaded   bool
	authRequired bool
	shutdown     bool
	dead         bool
	wake         chan struct{}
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

// SetView updates the chat ID this member socket is currently viewing ("" means no chat).
func (s *SocketSink) SetView(chatID string) {
	s.mu.Lock()
	s.viewSet = true
	s.viewChatID = chatID
	s.mu.Unlock()
}

// MatchesChat reports whether per-chat frames for chatID should be sent to this socket.
// Before the first sync frame, the socket receives all chats for its user.
func (s *SocketSink) MatchesChat(chatID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.viewSet {
		return true
	}
	return s.viewChatID == chatID
}

// CurrentView returns the chat ID currently synced on this socket (if any).
func (s *SocketSink) CurrentView() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewChatID, s.viewSet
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
func (s *SocketSink) Drain() (items []SocketOutput, authRequired, overloaded, shutdown, dead bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) > 0 {
		items = s.queue
		s.queue = nil
	}
	return items, s.authRequired, s.overloaded, s.shutdown, s.dead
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
