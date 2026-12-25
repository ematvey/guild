package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	mcpOAuthAccessPrefix  = "gmo_"
	mcpOAuthRefreshPrefix = "gmr_"
	mcpOAuthCodePrefix    = "gmc_"
	mcpOAuthScope         = "guild"
	mcpOAuthCodeTTL       = 5 * time.Minute
	mcpOAuthAccessTTL     = time.Hour
	mcpOAuthRefreshTTL    = 30 * 24 * time.Hour

	mcpServerClientsNotifyChannel = "guild_mcp_server_clients"
)

type oauthClient struct {
	ClientID                string
	ClientSecretHash        *string
	ClientName              string
	RedirectURIs            []string
	TokenEndpointAuthMethod string
}

type oauthAPIError struct {
	Status int
	Code   string
	Desc   string
}

func (e *oauthAPIError) Error() string { return e.Code + ": " + e.Desc }

func newOAuthErr(status int, code, desc string) *oauthAPIError {
	return &oauthAPIError{Status: status, Code: code, Desc: desc}
}

const oauthIPLimiterMaxEntries = 4096

type oauthIPLimiter struct {
	mu         sync.Mutex
	hits       map[string]oauthLimitEntry
	max        int
	maxEntries int
	window     time.Duration
}

type oauthLimitEntry struct {
	count int
	reset time.Time
}

func newOAuthIPLimiter() *oauthIPLimiter {
	return &oauthIPLimiter{hits: map[string]oauthLimitEntry{}, max: 30, maxEntries: oauthIPLimiterMaxEntries, window: time.Minute}
}

func (l *oauthIPLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.hits == nil {
		l.hits = map[string]oauthLimitEntry{}
	}
	for k, e := range l.hits {
		if now.After(e.reset) {
			delete(l.hits, k)
		}
	}
	limit := l.maxEntries
	if limit <= 0 {
		limit = oauthIPLimiterMaxEntries
	}
	e, exists := l.hits[key]
	if !exists && len(l.hits) >= limit {
		var oldestKey string
		var oldestReset time.Time
		for k, candidate := range l.hits {
			if oldestKey == "" || candidate.reset.Before(oldestReset) {
				oldestKey = k
				oldestReset = candidate.reset
			}
		}
		if oldestKey != "" {
			delete(l.hits, oldestKey)
		}
	}
	if e.reset.IsZero() || now.After(e.reset) {
		e = oauthLimitEntry{reset: now.Add(l.window)}
	}
	if e.count >= l.max {
		l.hits[key] = e
		return false
	}
	e.count++
	l.hits[key] = e
	return true
}

type mcpOAuthHandler struct {
	pool      *pgxpool.Pool
	authStore *auth.Store
	cfg       *config.Config
	logger    *slog.Logger
	limiter   *oauthIPLimiter
}

func newMCPOAuthHandler(pool *pgxpool.Pool, authStore *auth.Store, cfg *config.Config, logger *slog.Logger) *mcpOAuthHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &mcpOAuthHandler{
		pool:      pool,
		authStore: authStore,
		cfg:       cfg,
		logger:    logger,
		limiter:   newOAuthIPLimiter(),
	}
}

// OwnsPath reports whether the root server routes path to the Guild OAuth authorization server.
func (h *mcpOAuthHandler) OwnsPath(path string) bool {
	switch path {
	case "/.well-known/oauth-authorization-server",
		"/.well-known/oauth-protected-resource",
		"/.well-known/oauth-protected-resource/mcp",
		"/oauth/register",
		"/oauth/token",
		"/oauth/revoke":
		return true
	}
	return false
}

// RegisterMemberRoutes mounts the Member-facing MCP server settings API.
func oauthNoStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		next.ServeHTTP(w, r)
	})
}

func (h *mcpOAuthHandler) RegisterMemberRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	mux.Handle("GET /api/v1/mcp/server", requireUser(http.HandlerFunc(h.handleServerInfo)))
	mux.Handle("DELETE /api/v1/mcp/server/clients/{client_id}", requireUser(http.HandlerFunc(h.handleDeleteServerClient)))
	mux.Handle("GET /api/v1/oauth/authorize/context", oauthNoStore(requireUser(http.HandlerFunc(h.handleAuthorizeContext))))
	mux.Handle("POST /api/v1/oauth/authorize/decision", oauthNoStore(requireUser(http.HandlerFunc(h.handleAuthorizeDecision))))
}

func (h *mcpOAuthHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/oauth-authorization-server":
		if r.Method != http.MethodGet {
			writeOAuthError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
			return
		}
		h.writeAuthorizationServerMetadata(w)
	case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
		if r.Method != http.MethodGet {
			writeOAuthError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
			return
		}
		h.writeProtectedResourceMetadata(w)
	case "/oauth/register":
		if r.Method != http.MethodPost {
			writeOAuthError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
			return
		}
		h.handleRegister(w, r)
	case "/oauth/token":
		if r.Method != http.MethodPost {
			writeOAuthError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
			return
		}
		h.handleToken(w, r)
	case "/oauth/revoke":
		if r.Method != http.MethodPost {
			writeOAuthError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
			return
		}
		h.handleRevoke(w, r)
	default:
		writeOAuthError(w, http.StatusNotFound, "not_found", "no such OAuth endpoint")
	}
}

func (h *mcpOAuthHandler) apiURL() string {
	return strings.TrimRight(strings.TrimSpace(h.cfg.APIURL), "/")
}

func (h *mcpOAuthHandler) writeAuthorizationServerMetadata(w http.ResponseWriter) {
	issuer := h.apiURL()
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         issuer,
		"authorization_endpoint":                         issuer + "/oauth/authorize",
		"token_endpoint":                                 issuer + "/oauth/token",
		"registration_endpoint":                          issuer + "/oauth/register",
		"revocation_endpoint":                            issuer + "/oauth/revoke",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_basic", "client_secret_post"},
		"revocation_endpoint_auth_methods_supported":     []string{"none", "client_secret_basic", "client_secret_post"},
		"scopes_supported":                               []string{mcpOAuthScope},
		"authorization_response_iss_parameter_supported": true,
	})
}

func (h *mcpOAuthHandler) writeProtectedResourceMetadata(w http.ResponseWriter) {
	issuer := h.apiURL()
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"resource":                 issuer + "/mcp",
		"authorization_servers":    []string{issuer},
		"scopes_supported":         []string{mcpOAuthScope},
		"bearer_methods_supported": []string{"header"},
	})
}

func writeOAuthJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeOAuthJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func (h *mcpOAuthHandler) clientIP(r *http.Request) string {
	remote := canonicalIP(r.RemoteAddr)
	if remote == "" {
		remote = "unknown"
	}
	if !isTrustedProxyAddr(remote) {
		return remote
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			ip := canonicalIP(parts[i])
			if ip == "" || isTrustedProxyAddr(ip) {
				continue
			}
			return ip
		}
	}
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		if ip := canonicalIP(xri); ip != "" {
			return ip
		}
	}
	return remote
}

func canonicalIP(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	if idx := strings.IndexByte(raw, '%'); idx >= 0 {
		raw = raw[:idx]
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		return ""
	}
	return addr.Unmap().String()
}

func isTrustedProxyAddr(ip string) bool {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsUnspecified()
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	for len(s) > maxBytes {
		_, size := utf8.DecodeLastRuneInString(s)
		if size <= 0 {
			size = 1
		}
		s = s[:len(s)-size]
	}
	return s
}

type dcrRequest struct {
	RedirectURIs            []string `json:"redirect_uris"`
	ClientName              string   `json:"client_name"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	Scope                   string   `json:"scope"`
}

func (h *mcpOAuthHandler) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !h.limiter.allow(h.clientIP(r), time.Now()) {
		writeOAuthError(w, http.StatusTooManyRequests, "too_many_requests", "registration rate limit exceeded")
		return
	}
	var req dcrRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	if err := dec.Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON body")
		return
	}
	if len(req.RedirectURIs) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must contain at least one URI")
		return
	}
	if len(req.RedirectURIs) > 10 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "too many redirect_uris")
		return
	}
	seen := map[string]struct{}{}
	for _, raw := range req.RedirectURIs {
		if reason := validateOAuthRedirectURI(raw); reason != "" {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", reason)
			return
		}
		if _, dup := seen[raw]; dup {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris contains a duplicate")
			return
		}
		seen[raw] = struct{}{}
	}
	method := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if method == "" {
		method = "client_secret_basic"
	}
	switch method {
	case "none", "client_secret_basic", "client_secret_post":
	default:
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	}
	name := strings.TrimSpace(req.ClientName)
	if name == "" {
		name = "MCP client"
	}
	name = truncateUTF8Bytes(name, 200)
	clientID, err := crypto.RandomToken()
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to create client")
		return
	}
	clientID = "mcp_" + clientID
	var secretHash *string
	clientSecret := ""
	if method != "none" {
		secret, err := crypto.RandomToken()
		if err != nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to create client secret")
			return
		}
		clientSecret = secret
		hash := crypto.SHA256HexString(secret)
		secretHash = &hash
	}
	if _, err := h.pool.Exec(r.Context(),
		`INSERT INTO oauth_mcp_clients (id, client_id, client_secret_hash, client_name, redirect_uris, token_endpoint_auth_method)
		 VALUES ($1, $2, $3, $4, $5, $6)`,
		crypto.UUIDv7(), clientID, secretHash, name, req.RedirectURIs, method,
	); err != nil {
		h.logger.Error("oauth client registration failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to register client")
		return
	}
	resp := map[string]any{
		"client_id":                  clientID,
		"client_name":                name,
		"redirect_uris":              req.RedirectURIs,
		"token_endpoint_auth_method": method,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"client_id_issued_at":        time.Now().Unix(),
	}
	if clientSecret != "" {
		resp["client_secret"] = clientSecret
		resp["client_secret_expires_at"] = 0
	}
	writeOAuthJSON(w, http.StatusCreated, resp)
}

func validateOAuthRedirectURI(raw string) string {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "redirect URI must not be empty or contain surrounding whitespace"
	}
	if strings.Contains(raw, "#") {
		return "redirect URI must not contain a fragment"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "redirect URI must be an absolute URL"
	}
	if u.User != nil {
		return "redirect URI must not contain user info"
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return ""
	case "http":
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return ""
		}
		return "http redirect URIs are allowed only for loopback hosts"
	default:
		return "redirect URI scheme must be https, or http for a loopback host"
	}
}

func (h *mcpOAuthHandler) loadClient(ctx context.Context, clientID string) (*oauthClient, error) {
	var c oauthClient
	err := h.pool.QueryRow(ctx,
		`SELECT client_id, client_secret_hash, client_name, redirect_uris, token_endpoint_auth_method
		 FROM oauth_mcp_clients WHERE client_id = $1`, clientID,
	).Scan(&c.ClientID, &c.ClientSecretHash, &c.ClientName, &c.RedirectURIs, &c.TokenEndpointAuthMethod)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *oauthClient) allowsRedirect(raw string) bool {
	for _, u := range c.RedirectURIs {
		if u == raw {
			return true
		}
	}
	return false
}

type oauthAuthorizeRequest struct {
	ClientID            string  `json:"client_id"`
	RedirectURI         string  `json:"redirect_uri"`
	ResponseType        string  `json:"response_type"`
	CodeChallenge       string  `json:"code_challenge"`
	CodeChallengeMethod string  `json:"code_challenge_method"`
	Scope               string  `json:"scope"`
	State               string  `json:"state"`
	Resource            *string `json:"resource"`
	Approve             bool    `json:"approve"`
}

type validatedAuthorizeRequest struct {
	client      *oauthClient
	redirectURI string
	state       string
	challenge   string
	scope       string
}

func (h *mcpOAuthHandler) validateAuthorizeRequest(ctx context.Context, req oauthAuthorizeRequest) (*validatedAuthorizeRequest, *oauthAPIError) {
	clientID := strings.TrimSpace(req.ClientID)
	if clientID == "" {
		return nil, newOAuthErr(http.StatusBadRequest, "invalid_request", "missing client_id")
	}
	if req.RedirectURI == "" {
		return nil, newOAuthErr(http.StatusBadRequest, "invalid_request", "missing redirect_uri")
	}
	client, err := h.loadClient(ctx, clientID)
	if err != nil {
		h.logger.Error("oauth client lookup failed", "error", err)
		return nil, newOAuthErr(http.StatusInternalServerError, "server_error", "failed to load client")
	}
	if client == nil || !client.allowsRedirect(req.RedirectURI) {
		return nil, newOAuthErr(http.StatusBadRequest, "invalid_request", "unknown client or redirect_uri is not registered for this client")
	}
	if req.ResponseType != "code" {
		return nil, newOAuthErr(http.StatusBadRequest, "unsupported_response_type", "response_type must be code")
	}
	if req.CodeChallengeMethod != "S256" || req.CodeChallenge == "" {
		return nil, newOAuthErr(http.StatusBadRequest, "invalid_request", "PKCE with S256 code_challenge is required")
	}
	if decoded, err := crypto.Base64URLDecode(req.CodeChallenge); err != nil || len(decoded) != sha256.Size {
		return nil, newOAuthErr(http.StatusBadRequest, "invalid_request", "code_challenge must be a base64url-encoded SHA-256 digest")
	}
	scope := strings.TrimSpace(req.Scope)
	if scope == "" {
		scope = mcpOAuthScope
	}
	if scope != mcpOAuthScope {
		return nil, newOAuthErr(http.StatusBadRequest, "invalid_scope", "only the guild scope is supported")
	}
	if req.Resource != nil && *req.Resource != h.apiURL()+"/mcp" {
		return nil, newOAuthErr(http.StatusBadRequest, "invalid_target", "resource must be "+h.apiURL()+"/mcp")
	}
	return &validatedAuthorizeRequest{
		client:      client,
		redirectURI: req.RedirectURI,
		state:       req.State,
		challenge:   req.CodeChallenge,
		scope:       scope,
	}, nil
}

func (h *mcpOAuthHandler) handleAuthorizeContext(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	req := oauthAuthorizeRequest{
		ClientID:            q.Get("client_id"),
		RedirectURI:         q.Get("redirect_uri"),
		ResponseType:        q.Get("response_type"),
		CodeChallenge:       q.Get("code_challenge"),
		CodeChallengeMethod: q.Get("code_challenge_method"),
		Scope:               q.Get("scope"),
		State:               q.Get("state"),
	}
	if vals, ok := q["resource"]; ok {
		resource := ""
		if len(vals) > 0 {
			resource = vals[0]
		}
		req.Resource = &resource
	}
	valid, apiErr := h.validateAuthorizeRequest(r.Context(), req)
	if apiErr != nil {
		writeOAuthError(w, apiErr.Status, apiErr.Code, apiErr.Desc)
		return
	}
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"client_name":  valid.client.ClientName,
		"scope":        valid.scope,
		"redirect_uri": valid.redirectURI,
	})
}

func buildOAuthRedirectURL(redirectURI string, params url.Values) string {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return redirectURI
	}
	q := u.Query()
	for k, vals := range params {
		for _, v := range vals {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	u.Fragment = ""
	return u.String()
}

func (h *mcpOAuthHandler) handleAuthorizeDecision(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	var req oauthAuthorizeRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	if err := dec.Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body")
		return
	}
	valid, apiErr := h.validateAuthorizeRequest(r.Context(), req)
	if apiErr != nil {
		writeOAuthError(w, apiErr.Status, apiErr.Code, apiErr.Desc)
		return
	}
	params := url.Values{"iss": {h.apiURL()}}
	if valid.state != "" {
		params.Set("state", valid.state)
	}
	if !req.Approve {
		params.Set("error", "access_denied")
		params.Set("error_description", "the resource owner denied the request")
		writeOAuthJSON(w, http.StatusOK, map[string]string{"redirect_url": buildOAuthRedirectURL(valid.redirectURI, params)})
		return
	}
	rawCode, err := crypto.RandomToken()
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to create authorization code")
		return
	}
	code := mcpOAuthCodePrefix + rawCode
	if _, err := h.pool.Exec(r.Context(),
		`INSERT INTO oauth_mcp_codes (code_hash, client_id, org_id, user_id, redirect_uri, code_challenge, code_challenge_method, scope, auth_generation, expires_at)
		 VALUES ($1, $2, $3::uuid, $4::uuid, $5, $6, $7, $8, $9, now() + interval '5 minutes')`,
		crypto.SHA256HexString(code), valid.client.ClientID, user.OrgID, user.ID, valid.redirectURI,
		valid.challenge, "S256", valid.scope, user.AuthGeneration,
	); err != nil {
		h.logger.Error("oauth authorization code insert failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to store authorization code")
		return
	}
	params.Set("code", code)
	writeOAuthJSON(w, http.StatusOK, map[string]string{"redirect_url": buildOAuthRedirectURL(valid.redirectURI, params)})
}

func parseBasicClientAuth(r *http.Request) (id, secret string, present, malformed bool) {
	hdr := strings.TrimSpace(r.Header.Get("Authorization"))
	if hdr == "" || !strings.HasPrefix(strings.ToLower(hdr), "basic ") {
		return "", "", false, false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(hdr[len("basic "):]))
	if err != nil {
		return "", "", true, true
	}
	idx := strings.IndexByte(string(raw), ':')
	if idx < 0 {
		return "", "", true, true
	}
	pair := string(raw)
	id, err1 := url.QueryUnescape(pair[:idx])
	secret, err2 := url.QueryUnescape(pair[idx+1:])
	if err1 != nil || err2 != nil {
		return "", "", true, true
	}
	return id, secret, true, false
}

func (h *mcpOAuthHandler) authenticateClient(r *http.Request) (*oauthClient, *oauthAPIError) {
	if err := r.ParseForm(); err != nil {
		return nil, newOAuthErr(http.StatusBadRequest, "invalid_request", "invalid form body")
	}
	clientID := strings.TrimSpace(r.PostForm.Get("client_id"))
	clientSecret := r.PostForm.Get("client_secret")
	basicID, basicSecret, basicPresent, malformed := parseBasicClientAuth(r)
	if malformed {
		return nil, newOAuthErr(http.StatusUnauthorized, "invalid_client", "malformed client credentials")
	}
	if basicPresent {
		if clientID != "" && clientID != basicID {
			return nil, newOAuthErr(http.StatusUnauthorized, "invalid_client", "conflicting client credentials")
		}
		clientID = basicID
		clientSecret = basicSecret
	}
	if clientID == "" {
		return nil, newOAuthErr(http.StatusUnauthorized, "invalid_client", "missing client_id")
	}
	client, err := h.loadClient(r.Context(), clientID)
	if err != nil {
		h.logger.Error("oauth client lookup failed", "error", err)
		return nil, newOAuthErr(http.StatusInternalServerError, "server_error", "failed to load client")
	}
	if client == nil {
		return nil, newOAuthErr(http.StatusUnauthorized, "invalid_client", "unknown client")
	}
	switch client.TokenEndpointAuthMethod {
	case "none":
		if clientSecret != "" || basicPresent {
			return nil, newOAuthErr(http.StatusUnauthorized, "invalid_client", "public clients must not send a client secret")
		}
	case "client_secret_basic":
		if !basicPresent || client.ClientSecretHash == nil {
			return nil, newOAuthErr(http.StatusUnauthorized, "invalid_client", "client_secret_basic authentication required")
		}
		if !crypto.ConstantTimeEqual(crypto.SHA256HexString(clientSecret), *client.ClientSecretHash) {
			return nil, newOAuthErr(http.StatusUnauthorized, "invalid_client", "invalid client secret")
		}
	case "client_secret_post":
		if basicPresent || client.ClientSecretHash == nil || clientSecret == "" {
			return nil, newOAuthErr(http.StatusUnauthorized, "invalid_client", "client_secret_post authentication required")
		}
		if !crypto.ConstantTimeEqual(crypto.SHA256HexString(clientSecret), *client.ClientSecretHash) {
			return nil, newOAuthErr(http.StatusUnauthorized, "invalid_client", "invalid client secret")
		}
	default:
		return nil, newOAuthErr(http.StatusUnauthorized, "invalid_client", "unsupported client authentication method")
	}
	return client, nil
}

func pkceS256(verifier string) (string, bool) {
	if len(verifier) < 43 || len(verifier) > 128 {
		return "", false
	}
	for i := 0; i < len(verifier); i++ {
		c := verifier[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~' {
			continue
		}
		return "", false
	}
	sum := sha256.Sum256([]byte(verifier))
	return crypto.Base64URLEncode(sum[:]), true
}

type issuedOAuthTokens struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    int
	Scope        string
}

// lockOAuthClientTx serializes one OAuth client's token issuance and revocation
// through a transaction-scoped advisory lock keyed by client_id.
func lockOAuthClientTx(ctx context.Context, tx pgx.Tx, clientID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(('x' || substr(md5('oauth_mcp_client:' || $1), 1, 16))::bit(64)::bigint)`, clientID)
	return err
}

func issueOAuthTokens(ctx context.Context, tx pgx.Tx, familyID, clientID, orgID, userID, scope string, authGen int) (*issuedOAuthTokens, error) {
	accessRaw, err := crypto.RandomToken()
	if err != nil {
		return nil, err
	}
	refreshRaw, err := crypto.RandomToken()
	if err != nil {
		return nil, err
	}
	accessToken := mcpOAuthAccessPrefix + accessRaw
	refreshToken := mcpOAuthRefreshPrefix + refreshRaw
	if _, err := tx.Exec(ctx,
		`INSERT INTO oauth_mcp_tokens (token_hash, kind, family_id, client_id, org_id, user_id, scope, auth_generation, expires_at)
		 VALUES ($1, 'access', $2::uuid, $3, $4::uuid, $5::uuid, $6, $7, now() + interval '1 hour')`,
		crypto.SHA256HexString(accessToken), familyID, clientID, orgID, userID, scope, authGen,
	); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO oauth_mcp_tokens (token_hash, kind, family_id, client_id, org_id, user_id, scope, auth_generation, expires_at)
		 VALUES ($1, 'refresh', $2::uuid, $3, $4::uuid, $5::uuid, $6, $7, now() + interval '30 days')`,
		crypto.SHA256HexString(refreshToken), familyID, clientID, orgID, userID, scope, authGen,
	); err != nil {
		return nil, err
	}
	return &issuedOAuthTokens{AccessToken: accessToken, RefreshToken: refreshToken, ExpiresIn: int(mcpOAuthAccessTTL.Seconds()), Scope: scope}, nil
}

func (h *mcpOAuthHandler) handleToken(w http.ResponseWriter, r *http.Request) {
	client, authErr := h.authenticateClient(r)
	if authErr != nil {
		writeOAuthError(w, authErr.Status, authErr.Code, authErr.Desc)
		return
	}
	grantType := strings.TrimSpace(r.PostForm.Get("grant_type"))
	switch grantType {
	case "authorization_code":
		h.exchangeAuthorizationCode(w, r, client)
	case "refresh_token":
		h.exchangeRefreshToken(w, r, client)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "grant_type must be authorization_code or refresh_token")
	}
}

func (h *mcpOAuthHandler) exchangeAuthorizationCode(w http.ResponseWriter, r *http.Request, client *oauthClient) {
	rawCode := strings.TrimSpace(r.PostForm.Get("code"))
	if rawCode == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "missing authorization code")
		return
	}
	verifier := r.PostForm.Get("code_verifier")
	computedChallenge, verifierOK := pkceS256(verifier)
	if !verifierOK {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "invalid code_verifier")
		return
	}
	redirectURI := r.PostForm.Get("redirect_uri")
	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to exchange code")
		return
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := lockOAuthClientTx(r.Context(), tx, client.ClientID); err != nil {
		h.logger.Error("oauth code exchange lock failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to exchange code")
		return
	}

	var codeClientID, orgID, userID, codeRedirect, challenge, challengeMethod, scope string
	var authGen int
	var expiresAt time.Time
	var usedAt *time.Time
	err = tx.QueryRow(r.Context(),
		`SELECT client_id, org_id::text, user_id::text, redirect_uri, code_challenge, code_challenge_method, scope, auth_generation, expires_at, used_at
		 FROM oauth_mcp_codes WHERE code_hash = $1 FOR UPDATE`,
		crypto.SHA256HexString(rawCode),
	).Scan(&codeClientID, &orgID, &userID, &codeRedirect, &challenge, &challengeMethod, &scope, &authGen, &expiresAt, &usedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "unknown authorization code")
		return
	}
	if err != nil {
		h.logger.Error("oauth code lookup failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to exchange code")
		return
	}
	if usedAt != nil || !expiresAt.After(time.Now()) || codeClientID != client.ClientID || codeRedirect != redirectURI ||
		challengeMethod != "S256" || !crypto.ConstantTimeEqual(computedChallenge, challenge) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is invalid, expired, or already used")
		return
	}
	var active bool
	var userGen int
	err = tx.QueryRow(r.Context(), `SELECT active, auth_generation FROM users WHERE id = $1::uuid AND org_id = $2::uuid`, userID, orgID).Scan(&active, &userGen)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!active || userGen != authGen)) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the Member session is no longer valid")
		return
	}
	if err != nil {
		h.logger.Error("oauth user lookup failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to exchange code")
		return
	}
	tag, err := tx.Exec(r.Context(),
		`UPDATE oauth_mcp_codes SET used_at = now() WHERE code_hash = $1 AND used_at IS NULL`,
		crypto.SHA256HexString(rawCode),
	)
	if err != nil || tag.RowsAffected() != 1 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is already used")
		return
	}
	tokens, err := issueOAuthTokens(r.Context(), tx, crypto.UUIDv7(), client.ClientID, orgID, userID, scope, authGen)
	if err != nil {
		h.logger.Error("oauth token insert failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		h.logger.Error("oauth code exchange commit failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	h.notifyServerClients(r.Context(), orgID, userID)
	writeTokenResponse(w, tokens)
}

func (h *mcpOAuthHandler) exchangeRefreshToken(w http.ResponseWriter, r *http.Request, client *oauthClient) {
	rawToken := strings.TrimSpace(r.PostForm.Get("refresh_token"))
	if rawToken == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "missing refresh_token")
		return
	}
	tokenHash := crypto.SHA256HexString(rawToken)
	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to refresh token")
		return
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := lockOAuthClientTx(r.Context(), tx, client.ClientID); err != nil {
		h.logger.Error("oauth refresh lock failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to refresh token")
		return
	}

	var kind, familyID, tokenClientID, orgID, userID, scope string
	var authGen int
	var expiresAt time.Time
	var revokedAt, rotatedAt *time.Time
	err = tx.QueryRow(r.Context(),
		`SELECT kind, family_id::text, client_id, org_id::text, user_id::text, scope, auth_generation, expires_at, revoked_at, rotated_at
		 FROM oauth_mcp_tokens WHERE token_hash = $1 FOR UPDATE`,
		tokenHash,
	).Scan(&kind, &familyID, &tokenClientID, &orgID, &userID, &scope, &authGen, &expiresAt, &revokedAt, &rotatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "unknown refresh token")
		return
	}
	if err != nil {
		h.logger.Error("oauth refresh lookup failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to refresh token")
		return
	}
	if kind != "refresh" || tokenClientID != client.ClientID {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is invalid")
		return
	}
	if revokedAt != nil || rotatedAt != nil || !expiresAt.After(time.Now()) {
		if _, err := tx.Exec(r.Context(),
			`UPDATE oauth_mcp_tokens SET revoked_at = now() WHERE family_id = $1::uuid AND revoked_at IS NULL`,
			familyID,
		); err != nil {
			h.logger.Error("oauth refresh family revoke failed", "error", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to refresh token")
			return
		}
		if err := tx.Commit(r.Context()); err != nil {
			h.logger.Error("oauth refresh family revoke commit failed", "error", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to refresh token")
			return
		}
		h.notifyServerClients(r.Context(), orgID, userID)
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is invalid, expired, or already rotated")
		return
	}
	var active bool
	var userGen int
	err = tx.QueryRow(r.Context(), `SELECT active, auth_generation FROM users WHERE id = $1::uuid AND org_id = $2::uuid`, userID, orgID).Scan(&active, &userGen)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (!active || userGen != authGen)) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "the Member session is no longer valid")
		return
	}
	if err != nil {
		h.logger.Error("oauth user lookup failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to refresh token")
		return
	}
	tag, err := tx.Exec(r.Context(),
		`UPDATE oauth_mcp_tokens SET revoked_at = now(), rotated_at = now()
		 WHERE token_hash = $1 AND revoked_at IS NULL AND rotated_at IS NULL`,
		tokenHash,
	)
	if err != nil || tag.RowsAffected() != 1 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh token is already rotated")
		return
	}
	tokens, err := issueOAuthTokens(r.Context(), tx, familyID, client.ClientID, orgID, userID, scope, authGen)
	if err != nil {
		h.logger.Error("oauth token insert failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		h.logger.Error("oauth refresh commit failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to issue tokens")
		return
	}
	writeTokenResponse(w, tokens)
}

func writeTokenResponse(w http.ResponseWriter, tokens *issuedOAuthTokens) {
	writeOAuthJSON(w, http.StatusOK, map[string]any{
		"access_token":  tokens.AccessToken,
		"token_type":    "Bearer",
		"expires_in":    tokens.ExpiresIn,
		"refresh_token": tokens.RefreshToken,
		"scope":         tokens.Scope,
	})
}

func (h *mcpOAuthHandler) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "invalid form body")
		return
	}
	rawToken := strings.TrimSpace(r.PostForm.Get("token"))
	if rawToken == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "missing token")
		return
	}
	var client *oauthClient
	_, _, basicPresent, _ := parseBasicClientAuth(r)
	if basicPresent || r.PostForm.Get("client_id") != "" || r.PostForm.Get("client_secret") != "" {
		c, authErr := h.authenticateClient(r)
		if authErr != nil {
			writeOAuthError(w, authErr.Status, authErr.Code, authErr.Desc)
			return
		}
		client = c
	}
	tokenHash := crypto.SHA256HexString(rawToken)
	var tokenClientID, tokenOrgID, tokenUserID string
	err := h.pool.QueryRow(r.Context(), `SELECT client_id, org_id::text, user_id::text FROM oauth_mcp_tokens WHERE token_hash = $1`, tokenHash).Scan(&tokenClientID, &tokenOrgID, &tokenUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err != nil {
		h.logger.Error("oauth revoke lookup failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to revoke token")
		return
	}
	if client != nil && client.ClientID != tokenClientID {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "token does not belong to this client")
		return
	}
	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to revoke token")
		return
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := lockOAuthClientTx(r.Context(), tx, tokenClientID); err != nil {
		h.logger.Error("oauth revoke lock failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to revoke token")
		return
	}
	if _, err := tx.Exec(r.Context(),
		`UPDATE oauth_mcp_tokens SET revoked_at = now()
		 WHERE family_id = (SELECT family_id FROM oauth_mcp_tokens WHERE token_hash = $1) AND revoked_at IS NULL`,
		tokenHash,
	); err != nil {
		h.logger.Error("oauth revoke update failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to revoke token")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		h.logger.Error("oauth revoke commit failed", "error", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to revoke token")
		return
	}
	h.notifyServerClients(r.Context(), tokenOrgID, tokenUserID)
	w.WriteHeader(http.StatusOK)
}

type guildMCPClient struct {
	ID         string `json:"id"`
	ClientName string `json:"client_name"`
	CreatedAt  string `json:"created_at"`
	LastUsedAt string `json:"last_used_at"`
}

func listGuildMCPServerClients(ctx context.Context, pool *pgxpool.Pool, orgID, userID string) ([]guildMCPClient, error) {
	rows, err := pool.Query(ctx,
		`SELECT c.client_id, c.client_name,
		        to_char(c.created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"'),
		        to_char(MAX(COALESCE(t.last_used_at, t.created_at)) AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') 
		 FROM oauth_mcp_clients c
		 JOIN oauth_mcp_tokens t ON t.client_id = c.client_id
		 JOIN users u ON u.id = t.user_id AND u.org_id = t.org_id
		 WHERE t.org_id = $1::uuid AND t.user_id = $2::uuid AND t.revoked_at IS NULL
		   AND t.expires_at > now() AND t.auth_generation = u.auth_generation
		 GROUP BY c.client_id, c.client_name, c.created_at
		 ORDER BY MAX(COALESCE(t.last_used_at, t.created_at)) DESC, c.client_id`,
		orgID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	clients := make([]guildMCPClient, 0)
	for rows.Next() {
		var c guildMCPClient
		if err := rows.Scan(&c.ID, &c.ClientName, &c.CreatedAt, &c.LastUsedAt); err != nil {
			return nil, err
		}
		clients = append(clients, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return clients, nil
}

// notifyServerClients publishes the member's connected-client list change to the member WebSocket.
func (h *mcpOAuthHandler) notifyServerClients(ctx context.Context, orgID, userID string) {
	if orgID == "" || userID == "" {
		return
	}
	payload, err := json.Marshal(map[string]string{"org_id": orgID, "user_id": userID})
	if err != nil {
		return
	}
	if err := db.Notify(ctx, h.pool, mcpServerClientsNotifyChannel, string(payload)); err != nil {
		h.logger.Warn("notify mcp server clients failed", "error", err)
	}
}

func (h *mcpOAuthHandler) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	clients, err := listGuildMCPServerClients(r.Context(), h.pool, user.OrgID, user.ID)
	if err != nil {
		h.logger.Error("oauth server clients query failed", "error", err)
		WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"endpoint_url": h.apiURL() + "/mcp",
		"oauth_issuer": h.apiURL(),
		"scope":        mcpOAuthScope,
		"clients":      clients,
	})
}

func (h *mcpOAuthHandler) handleDeleteServerClient(w http.ResponseWriter, r *http.Request) {
	user := auth.UserFromContext(r.Context())
	if user == nil {
		WriteError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	clientID := strings.TrimSpace(r.PathValue("client_id"))
	if clientID == "" {
		WriteError(w, http.StatusBadRequest, "bad_request", "missing client_id")
		return
	}
	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if err := lockOAuthClientTx(r.Context(), tx, clientID); err != nil {
		h.logger.Error("oauth client revoke lock failed", "error", err)
		WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	tag, err := tx.Exec(r.Context(),
		`UPDATE oauth_mcp_tokens SET revoked_at = now()
		 WHERE org_id = $1::uuid AND user_id = $2::uuid AND client_id = $3 AND revoked_at IS NULL`,
		user.OrgID, user.ID, clientID,
	)
	if err != nil {
		h.logger.Error("oauth client revoke failed", "error", err)
		WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		h.logger.Error("oauth client revoke commit failed", "error", err)
		WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
		return
	}
	if tag.RowsAffected() > 0 {
		h.notifyServerClients(r.Context(), user.OrgID, user.ID)
	}
	w.WriteHeader(http.StatusNoContent)
}
