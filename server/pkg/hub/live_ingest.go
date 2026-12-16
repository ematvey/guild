package hub

import (
	"bufio"
	"crypto/subtle"
	"encoding/json"
	"hash/maphash"
	"io"
	"mime"
	"net/http"
	"slices"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/threads"
)

const (
	maxClearedWatermarks   = 1024
	maxSettledTurnsPerChat = 8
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

func (h *LiveHub) LiveBuffers(chatID string) threads.LiveBuffers {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.liveBuffers[chatID].LiveBuffers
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
	h.publishLiveLocked(chatID, agentloop.LiveChunk{})
	h.mu.Unlock()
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
	h.publishLiveLocked(chatID, agentloop.LiveChunk{})
	h.mu.Unlock()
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
	h.publishLiveLocked(chatID, agentloop.LiveChunk{})
	h.mu.Unlock()
}

func (h *LiveHub) clearLiveBuffersIdle(chatID string) {
	h.mu.Lock()
	if buf, exists := h.liveBuffers[chatID]; exists {
		if buf.turnID != "" {
			h.markTurnSettledLocked(chatID, buf.turnID)
		}
		delete(h.liveBuffers, chatID)
	}
	h.publishLiveLocked(chatID, agentloop.LiveChunk{})
	h.mu.Unlock()
}

func (h *LiveHub) ApplyLiveChunk(chunk agentloop.LiveChunk) (needSnapshot bool) {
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
		if chunk.Seq > 1 && !streamReady {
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
	h.publishLiveLocked(chat, chunk)
	h.mu.Unlock()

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
	defer h.mu.Unlock()
	buffer := h.liveBuffers[chat]
	snapshot := agentloop.LiveChunk{ChatID: chat, TurnID: buffer.turnID, Step: buffer.step,
		Kind: agentloop.LiveSnapshot, Seq: buffer.lastSeq, Content: buffer.Text,
		Thinking: buffer.Thinking, Phase: buffer.Phase}
	ch := make(chan agentloop.LiveChunk, 128)
	if h.liveSubscribers[chat] == nil {
		h.liveSubscribers[chat] = make(map[chan agentloop.LiveChunk]struct{})
	}
	h.liveSubscribers[chat][ch] = struct{}{}
	return snapshot, ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.removeLiveSubscriberLocked(chat, ch)
	}
}

func (h *LiveHub) removeLiveSubscriberLocked(chat string, ch chan agentloop.LiveChunk) {
	if _, ok := h.liveSubscribers[chat][ch]; ok {
		close(ch)
		delete(h.liveSubscribers[chat], ch)
		if len(h.liveSubscribers[chat]) == 0 {
			delete(h.liveSubscribers, chat)
		}
	}
}

func (h *LiveHub) notifyLiveReconnect() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for chat := range h.liveSubscribers {
		h.publishLiveLocked(chat, agentloop.LiveChunk{})
	}
}

func (h *LiveHub) publishLiveLocked(chat string, chunk agentloop.LiveChunk) {
	for ch := range h.liveSubscribers[chat] {
		select {
		case ch <- chunk:
		default:
			h.removeLiveSubscriberLocked(chat, ch)
		}
	}
}

func (h *LiveHub) notifyLiveCommit(chat string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.publishLiveLocked(chat, agentloop.LiveChunk{})
}

func (h *LiveHub) LiveIngestHandler(internalKey string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if internalKey == "" || subtle.ConstantTimeCompare([]byte(internalKey), []byte(r.Header.Get("X-Guild-Internal-Key"))) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		const maxFrame = 4 << 20
		ack := func(chunk agentloop.LiveChunk) error {
			return json.NewEncoder(w).Encode(struct {
				NeedSnapshot bool `json:"need_snapshot"`
			}{h.ApplyLiveChunk(chunk)})
		}
		contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if contentType == "application/x-ndjson" {
			controller := http.NewResponseController(w)
			if r.ProtoMajor == 1 && controller.EnableFullDuplex() != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-ndjson")
			scanner := bufio.NewScanner(r.Body)
			scanner.Buffer(make([]byte, 4096), maxFrame)
			for scanner.Scan() {
				var chunk agentloop.LiveChunk
				if json.Unmarshal(scanner.Bytes(), &chunk) != nil || chunk.ChatID == "" || chunk.TurnID == "" {
					break
				}
				if ack(chunk) != nil || controller.Flush() != nil {
					return
				}
			}
			return
		}
		var chunk agentloop.LiveChunk
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxFrame))
		if decoder.Decode(&chunk) != nil || chunk.ChatID == "" || chunk.TurnID == "" || decoder.Decode(new(any)) != io.EOF {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = ack(chunk)
	})
}
