package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/mcp"
)

// ServerConfig configures the standalone guild-gateway HTTP handler.
type ServerConfig struct {
	InternalKey     string // shared secret authenticating guild-server & internal callers
	PublicOrigin    string // public origin used for /oauth/mcp/callback
	OIDCIssuer      string
	OIDCJWKSURL     string
	OIDCRolesClaim  string
	OIDCAdminRole   string
	OIDCGroupsClaim string
	DefaultOrgID    string
	URLPolicy       mcp.URLPolicy
	StateSecret     string
	ActorResolver   func(ctx context.Context, bearer string) (*CallerIdentity, error)
}

// Server serves the complete semi-independent Guild Gateway (Hosted LLM + Integrations/Tool Gateway).
type Server struct {
	cfg      ServerConfig
	store    *Store
	oauth    *OAuthManager
	mcp      *MCPRouter
	llm      *LLMProxy
	verifier *JWKSVerifier
	mux      *http.ServeMux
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
	if cfg.StateSecret == "" {
		cfg.StateSecret = cfg.InternalKey
	}
	mcpClient := mcp.NewClient(cfg.URLPolicy)
	oauthMgr := NewOAuthManager(store, mcpClient, cfg.URLPolicy, cfg.StateSecret, cfg.PublicOrigin)
	router := NewMCPRouter(store, oauthMgr, mcpClient, cfg.URLPolicy)
	llmProxy := NewLLMProxy(store)
	var verifier *JWKSVerifier
	if cfg.OIDCIssuer != "" || cfg.OIDCJWKSURL != "" {
		verifier = NewJWKSVerifier(cfg.OIDCIssuer, cfg.OIDCJWKSURL)
	}
	s := &Server{
		cfg:      cfg,
		store:    store,
		oauth:    oauthMgr,
		mcp:      router,
		llm:      llmProxy,
		verifier: verifier,
		mux:      http.NewServeMux(),
	}
	s.registerRoutes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// Store returns the underlying Gateway store (useful for tests).
func (s *Server) Store() *Store { return s.store }

// MCPRouter returns the underlying MCP router (useful for tests).
func (s *Server) MCPRouter() *MCPRouter { return s.mcp }

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "service": "guild-gateway"})
	})

	// --- Hosted LLM Gateway (OpenAI & Anthropic compatible) ---
	s.mux.HandleFunc("GET /v1/models", s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.llm.HandleModels(w, r, c)
	}))
	s.mux.HandleFunc("POST /v1/chat/completions", s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.llm.HandleProxy(w, r, c, "/chat/completions")
	}))
	s.mux.HandleFunc("POST /v1/responses", s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.llm.HandleProxy(w, r, c, "/responses")
	}))
	s.mux.HandleFunc("POST /v1/messages", s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.llm.HandleProxy(w, r, c, "/messages")
	}))

	// --- Client-neutral Direct OIDC MCP endpoints (Cursor, Claude Code, Codex, external clients) ---
	s.mux.HandleFunc("POST /mcp", s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.mcp.ServeMCP(w, r, c, "", "mcp")
	}))
	s.mux.HandleFunc("POST /mcp/{slug}", s.withCaller(func(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
		s.mcp.ServeMCP(w, r, c, r.PathValue("slug"), "mcp")
	}))

	// --- Substrate Actor MCP endpoint (hosted kagent Agents) ---
	s.mux.HandleFunc("POST /internal/actor-mcp", s.handleActorMCP)

	// --- OAuth 2.1 browser callback ---
	s.mux.HandleFunc("GET /oauth/mcp/callback", s.handleOAuthCallback)

	// --- Member Connections & Onboarding API ---
	s.mux.HandleFunc("GET /api/v1/gateway/connections", s.withCaller(s.handleListConnections))
	s.mux.HandleFunc("POST /api/v1/gateway/connections/{slug}/oauth/start", s.withCaller(s.handleStartOAuth))
	s.mux.HandleFunc("POST /api/v1/gateway/connections/{slug}/token", s.withCaller(s.handleSaveMemberToken))
	s.mux.HandleFunc("DELETE /api/v1/gateway/connections/{slug}", s.withCaller(s.handleDisconnect))

	// --- Admin Control Center Integrations, Effective Access Matrix, & LLM Config API ---
	s.mux.HandleFunc("GET /api/v1/gateway/catalog", s.withAdmin(s.handleCatalog))
	s.mux.HandleFunc("GET /api/v1/gateway/integrations", s.withAdmin(s.handleListIntegrations))
	s.mux.HandleFunc("PUT /api/v1/gateway/integrations/{slug}", s.withAdmin(s.handleUpsertIntegration))
	s.mux.HandleFunc("DELETE /api/v1/gateway/integrations/{slug}", s.withAdmin(s.handleDeleteIntegration))
	s.mux.HandleFunc("POST /api/v1/gateway/integrations/{slug}/probe", s.withAdmin(s.handleProbeIntegration))
	s.mux.HandleFunc("GET /api/v1/gateway/integrations/{slug}/audit", s.withAdmin(s.handleIntegrationAudit))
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
		if orgID == "" {
			orgID = s.defaultOrgID(r.Context())
		}
		userID := r.Header.Get("X-Guild-User-ID")
		email := r.Header.Get("X-Guild-User-Email")
		role := r.Header.Get("X-Guild-User-Role")
		if role == "" {
			if userID == "" {
				role = "bot"
			} else {
				role = "member"
			}
		}
		var teams []string
		if raw := r.Header.Get("X-Guild-User-Teams"); raw != "" {
			for _, part := range strings.Split(raw, ",") {
				if p := strings.TrimSpace(part); p != "" {
					teams = append(teams, p)
				}
			}
		} else if userID != "" && orgID != "" {
			teams, _ = s.store.MemberTeams(r.Context(), orgID, userID)
		}
		return &CallerIdentity{
			OrgID:  orgID,
			UserID: userID,
			Email:  email,
			Role:   role,
			Teams:  teams,
			IsBot:  role == "bot" || userID == "",
		}, nil
	}

	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || tok == "" {
		if xk := r.Header.Get("x-api-key"); xk != "" {
			tok = xk
		} else {
			return nil, http.ErrNoCookie
		}
	}

	// 2. Guild API key lookup (hashed in api_keys table).
	if strings.HasPrefix(tok, "gk_") || strings.HasPrefix(tok, "guild_") {
		if caller := s.resolveAPIKey(r.Context(), tok); caller != nil {
			return caller, nil
		}
	}

	// 3. Keycloak OIDC Bearer JWT (Direct OIDC clients: Cursor, Claude Code, Codex).
	if s.verifier != nil {
		claims, err := s.verifier.Verify(r.Context(), tok)
		if err != nil {
			return nil, err
		}
		email, _ := claims["email"].(string)
		sub, _ := claims["sub"].(string)
		role := "member"
		if auth.ExtractRole(s.cfg.OIDCRolesClaim, s.cfg.OIDCAdminRole, claims) == "admin" {
			role = "admin"
		}
		teams, _ := auth.ExtractGroups(s.cfg.OIDCGroupsClaim, claims)
		orgID := s.defaultOrgID(r.Context())
		userID := ""
		if sub != "" || email != "" {
			_ = s.store.Pool().QueryRow(r.Context(), `
				SELECT id::text, org_id::text FROM users
				WHERE ($1 <> '' AND oidc_subject = $1) OR ($2 <> '' AND lower(email) = lower($2))
				LIMIT 1
			`, sub, email).Scan(&userID, &orgID)
		}
		if len(teams) == 0 && userID != "" && orgID != "" {
			teams, _ = s.store.MemberTeams(r.Context(), orgID, userID)
		}
		return &CallerIdentity{
			OrgID:  orgID,
			UserID: userID,
			Email:  email,
			Role:   role,
			Teams:  teams,
			IsBot:  false,
		}, nil
	}

	return nil, http.ErrNoCookie
}

func (s *Server) resolveAPIKey(ctx context.Context, rawKey string) *CallerIdentity {
	hash := crypto.SHA256HexString(rawKey)
	var orgID string
	var userID *string
	var role string
	var email string
	err := s.store.Pool().QueryRow(ctx, `
		SELECT k.org_id::text, k.user_id::text, COALESCE(u.role, 'bot'), COALESCE(u.email, '')
		FROM api_keys k
		LEFT JOIN users u ON u.id = k.user_id
		WHERE k.key_hash = $1 AND k.revoked_at IS NULL
		LIMIT 1
	`, hash).Scan(&orgID, &userID, &role, &email)
	if err != nil {
		return nil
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
		IsBot:  uid == "",
	}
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
	// Fallback when proxied through an internal verified gateway hop.
	caller, err := s.resolveCaller(r)
	if err != nil || caller == nil || caller.OrgID == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "invalid actor credentials")
		return
	}
	s.mcp.ServeMCP(w, r, caller, "", "actor_mcp")
}

// --- Member Connections handlers ---

func (s *Server) handleListConnections(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	if c.UserID == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "member identity required")
		return
	}
	sum, err := s.store.BuildMemberConnectionsSummary(r.Context(), c.OrgID, c.UserID, c.Role, c.Teams)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sum)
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
	authURL, err := s.oauth.StartOAuth(r.Context(), c.OrgID, c.UserID, r.PathValue("slug"), origin, body.ReturnTo)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "oauth_start_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"authorize_url": authURL})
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
	headers := body.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	if body.Token != "" && headers["Authorization"] == "" {
		headers["Authorization"] = "Bearer " + strings.TrimSpace(body.Token)
	}
	if len(headers) == 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "token or headers required")
		return
	}
	if err := s.store.UpsertMemberConnection(r.Context(), c.OrgID, c.UserID, r.PathValue("slug"), "connected", body.AccountLabel, "", nil, headers); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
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

func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")
	oauthErr := r.URL.Query().Get("error")
	returnTo, slug, err := s.oauth.CompleteOAuth(r.Context(), state, code, oauthErr)
	if returnTo == "" {
		returnTo = "/connections"
	}
	sep := "?"
	if strings.Contains(returnTo, "?") {
		sep = "&"
	}
	if err != nil {
		http.Redirect(w, r, returnTo+sep+"oauth_error="+err.Error()+"&integration="+slug, http.StatusFound)
		return
	}
	http.Redirect(w, r, returnTo+sep+"connected="+slug, http.StatusFound)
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
		Kind            string                  `json:"kind"`
		Label           string                  `json:"label"`
		Mode            string                  `json:"mode"`
		URL             string                  `json:"url"`
		Enabled         bool                    `json:"enabled"`
		Config          map[string]any          `json:"config"`
		OAuthConfig     OAuthClientConfig       `json:"oauth_config"`
		AudienceMode    string                  `json:"audience_mode"`
		AudienceCeiling string                  `json:"audience_ceiling"`
		TeamGrants      map[string]TeamGrant    `json:"team_grants"`
		ToolCuration    map[string]ToolCuration `json:"tool_curation"`
		Secrets         map[string]string       `json:"secrets"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	row, err := s.store.UpsertIntegration(r.Context(), UpsertIntegrationInput{
		OrgID:           c.OrgID,
		Name:            slug,
		Kind:            body.Kind,
		Label:           body.Label,
		Mode:            body.Mode,
		URL:             body.URL,
		Enabled:         body.Enabled,
		Config:          body.Config,
		OAuthConfig:     body.OAuthConfig,
		AudienceMode:    body.AudienceMode,
		AudienceCeiling: body.AudienceCeiling,
		TeamGrants:      body.TeamGrants,
		ToolCuration:    body.ToolCuration,
		Secrets:         body.Secrets,
	})
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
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

func (s *Server) handleProbeIntegration(w http.ResponseWriter, r *http.Request, c *CallerIdentity) {
	tools, err := s.mcp.ProbeIntegration(r.Context(), c.OrgID, r.PathValue("slug"), c)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "probe_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tools": tools})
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
	body.OrgID = c.OrgID
	body.Model = r.PathValue("model")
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
		Integration string   `json:"integration"`
		Tool        string   `json:"tool"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	if body.Teams == nil && body.UserID != "" && body.OrgID != "" {
		body.Teams, _ = s.store.MemberTeams(r.Context(), body.OrgID, body.UserID)
	}
	res, err := s.mcp.CheckAppTool(r.Context(), &CallerIdentity{
		OrgID: body.OrgID, UserID: body.UserID, Email: body.Email, Role: body.Role, Teams: body.Teams,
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
		Integration string         `json:"integration"`
		Tool        string         `json:"tool"`
		Args        map[string]any `json:"args"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON")
		return
	}
	if body.Teams == nil && body.UserID != "" && body.OrgID != "" {
		body.Teams, _ = s.store.MemberTeams(r.Context(), body.OrgID, body.UserID)
	}
	ok, content, errMsg := s.mcp.InvokeAppTool(r.Context(), &CallerIdentity{
		OrgID: body.OrgID, UserID: body.UserID, Email: body.Email, Role: body.Role, Teams: body.Teams,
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
