package hub_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/bus/bustest"
	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/restateexec"
)

func TestLivePublisherRoundTripWithHub(t *testing.T) {
	ctx := t.Context()
	workerBus, natsURL := bustest.Start(t)

	busA, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busA.Close)

	busB, err := bus.Connect(ctx, natsURL, nil)
	require.NoError(t, err)
	t.Cleanup(busB.Close)

	original, replacement := hub.NewLiveHub(), hub.NewLiveHub()
	original.AttachBus(busA)
	t.Cleanup(original.Close)
	replacement.AttachBus(busB)
	t.Cleanup(replacement.Close)

	// Viewer watches "chat" on Pod A so Pod A dynamically subscribes to guild.live.chat.
	_, _, unsubOrig := original.SubscribeLive("chat")
	defer unsubOrig()

	publisher := restateexec.NewNATSLivePublisher(workerBus)
	batch, finish := publisher.NewStepPublisher("chat", "turn", 1)
	defer finish()

	chunk := agentloop.LiveChunk{ChatID: "chat", TurnID: "turn", Step: 1, Kind: agentloop.LiveReset}
	require.NoError(t, batch.Publish(ctx, chunk))
	chunk.Kind, chunk.Thinking = agentloop.LiveThinkingDelta, "reason"
	require.NoError(t, batch.Publish(ctx, chunk))
	chunk.Kind, chunk.Content, chunk.Thinking = agentloop.LiveDelta, "prefix", ""
	require.NoError(t, batch.Publish(ctx, chunk))
	if flusher, ok := batch.(interface{ Flush(context.Context) error }); ok {
		require.NoError(t, flusher.Flush(ctx))
	}
	require.NoError(t, workerBus.Flush(ctx))

	require.Eventually(t, func() bool {
		return original.LiveBuffers("chat").Text == "prefix"
	}, 4*time.Second, 10*time.Millisecond)

	// Cold Pod B has no local buffer yet; LiveBuffersOrFetch recovers mid-step snapshot via NATS.
	coldSnap := replacement.LiveBuffersOrFetch(ctx, "chat")
	require.Equal(t, "prefix", coldSnap.Text)
	require.Equal(t, "reason", coldSnap.Thinking)

	// Attach a subscriber on Pod B and stream trailing deltas + LiveDone.
	snapB, subCh, unsubB := replacement.SubscribeLive("chat")
	defer unsubB()
	require.Equal(t, "prefix", snapB.Content)
	require.Equal(t, "reason", snapB.Thinking)

	chunk.Content = " tail"
	require.NoError(t, batch.Publish(ctx, chunk))
	if flusher, ok := batch.(interface{ Flush(context.Context) error }); ok {
		require.NoError(t, flusher.Flush(ctx))
	}
	require.NoError(t, workerBus.Flush(ctx))

	require.Eventually(t, func() bool {
		buffer := replacement.LiveBuffers("chat")
		return buffer.Text == "prefix tail" && buffer.Thinking == "reason"
	}, 4*time.Second, 10*time.Millisecond)

	chunk.Kind, chunk.Content = agentloop.LiveDone, ""
	require.NoError(t, publisher.Publish(ctx, chunk))
	require.NoError(t, workerBus.Flush(ctx))

	var gotDone bool
	deadline := time.After(2 * time.Second)
	for !gotDone {
		select {
		case got := <-subCh:
			if got.Kind == agentloop.LiveDone {
				gotDone = true
			}
		case <-deadline:
			t.Fatal("expected subscriber to receive LiveDone")
		}
	}
	// LiveDone preserves liveBuffers until durable PG commit clears them.
	require.Equal(t, "prefix tail", replacement.LiveBuffers("chat").Text)
	require.Equal(t, "reason", replacement.LiveBuffers("chat").Thinking)
}
