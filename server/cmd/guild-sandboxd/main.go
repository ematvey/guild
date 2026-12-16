package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"guild.dev/server/cmd/guild-sandboxd/sandboxd"
)

var (
	Version = "dev"
	Commit  = "unknown"
)

func envOr(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}

func healthHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

func serve(ctx context.Context, grpcAddr, healthAddr string, sandbox *sandboxd.Server) error {
	grpcListener, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return err
	}
	defer grpcListener.Close()

	healthListener, err := net.Listen("tcp", healthAddr)
	if err != nil {
		return err
	}
	defer healthListener.Close()

	return serveListeners(ctx, grpcListener, healthListener, sandbox)
}

func serveListeners(ctx context.Context, grpcListener, healthListener net.Listener, sandbox *sandboxd.Server) error {
	grpcServer := sandbox.GRPCServer()
	healthServer := &http.Server{Handler: healthHandler(), ReadHeaderTimeout: 10 * time.Second}
	defer grpcServer.Stop()
	defer healthServer.Close()

	slog.Info("guild-sandboxd listening", "grpc", grpcListener.Addr(), "health", healthListener.Addr(), "version", Version, "commit", Commit)
	serveErrors := make(chan error, 2)
	go func() { serveErrors <- grpcServer.Serve(grpcListener) }()
	go func() { serveErrors <- healthServer.Serve(healthListener) }()
	select {
	case <-ctx.Done():
		return nil
	case err := <-serveErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func run(ctx context.Context) error {
	sandbox, err := sandboxd.New(envOr("GUILD_SANDBOX_DATA_DIR", "/data"), os.Getenv("GUILD_SANDBOX_WORKSPACE_DIR"))
	if err != nil {
		return err
	}
	defer sandbox.Close()
	return serve(ctx, envOr("GUILD_SANDBOX_GRPC_ADDR", ":80"), envOr("GUILD_SANDBOX_HEALTH_ADDR", ":8081"), sandbox)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("guild-sandboxd failed", "error", err)
		os.Exit(1)
	}
}
