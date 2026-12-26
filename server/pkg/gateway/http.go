package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/mcp"
)

// ServerConfig configures the standalone guild-gateway HTTP handler.
type ServerConfig struct {
	InternalKey      string // shared secret authenticating guild-server & internal callers
	PublicOrigin     string // public origin used for /oauth/mcp/callback and MCP server metadata
	Version          string // build version advertised in MCP serverInfo
	OIDCIssuer       string
	OIDCJWKSURL      string
	OIDCRolesClaim   string
	OIDCAdminRole    string
	OIDCGroupsClaim  string
	ActorJWTIssuer   string
	ActorJWTJWKSURL  string
	ActorJWTJWKSFile string
	ActorJWTCAFile   string
	ActorJWTAudience string // default "guild-gateway"
	DefaultOrgID     string
	URLPolicy        mcp.URLPolicy
	StateSecret      string
	ActorResolver    func(ctx context.Context, bearer string) (*CallerIdentity, error)
	GuildServerURL   string // internal Guild server base URL for MCP Guild tools and Skills
	GuildInternalKey string // X-Guild-Internal-Key for guild-server internal routes
}

// Server serves the complete semi-independent Guild Gateway (Hosted LLM + Integrations/Tool Gateway).
type Server struct {
	cfg             ServerConfig
	store           *Store
	oauth           *OAuthManager
	mcp             *MCPRouter
	llm             *LLMProxy
	verifier        *JWKSVerifier
	actorVerifier   *JWKSVerifier
	mux             *http.ServeMux
	autoSyncEnabled atomic.Bool
}

// NewServer constructs a Gateway Server with its own isolated Store and encryption key.
func NewServer(store *Store, cfg ServerConfig) *Server {
	if cfg.OIDCRolesClaim == "" {
		cfg.OIDCRolesClaim = "realm_access.roles"
	}
	if cfg.OIDCAdminRole == "" {
		cfg.OIDCAdminRole = "guild-admin"
	}
	if cfg.OIDCGroupsClaim == "" {
		cfg.OIDCGroupsClaim = "groups"
	}
	if cfg.ActorJWTAudience == "" {
		cfg.ActorJWTAudience = "guild-gateway"
	}
	if cfg.StateSecret == "" {
		cfg.StateSecret = cfg.InternalKey
	}
	if cfg.GuildServerURL == "" {
		cfg.GuildServerURL = guildServerURLFromEnv()
	}
	cfg.GuildServerURL = strings.TrimRight(strings.TrimSpace(cfg.GuildServerURL), "/")
	if cfg.GuildInternalKey == "" {
		cfg.GuildInternalKey = strings.TrimSpace(os.Getenv("GUILD_INTERNAL_KEY"))
	}
	if cfg.GuildInternalKey == "" {
		cfg.GuildInternalKey = cfg.InternalKey
	}
	mcpClient := mcp.NewClient(cfg.URLPolicy)
	oauthMgr := NewOAuthManager(store, mcpClient, cfg.URLPolicy, cfg.StateSecret, cfg.PublicOrigin)
	router := NewMCPRouter(store, oauthMgr, mcpClient, cfg.URLPolicy)
	router.setGuildServer(cfg.GuildServerURL, cfg.GuildInternalKey)
	router.setServerMetadata(cfg.Version, cfg.PublicOrigin)
	llmProxy := NewLLMProxy(store)
	var verifier *JWKSVerifier
	if cfg.OIDCIssuer != "" || cfg.OIDCJWKSURL != "" {
		verifier = NewJWKSVerifier(cfg.OIDCIssuer, cfg.OIDCJWKSURL)
	}
	var actorVerifier *JWKSVerifier
	if cfg.ActorJWTIssuer != "" || cfg.ActorJWTJWKSURL != "" || cfg.ActorJWTJWKSFile != "" {
		actorJWKSURL := strings.TrimSpace(cfg.ActorJWTJWKSURL)
		if actorJWKSURL == "" && strings.TrimSpace(cfg.ActorJWTJWKSFile) == "" && strings.TrimSpace(cfg.ActorJWTIssuer) != "" {
			actorJWKSURL = strings.TrimRight(strings.TrimSpace(cfg.ActorJWTIssuer), "/") + "/openid/v1/jwks"
		}
		v, err := NewJWKSVerifierWithConfig(JWKSVerifierConfig{
			Issuer:   cfg.ActorJWTIssuer,
			JWKSURL:  actorJWKSURL,
			JWKSFile: cfg.ActorJWTJWKSFile,
			CAFile:   cfg.ActorJWTCAFile,
			Audience: cfg.ActorJWTAudience,
		})
		if err != nil {
			slog.Error("failed to initialize actor JWT verifier", "err", err)
		} else {
			actorVerifier = v
		}
	}
	s := &Server{
		cfg:           cfg,
		store:         store,
		oauth:         oauthMgr,
		mcp:           router,
		llm:           llmProxy,
		verifier:      verifier,
		actorVerifier: actorVerifier,
		mux:           http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func guildServerURLFromEnv() string {
	if raw := strings.TrimRight(strings.TrimSpace(os.Getenv("GUILD_SERVER_INTERNAL_URL")), "/"); raw != "" {
		return raw
	}
	host := strings.TrimSpace(os.Getenv("GUILD_SERVICE_HOST"))
	if host == "" {
		return ""
	}
	port := strings.TrimSpace(os.Getenv("GUILD_SERVICE_PORT"))
	if port == "" {
		port = "8080"
	}
	return "http://" + net.JoinHostPort(host, port)
}

// Store returns the underlying Gateway store (useful for tests).
func (s *Server) Store() *Store { return s.store }

// MCPRouter returns the underlying MCP router (useful for tests).
func (s *Server) MCPRouter() *MCPRouter { return s.mcp }

// StartOAuthKeepAlive starts periodic background refreshes for connected personal OAuth grants.
func (s *Server) StartOAuthKeepAlive(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	if s.oauth != nil {
		s.oauth.StartKeepAlive(ctx, interval, logger)
	}
}

// StartToolSync enables event-triggered background tool sync on integration/connection saves
// and starts the staggered periodic tool-catalog sync loop for enabled integrations.
func (s *Server) StartToolSync(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	s.autoSyncEnabled.Store(true)
	if s.mcp != nil && interval > 0 {
		s.mcp.StartToolSync(ctx, interval, logger)
	}
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "guild-gateway"})
	})

	// --- Hosted LLM Gateway (OpenAI & Anthropic compatible) ---
	handleModels := s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.llm.HandleModels(w, r, c)
	})
	handleChat := s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.llm.HandleProxy(w, r, c, "/chat/completions")
	})
	handleResponses := s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.llm.HandleProxy(w, r, c, "/responses")
	})
	handleMessages := s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.llm.HandleProxy(w, r, c, "/messages")
	})
	handleEmbeddings := s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.llm.HandleEmbeddings(w, r, c)
	})
	handleRerank := s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.llm.HandleRerank(w, r, c)
	})
	s.mux.HandleFunc("GET /v1/models", handleModels)
	s.mux.HandleFunc("POST /v1/chat/completions", handleChat)
	s.mux.HandleFunc("POST /v1/responses", handleResponses)
	s.mux.HandleFunc("POST /v1/messages", handleMessages)
	s.mux.HandleFunc("POST /v1/embeddings", handleEmbeddings)
	s.mux.HandleFunc("POST /v1/rerank", handleRerank)
	s.mux.HandleFunc("GET /openai/v1/models", handleModels)
	s.mux.HandleFunc("POST /openai/v1/chat/completions", handleChat)
	s.mux.HandleFunc("POST /openai/v1/responses", handleResponses)
	s.mux.HandleFunc("POST /openai/v1/embeddings", handleEmbeddings)
	s.mux.HandleFunc("POST /openai/v1/rerank", handleRerank)
	s.mux.HandleFunc("POST /anthropic/v1/messages", handleMessages)

	// --- Client-neutral Direct OIDC MCP endpoints (Cursor, Claude Code, Codex, external clients) ---
	s.mux.HandleFunc("POST /mcp", s.withExternalMCPCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.mcp.ServeMCP(w, r, c, "", "mcp")
	}))
	s.mux.HandleFunc("POST /mcp/{slug}", s.withExternalMCPCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.mcp.ServeMCP(w, r, c, r.PathValue("slug"), "mcp")
	}))

	// --- Substrate Actor MCP endpoint (hosted kagent Agents) ---
	s.mux.HandleFunc("POST /internal/actor-mcp", s.handleActorMCP)

	// --- OAuth 2.1 browser handoff and callback ---
	s.mux.HandleFunc("GET /oauth/mcp/start", s.handleOAuthBrowserStartPage)
	s.mux.HandleFunc("POST /oauth/mcp/start", s.handleOAuthBrowserStartConfirm)
	s.mux.HandleFunc("GET /oauth/mcp/callback", s.handleOAuthCallback)

	// --- Member Connections & Onboarding API ---
	s.mux.HandleFunc("GET /api/v1/gateway/connections", s.withCaller(s.handleListConnections))
	s.mux.HandleFunc("GET /api/v1/gateway/connections/{slug}", s.withCaller(s.handleGetConnectionDetail))
	s.mux.HandleFunc("POST /api/v1/gateway/connections/{slug}/oauth/start", s.withCaller(s.handleStartOAuth))
	s.mux.HandleFunc("POST /api/v1/gateway/connections/{slug}/token", s.withCaller(s.handleSaveMemberToken))
	s.mux.HandleFunc("DELETE /api/v1/gateway/connections/{slug}", s.withCaller(s.handleDisconnect))

	// --- Admin Control Center Integrations, Multi-Connections, Access Tester, Team Onboarding, & LLM Config API ---
	s.mux.HandleFunc("GET /api/v1/gateway/catalog", s.withAdmin(s.handleCatalog))
	s.mux.HandleFunc("GET /api/v1/gateway/integrations", s.withAdmin(s.handleListIntegrations))
	s.mux.HandleFunc("PUT /api/v1/gateway/integrations/{slug}", s.withAdmin(s.handleUpsertIntegration))
	s.mux.HandleFunc("DELETE /api/v1/gateway/integrations/{slug}", s.withAdmin(s.handleDeleteIntegration))
	s.mux.HandleFunc("PUT /api/v1/gateway/integrations/{slug}/connections/{conn}", s.withAdmin(s.handleUpsertSharedConnection))
	s.mux.HandleFunc("DELETE /api/v1/gateway/integrations/{slug}/connections/{conn}", s.withAdmin(s.handleDeleteSharedConnection))
	s.mux.HandleFunc("POST /api/v1/gateway/integrations/{slug}/connections/reorder", s.withAdmin(s.handleReorderSharedConnections))
	s.mux.HandleFunc("POST /api/v1/gateway/integrations/{slug}/probe", s.withAdmin(s.handleProbeIntegration))
	s.mux.HandleFunc("GET /api/v1/gateway/integrations/{slug}/access-test", s.withAdmin(s.handleAccessTest))
	s.mux.HandleFunc("GET /api/v1/gateway/integrations/{slug}/usage", s.withAdmin(s.handleIntegrationUsage))
	s.mux.HandleFunc("GET /api/v1/gateway/integrations/{slug}/adoption", s.withAdmin(s.handleIntegrationAdoption))
	s.mux.HandleFunc("GET /api/v1/gateway/integrations/{slug}/audit", s.withAdmin(s.handleIntegrationAudit))
	s.mux.HandleFunc("GET /api/v1/gateway/teams/{team}/onboarding", s.withAdmin(s.handleGetTeamOnboarding))
	s.mux.HandleFunc("PUT /api/v1/gateway/teams/{team}/onboarding", s.withAdmin(s.handleSetTeamOnboarding))
	s.mux.HandleFunc("GET /api/v1/gateway/usage-summary", s.withAdmin(s.handleUsageSummary))
	s.mux.HandleFunc("GET /api/v1/gateway/compliance", s.withAdmin(s.handleOrgCompliance))
	s.mux.HandleFunc("GET /api/v1/gateway/audit", s.withAdmin(s.handleAudit))
	s.mux.HandleFunc("GET /api/v1/gateway/access-matrix", s.withAdmin(s.handleAccessMatrix))

	s.mux.HandleFunc("GET /api/v1/gateway/llm/providers", s.withAdmin(s.handleListProviders))
	s.mux.HandleFunc("PUT /api/v1/gateway/llm/providers/{provider}", s.withAdmin(s.handleUpsertProvider))
	s.mux.HandleFunc("DELETE /api/v1/gateway/llm/providers/{provider}", s.withAdmin(s.handleDeleteProvider))
	s.mux.HandleFunc("GET /api/v1/gateway/llm/routes", s.withAdmin(s.handleListRoutes))
	s.mux.HandleFunc("PUT /api/v1/gateway/llm/routes/{model}", s.withAdmin(s.handleUpsertRoute))
	s.mux.HandleFunc("DELETE /api/v1/gateway/llm/routes/{model}", s.withAdmin(s.handleDeleteRoute))

	// --- Internal Safe App Tool & Team Simulation endpoints (authenticated by X-Guild-Gateway-Key) ---
	s.mux.HandleFunc("POST /internal/app-tool-check", s.withInternal(s.handleAppToolCheck))
	s.mux.HandleFunc("POST /internal/app-tool-call", s.withInternal(s.handleAppToolCall))
	s.mux.HandleFunc("POST /internal/app-team-simulate", s.withInternal(s.handleAppTeamSimulate))
}

func (s *Server) validInternalKey(r *http.Request) bool {
	if s.cfg.InternalKey == "" {
		return false
	}
	got := r.Header.Get("X-Guild-Gateway-Key")
	if got == "" {
		if scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
			got = tok
		}
	}
	return len(got) == len(s.cfg.InternalKey) && subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.InternalKey)) == 1
}

// resolveCaller authenticates via:
//  1. Verified internal proxy headers from guild-server (requires valid X-Guild-Gateway-Key), OR
//  2. Keycloak OIDC Bearer JWT (cryptographically verified via JWKS), OR
//  3. Guild API key (`guild_...` hashed in api_keys table).
func (s *Server) resolveCaller(r *http.Request) (*CallerIdentity, error) {
	// 1. Internal service-to-service call from guild-server or kagent ModelConfig.
	if s.validInternalKey(r) {
		orgID := r.Header.Get("X-Guild-Org-ID")
		userID := r.Header.Get("X-Guild-User-ID")
		email := r.Header.Get("X-Guild-User-Email")
		roleHdr := r.Header.Get("X-Guild-User-Role")
		teamsHdr := r.Header.Get("X-Guild-User-Teams")
		rolesHdr := r.Header.Get("X-Guild-Roles")

		botHdr := r.Header.Get("X-Guild-Is-Bot")
		chatID := r.Header.Get("X-Guild-Chat-Id")
		runID := r.Header.Get("X-Guild-Run-Id")
		sig := r.Header.Get("X-Guild-Gateway-Sig")
		// Legacy service credentials authorize the default bot only. An explicit
		// identity or usage scope requires a signature on the direct caller routes.
		// The Actor MCP endpoint also accepts its legacy bot headers.
		legacyActorBot := r.URL.Path == "/internal/actor-mcp" && sig == "" &&
			userID == "" && email == "" && roleHdr == "bot" && botHdr == "" && chatID == "" && runID == ""
		asserted := orgID != "" || userID != "" || email != "" || roleHdr != "" || teamsHdr != "" ||
			rolesHdr != "" || botHdr != "" || chatID != "" || runID != ""
		if sig != "" || (asserted && !legacyActorBot) {
			if subtle.ConstantTimeCompare([]byte(sig), []byte(callerSignature(s.cfg.InternalKey, r.Header))) != 1 {
				return nil, http.ErrNoCookie
			}
		}
		if (botHdr != "" && botHdr != "true") || (runID != "" && (!crypto.IsUUID(chatID) || !crypto.IsUUID(runID))) {
			return nil, http.ErrNoCookie
		}

		if orgID == "" {
			orgID = s.defaultOrgID(r.Context())
		}
		if userID != "" {
			deactivated, err := s.store.IsUserDeactivated(r.Context(), orgID, userID)
			if err != nil {
				return nil, err
			}
			if deactivated {
				return nil, errAccountDeactivated
			}
		}
		role := roleHdr
		if role == "" {
			if userID == "" {
				role = "bot"
			} else {
				role = "member"
			}
		}
		var teams []string
		if teamsHdr != "" {
			for _, part := range strings.Split(teamsHdr, ",") {
				if p := strings.TrimSpace(part); p != "" {
					teams = append(teams, p)
				}
			}
		} else if userID != "" && orgID != "" {
			teams, _ = s.store.MemberTeams(r.Context(), orgID, userID)
		}
		var roles []string
		if rolesHdr != "" {
			for _, part := range strings.Split(rolesHdr, ",") {
				if p := strings.TrimSpace(part); p != "" {
					roles = append(roles, p)
				}
			}
		} else if userID != "" && orgID != "" {
			roles, _ = s.store.MemberOIDCRoles(r.Context(), orgID, userID)
		}
		return &CallerIdentity{
			OrgID:         orgID,
			UserID:        userID,
			Email:         email,
			Role:          role,
			Teams:         teams,
			Roles:         roles,
			IsBot:         botHdr == "true" || role == "bot" || userID == "",
			ChatID:        chatID,
			internalRunID: runID,
		}, nil
	}

	var tok string
	fromXAPIKey := false
	scheme, bearer, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if ok && strings.EqualFold(scheme, "Bearer") && bearer != "" {
		tok = bearer
	} else if xk := strings.TrimSpace(r.Header.Get("x-api-key")); xk != "" {
		tok = xk
		fromXAPIKey = true
	} else {
		return nil, http.ErrNoCookie
	}

	// 2a. Guild OAuth MCP server access token (opaque gmo_ token hashed in oauth_mcp_tokens).
	if strings.HasPrefix(tok, "gmo_") {
		return s.resolveOAuthAccessToken(r.Context(), tok)
	}

	// 2. Guild API key lookup (hashed in api_keys table). Fail closed when an API
	// key token or x-api-key header was supplied so revoked keys never fall back to JWTs.
	if fromXAPIKey || isGatewayAPIKeyPrefix(tok) {
		if !isGatewayAPIKeyPrefix(tok) {
			return nil, errUnauthorizedAPIKey
		}
		return s.resolveAPIKey(r.Context(), tok)
	}

	// 3. Substrate ActorJWT (direct ate-idp-server ES256 verification + actor_bindings lookup).
	if s.actorVerifier != nil && (s.isActorJWTIssuer(tok) || s.verifier == nil) {
		return s.resolveActorJWT(r.Context(), tok)
	}

	// 4. Keycloak OIDC Bearer JWT (Direct OIDC human clients + client_credentials workloads).
	if s.verifier != nil {
		claims, err := s.verifier.Verify(r.Context(), tok)
		if err != nil {
			if s.actorVerifier != nil && s.actorVerifier.Issuer() == "" {
				return s.resolveActorJWT(r.Context(), tok)
			}
			return nil, err
		}
		email, _ := claims["email"].(string)
		iss, _ := claims["iss"].(string)
		iss = strings.TrimSpace(iss)
		sub, _ := claims["sub"].(string)
		sub = strings.TrimSpace(sub)
		clientID, _ := claims["client_id"].(string)
		if clientID == "" {
			clientID, _ = claims["clientId"].(string)
		}
		preferredUsername, _ := claims["preferred_username"].(string)
		roles, hasRolesClaim := auth.ExtractAllRolesWithPresence(s.cfg.OIDCRolesClaim, claims)
		teams, hasGroupsClaim := auth.ExtractGroups(s.cfg.OIDCGroupsClaim, claims)
		orgID := s.defaultOrgID(r.Context())

		// Detect Keycloak client_credentials workload tokens (service accounts without human email).
		if email == "" && (clientID != "" || strings.HasPrefix(preferredUsername, "service-account-")) {
			return &CallerIdentity{
				OrgID: orgID,
				Role:  "bot",
				Teams: teams,
				Roles: roles,
				IsBot: true,
			}, nil
		}

		role := "member"
		if auth.ExtractRole(s.cfg.OIDCRolesClaim, s.cfg.OIDCAdminRole, claims) == "admin" {
			role = "admin"
		}
		// Resolve direct OIDC human callers strictly by bound (oidc_issuer, oidc_subject).
		// Never fall back to email matching so a recreated/unverified IdP account with a
		// new subject cannot inherit another user's UserID or personal credentials.
		if iss == "" || sub == "" {
			return nil, errors.New("oidc token missing issuer or subject")
		}
		var userID, boundOrgID string
		var active bool
		if err := s.store.Pool().QueryRow(r.Context(), `
			SELECT id::text, org_id::text, active FROM users
			WHERE oidc_issuer = $1 AND oidc_subject = $2
			LIMIT 1
		`, iss, sub).Scan(&userID, &boundOrgID, &active); err != nil {
			return nil, errors.New("oidc identity is not bound to a guild user")
		}
		if !active {
			return nil, errAccountDeactivated
		}
		orgID = boundOrgID
		// Only fall back to stored DB memberships/roles when the verified OIDC token
		// omitted the corresponding claim; an explicitly empty claim (e.g. "roles": []
		// or "groups": []) is authoritative and must not restore revoked access.
		if !hasGroupsClaim && userID != "" && orgID != "" {
			teams, _ = s.store.MemberTeams(r.Context(), orgID, userID)
		}
		if !hasRolesClaim && userID != "" && orgID != "" {
			roles, _ = s.store.MemberOIDCRoles(r.Context(), orgID, userID)
		}
		return &CallerIdentity{
			OrgID:  orgID,
			UserID: userID,
			Email:  email,
			Role:   role,
			Teams:  teams,
			Roles:  roles,
			IsBot:  false,
		}, nil
	}

	return nil, http.ErrNoCookie
}

func (s *Server) isActorJWTIssuer(rawToken string) bool {
	if s.actorVerifier == nil {
		return false
	}
	wantIss := s.actorVerifier.Issuer()
	if wantIss == "" {
		return false
	}
	return peekJWTIssuer(rawToken) == wantIss
}

func (s *Server) resolveActorJWT(ctx context.Context, rawToken string) (*CallerIdentity, error) {
	claims, err := s.actorVerifier.VerifyActorJWT(ctx, rawToken, s.cfg.ActorJWTAudience)
	if err != nil {
		return nil, err
	}
	return s.store.ResolveActorBinding(ctx, claims.ActorUID)
}

var (
	errUnauthorizedAPIKey         = errors.New("invalid or revoked api key")
	errUnauthorizedMCPServerToken = errors.New("invalid or revoked oauth access token")
	errAccountDeactivated         = errors.New("account deactivated")
)

func (s *Server) resolveOAuthAccessToken(ctx context.Context, rawToken string) (*CallerIdentity, error) {
	hash := crypto.SHA256HexString(rawToken)
	var orgID, userID, role, email string
	var roles []string
	var active bool
	var tokenGeneration, userGeneration int64
	err := s.store.Pool().QueryRow(ctx, `
		SELECT t.org_id::text, t.user_id::text, COALESCE(u.role, 'member'), COALESCE(u.email, ''),
		       COALESCE(u.oidc_roles, '{}'), COALESCE(u.active, false),
		       t.auth_generation, COALESCE(u.auth_generation, 0)
		FROM oauth_mcp_tokens t
		JOIN users u ON u.id = t.user_id AND u.org_id = t.org_id
		WHERE t.token_hash = $1
		  AND t.kind = 'access'
		  AND t.revoked_at IS NULL
		  AND t.expires_at > now()
		LIMIT 1
	`, hash).Scan(&orgID, &userID, &role, &email, &roles, &active, &tokenGeneration, &userGeneration)
	if err != nil {
		return nil, errUnauthorizedMCPServerToken
	}
	if !active {
		return nil, errAccountDeactivated
	}
	if tokenGeneration != userGeneration {
		return nil, errUnauthorizedMCPServerToken
	}
	// Best-effort activity timestamp; token use must not fail when the update fails.
	_, _ = s.store.Pool().Exec(ctx, `UPDATE oauth_mcp_tokens SET last_used_at = now() WHERE token_hash = $1`, hash)
	var teams []string
	if userID != "" {
		teams, _ = s.store.MemberTeams(ctx, orgID, userID)
	}
	return &CallerIdentity{
		OrgID:   orgID,
		UserID:  userID,
		Email:   email,
		Role:    role,
		Teams:   teams,
		Roles:   roles,
		IsBot:   false,
		MCPOnly: true,
	}, nil
}

func isGatewayAPIKeyPrefix(tok string) bool {
	return strings.HasPrefix(tok, "gk_") ||
		strings.HasPrefix(tok, "guild_") ||
		strings.HasPrefix(tok, "gw_") ||
		strings.HasPrefix(tok, "gld_")
}

func (s *Server) resolveAPIKey(ctx context.Context, rawKey string) (*CallerIdentity, error) {
	hash := crypto.SHA256HexString(rawKey)
	var orgID string
	var userID *string
	var role string
	var email string
	var roles []string
	var creatorActive bool
	var ownerActive bool
	err := s.store.Pool().QueryRow(ctx, `
		SELECT k.org_id::text, k.user_id::text, COALESCE(u.role, 'bot'), COALESCE(u.email, ''), COALESCE(u.oidc_roles, '{}'),
		       creator.active, COALESCE(u.active, true)
		FROM api_keys k
		JOIN users creator ON creator.id = k.created_by
		LEFT JOIN users u ON u.id = k.user_id
		WHERE k.key_hash = $1
		  AND k.revoked_at IS NULL
		  AND k.auth_generation = creator.auth_generation
		LIMIT 1
	`, hash).Scan(&orgID, &userID, &role, &email, &roles, &creatorActive, &ownerActive)
	if err != nil {
		return nil, errUnauthorizedAPIKey
	}
	if !creatorActive || !ownerActive {
		return nil, errAccountDeactivated
	}
	uid := ""
	if userID != nil {
		uid = *userID
	}
	var teams []string
	if uid != "" {
		teams, _ = s.store.MemberTeams(ctx, orgID, uid)
	}
	return &CallerIdentity{
		OrgID:  orgID,
		UserID: uid,
		Email:  email,
		Role:   role,
		Teams:  teams,
		Roles:  roles,
		IsBot:  uid == "",
	}, nil
}

func (s *Server) defaultOrgID(ctx context.Context) string {
	if s.cfg.DefaultOrgID != "" {
		return s.cfg.DefaultOrgID
	}
	var id string
	_ = s.store.Pool().QueryRow(ctx, `SELECT id::text FROM orgs ORDER BY created_at ASC LIMIT 1`).Scan(&id)
	return id
}

func (s *Server) withCaller(next func(http.ResponseWriter, *http.Request, *CallerIdentity)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, err := s.resolveCaller(r)
		if err != nil || caller == nil || caller.OrgID == "" {
			if errors.Is(err, errAccountDeactivated) {
				writeJSONError(w, http.StatusForbidden, "account_deactivated", "account deactivated")
				return
			}
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if caller.MCPOnly {
			writeJSONError(w, http.StatusUnauthorized, "invalid_token", "OAuth token is valid only for the MCP endpoint")
			return
		}
		next(w, r, caller)
	}
}

func (s *Server) withExternalMCPCaller(next func(http.ResponseWriter, *http.Request, *CallerIdentity)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, err := s.resolveCaller(r)
		if err != nil || caller == nil || caller.OrgID == "" {
			if errors.Is(err, errAccountDeactivated) {
				writeJSONError(w, http.StatusForbidden, "account_deactivated", "account deactivated")
				return
			}
			origin := strings.TrimRight(strings.TrimSpace(s.cfg.PublicOrigin), "/")
			challenge := `Bearer scope="guild"`
			if origin != "" {
				challenge = fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="guild"`, origin)
			}
			w.Header().Set("WWW-Authenticate", challenge)
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		next(w, r, caller)
	}
}

func (s *Server) withAdmin(next func(http.ResponseWriter, *http.Request, *CallerIdentity)) http.HandlerFunc {
	return s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		if c.Role != "admin" {
			writeJSONError(w, http.StatusForbidden, "forbidden", "admin access required")
			return
		}
		next(w, r, c)
	})
}

func (s *Server) withInternal(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.validInternalKey(r) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "internal gateway key required")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleActorMCP(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ActorResolver != nil {
		_, tok, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		caller, err := s.cfg.ActorResolver(r.Context(), tok)
		if err != nil || caller == nil || caller.OrgID == "" {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid actor token")
			return
		}
		s.mcp.ServeMCP(w, r, caller, "", "actor_mcp")
		return
	}
	// Verified actor headers proxied from AgentGateway's actor-mcp listener after actor-identity-resolver extAuth.
	// NEVER trust X-Verified-* headers unless X-Guild-Gateway-Key is valid.
	if strings.TrimSpace(r.Header.Get("X-Verified-Principal-Kind")) != "" {
		if !s.validInternalKey(r) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "internal gateway key required")
			return
		}
		if r.Header.Get("X-Guild-User-ID") == "" && r.Header.Get("X-Guild-Org-ID") == "" {
			caller, err := s.resolveVerifiedActor(r)
			if err != nil || caller == nil || caller.OrgID == "" {
				if errors.Is(err, errAccountDeactivated) {
					writeJSONError(w, http.StatusForbidden, "account_deactivated", "account deactivated")
					return
				}
				writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid actor credentials")
				return
			}
			s.mcp.ServeMCP(w, r, caller, "", "actor_mcp")
			return
		}
	}
	// Fallback when proxied through an internal verified gateway hop.
	caller, err := s.resolveCaller(r)
	if err != nil || caller == nil || caller.OrgID == "" {
		if errors.Is(err, errAccountDeactivated) {
			writeJSONError(w, http.StatusForbidden, "account_deactivated", "account deactivated")
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid actor credentials")
		return
	}
	if caller.MCPOnly {
		writeJSONError(w, http.StatusUnauthorized, "invalid_token", "OAuth token is valid only for the MCP endpoint")
		return
	}
	s.mcp.ServeMCP(w, r, caller, "", "actor_mcp")
}

func (s *Server) resolveVerifiedActor(r *http.Request) (*CallerIdentity, error) {
	kind := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Verified-Principal-Kind")))
	sub := strings.TrimSpace(r.Header.Get("X-Verified-Subject"))
	email := strings.TrimSpace(r.Header.Get("X-Verified-Email"))
	if email == "" {
		email = strings.TrimSpace(r.Header.Get("X-Verified-Workspace-Account"))
	}
	headerRoles := parseCommaHeader(r.Header.Get("X-Verified-Roles"))
	headerTeams := parseCommaHeader(r.Header.Get("X-Verified-Teams"))
	orgID := s.defaultOrgID(r.Context())

	if kind == "human" && (sub != "" || email != "") {
		var userID, dbOrgID, dbRole, dbEmail string
		var dbRoles []string
		var active bool
		err := s.store.Pool().QueryRow(r.Context(), `
			SELECT id::text, org_id::text, COALESCE(role, ''), COALESCE(email, ''), COALESCE(oidc_roles, '{}'), active
			FROM users
			WHERE ($1 <> '' AND oidc_subject = $1) OR ($2 <> '' AND lower(email) = lower($2))
			LIMIT 1
		`, sub, email).Scan(&userID, &dbOrgID, &dbRole, &dbEmail, &dbRoles, &active)
		if err == nil {
			if !active {
				return nil, errAccountDeactivated
			}
			if dbOrgID != "" {
				orgID = dbOrgID
			}
			if dbEmail != "" {
				email = dbEmail
			}
		}
		roles := mergeUniqueStrings(headerRoles, dbRoles)
		adminRole := s.cfg.OIDCAdminRole
		if adminRole == "" {
			adminRole = "guild-admin"
		}
		role := "member"
		if dbRole == "admin" {
			role = "admin"
		} else {
			for _, rl := range roles {
				if rl == adminRole {
					role = "admin"
					break
				}
			}
		}
		var dbTeams []string
		if userID != "" && orgID != "" {
			dbTeams, _ = s.store.MemberTeams(r.Context(), orgID, userID)
		}
		teams := mergeUniqueStrings(headerTeams, dbTeams)
		return &CallerIdentity{
			OrgID:  orgID,
			UserID: userID,
			Email:  email,
			Role:   role,
			Teams:  teams,
			Roles:  roles,
			IsBot:  false,
		}, nil
	}

	return &CallerIdentity{
		OrgID: orgID,
		Role:  "bot",
		Teams: headerTeams,
		Roles: headerRoles,
		IsBot: true,
	}, nil
}

func parseCommaHeader(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	return mergeUniqueStrings(strings.Split(raw, ","))
}

func mergeUniqueStrings(lists ...[]string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, list := range lists {
		for _, item := range list {
			v := strings.TrimSpace(item)
			if v == "" {
				continue
			}
			if _, ok := seen[v]; ok {
				continue
			}
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// --- Member Connections handlers ---

func (s *Server) handleListConnections(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	if c.UserID == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "member identity required")
		return
	}
	sum, err := s.store.BuildMemberConnectionsSummaryForCaller(r.Context(), c)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleGetConnectionDetail(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	if c.UserID == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "member identity required")
		return
	}
	detail, err := s.store.BuildMemberConnectionDetailForCaller(r.Context(), c, r.PathValue("slug"), r.URL.Query().Get("scope"))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if detail == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "connection not found")
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleStartOAuth(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	if c.UserID == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "member identity required")
		return
	}
	var body struct {
		ReturnTo string `json:"return_to"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body)
	}
	origin := r.Header.Get("X-Guild-Public-Origin")
	if origin == "" {
		scheme := "https"
		if r.TLS == nil && r.Header.Get("X-Forwarded-Proto") != "https" {
			scheme = "http"
		}
		origin = scheme + "://" + r.Host
	}
	authURL, browserNonce, err := s.oauth.StartOAuth(r.Context(), c.OrgID, c.UserID, r.PathValue("slug"), origin, body.ReturnTo)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "oauth_start_failed", err.Error())
		return
	}
	userCode, userCodeHash, err := newOAuthUserCode()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "oauth_start_failed", err.Error())
		return
	}
	browserStartURL, err := s.oauth.BrowserStartURL(origin, authURL, browserNonce, userCodeHash, r.PathValue("slug"), c.Email)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "oauth_start_failed", err.Error())
		return
	}
	s.setOAuthBrowserNonceCookie(w, r, browserNonce, origin)
	writeJSON(w, http.StatusOK, map[string]any{
		"authorize_url":     authURL,
		"browser_start_url": browserStartURL,
		"user_code":         userCode,
	})
}

func (s *Server) setOAuthBrowserNonceCookie(w http.ResponseWriter, r *http.Request, nonce, origin string) {
	http.SetCookie(w, &http.Cookie{
		Name:     OAuthBrowserNonceCookieName(nonce),
		Value:    nonce,
		Path:     oauthCallbackPath,
		MaxAge:   int(oauthStateTTL.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureOAuthCookie(r, origin, s.cfg.PublicOrigin),
	})
}

func (s *Server) clearOAuthBrowserNonceCookie(w http.ResponseWriter, r *http.Request, cookieName string) {
	if cookieName == "" {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     oauthCallbackPath,
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isSecureOAuthCookie(r, r.Header.Get("X-Guild-Public-Origin"), s.cfg.PublicOrigin),
	})
}

func (s *Server) renderOAuthBrowserStartPage(w http.ResponseWriter, token string, st *browserStartState, errMsg string, status int) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	scriptNonce := randomURLToken(16)
	policy := "default-src 'none'; style-src 'unsafe-inline'; script-src 'nonce-" + scriptNonce + "'; connect-src 'self'; form-action 'self'"
	if u, err := url.Parse(st.AuthorizeURL); err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
		policy += " " + u.Scheme + "://" + u.Host
	}
	w.Header().Set("Content-Security-Policy", policy)
	w.WriteHeader(status)
	integration := "this connection"
	if st.IntegrationName != "" {
		integration = "<strong>" + html.EscapeString(st.IntegrationName) + "</strong>"
	}
	slugJSON, _ := json.Marshal(st.IntegrationName)
	errHTML := ""
	if errMsg != "" {
		errHTML = `<p role="alert" style="color:#b91c1c">` + html.EscapeString(errMsg) + `</p>`
	}
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Connect in Guild</title></head>
<body style="font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;line-height:1.5">
<h1>Connect %s</h1>
%s
<p id="status" role="status">Connecting %s with your Guild account...</p>
<script nonce="%s">
(function () {
  var slug = %s;
  var nonceKey = 'guild.oidc.nonce';
  var tokenKey = 'guild_token';
  var statusEl = document.getElementById('status');
  function show(text) {
    if (!statusEl) return;
    statusEl.textContent = text;
    statusEl.hidden = false;
  }
  function readToken() {
    try { return localStorage.getItem(tokenKey) || ''; } catch (e) { return ''; }
  }
  function writeToken(t) {
    try { localStorage.setItem(tokenKey, t); } catch (e) {}
  }
  function removeToken() {
    try { localStorage.removeItem(tokenKey); } catch (e) {}
  }
  function adoptFragment() {
    if (!location.hash || location.hash.length < 2) return;
    var p = new URLSearchParams(location.hash.slice(1));
    var t = p.get('oidc_token') || '';
    var n = p.get('nonce') || '';
    var expected = '';
    try {
      expected = sessionStorage.getItem(nonceKey) || '';
      sessionStorage.removeItem(nonceKey);
    } catch (e) {}
    if (t && n && expected && n === expected) writeToken(t);
    history.replaceState(null, '', location.pathname + location.search);
  }
  async function beginLogin() {
    var bytes = new Uint8Array(32);
    crypto.getRandomValues(bytes);
    var nonce = Array.from(bytes, function (b) { return b.toString(16).padStart(2, '0'); }).join('');
    try { sessionStorage.setItem(nonceKey, nonce); } catch (e) {}
    var loginUrl = '/api/v1/auth/oidc/login';
    var org = '';
    try {
      var st = await fetch('/api/v1/auth/oidc/status');
      if (st.ok) { var sj = await st.json(); org = sj.org_id || ''; }
      var pr = await fetch('/api/v1/auth/providers');
      if (pr.ok) {
        var pj = await pr.json();
        var ps = Array.isArray(pj.providers) ? pj.providers : [];
        var p = ps.find(function (x) { return x && x.is_default; }) || ps[0];
        if (p && p.login_url) loginUrl = p.login_url;
      }
    } catch (e) {}
    var u = new URL(loginUrl, location.origin);
    if (org) u.searchParams.set('org_id', org);
    u.searchParams.set('nonce', nonce);
    u.searchParams.set('return_to', location.pathname + location.search);
    location.replace(u.toString());
  }
  async function connect() {
    var tok = readToken();
    if (!tok) { await beginLogin(); return; }
    var res;
    try {
      res = await fetch('/api/v1/connections/' + encodeURIComponent(slug) + '/oauth/start', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json', 'Authorization': 'Bearer ' + tok },
        body: JSON.stringify({ return_to: '/connections' })
      });
    } catch (e) {
      show('Cannot reach Guild. Check your connection and try again.');
      return;
    }
    if (res.status === 401 || res.status === 403) {
      removeToken();
      await beginLogin();
      return;
    }
    if (!res.ok) {
      var msg = 'Could not start the connection.';
      try { var ej = await res.json(); if (ej && ej.error && ej.error.message) msg = ej.error.message; } catch (e) {}
      show(msg);
      return;
    }
    var data;
    try { data = await res.json(); } catch (e) { show('Guild sent an invalid response.'); return; }
    if (!data || !data.authorize_url) { show('Guild did not return an authorization URL.'); return; }
    location.replace(data.authorize_url);
  }
  try { adoptFragment(); } catch (e) {}
  connect();
})();
</script>
</body>
</html>`, integration, errHTML, integration, scriptNonce, string(slugJSON))
}

func sanitizeOAuthReturnTo(returnTo string) string {
	returnTo = strings.TrimSpace(returnTo)
	if returnTo == "" || !strings.HasPrefix(returnTo, "/") || (len(returnTo) > 1 && (returnTo[1] == '/' || returnTo[1] == '\\')) {
		return "/connections"
	}
	return returnTo
}

func (s *Server) renderOAuthCallbackPage(w http.ResponseWriter, returnTo, slug, errMsg string, status int) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	scriptNonce := randomURLToken(16)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src 'nonce-"+scriptNonce+"'")
	w.WriteHeader(status)

	safeReturnTo := html.EscapeString(sanitizeOAuthReturnTo(returnTo))
	if errMsg != "" {
		heading := "Connection failed"
		if slug != "" {
			heading = "Could not connect " + html.EscapeString(slug)
		}
		_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Connection failed — Guild</title></head>
<body style="font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;line-height:1.5">
<h1>%s</h1>
<p role="alert" style="color:#b91c1c">%s</p>
<p>Return to Guild and try connecting again.</p>
<p style="display:flex;gap:0.75rem;align-items:center;margin-top:1.5rem">
<button id="close-tab" type="button" style="padding:0.5rem 1rem;border:1px solid #d4d4d8;border-radius:0.375rem;background:#fff;cursor:pointer;font:inherit">Close tab</button>
<a href="%s" style="color:inherit">Open Guild</a>
</p>
<script nonce="%s">
(function () {
  var btn = document.getElementById('close-tab');
  if (btn) btn.addEventListener('click', function () { window.close(); });
})();
</script>
</body>
</html>`, heading, html.EscapeString(errMsg), safeReturnTo, scriptNonce)
		return
	}

	heading := "Connection complete"
	if slug != "" {
		heading = "Connected " + html.EscapeString(slug)
	}
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Connected — Guild</title></head>
<body style="font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;line-height:1.5">
<h1>%s</h1>
<p role="status">Your connection is active in Guild. You can close this tab.</p>
<p style="display:flex;gap:0.75rem;align-items:center;margin-top:1.5rem">
<button id="close-tab" type="button" style="padding:0.5rem 1rem;border:1px solid #d4d4d8;border-radius:0.375rem;background:#fff;cursor:pointer;font:inherit">Close tab</button>
<a href="%s" style="color:inherit">Open Guild</a>
</p>
<script nonce="%s">
(function () {
  var btn = document.getElementById('close-tab');
  if (btn) btn.addEventListener('click', function () { window.close(); });
  try { window.close(); } catch (e) {}
})();
</script>
</body>
</html>`, heading, safeReturnTo, scriptNonce)
}

func (s *Server) handleOAuthBrowserStartPage(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	st, err := s.oauth.decryptBrowserStart(token)
	if err != nil {
		s.renderOAuthCallbackPage(w, "/connections", "", "invalid_or_expired_start", http.StatusBadRequest)
		return
	}
	s.renderOAuthBrowserStartPage(w, token, st, "", http.StatusOK)
}

func (s *Server) handleOAuthBrowserStartConfirm(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("Invalid request."))
		return
	}
	token := r.FormValue("token")
	st, err := s.oauth.decryptBrowserStart(token)
	if err != nil {
		s.renderOAuthCallbackPage(w, "/connections", "", "invalid_or_expired_start", http.StatusBadRequest)
		return
	}
	code := r.FormValue("code")
	if subtle.ConstantTimeCompare([]byte(hashOAuthNonce(normalizeOAuthUserCode(code))), []byte(st.UserCodeHash)) != 1 {
		s.renderOAuthBrowserStartPage(w, token, st, "The code does not match the code shown in Guild.", http.StatusBadRequest)
		return
	}
	s.setOAuthBrowserNonceCookie(w, r, st.BrowserNonce, r.Header.Get("X-Guild-Public-Origin"))
	http.Redirect(w, r, st.AuthorizeURL, http.StatusFound)
}

func isSecureOAuthCookie(r *http.Request, origin, publicOrigin string) bool {
	if r != nil && (r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")) {
		return true
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(origin)), "https://") {
		return true
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(publicOrigin)), "https://")
}

func (s *Server) handleSaveMemberToken(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	if c.UserID == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "member identity required")
		return
	}
	var body struct {
		Token        string            `json:"token"`
		Headers      map[string]string `json:"headers"`
		AccountLabel string            `json:"account_label"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	slug := r.PathValue("slug")
	var it *IntegrationRow
	if loaded, ierr := s.store.CachedIntegration(r.Context(), c.OrgID, slug); ierr == nil && loaded != nil {
		it = loaded
		if !integrationAllowsMemberAuth(it) {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "This integration only supports shared organization connections")
			return
		}
	}
	headers := body.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	if tok := strings.TrimSpace(body.Token); tok != "" {
		hdrName := "Authorization"
		hdrPrefix := "Bearer "
		if it != nil {
			if customHdr := strings.TrimSpace(it.MemberAuth.TokenHeader); customHdr != "" {
				hdrName = customHdr
				if strings.EqualFold(hdrName, "Authorization") {
					hdrPrefix = "Bearer "
				} else {
					hdrPrefix = ""
				}
			}
			if it.MemberAuth.TokenPrefix != nil {
				hdrPrefix = *it.MemberAuth.TokenPrefix
			}
		}
		if headers[hdrName] == "" {
			headers[hdrName] = hdrPrefix + tok
		}
	}
	if len(headers) == 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "token or headers required")
		return
	}
	if err := s.store.UpsertMemberConnection(r.Context(), c.OrgID, c.UserID, slug, "connected", body.AccountLabel, "", nil, headers); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	if it != nil && it.MemberAuth.Enabled {
		probeCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		_, _ = s.mcp.ProbeMemberConnection(probeCtx, it, c)
		cancel()
	}
	writeJSON(w, http.StatusOK, map[string]any{"connected": true})
}

func (s *Server) handleDisconnect(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	if c.UserID == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "member identity required")
		return
	}
	if err := s.store.DeleteMemberConnection(r.Context(), c.OrgID, c.UserID, r.PathValue("slug")); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"disconnected": true})
}

func classifyOAuthCallbackError(oauthErr string, err error) string {
	if oauthErr != "" {
		return "provider_error"
	}
	if err == nil {
		return "ok"
	}
	msg := err.Error()
	switch {
	case msg == "session_mismatch":
		return "session_mismatch"
	case strings.Contains(msg, "expired"):
		return "expired_state"
	case strings.Contains(msg, "state"):
		return "invalid_state"
	case strings.Contains(msg, "token"):
		return "token_exchange_failed"
	default:
		return "callback_failed"
	}
}

func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	oauthErr := r.URL.Query().Get("error")
	flowCookieName := s.oauth.CallbackNonceCookieName(state)
	var browserNonce string
	hasFlowCookie := false
	usedBaseCookie := false
	if flowCookieName != "" {
		if c, err := r.Cookie(flowCookieName); err == nil && c != nil {
			browserNonce = c.Value
			hasFlowCookie = true
		}
	}
	if browserNonce == "" {
		if c, err := r.Cookie(OAuthBrowserNonceCookie); err == nil && c != nil {
			browserNonce = c.Value
			usedBaseCookie = true
		}
	}
	if browserNonce == "" {
		browserNonce = strings.TrimSpace(r.Header.Get("X-Guild-OAuth-Nonce"))
	}
	// Clear only this flow's single-use browser binding cookie so concurrent OAuth tabs stay intact.
	if hasFlowCookie {
		s.clearOAuthBrowserNonceCookie(w, r, flowCookieName)
	}
	returnTo, slug, orgID, userID, err := s.oauth.CompleteOAuth(r.Context(), state, code, oauthErr, browserNonce)
	if usedBaseCookie && err == nil {
		s.clearOAuthBrowserNonceCookie(w, r, OAuthBrowserNonceCookie)
	}
	if returnTo == "" {
		returnTo = "/connections"
	}
	if err != nil {
		slog.Warn("oauth callback failed", "reason", classifyOAuthCallbackError(oauthErr, err))
		s.renderOAuthCallbackPage(w, returnTo, slug, err.Error(), http.StatusBadRequest)
		return
	}
	if orgID != "" && userID != "" && slug != "" {
		if it, ierr := s.store.CachedIntegration(r.Context(), orgID, slug); ierr == nil && it != nil && it.MemberAuth.Enabled {
			probeCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			_, _ = s.mcp.ProbeMemberConnection(probeCtx, it, &CallerIdentity{OrgID: orgID, UserID: userID})
			cancel()
		}
	}
	s.renderOAuthCallbackPage(w, returnTo, slug, "", http.StatusOK)
}

// --- Admin Control Center handlers ---

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request, _ *CallerIdentity) {
	entries := ListCatalog(r.URL.Query().Get("q"), r.URL.Query().Get("category"))
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries})
}

func (s *Server) handleListIntegrations(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	rows, err := s.store.ListIntegrations(r.Context(), c.OrgID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"integrations": rows})
}

func (s *Server) handleUpsertIntegration(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	slug := r.PathValue("slug")
	var body struct {
		Kind              string                        `json:"kind"`
		Label             string                        `json:"label"`
		Mode              string                        `json:"mode"`
		URL               string                        `json:"url"`
		Enabled           bool                          `json:"enabled"`
		Config            map[string]any                `json:"config"`
		OAuthConfig       OAuthClientConfig             `json:"oauth_config"`
		ToolCuration      map[string]ToolCuration       `json:"tool_curation"`
		Secrets           map[string]string             `json:"secrets"`
		MemberAuth        *MemberAuthInput              `json:"member_auth"`
		SharedConnections []UpsertSharedConnectionInput `json:"shared_connections"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	row, err := s.store.UpsertIntegration(r.Context(), UpsertIntegrationInput{
		OrgID:             c.OrgID,
		Name:              slug,
		Kind:              body.Kind,
		Label:             body.Label,
		Mode:              body.Mode,
		URL:               body.URL,
		Enabled:           body.Enabled,
		Config:            body.Config,
		OAuthConfig:       body.OAuthConfig,
		ToolCuration:      body.ToolCuration,
		Secrets:           body.Secrets,
		MemberAuth:        body.MemberAuth,
		SharedConnections: body.SharedConnections,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if s.autoSyncEnabled.Load() && row != nil && row.Enabled {
		s.mcp.TriggerBackgroundSync(row.OrgID, row.Name, "", c)
	}
	writeJSON(w, http.StatusOK, map[string]any{"integration": row})
}

func (s *Server) handleDeleteIntegration(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	if err := s.store.DeleteIntegration(r.Context(), c.OrgID, r.PathValue("slug")); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleUpsertSharedConnection(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	slug := r.PathValue("slug")
	connName := r.PathValue("conn")
	var body UpsertSharedConnectionInput
	if err := json.NewDecoder(io.LimitReader(r.Body, 512<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	body.Name = connName
	conn, it, err := s.store.UpsertSharedConnection(r.Context(), c.OrgID, slug, body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if s.autoSyncEnabled.Load() && it != nil && it.Enabled && conn != nil && conn.Enabled {
		s.mcp.TriggerBackgroundSync(it.OrgID, it.Name, conn.Name, c)
	}
	writeJSON(w, http.StatusOK, map[string]any{"connection": conn, "integration": it})
}

func (s *Server) handleDeleteSharedConnection(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	slug := r.PathValue("slug")
	connName := r.PathValue("conn")
	it, err := s.store.DeleteSharedConnection(r.Context(), c.OrgID, slug, connName)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "integration": it})
}

func (s *Server) handleReorderSharedConnections(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	slug := r.PathValue("slug")
	var body struct {
		Order []string `json:"order"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	it, err := s.store.ReorderSharedConnections(r.Context(), c.OrgID, slug, body.Order)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	var conns []SharedConnectionRow
	if it != nil {
		conns = it.SharedConnections
	}
	writeJSON(w, http.StatusOK, map[string]any{"integration": it, "shared_connections": conns})
}

func (s *Server) handleProbeIntegration(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	var body struct {
		Connection     string `json:"connection"`
		IfStaleSeconds int    `json:"if_stale_seconds"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body)
	}
	if body.IfStaleSeconds > 0 {
		res, err := s.mcp.ProbeIntegrationIfStale(
			r.Context(),
			c.OrgID,
			r.PathValue("slug"),
			body.Connection,
			time.Duration(body.IfStaleSeconds)*time.Second,
			c,
		)
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "probe_failed", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                true,
			"fresh":             res.Fresh,
			"skipped":           res.Skipped,
			"reason":            res.Reason,
			"tools":             res.Tools,
			"probed_connection": res.ProbedConnection,
		})
		return
	}
	tools, probedConn, err := s.mcp.ProbeIntegration(r.Context(), c.OrgID, r.PathValue("slug"), body.Connection, c)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "probe_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tools": tools, "probed_connection": probedConn})
}

func (s *Server) handleAccessTest(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	slug := r.PathValue("slug")
	userID := strings.TrimSpace(r.URL.Query().Get("user_id"))
	team := strings.TrimSpace(r.URL.Query().Get("team"))

	if userID != "" {
		res, err := s.store.EvaluateAccessTestUser(r.Context(), c.OrgID, slug, userID)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	if team != "" {
		res, err := s.store.EvaluateAccessTestTeam(r.Context(), c.OrgID, slug, team)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	dir, err := s.store.ListAccessTestDirectory(r.Context(), c.OrgID, slug)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, dir)
}

func (s *Server) handleGetTeamOnboarding(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	team := r.PathValue("team")
	res, err := s.store.GetTeamOnboarding(r.Context(), c.OrgID, team)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSetTeamOnboarding(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	team := r.PathValue("team")
	var body struct {
		Integrations []string `json:"integrations"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	res, err := s.store.SetTeamOnboarding(r.Context(), c.OrgID, team, body.Integrations)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleIntegrationAudit(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.store.ListAudit(r.Context(), c.OrgID, r.PathValue("slug"), limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.store.ListAudit(r.Context(), c.OrgID, r.URL.Query().Get("integration"), limit)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

func (s *Server) handleAccessMatrix(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	entries, err := s.store.ComputeAccessMatrix(r.Context(), c.OrgID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": entries})
}

func (s *Server) handleUsageSummary(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	res, err := s.store.GetUsageSummary(r.Context(), c.OrgID, days)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleIntegrationUsage(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	res, err := s.store.GetIntegrationUsage(r.Context(), c.OrgID, r.PathValue("slug"), days)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleIntegrationAdoption(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	activeDays, _ := strconv.Atoi(r.URL.Query().Get("active_days"))
	res, err := s.store.GetIntegrationAdoption(r.Context(), c.OrgID, r.PathValue("slug"), activeDays)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleOrgCompliance(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	activeDays, _ := strconv.Atoi(r.URL.Query().Get("active_days"))
	res, err := s.store.GetOrgCompliance(r.Context(), c.OrgID, activeDays)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// --- Admin Hosted LLM Gateway handlers ---

func (s *Server) handleListProviders(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	rows, err := s.store.ListProviders(r.Context(), c.OrgID)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": rows})
}

func (s *Server) handleUpsertProvider(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	var body struct {
		Protocol string `json:"protocol"`
		BaseURL  string `json:"base_url"`
		APIKey   string `json:"api_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	row, err := s.store.UpsertProvider(r.Context(), c.OrgID, r.PathValue("provider"), body.Protocol, body.BaseURL, body.APIKey)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": row})
}

func (s *Server) handleDeleteProvider(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	if err := s.store.DeleteProvider(r.Context(), c.OrgID, r.PathValue("provider")); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

func (s *Server) handleListRoutes(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	rows, err := s.store.ListModelRoutes(r.Context(), c.OrgID, false)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"routes": rows})
}

func (s *Server) handleUpsertRoute(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	var body LLMModelRouteRow
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	pathModel := strings.TrimSpace(r.PathValue("model"))
	body.OrgID = c.OrgID
	if strings.TrimSpace(body.Model) == "" {
		body.Model = pathModel
	} else if strings.TrimSpace(body.OriginalModel) == "" && strings.TrimSpace(body.Model) != pathModel {
		body.OriginalModel = pathModel
	}
	row, err := s.store.UpsertModelRoute(r.Context(), body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"route": row})
}

func (s *Server) handleDeleteRoute(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	if err := s.store.DeleteModelRoute(r.Context(), c.OrgID, r.PathValue("model")); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true})
}

// --- Internal Safe App Tool & Team Simulation handlers ---

func (s *Server) handleAppToolCheck(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OrgID       string   `json:"org_id"`
		UserID      string   `json:"user_id"`
		Email       string   `json:"email"`
		Role        string   `json:"role"`
		Teams       []string `json:"teams"`
		Roles       []string `json:"roles"`
		Integration string   `json:"integration"`
		Tool        string   `json:"tool"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	if body.UserID != "" {
		deactivated, err := s.store.IsUserDeactivated(r.Context(), body.OrgID, body.UserID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		if deactivated {
			writeJSONError(w, http.StatusForbidden, "account_deactivated", "account deactivated")
			return
		}
	}
	if body.Teams == nil && body.UserID != "" && body.OrgID != "" {
		body.Teams, _ = s.store.MemberTeams(r.Context(), body.OrgID, body.UserID)
	}
	if body.Roles == nil && body.UserID != "" && body.OrgID != "" {
		body.Roles, _ = s.store.MemberOIDCRoles(r.Context(), body.OrgID, body.UserID)
	}
	res, err := s.mcp.CheckAppTool(r.Context(), &CallerIdentity{
		OrgID: body.OrgID, UserID: body.UserID, Email: body.Email, Role: body.Role, Teams: body.Teams, Roles: body.Roles,
	}, body.Integration, body.Tool)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleAppToolCall(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OrgID       string         `json:"org_id"`
		UserID      string         `json:"user_id"`
		Email       string         `json:"email"`
		Role        string         `json:"role"`
		Teams       []string       `json:"teams"`
		Roles       []string       `json:"roles"`
		Integration string         `json:"integration"`
		Tool        string         `json:"tool"`
		Args        map[string]any `json:"args"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	if body.UserID != "" {
		deactivated, err := s.store.IsUserDeactivated(r.Context(), body.OrgID, body.UserID)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
			return
		}
		if deactivated {
			writeJSONError(w, http.StatusForbidden, "account_deactivated", "account deactivated")
			return
		}
	}
	if body.Teams == nil && body.UserID != "" && body.OrgID != "" {
		body.Teams, _ = s.store.MemberTeams(r.Context(), body.OrgID, body.UserID)
	}
	if body.Roles == nil && body.UserID != "" && body.OrgID != "" {
		body.Roles, _ = s.store.MemberOIDCRoles(r.Context(), body.OrgID, body.UserID)
	}
	ok, content, errMsg := s.mcp.InvokeAppTool(r.Context(), &CallerIdentity{
		OrgID: body.OrgID, UserID: body.UserID, Email: body.Email, Role: body.Role, Teams: body.Teams, Roles: body.Roles,
	}, body.Integration, body.Tool, body.Args)
	writeJSON(w, http.StatusOK, map[string]any{"ok": ok, "content": content, "error": errMsg})
}

func (s *Server) handleAppTeamSimulate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		OrgID        string               `json:"org_id"`
		Requirements []AppToolRequirement `json:"requirements"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	sims, err := s.store.SimulateAppTeams(r.Context(), body.OrgID, body.Requirements)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"teams": sims})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}
