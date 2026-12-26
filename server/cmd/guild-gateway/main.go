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
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/mcp"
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

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	bindAddr := envOr("GUILD_GATEWAY_BIND_ADDR", "0.0.0.0:8081")
	dbURL := envOr("GUILD_GATEWAY_DATABASE_URL", os.Getenv("GUILD_DATABASE_URL"))
	if dbURL == "" {
		logger.Error("GUILD_GATEWAY_DATABASE_URL (or GUILD_DATABASE_URL) is required")
		os.Exit(1)
	}
	masterKeyHex := envOr("GUILD_GATEWAY_MASTER_KEY_HEX", os.Getenv("GUILD_MASTER_KEY_HEX"))
	masterKey, err := crypto.MasterKeyBytes(masterKeyHex)
	if err != nil {
		logger.Error("invalid GUILD_GATEWAY_MASTER_KEY_HEX", "err", err)
		os.Exit(1)
	}
	internalKey := envOr("GUILD_GATEWAY_INTERNAL_KEY", "")
	guildInternalKey := envOr("GUILD_INTERNAL_KEY", internalKey)
	stateSecret := envOr("GUILD_GATEWAY_STATE_SECRET", masterKeyHex)

	rootCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(rootCtx, dbURL, 16)
	if err != nil {
		logger.Error("failed to connect to PostgreSQL", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	if natsURL := strings.TrimSpace(os.Getenv("GUILD_NATS_URL")); natsURL != "" {
		natsBus, err := bus.Connect(rootCtx, natsURL, logger)
		if err != nil {
			logger.Error("failed to connect to NATS", "url", natsURL, "err", err)
			os.Exit(1)
		}
		defer natsBus.Close()
		unbindBus := db.BindBus(pool, natsBus)
		defer unbindBus()
	}

	if envOr("GUILD_GATEWAY_RUN_MIGRATIONS", "0") == "1" {
		if err := db.ApplyAllMigrations(rootCtx, pool, logger); err != nil {
			logger.Error("database migration failed", "err", err)
			os.Exit(1)
		}
	}

	var allowedHosts []string
	if raw := strings.TrimSpace(os.Getenv("GUILD_MCP_ALLOWED_HOSTS")); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if h := strings.TrimSpace(part); h != "" {
				allowedHosts = append(allowedHosts, h)
			}
		}
	}
	allowPrivate := envOr("GUILD_MCP_ALLOW_PRIVATE", "1") == "1"

	cacheRefresh := gateway.DefaultCacheRefreshInterval
	if raw := strings.TrimSpace(os.Getenv("GUILD_GATEWAY_CACHE_REFRESH")); raw != "" {
		if d, derr := time.ParseDuration(raw); derr == nil && d > 0 {
			cacheRefresh = d
		} else {
			logger.Warn("invalid GUILD_GATEWAY_CACHE_REFRESH, using default", "value", raw, "default", cacheRefresh)
		}
	}

	store := gateway.NewStore(pool, masterKey)
	store.StartCacheRefresh(rootCtx, cacheRefresh)

	srvHandler := gateway.NewServer(store, gateway.ServerConfig{
		InternalKey:      internalKey,
		PublicOrigin:     envOr("GUILD_GATEWAY_PUBLIC_ORIGIN", os.Getenv("GUILD_API_URL")),
		Version:          Version,
		OIDCIssuer:       envOr("GUILD_OIDC_ISSUER", ""),
		OIDCJWKSURL:      envOr("GUILD_OIDC_JWKS_URL", ""),
		OIDCRolesClaim:   envOr("GUILD_OIDC_ROLES_CLAIM", "realm_access.roles"),
		OIDCAdminRole:    envOr("GUILD_OIDC_ADMIN_ROLE", "guild-admin"),
		OIDCGroupsClaim:  envOr("GUILD_OIDC_GROUPS_CLAIM", "groups"),
		ActorJWTIssuer:   envOr("GUILD_ACTOR_JWT_ISSUER", os.Getenv("GUILD_SUBSTRATE_IDP_ISSUER")),
		ActorJWTJWKSURL:  envOr("GUILD_ACTOR_JWT_JWKS_URL", os.Getenv("GUILD_SUBSTRATE_IDP_JWKS_URL")),
		ActorJWTJWKSFile: envOr("GUILD_ACTOR_JWT_JWKS_FILE", ""),
		ActorJWTCAFile:   envOr("GUILD_ACTOR_JWT_CA_FILE", os.Getenv("GUILD_SUBSTRATE_CA_FILE")),
		ActorJWTAudience: envOr("GUILD_ACTOR_JWT_AUDIENCE", "guild-gateway"),
		URLPolicy: mcp.URLPolicy{
			AllowedHosts: allowedHosts,
			AllowPrivate: allowPrivate,
		},
		StateSecret:      stateSecret,
		GuildServerURL:   envOr("GUILD_SERVER_INTERNAL_URL", ""),
		GuildInternalKey: guildInternalKey,
	})

	oauthKeepAlive := gateway.DefaultOAuthKeepAliveInterval
	if raw := strings.TrimSpace(os.Getenv("GUILD_GATEWAY_OAUTH_KEEPALIVE")); raw != "" {
		if d, derr := time.ParseDuration(raw); derr == nil && d >= 0 {
			oauthKeepAlive = d
		} else {
			logger.Warn("invalid GUILD_GATEWAY_OAUTH_KEEPALIVE, using default", "value", raw, "default", oauthKeepAlive)
		}
	}
	if oauthKeepAlive > 0 {
		srvHandler.StartOAuthKeepAlive(rootCtx, oauthKeepAlive, logger)
	}

	toolSyncInterval := gateway.DefaultToolSyncInterval
	if raw := strings.TrimSpace(os.Getenv("GUILD_GATEWAY_TOOL_SYNC_INTERVAL")); raw != "" {
		if d, derr := time.ParseDuration(raw); derr == nil && d >= 0 {
			toolSyncInterval = d
		} else {
			logger.Warn("invalid GUILD_GATEWAY_TOOL_SYNC_INTERVAL, using default", "value", raw, "default", toolSyncInterval)
		}
	}
	if toolSyncInterval > 0 {
		srvHandler.StartToolSync(rootCtx, toolSyncInterval, logger)
	}

	httpSrv := &http.Server{
		Addr:              bindAddr,
		Handler:           srvHandler,
		ReadHeaderTimeout: 15 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("guild-gateway listening", "addr", bindAddr, "version", Version, "commit", Commit)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-rootCtx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		if err != nil {
			logger.Error("guild-gateway http error", "err", err)
			os.Exit(1)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("graceful shutdown failed", "err", err)
	}
	logger.Info("guild-gateway stopped")
}
