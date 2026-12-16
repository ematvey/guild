package hub

import (
	"context"
	"encoding/json"
	"hash/maphash"
	"slices"
	"time"

	"github.com/nats-io/nats.go"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/threads"
)

const (
	maxClearedWatermarks       = 1024
	maxSettledTurnsPerChat     = 8
	liveSnapshotFetchTimeout   = 150 * time.Millisecond
	liveSnapshotRequestTimeout = 200 * time.Millisecond
	liveSubFlushTimeout        = 250 * time.Millisecond
)

type chatLiveWatermark struct {
	turnID           string
	clearedStep      int
	toolsClearedStep int
	settledTurns     []string
	seq              uint64
}

type liveBuffer struct {
	threads.LiveBuffers
	turnID  string
	step    int
	lastSeq uint64
	synced  bool
}

type chatLiveSub struct {
	viewers           int
	sub               *nats.Subscription
	snapshotInFlight  bool
	snapshotPending   bool
	snapshotTargetSeq uint64
}

func (h *LiveHub) LiveBuffers(chatID string) threads.LiveBuffers {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.liveBuffers[chatID].LiveBuffers
}

// LiveBuffersOrFetch returns the local in-memory live buffers for chatID if active,
// otherwise requests a snapshot over Core NATS from the active turn worker.
// Idle chats (nats.ErrNoResponders) return empty immediately.
func (h *LiveHub) LiveBuffersOrFetch(ctx context.Context, chatID string) threads.LiveBuffers {
	if chatID == "" {
		return threads.LiveBuffers{}
	}
	h.mu.RLock()
	buf := h.liveBuffers[chatID]
	b := h.bus
	subEntry := h.chatLiveSubs[chatID]
	hasSub := subEntry != nil && subEntry.sub != nil
	h.mu.RUnlock()
	if b == nil || (buf.turnID != "" && hasSub) {
		return buf.LiveBuffers
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, liveSnapshotFetchTimeout)
	defer cancel()
	msg, err := b.Request(reqCtx, bus.LiveSnapshotSubject(chatID), nil)
	if err != nil || msg == nil || len(msg.Data) == 0 {
		return h.LiveBuffers(chatID)
	}
	var snap agentloop.LiveChunk
	if json.Unmarshal(msg.Data, &snap) != nil || snap.ChatID == "" || snap.TurnID == "" {
		return h.LiveBuffers(chatID)
	}
	if snap.Kind == "" {
		snap.Kind = agentloop.LiveSnapshot
	}
	h.mu.RLock()
	stillSub := h.chatLiveSubs[chatID] != nil && h.chatLiveSubs[chatID].sub != nil
	stale := h.isChunkStaleLocked(chatID, snap)
	h.mu.RUnlock()
	if stale {
		return threads.LiveBuffers{}
	}
	if stillSub {
		h.applyLiveChunk(snap, false)
		return h.LiveBuffers(chatID)
	}
	return threads.LiveBuffers{
		Text:     snap.Content,
		Thinking: snap.Thinking,
		Phase:    snap.Phase,
	}
}

func (h *LiveHub) setWatermarkLocked(chatID string, wm chatLiveWatermark) {
	if h.clearedWatermarks == nil {
		h.clearedWatermarks = make(map[string]chatLiveWatermark)
	}
	h.clearedWatermarkSeq++
	wm.seq = h.clearedWatermarkSeq
	h.clearedWatermarks[chatID] = wm
	if len(h.clearedWatermarks) > maxClearedWatermarks {
		var oldestChat string
		var oldestSeq uint64
		for cid, entry := range h.clearedWatermarks {
			if oldestChat == "" || entry.seq < oldestSeq {
				oldestChat = cid
				oldestSeq = entry.seq
			}
		}
		if oldestChat != "" {
			delete(h.clearedWatermarks, oldestChat)
		}
	}
}

func (h *LiveHub) markTurnSettledLocked(chatID, turnID string) {
	wm := h.clearedWatermarks[chatID]
	if !slices.Contains(wm.settledTurns, turnID) {
		wm.settledTurns = append(wm.settledTurns, turnID)
		if len(wm.settledTurns) > maxSettledTurnsPerChat {
			wm.settledTurns = append([]string(nil), wm.settledTurns[len(wm.settledTurns)-maxSettledTurnsPerChat:]...)
		}
	}
	if wm.turnID == turnID {
		wm.turnID = ""
		wm.clearedStep = 0
		wm.toolsClearedStep = 0
	}
	h.setWatermarkLocked(chatID, wm)
}

func (h *LiveHub) isChunkStaleLocked(chat string, chunk agentloop.LiveChunk) bool {
	if chunk.Kind == agentloop.LiveDone {
		return false
	}
	wm, ok := h.clearedWatermarks[chat]
	if !ok {
		return false
	}
	if slices.Contains(wm.settledTurns, chunk.TurnID) {
		return true
	}
	if wm.turnID == chunk.TurnID {
		switch chunk.Kind {
		case agentloop.LiveDelta, agentloop.LiveThinkingDelta, agentloop.LiveSnapshot, agentloop.LiveReset, agentloop.LivePhase:
			if wm.clearedStep > 0 && chunk.Step <= wm.clearedStep {
				return true
			}
		case agentloop.LiveToolStarted, agentloop.LiveToolCompleted:
			if (wm.toolsClearedStep > 0 && chunk.Step <= wm.toolsClearedStep) ||
				(wm.clearedStep > 0 && chunk.Step < wm.clearedStep) {
				return true
			}
		}
	}
	return false
}

func (h *LiveHub) clearLiveBuffers(chatID string) {
	h.mu.Lock()
	delete(h.liveBuffers, chatID)
	unsubs := h.publishLiveLocked(chatID, agentloop.LiveChunk{})
	h.mu.Unlock()
	unsubscribeAll(unsubs)
}

func (h *LiveHub) clearLiveBuffersForStep(chatID, turnID string, step int, isToolResult bool) {
	h.mu.Lock()
	if turnID != "" && step > 0 {
		wm := h.clearedWatermarks[chatID]
		if wm.turnID != turnID {
			wm.turnID = turnID
			wm.clearedStep = 0
			wm.toolsClearedStep = 0
		}
		if isToolResult {
			if step > wm.toolsClearedStep {
				wm.toolsClearedStep = step
			}
		} else {
			if step > wm.clearedStep {
				wm.clearedStep = step
			}
		}
		h.setWatermarkLocked(chatID, wm)
	}
	if buf, exists := h.liveBuffers[chatID]; exists {
		if turnID == "" || (buf.turnID == turnID && (step <= 0 || buf.step <= step)) {
			delete(h.liveBuffers, chatID)
		}
	}
	unsubs := h.publishLiveLocked(chatID, agentloop.LiveChunk{})
	h.mu.Unlock()
	unsubscribeAll(unsubs)
}

func (h *LiveHub) clearLiveBuffersForTurn(chatID, turnID string) {
	h.mu.Lock()
	if turnID != "" {
		h.markTurnSettledLocked(chatID, turnID)
	}
	if buf, exists := h.liveBuffers[chatID]; exists {
		if turnID == "" || buf.turnID == "" || buf.turnID == turnID {
			delete(h.liveBuffers, chatID)
		}
	}
	unsubs := h.publishLiveLocked(chatID, agentloop.LiveChunk{})
	h.mu.Unlock()
	unsubscribeAll(unsubs)
}

func (h *LiveHub) clearLiveBuffersIdle(chatID string) {
	h.mu.Lock()
	if buf, exists := h.liveBuffers[chatID]; exists {
		if buf.turnID != "" {
			h.markTurnSettledLocked(chatID, buf.turnID)
		}
		delete(h.liveBuffers, chatID)
	}
	unsubs := h.publishLiveLocked(chatID, agentloop.LiveChunk{})
	h.mu.Unlock()
	unsubscribeAll(unsubs)
}

func (h *LiveHub) ApplyLiveChunk(chunk agentloop.LiveChunk) (needSnapshot bool) {
	return h.applyLiveChunk(chunk, true)
}

func (h *LiveHub) applyLiveChunk(chunk agentloop.LiveChunk, emitCallbacks bool) (needSnapshot bool) {
	chat, turn := chunk.ChatID, chunk.TurnID
	// Keep delivery ordered for a chat while other chats can ingest frames.
	order := &h.liveApplyMu[maphash.String(h.liveHash, chat)%uint64(len(h.liveApplyMu))]
	order.Lock()
	defer order.Unlock()
	h.mu.Lock()
	if h.isChunkStaleLocked(chat, chunk) {
		h.mu.Unlock()
		return false
	}
	buffer := h.liveBuffers[chat]
	matches := buffer.turnID == turn && buffer.step == chunk.Step
	streamReady := matches && buffer.synced
	kind := chunk.Kind
	if kind == agentloop.LiveDelta || kind == agentloop.LiveThinkingDelta {
		if chunk.Seq > 1 && (!streamReady || (buffer.lastSeq > 0 && chunk.Seq > buffer.lastSeq+1)) {
			h.mu.Unlock()
			return true
		}
	}
	if kind != agentloop.LiveReset && kind != agentloop.LiveDone && streamReady && chunk.Seq != 0 && chunk.Seq <= buffer.lastSeq {
		h.mu.Unlock()
		return false
	}
	switch kind {
	case agentloop.LiveReset, agentloop.LiveSnapshot:
		buffer = liveBuffer{turnID: turn, step: chunk.Step, lastSeq: chunk.Seq, synced: true,
			LiveBuffers: threads.LiveBuffers{Text: chunk.Content, Thinking: chunk.Thinking, Phase: chunk.Phase}}
		if kind == agentloop.LiveReset {
			buffer.LiveBuffers = threads.LiveBuffers{}
		}
	case agentloop.LiveDelta, agentloop.LiveThinkingDelta:
		if !streamReady {
			phase := ""
			if buffer.turnID == turn {
				phase = buffer.Phase
			}
			buffer = liveBuffer{turnID: turn, step: chunk.Step, synced: true, LiveBuffers: threads.LiveBuffers{Phase: phase}}
		}
		if kind == agentloop.LiveDelta {
			buffer.Text += chunk.Content
		} else {
			buffer.Thinking += chunk.DeltaText()
		}
		buffer.lastSeq = chunk.Seq
	case agentloop.LivePhase:
		if buffer.turnID != turn {
			buffer = liveBuffer{turnID: turn, step: chunk.Step}
		}
		buffer.Phase = chunk.Phase
		if streamReady && chunk.Seq != 0 {
			buffer.lastSeq = chunk.Seq
		}
	case agentloop.LiveToolStarted, agentloop.LiveToolCompleted:
		if streamReady && chunk.Seq != 0 {
			buffer.lastSeq = chunk.Seq
		}
	case agentloop.LiveDone:
		// Keep liveBuffers[chat] intact until durable PG commit clears it so clients
		// syncing between LiveDone and PG NOTIFY never observe a blank/flickering message.
	default:
		h.mu.Unlock()
		return false
	}
	if kind != agentloop.LiveDone {
		if buffer.turnID == "" {
			delete(h.liveBuffers, chat)
		} else {
			h.liveBuffers[chat] = buffer
		}
	}
	var unsubs []*nats.Subscription
	if emitCallbacks {
		unsubs = h.publishLiveLocked(chat, chunk)
	}
	h.mu.Unlock()
	unsubscribeAll(unsubs)

	if !emitCallbacks {
		return false
	}

	switch kind {
	case agentloop.LiveReset, agentloop.LiveSnapshot:
		h.OnLiveReset(chat, turn)
	case agentloop.LiveDelta, agentloop.LiveThinkingDelta:
		h.OnLiveDelta(chat, turn, string(kind), chunk.DeltaText())
	case agentloop.LivePhase:
		h.OnLivePhase(chat, turn, chunk.Phase)
	case agentloop.LiveToolStarted:
		h.OnLiveToolStarted(chat, turn, chunk.ToolCallID, chunk.ToolName, chunk.ToolArgs, chunk.Executor)
	case agentloop.LiveToolCompleted:
		h.OnLiveToolCompleted(chat, turn, chunk.ToolCallID, chunk.ToolName, chunk.Content, chunk.IsError)
	case agentloop.LiveDone:
		h.OnLiveDone(chat, turn, chunk.Content)
	}
	return false
}

// SubscribeLive returns a volatile snapshot followed by live chunks. An empty
// chunk signals a durable change. Slow subscribers reconnect to replay it.
func (h *LiveHub) SubscribeLive(chat string) (agentloop.LiveChunk, <-chan agentloop.LiveChunk, func()) {
	h.mu.Lock()
	needSub := h.addChatViewerLocked(chat)
	hasBuf := h.liveBuffers[chat].turnID != ""
	hasBus := h.bus != nil
	h.mu.Unlock()

	if needSub {
		h.ensureChatLiveSub(chat)
	}
	if hasBus && !hasBuf && chat != "" {
		_ = h.LiveBuffersOrFetch(context.Background(), chat)
	}

	h.mu.Lock()
	buffer := h.liveBuffers[chat]
	snapshot := agentloop.LiveChunk{ChatID: chat, TurnID: buffer.turnID, Step: buffer.step,
		Kind: agentloop.LiveSnapshot, Seq: buffer.lastSeq, Content: buffer.Text,
		Thinking: buffer.Thinking, Phase: buffer.Phase}
	ch := make(chan agentloop.LiveChunk, 128)
	if h.liveSubscribers[chat] == nil {
		h.liveSubscribers[chat] = make(map[chan agentloop.LiveChunk]struct{})
	}
	h.liveSubscribers[chat][ch] = struct{}{}
	h.mu.Unlock()

	return snapshot, ch, func() {
		h.mu.Lock()
		unsub := h.removeLiveSubscriberLocked(chat, ch)
		h.mu.Unlock()
		if unsub != nil {
			_ = unsub.Unsubscribe()
		}
	}
}

func (h *LiveHub) removeLiveSubscriberLocked(chat string, ch chan agentloop.LiveChunk) *nats.Subscription {
	if _, ok := h.liveSubscribers[chat][ch]; ok {
		close(ch)
		delete(h.liveSubscribers[chat], ch)
		if len(h.liveSubscribers[chat]) == 0 {
			delete(h.liveSubscribers, chat)
		}
		return h.removeChatViewerLocked(chat)
	}
	return nil
}

func (h *LiveHub) notifyLiveReconnect() {
	h.mu.Lock()
	var unsubs []*nats.Subscription
	for chat := range h.liveSubscribers {
		unsubs = append(unsubs, h.publishLiveLocked(chat, agentloop.LiveChunk{})...)
	}
	h.mu.Unlock()
	unsubscribeAll(unsubs)
}

func (h *LiveHub) publishLiveLocked(chat string, chunk agentloop.LiveChunk) []*nats.Subscription {
	var unsubs []*nats.Subscription
	for ch := range h.liveSubscribers[chat] {
		select {
		case ch <- chunk:
		default:
			if sub := h.removeLiveSubscriberLocked(chat, ch); sub != nil {
				unsubs = append(unsubs, sub)
			}
		}
	}
	return unsubs
}

func (h *LiveHub) notifyLiveCommit(chat string) {
	h.mu.Lock()
	unsubs := h.publishLiveLocked(chat, agentloop.LiveChunk{})
	h.mu.Unlock()
	unsubscribeAll(unsubs)
}

func (h *LiveHub) addChatViewerLocked(chatID string) bool {
	if chatID == "" {
		return false
	}
	if h.chatLiveSubs == nil {
		h.chatLiveSubs = make(map[string]*chatLiveSub)
	}
	entry := h.chatLiveSubs[chatID]
	if entry == nil {
		entry = &chatLiveSub{viewers: 1}
		h.chatLiveSubs[chatID] = entry
		return h.bus != nil
	}
	entry.viewers++
	return entry.sub == nil && h.bus != nil
}

func (h *LiveHub) removeChatViewerLocked(chatID string) *nats.Subscription {
	if chatID == "" || h.chatLiveSubs == nil {
		return nil
	}
	entry := h.chatLiveSubs[chatID]
	if entry == nil {
		return nil
	}
	entry.viewers--
	if entry.viewers > 0 {
		return nil
	}
	sub := entry.sub
	delete(h.chatLiveSubs, chatID)
	if h.bus != nil {
		delete(h.liveBuffers, chatID)
	}
	return sub
}

func (h *LiveHub) ensureChatLiveSub(chatID string) {
	if chatID == "" {
		return
	}
	h.mu.RLock()
	b := h.bus
	entry := h.chatLiveSubs[chatID]
	need := b != nil && entry != nil && entry.viewers > 0 && entry.sub == nil
	h.mu.RUnlock()
	if !need {
		return
	}

	sub, err := b.Subscribe(bus.LiveSubject(chatID), func(msg *nats.Msg) {
		var chunk agentloop.LiveChunk
		if json.Unmarshal(msg.Data, &chunk) != nil || chunk.ChatID == "" || chunk.TurnID == "" {
			return
		}
		if h.ApplyLiveChunk(chunk) {
			h.requestLiveSnapshot(chatID, chunk.Seq)
		}
	})
	if err != nil {
		return
	}

	h.mu.Lock()
	cur := h.chatLiveSubs[chatID]
	if h.bus != b || cur == nil || cur.viewers <= 0 || cur.sub != nil {
		h.mu.Unlock()
		_ = sub.Unsubscribe()
		return
	}
	cur.sub = sub
	h.mu.Unlock()

	flushCtx, cancel := context.WithTimeout(context.Background(), liveSubFlushTimeout)
	_ = b.Flush(flushCtx)
	cancel()
}

func (h *LiveHub) requestLiveSnapshot(chatID string, targetSeq uint64) {
	if chatID == "" {
		return
	}
	h.mu.Lock()
	b := h.bus
	entry := h.chatLiveSubs[chatID]
	if b == nil || entry == nil {
		h.mu.Unlock()
		return
	}
	if entry.snapshotInFlight {
		entry.snapshotPending = true
		if targetSeq > entry.snapshotTargetSeq {
			entry.snapshotTargetSeq = targetSeq
		}
		h.mu.Unlock()
		return
	}
	entry.snapshotInFlight = true
	entry.snapshotPending = false
	entry.snapshotTargetSeq = targetSeq
	h.mu.Unlock()

	go func() {
		const maxSnapshotRetries = 4
		for attempt := 0; attempt < maxSnapshotRetries; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), liveSnapshotRequestTimeout)
			msg, err := b.Request(ctx, bus.LiveSnapshotSubject(chatID), nil)
			cancel()
			if err == nil && msg != nil && len(msg.Data) > 0 {
				var snap agentloop.LiveChunk
				if json.Unmarshal(msg.Data, &snap) == nil && snap.ChatID != "" && snap.TurnID != "" {
					if snap.Kind == "" {
						snap.Kind = agentloop.LiveSnapshot
					}
					h.ApplyLiveChunk(snap)
				}
			}

			h.mu.Lock()
			e := h.chatLiveSubs[chatID]
			if e == nil || h.bus != b {
				if e != nil {
					e.snapshotInFlight = false
					e.snapshotPending = false
					e.snapshotTargetSeq = 0
				}
				h.mu.Unlock()
				return
			}
			buf := h.liveBuffers[chatID]
			caughtUp := buf.synced && (e.snapshotTargetSeq == 0 || buf.lastSeq >= e.snapshotTargetSeq)
			if e.snapshotPending && !caughtUp && attempt+1 < maxSnapshotRetries {
				e.snapshotPending = false
				h.mu.Unlock()
				continue
			}
			e.snapshotInFlight = false
			e.snapshotPending = false
			e.snapshotTargetSeq = 0
			h.mu.Unlock()
			return
		}
	}()
}

func (h *LiveHub) syncMemberView(connID string, sink *SocketSink) {
	if sink == nil || connID == "" {
		return
	}
	h.mu.Lock()
	prevChatID, ok := h.memberViews[connID]
	if !ok {
		h.mu.Unlock()
		return
	}
	curChatID, viewSet := sink.CurrentView()
	if !viewSet {
		curChatID = ""
	}
	if prevChatID == curChatID {
		h.mu.Unlock()
		return
	}
	h.memberViews[connID] = curChatID
	unsub := h.removeChatViewerLocked(prevChatID)
	needSub := h.addChatViewerLocked(curChatID)
	h.mu.Unlock()

	if unsub != nil {
		_ = unsub.Unsubscribe()
	}
	if needSub {
		h.ensureChatLiveSub(curChatID)
	}
}

func (h *LiveHub) invalidateLiveBuffersOnReconnect() {
	h.mu.Lock()
	clear(h.liveBuffers)
	var watched []string
	for chatID, entry := range h.chatLiveSubs {
		if entry != nil && entry.viewers > 0 {
			watched = append(watched, chatID)
		}
	}
	h.mu.Unlock()
	for _, chatID := range watched {
		h.requestLiveSnapshot(chatID, 0)
	}
}

func unsubscribeAll(subs []*nats.Subscription) {
	for _, sub := range subs {
		if sub != nil {
			_ = sub.Unsubscribe()
		}
	}
}
