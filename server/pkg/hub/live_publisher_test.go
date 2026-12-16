package hub_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/restateexec"
)

func TestLivePublisherRoundTripWithHub(t *testing.T) {
	for _, http2 := range []bool{false, true} {
		name := "HTTP1"
		if http2 {
			name = "HTTP2"
		}
		t.Run(name, func(t *testing.T) {
			original, replacement := hub.NewLiveHub(), hub.NewLiveHub()
			var current atomic.Pointer[hub.LiveHub]
			current.Store(original)
			const key = "fixture-key"
			mux := http.NewServeMux()
			mux.HandleFunc("POST /internal/live-frame", func(w http.ResponseWriter, r *http.Request) {
				current.Load().LiveIngestHandler(key).ServeHTTP(w, r)
			})
			srv := httptest.NewUnstartedServer(mux)
			if http2 {
				srv.EnableHTTP2 = true
				srv.StartTLS()
			} else {
				srv.Start()
			}
			t.Cleanup(srv.Close)
			publisher := &restateexec.HTTPLivePublisher{URL: srv.URL, InternalKey: key, Client: srv.Client()}
			ctx := t.Context()
			batch, finish := publisher.NewStepPublisher()
			defer finish(ctx)
			chunk := agentloop.LiveChunk{ChatID: "chat", TurnID: "turn", Step: 1, Kind: agentloop.LiveReset}
			require.NoError(t, batch.Publish(ctx, chunk))
			chunk.Kind, chunk.Thinking = agentloop.LiveThinkingDelta, "reason"
			require.NoError(t, batch.Publish(ctx, chunk))
			chunk.Kind, chunk.Content, chunk.Thinking = agentloop.LiveDelta, "prefix", ""
			require.NoError(t, batch.Publish(ctx, chunk))
			require.NoError(t, batch.Flush(ctx))
			require.Equal(t, "prefix", original.LiveBuffers("chat").Text)
			// Close the step stream so the next frame reaches a different server instance.
			current.Store(replacement)
			srv.CloseClientConnections()
			chunk.Content = " tail"
			require.NoError(t, batch.Publish(ctx, chunk))
			_ = batch.Flush(ctx)
			require.Eventually(t, func() bool {
				buffer := replacement.LiveBuffers("chat")
				return buffer.Text == "prefix tail" && buffer.Thinking == "reason"
			}, 4*time.Second, 10*time.Millisecond)
			chunk.Kind, chunk.Content = agentloop.LiveDone, ""
			require.NoError(t, publisher.Publish(ctx, chunk))
			require.Empty(t, replacement.LiveBuffers("chat"))
		})
	}
}
