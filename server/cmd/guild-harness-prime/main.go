// Command guild-harness-prime serves the Guild v0.9 HarnessService gRPC
// contract over HTTP/2 h2c on :80 and HTTP /readyz on :8081, wrapping
// prime-agent with zero kagent dependencies.
package main

import (
	"cmp"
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

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	"guild.dev/server/pkg/harnesspb"
)

var (
	Version = "0.10.7-v2"
	Commit  = "unknown"
)

func main() {
	logger := newLogger(cmp.Or(os.Getenv("GUILD_LOG_LEVEL"), "info"))
	slog.SetDefault(logger)

	grpcAddr := cmp.Or(strings.TrimSpace(os.Getenv("GUILD_HARNESS_GRPC_ADDR")), ":80")
	healthAddr := cmp.Or(strings.TrimSpace(os.Getenv("GUILD_HARNESS_HEALTH_ADDR")), ":8081")

	cfg := defaultPrimeConfig()
	srv, err := NewHarnessServer(cfg, Version, logger)
	if err != nil {
		logger.Error("failed to initialize Prime v2 harness", "err", err)
		os.Exit(1)
	}

	grpcLis, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		logger.Error("failed to listen for gRPC h2c", "addr", grpcAddr, "err", err)
		os.Exit(1)
	}

	grpcServer := newGRPCServer(srv)

	healthMux := http.NewServeMux()
	healthMux.Handle("/readyz", srv.ReadyzHandler())
	healthServer := &http.Server{
		Addr:              healthAddr,
		Handler:           healthMux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	healthLis, err := net.Listen("tcp", healthAddr)
	if err != nil {
		logger.Error("failed to listen for /readyz", "addr", healthAddr, "err", err)
		os.Exit(1)
	}

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 2)
	go func() {
		logger.Info("guild-harness-prime gRPC h2c listening",
			"addr", grpcLis.Addr().String(),
			"version", Version,
			"commit", Commit,
		)
		if err := grpcServer.Serve(grpcLis); err != nil {
			errCh <- err
		}
	}()
	go func() {
		logger.Info("guild-harness-prime /readyz listening", "addr", healthLis.Addr().String())
		if err := healthServer.Serve(healthLis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-rootCtx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		logger.Error("server exited unexpectedly", "err", err)
		os.Exit(1)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_ = healthServer.Shutdown(shutdownCtx)
	grpcServer.GracefulStop()
	srv.Close(shutdownCtx)
	logger.Info("guild-harness-prime stopped")
}

func newGRPCServer(srv *HarnessServer) *grpc.Server {
	gs := grpc.NewServer(
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	harnesspb.RegisterHarnessServiceServer(gs, srv)
	return gs
}

func newLogger(level string) *slog.Logger {
	lvl := slog.LevelInfo
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}
