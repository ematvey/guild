package bustest

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"guild.dev/server/pkg/bus"
)

const (
	readyTimeout   = 5 * time.Second
	connectTimeout = 5 * time.Second
)

// StartOnPort starts an embedded Core NATS server on 127.0.0.1 using port (-1 for a random port).
func StartOnPort(port int) (*server.Server, string, error) {
	opts := &server.Options{
		Host:   "127.0.0.1",
		Port:   port,
		NoLog:  true,
		NoSigs: true,
	}
	srv, err := server.NewServer(opts)
	if err != nil {
		return nil, "", fmt.Errorf("create embedded nats server: %w", err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(readyTimeout) {
		srv.Shutdown()
		srv.WaitForShutdown()
		return nil, "", fmt.Errorf("embedded nats server did not become ready within %s", readyTimeout)
	}
	return srv, srv.ClientURL(), nil
}

// Port returns the TCP port bound by srv.
func Port(srv *server.Server) int {
	if srv == nil || srv.Addr() == nil {
		return 0
	}
	if tcp, ok := srv.Addr().(*net.TCPAddr); ok {
		return tcp.Port
	}
	return 0
}

// StartRaw starts an embedded Core NATS server on an ephemeral port and connects a *bus.Bus.
// Callers must invoke cleanup to close the bus and shut down the server.
func StartRaw() (srv *server.Server, b *bus.Bus, url string, cleanup func(), err error) {
	srv, url, err = StartOnPort(-1)
	if err != nil {
		return nil, nil, "", nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	defer cancel()
	b, err = bus.Connect(ctx, url, nil)
	if err != nil {
		srv.Shutdown()
		srv.WaitForShutdown()
		return nil, nil, "", nil, err
	}
	cleanup = func() {
		b.Close()
		srv.Shutdown()
		srv.WaitForShutdown()
	}
	return srv, b, url, cleanup, nil
}

// Start starts an embedded Core NATS server and returns a connected *bus.Bus and its URL.
// Both the bus and embedded server are shut down automatically via t.Cleanup.
func Start(t testing.TB) (*bus.Bus, string) {
	t.Helper()
	_, b, url := StartWithServer(t)
	return b, url
}

// StartWithServer starts an embedded Core NATS server and connected *bus.Bus, exposing the
// underlying *server.Server for reconnect and fault-injection tests.
func StartWithServer(t testing.TB) (*server.Server, *bus.Bus, string) {
	t.Helper()
	srv, b, url, cleanup, err := StartRaw()
	if err != nil {
		t.Fatalf("bustest.Start: %v", err)
	}
	t.Cleanup(cleanup)
	return srv, b, url
}

// Restart stops prev and starts a fresh embedded Core NATS server bound to the same TCP port.
// The replacement server is shut down automatically via t.Cleanup.
func Restart(t testing.TB, prev *server.Server) (*server.Server, string) {
	t.Helper()
	port := Port(prev)
	if port <= 0 {
		t.Fatalf("bustest.Restart: invalid server port %d", port)
	}
	prev.Shutdown()
	prev.WaitForShutdown()

	var (
		srv *server.Server
		url string
		err error
	)
	deadline := time.Now().Add(3 * time.Second)
	for {
		srv, url, err = StartOnPort(port)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("bustest.Restart(port=%d): %v", port, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Cleanup(func() {
		srv.Shutdown()
		srv.WaitForShutdown()
	})
	return srv, url
}
