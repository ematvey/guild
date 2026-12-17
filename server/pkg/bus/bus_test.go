package bus_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/bus/bustest"
)

func TestBusConnectValidationAndUnreachable(t *testing.T) {
	if _, err := bus.Connect(context.Background(), "", nil); err == nil {
		t.Fatal("expected error for empty NATS URL")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := bus.Connect(ctx, "nats://127.0.0.1:1", nil); err == nil {
		t.Fatal("expected error for unreachable NATS URL")
	}
}

func TestBusPubSubAndFIFOOrdering(t *testing.T) {
	b, url := bustest.Start(t)
	if !b.IsConnected() {
		t.Fatal("expected bus to be connected")
	}
	if b.PodID() == "" {
		t.Fatal("expected non-empty PodID")
	}
	if b.URL() != url {
		t.Fatalf("expected URL %q, got %q", url, b.URL())
	}

	const total = 50
	var (
		mu       sync.Mutex
		received []string
		done     = make(chan struct{})
	)

	sub, err := b.Subscribe("guild.test.fifo", func(msg *nats.Msg) {
		mu.Lock()
		received = append(received, string(msg.Data))
		if len(received) == total {
			close(done)
		}
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.Flush(ctx); err != nil {
		t.Fatalf("Flush after subscribe: %v", err)
	}

	for i := 0; i < total; i++ {
		if err := b.PublishString("guild.test.fifo", fmt.Sprintf("msg-%02d", i)); err != nil {
			t.Fatalf("PublishString(%d): %v", i, err)
		}
	}
	if err := b.Flush(ctx); err != nil {
		t.Fatalf("Flush after publish: %v", err)
	}

	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %d messages", total)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != total {
		t.Fatalf("expected %d messages, got %d", total, len(received))
	}
	for i := 0; i < total; i++ {
		want := fmt.Sprintf("msg-%02d", i)
		if received[i] != want {
			t.Fatalf("FIFO mismatch at index %d: want %q, got %q", i, want, received[i])
		}
	}
}

func TestBusRequestReplyAndNoResponders(t *testing.T) {
	b, _ := bustest.Start(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Without a subscriber, Core NATS returns ErrNoResponders immediately.
	if _, err := b.Request(ctx, "guild.test.missing", []byte("ping")); !errors.Is(err, nats.ErrNoResponders) {
		t.Fatalf("expected nats.ErrNoResponders, got %v", err)
	}

	sub, err := b.Subscribe("guild.test.echo", func(msg *nats.Msg) {
		_ = msg.Respond([]byte("echo:" + string(msg.Data)))
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	if err := b.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	reply, err := b.Request(ctx, "guild.test.echo", []byte("hello"))
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	if string(reply.Data) != "echo:hello" {
		t.Fatalf("expected %q, got %q", "echo:hello", string(reply.Data))
	}
}

func TestBusOnReconnect(t *testing.T) {
	srv, b, _ := bustest.StartWithServer(t)

	reconnected := make(chan struct{}, 4)
	unsub := b.OnReconnect(func() {
		reconnected <- struct{}{}
	})
	defer unsub()

	unsubCalled := make(chan struct{}, 4)
	unsub2 := b.OnReconnect(func() {
		unsubCalled <- struct{}{}
	})
	unsub2() // Unregistered before reconnect; must not fire.

	bustest.Restart(t, srv)

	select {
	case <-reconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnReconnect callback after NATS restart")
	}

	select {
	case <-unsubCalled:
		t.Fatal("unsubscribed reconnect handler should not have fired")
	case <-time.After(100 * time.Millisecond):
	}

	// Verify pub/sub works again after reconnect.
	got := make(chan string, 1)
	sub, err := b.Subscribe("guild.test.after-reconnect", func(msg *nats.Msg) {
		got <- string(msg.Data)
	})
	if err != nil {
		t.Fatalf("Subscribe after reconnect: %v", err)
	}
	defer func() { _ = sub.Unsubscribe() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.Flush(ctx); err != nil {
		t.Fatalf("Flush after reconnect: %v", err)
	}
	if err := b.Publish("guild.test.after-reconnect", []byte("ok")); err != nil {
		t.Fatalf("Publish after reconnect: %v", err)
	}
	select {
	case v := <-got:
		if v != "ok" {
			t.Fatalf("expected %q, got %q", "ok", v)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for post-reconnect message")
	}
}

func TestSubjectBuilders(t *testing.T) {
	if got := bus.NotifySubject("guild_chats"); got != "guild.notify.guild_chats" {
		t.Fatalf("NotifySubject: %q", got)
	}
	if got := bus.LiveSubject("chat-1"); got != "guild.live.chat-1" {
		t.Fatalf("LiveSubject: %q", got)
	}
	if got := bus.LiveSnapshotSubject("chat-1"); got != "guild.live.chat-1.snapshot" {
		t.Fatalf("LiveSnapshotSubject: %q", got)
	}
	if got := bus.TurnStopSubject("turn-1"); got != "guild.stop.turn-1" {
		t.Fatalf("TurnStopSubject: %q", got)
	}
	if got := bus.MachineDispatchSubject("m-1"); got != "guild.machine.m-1.dispatch" {
		t.Fatalf("MachineDispatchSubject: %q", got)
	}
	if got := bus.MachineCancelSubject("m-1"); got != "guild.machine.m-1.cancel" {
		t.Fatalf("MachineCancelSubject: %q", got)
	}
	if got := bus.MachineRequestSubject("m-1"); got != "guild.machine.m-1.req" {
		t.Fatalf("MachineRequestSubject: %q", got)
	}
	if got := bus.MachineDisplaceSubject("m-1"); got != "guild.machine.m-1.displace" {
		t.Fatalf("MachineDisplaceSubject: %q", got)
	}
	if got := bus.WSTicketClaimSubject("pod-1"); got != "guild.ws.ticket.claim.pod-1" {
		t.Fatalf("WSTicketClaimSubject: %q", got)
	}
}
