package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/httpapi"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/telemetry"
)

var (
	Version = "dev"
	Commit  = "unknown"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		slog.Error("configuration invalid", "err", err)
		os.Exit(1)
	}

	logger := newLogger(cfg.LogLevel)
	slog.SetDefault(logger)

	masterKey, err := crypto.MasterKeyBytes(cfg.MasterKeyHex)
	if err != nil {
		logger.Error("invalid master key", "err", err)
		os.Exit(1)
	}

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(rootCtx, cfg.DatabaseURL, cfg.PoolMax)
	if err != nil {
		logger.Error("failed to connect to PostgreSQL", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := db.ApplyAllMigrations(rootCtx, pool, logger); err != nil {
		logger.Error("database migration failed", "err", err)
		os.Exit(1)
	}

	objStore := s3.NewClient(cfg.S3URL, cfg.S3Bucket, cfg.S3AccessKeyID, cfg.S3SecretAccessKey)
	if err := objStore.EnsureBucket(rootCtx); err != nil {
		logger.Warn("object store bucket check failed at startup", "bucket", cfg.S3Bucket, "err", err)
	}

	if strings.TrimSpace(cfg.NATSURL) == "" {
		logger.Error("GUILD_NATS_URL is required")
		os.Exit(1)
	}
	natsBus, err := bus.Connect(rootCtx, cfg.NATSURL, logger)
	if err != nil {
		logger.Error("failed to connect to NATS", "url", cfg.NATSURL, "err", err)
		os.Exit(1)
	}
	defer natsBus.Close()
	unbindBus := db.BindBus(pool, natsBus)
	defer unbindBus()

	notifyHub := db.NewNotifyHub(rootCtx, natsBus, logger)
	defer notifyHub.Close()

	emitter := telemetry.NewEmitter(cfg.OTLPTraceEndpoint, cfg.TracePayloads, cfg.OTLPTraceUserEmail, logger)

	app := httpapi.NewApp(
		cfg,
		httpapi.BuildInfo{Version: Version, Commit: Commit},
		pool,
		objStore,
		masterKey,
		logger,
		httpapi.WithBus(natsBus),
		httpapi.WithNotifyHub(notifyHub),
		httpapi.WithTelemetryEmitter(emitter),
	)
	orgID, err := app.Auth.Store().EnsureDefaultOrg(rootCtx, cfg.OrgName)
	if err != nil {
		logger.Error("failed to ensure default organization", "err", err)
		os.Exit(1)
	}
	if cfg.NativeDirectory {
		if err := app.Auth.Store().BootstrapNative(rootCtx, orgID, os.Getenv("GUILD_NATIVE_ADMIN_EMAIL"), os.Getenv("GUILD_NATIVE_ADMIN_PASSWORD")); err != nil {
			logger.Error("native administrator setup failed", "err", err)
			os.Exit(1)
		}
	}
	if err := app.Start(rootCtx); err != nil {
		logger.Error("failed to start background services", "err", err)
		os.Exit(1)
	}
	logger.Info("default organization ready", "org_id", orgID, "version", Version, "commit", Commit)

	srv := &http.Server{
		Addr:              cfg.BindAddr,
		Handler:           app,
		ReadHeaderTimeout: 15 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("guild-server listening", "addr", cfg.BindAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-rootCtx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		if err != nil {
			logger.Error("http server error", "err", err)
			os.Exit(1)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Shutdown(shutdownCtx)
	}()
	app.Shutdown(shutdownCtx)
	if err := <-srvDone; err != nil {
		logger.Warn("graceful http shutdown failed", "err", err)
	}
	logger.Info("guild-server stopped")
}

func newLogger(level string) *slog.Logger {
	var lv slog.Level
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		lv = slog.LevelDebug
	case "warn", "warning":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lv}))
}
