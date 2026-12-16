package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/threads"
)

func TestApplyLiveChunkAndCommit(t *testing.T) {
	h := NewLiveHub()
	feed := NewFeedForwarder(h, nil, nil, SnapshotProviders{}, nil)
	var resets []threads.LiveBuffers
	h.OnLiveResetCallback = func(_ context.Context, chat string) {
		resets = append(resets, h.LiveBuffers(chat))
	}
	chunk := agentloop.LiveChunk{ChatID: "chat", TurnID: "turn", Step: 1, Seq: 2, Kind: agentloop.LiveDelta, Content: "tail"}
	require.True(t, h.ApplyLiveChunk(chunk))
	require.Empty(t, h.LiveBuffers("chat"))
	require.Empty(t, resets)

	chunk.Kind, chunk.Content, chunk.Thinking, chunk.Phase = agentloop.LiveSnapshot, "prefix tail", "reason", "working"
	require.False(t, h.ApplyLiveChunk(chunk))
	require.Equal(t, []threads.LiveBuffers{{Text: "prefix tail", Thinking: "reason", Phase: "working"}}, resets)
	chunk.Seq, chunk.Kind, chunk.Content = 3, agentloop.LiveDelta, " end"
	require.False(t, h.ApplyLiveChunk(chunk))
	require.False(t, h.ApplyLiveChunk(chunk))
	chunk.Seq, chunk.Kind, chunk.Content, chunk.Thinking = 4, agentloop.LiveThinkingDelta, "", " more"
	require.False(t, h.ApplyLiveChunk(chunk))
	require.Equal(t, threads.LiveBuffers{Text: "prefix tail end", Thinking: "reason more", Phase: "working"}, h.LiveBuffers("chat"))

	feed.handleNotify("guild_thread_committed", "chat")
	require.Empty(t, h.LiveBuffers("chat"))
	chunk.Seq, chunk.Kind = 1, agentloop.LiveReset
	require.False(t, h.ApplyLiveChunk(chunk))
	require.Empty(t, resets[1])
	chunk.Seq, chunk.Kind, chunk.Content = 2, agentloop.LiveDelta, "new attempt"
	require.False(t, h.ApplyLiveChunk(chunk))
	require.Equal(t, "new attempt", h.LiveBuffers("chat").Text)
}

func TestLiveIngestSingleFrameAcknowledgements(t *testing.T) {
	h := NewLiveHub()
	handler := h.LiveIngestHandler("fixture-key")
	post := func(key, chunk string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/internal/live-frame", strings.NewReader(chunk))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Guild-Internal-Key", key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	chunk := `{"chat_id":"chat","turn_id":"turn","step":1,"seq":2,"kind":"delta","content":"tail"}`
	require.Equal(t, http.StatusUnauthorized, post("wrong-key", chunk).Code)
	require.Equal(t, http.StatusBadRequest, post("fixture-key", chunk+chunk).Code)
	response := post("fixture-key", chunk)
	require.Equal(t, http.StatusOK, response.Code)
	require.JSONEq(t, `{"need_snapshot":true}`, response.Body.String())
	response = post("fixture-key", strings.Replace(chunk, "delta", "snapshot", 1))
	require.Equal(t, http.StatusOK, response.Code)
	require.JSONEq(t, `{"need_snapshot":false}`, response.Body.String())
}
