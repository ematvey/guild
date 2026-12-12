package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"

	"guild.dev/server/pkg/harnesspb"
)

var (
	Version = "dev"
	Commit  = "unknown"
)

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt32Or(key string, fallback int32) int32 {
	if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 32); err == nil && n > 0 {
			return int32(n)
		}
	}
	return fallback
}

// parseDeferToolsThreshold parses GUILD_HARNESS_DEFER_TOOLS_THRESHOLD.
// Empty/invalid values return defaultDeferToolsThreshold (24); values <= 0 return -1 (disabled).
func parseDeferToolsThreshold(raw string) int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultDeferToolsThreshold
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil {
		return defaultDeferToolsThreshold
	}
	if n <= 0 {
		return -1
	}
	return n
}

func parseEnvBool(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// newGRPCServer builds the h2c gRPC server configured per the Guild v0.9 harness contract.
func newGRPCServer(srv *HarnessServer) *grpc.Server {
	grpcSrv := grpc.NewServer(
		grpc.MaxRecvMsgSize(16*1024*1024),
		grpc.MaxSendMsgSize(16*1024*1024),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			Time:    30 * time.Second,
			Timeout: 10 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	harnesspb.RegisterHarnessServiceServer(grpcSrv, srv)
	return grpcSrv
}

// newHealthHandler serves GET /readyz (and /healthz) for Substrate wakeup_probe.
func newHealthHandler(srv *HarnessServer) http.Handler {
	mux := http.NewServeMux()
	readyHandler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ready":      true,
			"harness_id": srv.HarnessID(),
			"configured": srv.IsConfigured(),
		})
	}
	mux.HandleFunc("/readyz", readyHandler)
	mux.HandleFunc("/healthz", readyHandler)
	return mux
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	grpcAddr := envOr("GUILD_HARNESS_GRPC_ADDR", ":80")
	healthAddr := envOr("GUILD_HARNESS_HEALTH_ADDR", ":8081")
	dataDir := envOr("GUILD_HARNESS_DATA_DIR", "/data")
	workspaceDir := envOr("GUILD_HARNESS_WORKSPACE_DIR", filepath.Join(dataDir, "workspace"))
	disableSandboxTools := parseEnvBool(os.Getenv("GUILD_HARNESS_DISABLE_SANDBOX_TOOLS"))
	authHeader := envOr("GUILD_HARNESS_AUTH_HEADER", "placeholder")
	contextWindow := envInt32Or("GUILD_MODEL_CONTEXT_WINDOW", defaultContextWindow)
	deferToolsThreshold := parseDeferToolsThreshold(os.Getenv("GUILD_HARNESS_DEFER_TOOLS_THRESHOLD"))

	srv := NewHarnessServer(ServerConfig{
		HarnessID:            defaultHarnessID,
		Version:              Version,
		DataDir:              dataDir,
		WorkspaceDir:         workspaceDir,
		DisableSandboxTools:  disableSandboxTools,
		DefaultContextWindow: contextWindow,
		DeferToolsThreshold:  deferToolsThreshold,
		AuthHeader:           authHeader,
		Logger:               logger,
	})

	grpcLis, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		logger.Error("failed to bind gRPC h2c listener", "addr", grpcAddr, "err", err)
		os.Exit(1)
	}
	grpcSrv := newGRPCServer(srv)

	healthLis, err := net.Listen("tcp", healthAddr)
	if err != nil {
		_ = grpcLis.Close()
		logger.Error("failed to bind health listener", "addr", healthAddr, "err", err)
		os.Exit(1)
	}
	healthSrv := &http.Server{
		Handler:           newHealthHandler(srv),
		ReadHeaderTimeout: 10 * time.Second,
	}

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 2)
	go func() {
		logger.Info("guild-harness-general gRPC h2c listening", "addr", grpcLis.Addr().String(), "version", Version, "commit", Commit)
		if err := grpcSrv.Serve(grpcLis); err != nil {
			errCh <- err
		}
	}()
	go func() {
		logger.Info("guild-harness-general health probe listening", "addr", healthLis.Addr().String())
		if err := healthSrv.Serve(healthLis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-rootCtx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		logger.Error("server error", "err", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := healthSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("health server shutdown failed", "err", err)
	}

	srv.Shutdown(5 * time.Second)

	grpcDone := make(chan struct{})
	go func() {
		grpcSrv.GracefulStop()
		close(grpcDone)
	}()
	select {
	case <-grpcDone:
	case <-time.After(10 * time.Second):
		logger.Warn("gRPC graceful stop timed out, forcing stop")
		grpcSrv.Stop()
	}
	logger.Info("guild-harness-general stopped")
}
