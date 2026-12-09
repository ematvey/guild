package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/access"
	"guild.dev/server/internal/auth"
	"guild.dev/server/internal/config"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/org"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/telemetry"
	"guild.dev/server/internal/web"
)

const defaultMaxBodyBytes = 2 * 1024 * 1024

// BuildInfo carries build-time version metadata exposed by /api/v1/health.
type BuildInfo struct {
	Version string
	Commit  string
}

// App bundles the wired HTTP handler and core domain services.
type App struct {
	Config    *config.Config
	Build     BuildInfo
	Pool      *pgxpool.Pool
	Objects   s3.Store
	Auth      *auth.Handler
	Org       *org.Handler
	OrgStore  *org.Store
	Access    *access.Handler
	Mux       *http.ServeMux
	handler   http.Handler
	logger    *slog.Logger
}

// NewApp wires the HTTP router, foundation services, auth, org, access, Faro proxy, and SPA handler.
func NewApp(
	cfg *config.Config,
	build BuildInfo,
	pool *pgxpool.Pool,
	objects s3.Store,
	masterKey []byte,
	logger *slog.Logger,
) *App {
	if logger == nil {
		logger = slog.Default()
	}
	if build.Version == "" {
		build.Version = "dev"
	}
	if build.Commit == "" {
		build.Commit = "unknown"
	}

	authStore := auth.NewStore(pool)
	recheck := auth.NewIDPRecheck(authStore, cfg, masterKey, logger)
	authHandler := auth.NewHandler(authStore, recheck, cfg, masterKey, logger)

	orgStore := org.NewStore(pool, cfg)
	orgHandler := org.NewHandler(
		orgStore,
		objects,
		authHandler.RequireUser,
		authHandler.RequireAdmin,
		func(ctx context.Context) (string, bool) {
			u := auth.UserFromContext(ctx)
			if u == nil {
				return "", false
			}
			return u.OrgID, true
		},
	)

	accessStore := access.NewStore(pool)
	accessHandler := access.NewHandler(
		accessStore,
		authHandler.RequireUser,
		func(ctx context.Context) (access.Caller, bool) {
			u := auth.UserFromContext(ctx)
			if u == nil {
				return access.Caller{}, false
			}
			return access.Caller{
				OrgID:   u.OrgID,
				UserID:  u.ID,
				IsAdmin: u.Role == "admin",
			}, true
		},
	)

	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		if pool != nil {
			if err := db.HealthCheck(r.Context(), pool); err != nil {
				WriteError(w, http.StatusServiceUnavailable, "db_unavailable", "database health check failed")
				return
			}
		}
		WriteJSON(w, http.StatusOK, map[string]string{
			"status":  "ok",
			"version": build.Version,
			"commit":  build.Commit,
		})
	})

	authHandler.RegisterRoutes(apiMux)
	orgHandler.RegisterRoutes(apiMux)
	accessHandler.RegisterRoutes(apiMux)

	// Unmatched /api/* paths return the uniform JSON not-found envelope.
	apiMux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, http.StatusNotFound, "not_found", "no such route")
	})

	faroHandler := telemetry.FaroHandler(cfg.FaroURL, nil)
	spaHandler := web.NewHandler(cfg.WebDistDir, cfg.ControlDistDir)

	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/faro/collect" {
			faroHandler.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			apiMux.ServeHTTP(w, r)
			return
		}
		spaHandler.ServeHTTP(w, r)
	})

	chain := recoveryMiddleware(logger,
		corsMiddleware(
			bodyLimitMiddleware(
				surfaceMiddleware(root),
			),
		),
	)

	return &App{
		Config:   cfg,
		Build:    build,
		Pool:     pool,
		Objects:  objects,
		Auth:     authHandler,
		Org:      orgHandler,
		OrgStore: orgStore,
		Access:   accessHandler,
		Mux:      apiMux,
		handler:  chain,
		logger:   logger,
	}
}

// ServeHTTP dispatches HTTP requests through the configured middleware and router.
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.handler.ServeHTTP(w, r)
}

func bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Upload routes enforce their own specific body limits.
		if r.Body != nil && !strings.HasSuffix(r.URL.Path, "/logo") && !strings.Contains(r.URL.Path, "/attachments") && !strings.Contains(r.URL.Path, "/registry/") && r.URL.Path != "/faro/collect" {
			r.Body = http.MaxBytesReader(w, r.Body, defaultMaxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func recoveryMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				logger.Error("http handler panic", "panic", rec, "path", r.URL.Path, "stack", string(debug.Stack()))
				WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
