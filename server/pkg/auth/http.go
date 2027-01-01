package auth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
)

const (
	oidcStateTTLSeconds = 600
	oidcNonceCookieName = "guild_oidc_nonce"
)

var (
	reNonceHex = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	reReturnTo = regexp.MustCompile(`^(?:/org|/settings|/control|/oauth/mcp/start|/oauth/authorize)(?:[/?]|$)`)
)

type oidcStateClaims struct {
	Org      string `json:"org"`
	Provider string `json:"provider,omitempty"`
	App      string `json:"app"`
	ReturnTo string `json:"returnTo,omitempty"`
	Exp      int64  `json:"exp"`
	Nonce    string `json:"nonce"`
}

type oidcDiscovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
	EndSessionEndpoint    string `json:"end_session_endpoint"`
}

// Handler wires OIDC/SAML SSO, sessions, pairing tokens, API keys, account preferences,
// upstream identity provider management, and read-only admin user/team directories onto an http.ServeMux.
type Handler struct {
	store      *Store
	recheck    *IDPRecheck
	cfg        *config.Config
	masterKey  []byte
	httpClient *http.Client
	logger     *slog.Logger
	samlReplay *samlReplayCache
}

// NewHandler creates an auth Handler.
func NewHandler(store *Store, recheck *IDPRecheck, cfg *config.Config, masterKey []byte, logger *slog.Logger) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return &Handler{
		store:      store,
		recheck:    recheck,
		cfg:        cfg,
		masterKey:  masterKey,
		httpClient: newOIDCHTTPClient(10 * time.Second),
		logger:     logger,
		samlReplay: newSAMLReplayCache(),
	}
}

func (h *Handler) replayCache() *samlReplayCache {
	if h.samlReplay == nil {
		h.samlReplay = newSAMLReplayCache()
	}
	return h.samlReplay
}

// Store exposes the underlying auth Store.
func (h *Handler) Store() *Store { return h.store }

// Recheck exposes the underlying IDPRecheck service.
func (h *Handler) Recheck() *IDPRecheck { return h.recheck }

// RegisterRoutes attaches all auth, pairing, API key, identity provider, and directory routes.
func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	// Multi-provider discovery & OIDC SSO
	mux.HandleFunc("GET /api/v1/auth/providers", h.handlePublicAuthProviders)
	if h.cfg != nil && h.cfg.NativeDirectory {
		h.registerNativeRoutes(mux)
	} else {
		mux.HandleFunc("GET /api/v1/auth/oidc/status", h.handleOIDCStatus)
		mux.HandleFunc("GET /api/v1/auth/oidc/login", h.handleOIDCLogin)
		mux.HandleFunc("GET /api/v1/auth/oidc/callback", h.handleOIDCCallback)

		// SAML 2.0 Service Provider
		mux.HandleFunc("GET /api/v1/auth/saml/metadata", h.handleSAMLMetadata)
		mux.HandleFunc("GET /api/v1/auth/saml/login", h.handleSAMLLogin)
		mux.HandleFunc("POST /api/v1/auth/saml/acs", h.handleSAMLACS)

		// Admin identity provider CRUD & connectivity test
		h.RegisterAdminProviderRoutes(mux)
	}

	// Sessions
	mux.Handle("GET /api/v1/auth/me", h.RequireUser(http.HandlerFunc(h.handleMe)))
	mux.Handle("POST /api/v1/auth/refresh", h.RequireSession(http.HandlerFunc(h.handleRefresh)))
	mux.Handle("POST /api/v1/auth/logout", h.RequireSession(http.HandlerFunc(h.handleLogout)))

	// Pairing (session-only: API keys cannot mint or manage device pairing secrets)
	mux.HandleFunc("POST /api/v1/auth/pair", h.handlePair)
	mux.Handle("POST /api/v1/auth/pairing-tokens", h.RequireSession(http.HandlerFunc(h.handleCreatePairingToken)))
	mux.Handle("GET /api/v1/auth/pairing-tokens", h.RequireSession(http.HandlerFunc(h.handleListPairingTokens)))
	mux.Handle("DELETE /api/v1/auth/pairing-tokens/{id}", h.RequireSession(http.HandlerFunc(h.handleDeletePairingToken)))

	// Account preferences
	mux.Handle("GET /api/v1/me/approval", h.RequireUser(http.HandlerFunc(h.handleGetApproval)))
	mux.Handle("PUT /api/v1/me/approval", h.RequireUser(http.HandlerFunc(h.handlePutApproval)))
	mux.Handle("PUT /api/v1/me/onboarded", h.RequireUser(http.HandlerFunc(h.handlePutOnboarded)))

	// API keys (session-only: API keys cannot mint or revoke API keys)
	mux.Handle("GET /api/v1/api-keys", h.RequireSession(http.HandlerFunc(h.handleListPersonalAPIKeys)))
	mux.Handle("POST /api/v1/api-keys", h.RequireSession(http.HandlerFunc(h.handleCreatePersonalAPIKey)))
	mux.Handle("DELETE /api/v1/api-keys/{id}", h.RequireSession(http.HandlerFunc(h.handleDeletePersonalAPIKey)))
	mux.Handle("GET /api/v1/admin/api-keys", h.RequireAdminSession(http.HandlerFunc(h.handleListOrgAPIKeys)))
	mux.Handle("POST /api/v1/admin/api-keys", h.RequireAdminSession(http.HandlerFunc(h.handleCreateOrgAPIKey)))
	mux.Handle("DELETE /api/v1/admin/api-keys/{id}", h.RequireAdminSession(http.HandlerFunc(h.handleDeleteOrgAPIKey)))

	// Directory queries
	mux.Handle("GET /api/v1/admin/users", h.RequireAdmin(http.HandlerFunc(h.handleListUsers)))
	mux.Handle("GET /api/v1/admin/teams", h.RequireAdmin(http.HandlerFunc(h.handleListTeams)))
	mux.Handle("GET /api/v1/admin/teams/{id}/members", h.RequireAdmin(http.HandlerFunc(h.handleListTeamMembers)))

	if h.cfg != nil && h.cfg.NativeDirectory {
		return
	}
	idpOwnsUsers := h.RequireAdmin(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, errMethodNotAllowed("identity provider owns user accounts and admin roles; manage users in your identity provider"))
	}))
	idpOwnsTeams := h.RequireAdmin(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, errMethodNotAllowed("identity provider groups own teams and team membership; manage groups in your identity provider"))
	}))
	mux.Handle("POST /api/v1/admin/users", idpOwnsUsers)
	mux.Handle("PUT /api/v1/admin/users/{id}", idpOwnsUsers)
	mux.Handle("DELETE /api/v1/admin/users/{id}", idpOwnsUsers)
	mux.Handle("POST /api/v1/admin/teams", idpOwnsTeams)
	mux.Handle("PUT /api/v1/admin/teams/{id}", idpOwnsTeams)
	mux.Handle("DELETE /api/v1/admin/teams/{id}", idpOwnsTeams)
	mux.Handle("POST /api/v1/admin/teams/{id}/members", idpOwnsTeams)
	mux.Handle("DELETE /api/v1/admin/teams/{id}/members/{userId}", idpOwnsTeams)
}

// AuthenticateRequest validates the Authorization: Bearer <token> header (session token
// or personal Guild API key `gk_...` / `guild_...`) and returns the authenticated user.
func (h *Handler) AuthenticateRequest(r *http.Request) (*User, string, error) {
	token, err := bearerToken(r)
	if err != nil {
		return nil, "", err
	}
	if strings.HasPrefix(token, "gk_") || strings.HasPrefix(token, "guild_") {
		keyID, err := h.store.ValidateAPIKey(r.Context(), token)
		if err != nil {
			return nil, "", err
		}
		if keyID == nil || keyID.UserID == "" {
			return nil, "", errUnauthorized("personal api key required")
		}
		user, err := h.store.GetUser(r.Context(), keyID.UserID)
		if err != nil || user == nil || user.OrgID != keyID.OrgID {
			return nil, "", errUnauthorized("api key user is unavailable")
		}
		if !user.Active {
			return nil, "", errAccountDeactivated()
		}
		if h.recheck != nil {
			h.recheck.NoteActivity(user)
		}
		return user, token, nil
	}
	user, err := h.store.ValidateSession(r.Context(), token)
	if err != nil {
		return nil, "", err
	}
	if !user.Active {
		return nil, "", errAccountDeactivated()
	}
	if h.recheck != nil {
		h.recheck.NoteActivity(user)
	}
	return user, token, nil
}

// RequireSession authenticates a Bearer session token only (rejecting API keys).
func (h *Handler) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, err := bearerToken(r)
		if err != nil {
			writeError(w, err)
			return
		}
		if strings.HasPrefix(token, "gk_") || strings.HasPrefix(token, "guild_") {
			writeError(w, errForbidden("session authentication required"))
			return
		}
		user, err := h.store.ValidateSession(r.Context(), token)
		if err != nil {
			writeError(w, err)
			return
		}
		if !user.Active {
			writeError(w, errAccountDeactivated())
			return
		}
		if h.recheck != nil {
			h.recheck.NoteActivity(user)
		}
		next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), user)))
	})
}

// RequireAdminSession authenticates an admin Bearer session token only (rejecting API keys).
func (h *Handler) RequireAdminSession(next http.Handler) http.Handler {
	return h.RequireSession(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := UserFromContext(r.Context())
		if user == nil || user.Role != "admin" {
			writeError(w, errForbidden("admin role required"))
			return
		}
		next.ServeHTTP(w, r)
	}))
}

// RequireUser middleware authenticates a Bearer session token or personal API key and stores *User in context.
func (h *Handler) RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, _, err := h.AuthenticateRequest(r)
		if err != nil {
			writeError(w, err)
			return
		}
		if !user.Active {
			writeError(w, errAccountDeactivated())
			return
		}
		next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), user)))
	})
}

// RequireAdmin middleware authenticates a Bearer session token and enforces role == "admin".
func (h *Handler) RequireAdmin(next http.Handler) http.Handler {
	return h.RequireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := UserFromContext(r.Context())
		if user == nil || user.Role != "admin" {
			writeError(w, errForbidden("admin role required"))
			return
		}
		next.ServeHTTP(w, r)
	}))
}

func bearerToken(r *http.Request) (string, error) {
	hdr := r.Header.Get("Authorization")
	if hdr == "" {
		return "", errUnauthorized("missing authorization header")
	}
	if !strings.HasPrefix(hdr, "Bearer ") {
		return "", errUnauthorized("expected Bearer token")
	}
	tok := strings.TrimPrefix(hdr, "Bearer ")
	if tok == "" {
		return "", errUnauthorized("missing bearer token")
	}
	return tok, nil
}

// ---------- Public Providers & OIDC SSO ----------

func (h *Handler) handlePublicAuthProviders(w http.ResponseWriter, r *http.Request) {
	if h.cfg.NativeDirectory {
		writeJSON(w, 200, map[string]any{"native": true, "providers": []any{}})
		return
	}
	orgID, err := h.store.EnsureDefaultOrg(r.Context(), h.cfg.OrgName)
	if err != nil {
		writeError(w, errInternal("failed to resolve default organization"))
		return
	}
	providers, err := h.publicAuthProviders(r.Context(), orgID)
	if err != nil {
		writeError(w, errInternal("failed to list auth providers"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"providers": providers,
	})
}

func (h *Handler) handleOIDCStatus(w http.ResponseWriter, r *http.Request) {
	orgID, err := h.store.EnsureDefaultOrg(r.Context(), h.cfg.OrgName)
	if err != nil {
		writeError(w, errInternal("failed to resolve default organization"))
		return
	}
	providers, err := h.publicAuthProviders(r.Context(), orgID)
	if err != nil {
		writeError(w, errInternal("failed to resolve auth providers"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"configured": len(providers) > 0,
		"org_id":     orgID,
		"providers":  providers,
	})
}

func (h *Handler) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	nonce := q.Get("nonce")
	if !reNonceHex.MatchString(nonce) {
		writeError(w, errBadRequest("missing or invalid login nonce"))
		return
	}
	defaultOrgID, err := h.store.EnsureDefaultOrg(r.Context(), h.cfg.OrgName)
	if err != nil {
		writeError(w, errInternal("failed to ensure default organization"))
		return
	}
	orgID := q.Get("org_id")
	if orgID == "" {
		orgID = defaultOrgID
	} else if !crypto.IsUUID(orgID) {
		writeError(w, errBadRequest("invalid org_id"))
		return
	}
	if orgID != defaultOrgID {
		writeError(w, errNotFound("no oidc config for org"))
		return
	}

	resolved, err := h.resolveOIDCProvider(r.Context(), orgID, q.Get("provider"))
	if err != nil {
		writeError(w, err)
		return
	}
	oidcCfg := resolved.OIDCConfig

	disc, err := fetchDiscovery(r.Context(), h.httpClient, oidcCfg.Issuer)
	if err != nil {
		writeError(w, err)
		return
	}

	appOrigin := strings.TrimRight(h.cfg.APIURL, "/")
	redirectURI := appOrigin + "/api/v1/auth/oidc/callback"
	returnTo := ""
	if dest := q.Get("return_to"); reReturnTo.MatchString(dest) {
		returnTo = dest
	}

	state, err := crypto.SignHS256JWT(h.cfg.JWTSecret, oidcStateClaims{
		Org:      orgID,
		Provider: resolved.Provider.Slug,
		App:      appOrigin,
		ReturnTo: returnTo,
		Exp:      time.Now().Unix() + oidcStateTTLSeconds,
		Nonce:    nonce,
	})
	if err != nil {
		writeError(w, errInternal("failed to sign oidc state"))
		return
	}

	verifier := pkceCodeVerifier(h.cfg.JWTSecret, state)
	challengeSum := sha256.Sum256([]byte(verifier))
	challenge := crypto.Base64URLEncode(challengeSum[:])

	authURL, err := url.Parse(disc.AuthorizationEndpoint)
	if err != nil {
		writeError(w, errInternal("invalid authorization endpoint"))
		return
	}
	params := authURL.Query()
	params.Set("response_type", "code")
	params.Set("client_id", oidcCfg.ClientID)
	params.Set("redirect_uri", redirectURI)
	params.Set("scope", resolved.OIDCExtra.EffectiveScopes())
	params.Set("state", state)
	params.Set("code_challenge", challenge)
	params.Set("code_challenge_method", "S256")
	params.Set("access_type", "offline")
	switch q.Get("prompt") {
	case "select_account", "login":
		params.Set("prompt", q.Get("prompt"))
	}
	authURL.RawQuery = params.Encode()

	http.SetCookie(w, buildNonceCookie(h.cfg.APIURL, nonce, oidcStateTTLSeconds))
	http.Redirect(w, r, authURL.String(), http.StatusFound)
}

func (h *Handler) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	code := q.Get("code")
	if code == "" {
		writeError(w, errBadRequest("missing code"))
		return
	}
	stateParam := q.Get("state")
	if stateParam == "" {
		writeError(w, errBadRequest("missing state"))
		return
	}
	var state oidcStateClaims
	if err := crypto.VerifyHS256JWT(h.cfg.JWTSecret, stateParam, 60*time.Second, &state); err != nil {
		writeError(w, errUnauthorized("bad state"))
		return
	}
	if err := verifyBrowserNonce(r, state.Nonce); err != nil {
		writeError(w, err)
		return
	}

	defaultOrgID, err := h.store.EnsureDefaultOrg(r.Context(), h.cfg.OrgName)
	if err != nil {
		writeError(w, errInternal("failed to resolve default organization"))
		return
	}
	if state.Org != defaultOrgID {
		writeError(w, errNotFound("no oidc config for org"))
		return
	}
	resolved, err := h.resolveOIDCProvider(r.Context(), state.Org, state.Provider)
	if err != nil {
		writeError(w, err)
		return
	}
	oidcCfg := resolved.OIDCConfig
	oidcExtra := resolved.OIDCExtra

	disc, err := fetchDiscovery(r.Context(), h.httpClient, oidcCfg.Issuer)
	if err != nil {
		writeError(w, err)
		return
	}

	redirectURI := strings.TrimRight(state.App, "/") + "/api/v1/auth/oidc/callback"
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {pkceCodeVerifier(h.cfg.JWTSecret, stateParam)},
		"redirect_uri":  {redirectURI},
		"client_id":     {oidcCfg.ClientID},
	}
	if oidcCfg.ClientSecret != "" {
		form.Set("client_secret", oidcCfg.ClientSecret)
	}
	tokenReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, disc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		writeError(w, errInternal("oidc token request failed"))
		return
	}
	tokenReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokenResp, err := h.httpClient.Do(tokenReq)
	if err != nil {
		writeError(w, errInternal(fmt.Sprintf("oidc token exchange failed: %v", err)))
		return
	}
	defer tokenResp.Body.Close()
	if tokenResp.StatusCode < 200 || tokenResp.StatusCode >= 300 {
		writeError(w, errUnauthorized(fmt.Sprintf("oidc token exchange failed: %d", tokenResp.StatusCode)))
		return
	}

	var tokenBody struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		IDToken      string `json:"id_token"`
	}
	if err := json.NewDecoder(io.LimitReader(tokenResp.Body, 1<<20)).Decode(&tokenBody); err != nil {
		writeError(w, errInternal("oidc token parse failed"))
		return
	}
	if tokenBody.AccessToken == "" {
		writeError(w, errUnauthorized("identity provider did not return an access_token"))
		return
	}
	// Strict IdP credential check for env OIDC: require refresh_token before persisting identity.
	if resolved.Provider.Source == ProviderSourceEnv && tokenBody.RefreshToken == "" {
		writeError(w, errUnauthorized("identity provider did not issue a refresh token; ensure offline_access scope and refresh tokens are enabled in your identity provider"))
		return
	}
	idClaims, err := ParseAndValidateIDToken(oidcCfg, tokenBody.IDToken, time.Now())
	if err != nil {
		writeError(w, err)
		return
	}

	var userinfo map[string]any
	if disc.UserinfoEndpoint != "" {
		uiReq, err := http.NewRequestWithContext(r.Context(), http.MethodGet, disc.UserinfoEndpoint, nil)
		if err != nil {
			writeError(w, errInternal("oidc userinfo request failed"))
			return
		}
		uiReq.Header.Set("Authorization", "Bearer "+tokenBody.AccessToken)
		uiResp, err := h.httpClient.Do(uiReq)
		if err != nil {
			writeError(w, errInternal(fmt.Sprintf("oidc userinfo failed: %v", err)))
			return
		}
		defer uiResp.Body.Close()
		if uiResp.StatusCode < 200 || uiResp.StatusCode >= 300 {
			writeError(w, errUnauthorized(fmt.Sprintf("oidc userinfo failed: %d", uiResp.StatusCode)))
			return
		}
		if err := json.NewDecoder(io.LimitReader(uiResp.Body, 1<<20)).Decode(&userinfo); err != nil {
			writeError(w, errInternal("oidc userinfo parse failed"))
			return
		}
		if extractStringField(userinfo, "sub") != idClaims.Subject {
			writeError(w, errUnauthorized("identity provider returned inconsistent subject between ID token and userinfo"))
			return
		}
	} else if resolved.Provider.Source == ProviderSourceEnv {
		writeError(w, errInternal("identity provider has no userinfo endpoint"))
		return
	}

	emailClaim := ""
	nameClaim := ""
	pictureClaim := ""
	if oidcExtra != nil {
		emailClaim = oidcExtra.EmailClaim
		nameClaim = oidcExtra.NameClaim
		pictureClaim = oidcExtra.PictureClaim
	}

	email, emailSource := ExtractStringClaimWithSource(emailClaim, "email", userinfo, idClaims.Raw)
	if email == "" {
		writeError(w, errUnauthorized("identity provider returned no email claim"))
		return
	}
	trimmedEmailClaim := strings.TrimSpace(emailClaim)
	isStandardEmailClaim := trimmedEmailClaim == "" || strings.EqualFold(trimmedEmailClaim, "email")
	srcVerified, srcHasVerified := ExtractBoolClaimWithPresence("email_verified", emailSource)
	anyVerified, anyHasVerified := ExtractBoolClaimWithPresence("email_verified", userinfo, idClaims.Raw)
	if (srcHasVerified && !srcVerified) || (anyHasVerified && !anyVerified) || (isStandardEmailClaim && !srcVerified) {
		writeError(w, errUnauthorized("identity provider did not verify the email claim"))
		return
	}
	emailUnverified := !srcVerified

	var displayName *string
	if name := ExtractStringClaim(nameClaim, "name", userinfo, idClaims.Raw); name != "" {
		displayName = &name
	}
	var avatarURL *string
	if pic := sanitizeAvatarURL(ExtractStringClaim(pictureClaim, "picture", userinfo, idClaims.Raw)); pic != "" {
		avatarURL = &pic
	}
	var givenName *string
	if gn := ExtractStringClaim("", "given_name", userinfo, idClaims.Raw); gn != "" {
		givenName = &gn
	}
	var familyName *string
	if fn := ExtractStringClaim("", "family_name", userinfo, idClaims.Raw); fn != "" {
		familyName = &fn
	}
	var externalID *string
	if ext := ExtractStringClaim("", "external_id", userinfo, idClaims.Raw); ext != "" {
		externalID = &ext
	}

	accessClaims := ParseAccessTokenClaims(oidcCfg, tokenBody.AccessToken, idClaims.Subject, time.Now())
	role := ExtractRole(oidcCfg.RolesClaim, oidcCfg.AdminRole, idClaims.Raw, accessClaims, userinfo)
	oidcRoles := ExtractAllRoles(oidcCfg.RolesClaim, idClaims.Raw, accessClaims, userinfo)
	groups, hasGroups := ExtractGroups(oidcCfg.GroupsClaim, idClaims.Raw, accessClaims, userinfo)

	var encRefresh, encIDToken string
	if tokenBody.RefreshToken != "" {
		encRefresh, err = crypto.EncryptSecret(h.masterKey, tokenBody.RefreshToken)
		if err != nil {
			writeError(w, errInternal("failed to encrypt refresh token"))
			return
		}
		encIDToken, err = crypto.EncryptSecret(h.masterKey, tokenBody.IDToken)
		if err != nil {
			writeError(w, errInternal("failed to encrypt ID token"))
			return
		}
	}

	user, sessionToken, err := h.store.ResolveAndSyncFederatedLogin(r.Context(), FederatedLoginSyncInput{
		OrgID:                     state.Org,
		IdentityType:              ProtocolOIDC,
		Issuer:                    normalizeIssuer(disc.Issuer),
		Subject:                   idClaims.Subject,
		ExternalID:                externalID,
		Email:                     email,
		EmailUnverified:           emailUnverified,
		AllowLegacyManagedUpgrade: resolved.Provider.Source == ProviderSourceEnv,
		DisplayName:               displayName,
		AvatarURL:                 avatarURL,
		GivenName:                 givenName,
		FamilyName:                familyName,
		Role:                      role,
		OIDCRoles:                 oidcRoles,
		Groups:                    groups,
		HasGroups:                 hasGroups,
		TokenEndpoint:             disc.TokenEndpoint,
		EncryptedRefreshToken:     encRefresh,
		ProviderKey:               oidcCfg.ProviderKey(),
		EncryptedIDToken:          encIDToken,
		IDTokenExpiresAt:          idClaims.ExpiresAt,
	})
	if err != nil {
		writeError(w, err)
		return
	}

	destPath := "/"
	if state.ReturnTo != "" {
		destPath = state.ReturnTo
	}
	target := strings.TrimRight(state.App, "/") + destPath +
		"#oidc_token=" + url.QueryEscape(sessionToken) +
		"&email=" + url.QueryEscape(user.Email) +
		"&nonce=" + url.QueryEscape(state.Nonce)

	http.SetCookie(w, buildNonceCookie(h.cfg.APIURL, "", -1))
	http.Redirect(w, r, target, http.StatusFound)
}

// ---------- Sessions ----------

func (h *Handler) handleMe(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil || !user.Active {
		writeError(w, errAccountDeactivated())
		return
	}
	writeJSON(w, http.StatusOK, user.Info())
}

func (h *Handler) handleRefresh(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if user == nil || !user.Active {
		writeError(w, errAccountDeactivated())
		return
	}
	token, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if user.IdentityType == ProtocolOIDC && h.recheck != nil {
		link, err := h.store.GetOIDCIdentity(r.Context(), nil, user.ID)
		if err != nil {
			writeError(w, errInternal("failed to load oidc identity"))
			return
		}
		shouldRecheck := link != nil
		if !shouldRecheck && h.cfg != nil && h.cfg.OIDC != nil {
			// Only require a refresh link for users bound to the strict env OIDC provider
			// (when it is not shadowed by a DB provider); DB OIDC providers may legitimately
			// omit refresh tokens (e.g. Google Workspace without offline_access).
			userIssuer := ""
			if user.OIDCIssuer != nil {
				userIssuer = normalizeIssuer(*user.OIDCIssuer)
			}
			if userIssuer != "" && userIssuer == normalizeIssuer(h.cfg.OIDC.Issuer) {
				dbProv, pErr := h.store.GetAuthProviderByIssuer(r.Context(), user.OrgID, userIssuer)
				if pErr != nil {
					writeError(w, errInternal("failed to resolve auth provider"))
					return
				}
				if dbProv == nil {
					shouldRecheck = true
				}
			}
		}
		if shouldRecheck {
			if _, err := h.recheck.RefreshAndSync(r.Context(), user); err != nil {
				writeError(w, err)
				return
			}
		}
	}
	if err := h.store.RefreshSession(r.Context(), token); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	token, err := bearerToken(r)
	if err != nil {
		writeError(w, err)
		return
	}
	if err := h.store.RevokeSession(r.Context(), token); err != nil {
		writeError(w, errInternal("failed to revoke session"))
		return
	}
	resp := map[string]any{"ok": true}
	if logoutURL := h.buildOIDCLogoutURL(r, user); logoutURL != "" {
		resp["logout_url"] = logoutURL
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) buildOIDCLogoutURL(r *http.Request, user *User) string {
	if user == nil || user.IdentityType != ProtocolOIDC || user.OIDCIssuer == nil {
		return ""
	}
	userIssuer := normalizeIssuer(*user.OIDCIssuer)
	if userIssuer == "" {
		return ""
	}
	var link *OIDCIdentity
	if h.store != nil {
		link, _ = h.store.GetOIDCIdentity(r.Context(), nil, user.ID)
	}
	oidcCfg := h.resolveOIDCProviderForLogout(r.Context(), user.OrgID, userIssuer, link)
	if oidcCfg == nil {
		return ""
	}

	discCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	disc, err := fetchDiscovery(discCtx, h.httpClient, oidcCfg.Issuer)
	if err != nil {
		h.logger.Debug("oidc logout discovery failed; returning local logout only", "issuer", oidcCfg.Issuer, "err", err)
		return ""
	}
	endSessionRaw := strings.TrimSpace(disc.EndSessionEndpoint)
	if endSessionRaw == "" {
		return ""
	}
	validEndSession, err := validateIdentityEndpoint(endSessionRaw)
	if err != nil {
		h.logger.Warn("oidc end_session_endpoint failed validation", "issuer", oidcCfg.Issuer, "err", err)
		return ""
	}
	endSessionURL, err := url.Parse(validEndSession)
	if err != nil {
		return ""
	}

	params := endSessionURL.Query()
	if oidcCfg.ClientID != "" {
		params.Set("client_id", oidcCfg.ClientID)
	}
	if origin := h.resolvePostLogoutOrigin(r); origin != "" {
		params.Set("post_logout_redirect_uri", origin+"/?signed_out=1")
	}
	if idTokenHint := h.decryptIDTokenHint(link, oidcCfg); idTokenHint != "" {
		params.Set("id_token_hint", idTokenHint)
	}
	endSessionURL.RawQuery = params.Encode()
	return endSessionURL.String()
}

func (h *Handler) resolveOIDCProviderForLogout(ctx context.Context, orgID, userIssuer string, link *OIDCIdentity) *config.OIDCConfig {
	targetClientID := ""
	if link != nil && link.ProviderKey != nil {
		if linkIssuer, linkClientID, ok := parseProviderKey(*link.ProviderKey); ok && linkIssuer == userIssuer {
			targetClientID = linkClientID
		}
	}
	if h.store != nil {
		if p, err := h.store.GetAuthProviderByIssuerAndClient(ctx, orgID, userIssuer, targetClientID); err == nil && p != nil && p.Config.OIDC != nil {
			return &config.OIDCConfig{
				Issuer:   normalizeIssuer(p.Config.OIDC.Issuer),
				ClientID: p.Config.OIDC.ClientID,
			}
		}
	}
	if h.cfg != nil && h.cfg.OIDC != nil && normalizeIssuer(h.cfg.OIDC.Issuer) == userIssuer {
		if targetClientID == "" || h.cfg.OIDC.ClientID == targetClientID {
			return &config.OIDCConfig{
				Issuer:   normalizeIssuer(h.cfg.OIDC.Issuer),
				ClientID: h.cfg.OIDC.ClientID,
			}
		}
	}
	return nil
}

func (h *Handler) decryptIDTokenHint(link *OIDCIdentity, provider *config.OIDCConfig) string {
	if len(h.masterKey) == 0 || provider == nil {
		return ""
	}
	if link == nil || link.EncryptedIDToken == nil || *link.EncryptedIDToken == "" {
		return ""
	}
	if !oidcIdentityMatchesProvider(link, provider) {
		return ""
	}
	idToken, err := crypto.DecryptSecret(h.masterKey, *link.EncryptedIDToken)
	if err != nil || strings.TrimSpace(idToken) == "" {
		return ""
	}
	return idToken
}

func oidcIdentityMatchesProvider(link *OIDCIdentity, provider *config.OIDCConfig) bool {
	if link == nil || provider == nil || link.ProviderKey == nil || strings.TrimSpace(*link.ProviderKey) == "" {
		return false
	}
	if *link.ProviderKey == provider.ProviderKey() {
		return true
	}
	var parts []string
	if err := json.Unmarshal([]byte(*link.ProviderKey), &parts); err == nil && len(parts) >= 1 {
		if normalizeIssuer(parts[0]) != normalizeIssuer(provider.Issuer) {
			return false
		}
		if len(parts) >= 2 && parts[1] != "" && provider.ClientID != "" && parts[1] != provider.ClientID {
			return false
		}
		return true
	}
	return false
}

func (h *Handler) resolvePostLogoutOrigin(r *http.Request) string {
	var fallback string
	if h.cfg != nil {
		fallback = strings.TrimRight(strings.TrimSpace(h.cfg.APIURL), "/")
	}
	allowed := canonicalOrigin(fallback)
	if allowed == "" {
		return fallback
	}
	for _, raw := range []string{r.Header.Get("Origin"), r.Header.Get("Referer")} {
		if cand := canonicalOrigin(raw); cand != "" && cand == allowed {
			return cand
		}
	}
	return allowed
}

func canonicalOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return scheme + "://" + strings.ToLower(u.Host)
}

// ---------- Pairing ----------

func (h *Handler) handlePair(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, err)
		return
	}
	if body.Code == "" {
		writeError(w, errBadRequest("missing code"))
		return
	}
	secret, err := SecretFromPairingCode(body.Code)
	if err != nil {
		writeError(w, errUnauthorized("malformed pairing code"))
		return
	}
	_, userID, authGen, err := h.store.RedeemPairingToken(r.Context(), secret)
	if err != nil {
		writeError(w, err)
		return
	}
	user, err := h.store.GetUser(r.Context(), userID)
	if err != nil {
		writeError(w, err)
		return
	}
	if !user.Active {
		writeError(w, errAccountDeactivated())
		return
	}
	token, err := h.store.CreateSessionForCredential(r.Context(), user.ID, authGen)
	if err != nil {
		writeError(w, errInternal("failed to create session"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token": token,
		"user":  user.Info(),
	})
}

func (h *Handler) handleCreatePairingToken(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	var body struct {
		TTLMinutes *int `json:"ttl_minutes"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		writeError(w, err)
		return
	}
	ttl := 30
	if body.TTLMinutes != nil {
		ttl = *body.TTLMinutes
		if ttl < 1 {
			ttl = 1
		}
		if ttl > 24*60 {
			ttl = 24 * 60
		}
	}
	row, secret, err := h.store.CreatePairingToken(r.Context(), user.OrgID, user.ID, ttl, user.SessionGeneration)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":         row.ID,
		"secret":     secret,
		"expires_at": row.ExpiresAt,
	})
}

func (h *Handler) handleListPairingTokens(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	rows, err := h.store.ListPairingTokens(r.Context(), user.ID)
	if err != nil {
		writeError(w, errInternal("failed to list pairing tokens"))
		return
	}
	type listItem struct {
		ID        string `json:"id"`
		CreatedAt string `json:"created_at"`
		ExpiresAt string `json:"expires_at"`
	}
	tokens := make([]listItem, 0, len(rows))
	for _, row := range rows {
		tokens = append(tokens, listItem{
			ID:        row.ID,
			CreatedAt: row.CreatedAt,
			ExpiresAt: row.ExpiresAt,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
}

func (h *Handler) handleDeletePairingToken(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	if err := h.store.RevokePairingToken(r.Context(), user.ID, id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// ---------- Account Preferences ----------

func (h *Handler) handleGetApproval(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	raw, err := h.store.Approval(r.Context(), user.ID)
	if err != nil {
		writeError(w, err)
		return
	}
	var val any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &val)
	}
	writeJSON(w, http.StatusOK, map[string]any{"approval": val})
}

func (h *Handler) handlePutApproval(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	var body map[string]json.RawMessage
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, err)
		return
	}
	var rawVal json.RawMessage
	if wrapped, hasWrapped := body["approval"]; hasWrapped {
		rawVal = wrapped
	} else {
		b, _ := json.Marshal(body)
		rawVal = b
	}
	if string(rawVal) == "null" {
		if err := h.store.SetApproval(r.Context(), user.ID, nil); err != nil {
			writeError(w, errInternal("failed to clear approval policy"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"approval": nil})
		return
	}
	if err := validateApprovalPolicy(rawVal); err != nil {
		writeError(w, err)
		return
	}
	if err := h.store.SetApproval(r.Context(), user.ID, rawVal); err != nil {
		writeError(w, errInternal("failed to save approval policy"))
		return
	}
	var val any
	_ = json.Unmarshal(rawVal, &val)
	writeJSON(w, http.StatusOK, map[string]any{"approval": val})
}

func (h *Handler) handlePutOnboarded(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	if err := h.store.MarkOnboarded(r.Context(), user.ID); err != nil {
		writeError(w, errInternal("failed to update onboarded flag"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ---------- API Keys ----------

func (h *Handler) handleListPersonalAPIKeys(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	keys, err := h.store.ListUserAPIKeys(r.Context(), user.ID)
	if err != nil {
		writeError(w, errInternal("failed to list api keys"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (h *Handler) handleCreatePersonalAPIKey(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		writeError(w, err)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "api key"
	}
	uid := user.ID
	key, plaintext, err := h.store.CreateAPIKey(r.Context(), user.OrgID, user.ID, name, &uid, user.SessionGeneration)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": key, "plaintext": plaintext})
}

func (h *Handler) handleDeletePersonalAPIKey(w http.ResponseWriter, r *http.Request) {
	user := UserFromContext(r.Context())
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	if err := h.store.RevokeUserAPIKey(r.Context(), user.ID, id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

func (h *Handler) handleListOrgAPIKeys(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	keys, err := h.store.ListOrgAPIKeys(r.Context(), admin.OrgID)
	if err != nil {
		writeError(w, errInternal("failed to list org api keys"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (h *Handler) handleCreateOrgAPIKey(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeOptionalJSONBody(r, &body); err != nil {
		writeError(w, err)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = "api key"
	}
	key, plaintext, err := h.store.CreateAPIKey(r.Context(), admin.OrgID, admin.ID, name, nil, admin.SessionGeneration)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"key": key, "plaintext": plaintext})
}

func (h *Handler) handleDeleteOrgAPIKey(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	id := r.PathValue("id")
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid id"))
		return
	}
	if err := h.store.RevokeOrgAPIKey(r.Context(), admin.OrgID, id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// ---------- Admin Users & Teams ----------

func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	users, err := h.store.ListUsers(r.Context(), admin.OrgID)
	if err != nil {
		writeError(w, errInternal("failed to list users"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": users, "native": h.cfg != nil && h.cfg.NativeDirectory})
}

func (h *Handler) handleListTeams(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	teams, err := h.store.ListTeams(r.Context(), admin.OrgID)
	if err != nil {
		writeError(w, errInternal("failed to list teams"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"teams": teams, "native": h.cfg != nil && h.cfg.NativeDirectory})
}

func (h *Handler) handleListTeamMembers(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	teamID := r.PathValue("id")
	if !crypto.IsUUID(teamID) {
		writeError(w, errBadRequest("invalid team id"))
		return
	}
	members, err := h.store.ListTeamMembers(r.Context(), admin.OrgID, teamID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"members": members})
}

// ---------- Helpers ----------

func pkceCodeVerifier(jwtSecret, state string) string {
	return crypto.Base64URLEncode(crypto.HMACSHA256([]byte(jwtSecret), []byte("oidc-pkce:"), []byte(state)))
}

func buildNonceCookie(apiURL, nonce string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     oidcNonceCookieName,
		Value:    nonce,
		Path:     "/api/v1/auth/oidc",
		HttpOnly: true,
		Secure:   strings.HasPrefix(apiURL, "https://"),
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	}
}

func verifyBrowserNonce(r *http.Request, expected string) error {
	if !reNonceHex.MatchString(expected) {
		return errUnauthorized("login did not originate in this browser")
	}
	var found []string
	for _, c := range r.Cookies() {
		if c.Name == oidcNonceCookieName {
			found = append(found, c.Value)
		}
	}
	if len(found) != 1 || !crypto.ConstantTimeEqual(found[0], expected) {
		return errUnauthorized("login did not originate in this browser")
	}
	return nil
}

const maxAvatarURLLength = 2048

var blockedMetadataPrefixes = []netip.Prefix{
	netip.MustParsePrefix("169.254.0.0/16"),    // IPv4 link-local & cloud IMDS (169.254.169.254)
	netip.MustParsePrefix("fe80::/10"),         // IPv6 link-local
	netip.MustParsePrefix("fd00:ec2::254/128"), // AWS EC2 IPv6 IMDS
}

func normalizeIssuer(issuer string) string {
	return strings.TrimRight(strings.TrimSpace(issuer), "/")
}

// sanitizeAvatarURL validates an upstream IdP avatar/picture URL.
// Only http and https URLs with a non-empty host up to 2048 bytes are accepted.
func sanitizeAvatarURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxAvatarURLLength {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" || u.Hostname() == "" {
		return ""
	}
	return trimmed
}

func isBlockedMetadataAddr(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	for _, pfx := range blockedMetadataPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

func isBlockedMetadataHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	if h == "metadata.google.internal" || strings.HasSuffix(h, ".metadata.google.internal") ||
		h == "metadata.goog" || strings.HasSuffix(h, ".metadata.goog") {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return isBlockedMetadataAddr(addr)
	}
	return false
}

func oidcSafeDialContext(baseDialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if baseDialer == nil {
		baseDialer = &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if isBlockedMetadataHost(host) {
			return nil, fmt.Errorf("blocked metadata or link-local address %q", host)
		}
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			if isBlockedMetadataAddr(ip) {
				return nil, fmt.Errorf("blocked metadata or link-local IP %s", ip)
			}
			return baseDialer.DialContext(ctx, network, addr)
		}
		ipNet := "ip"
		if strings.HasSuffix(network, "4") {
			ipNet = "ip4"
		} else if strings.HasSuffix(network, "6") {
			ipNet = "ip6"
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, ipNet, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("no IP addresses resolved for %q", host)
		}
		for _, ip := range ips {
			if isBlockedMetadataAddr(ip) {
				return nil, fmt.Errorf("host %q resolved to blocked metadata or link-local IP %s", host, ip)
			}
		}
		var lastErr error
		for _, ip := range ips {
			conn, dialErr := baseDialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, fmt.Errorf("failed to dial %q", addr)
	}
}

func newOIDCHTTPClient(timeout time.Duration) *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = oidcSafeDialContext(nil)
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func validateIdentityEndpoint(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", errInternal("oidc endpoint URL is invalid")
	}
	h := u.Hostname()
	if isBlockedMetadataHost(h) {
		return "", errInternal("oidc endpoint points to a disallowed metadata or link-local address")
	}
	loopback := h == "localhost" || h == "127.0.0.1" || h == "::1"
	if (u.Scheme != "https" && !(u.Scheme == "http" && loopback)) || u.User != nil {
		return "", errInternal("oidc endpoint requires HTTPS")
	}
	return u.String(), nil
}

func fetchDiscovery(ctx context.Context, client *http.Client, issuer string) (*oidcDiscovery, error) {
	discURL, err := validateIdentityEndpoint(strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration")
	if err != nil {
		return nil, err
	}
	// #nosec G704 -- discURL is validated by validateIdentityEndpoint (HTTPS/loopback only, blocks metadata/link-local hosts) and client enforces safe dialing with redirects disabled.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, discURL, nil)
	if err != nil {
		return nil, errInternal("oidc discovery request failed")
	}
	// #nosec G704 -- discURL is validated by validateIdentityEndpoint and client enforces oidcSafeDialContext with redirects disabled.
	resp, err := client.Do(req)
	if err != nil {
		return nil, errInternal(fmt.Sprintf("oidc discovery failed: %v", err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errInternal(fmt.Sprintf("oidc discovery failed: %d", resp.StatusCode))
	}
	var doc oidcDiscovery
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return nil, errInternal("oidc discovery parse failed")
	}
	if strings.TrimRight(doc.Issuer, "/") != strings.TrimRight(issuer, "/") {
		return nil, errInternal("oidc discovery issuer mismatch")
	}
	if doc.AuthorizationEndpoint == "" || doc.TokenEndpoint == "" {
		return nil, errInternal("oidc discovery missing required endpoints")
	}
	if doc.AuthorizationEndpoint, err = validateIdentityEndpoint(doc.AuthorizationEndpoint); err != nil {
		return nil, err
	}
	if doc.TokenEndpoint, err = validateIdentityEndpoint(doc.TokenEndpoint); err != nil {
		return nil, err
	}
	if doc.UserinfoEndpoint != "" {
		if doc.UserinfoEndpoint, err = validateIdentityEndpoint(doc.UserinfoEndpoint); err != nil {
			return nil, err
		}
	}
	return &doc, nil
}

func decodeJSONBody(r *http.Request, out any) error {
	if r.Body == nil {
		return errBadRequest("expected JSON body")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(out); err != nil {
		return errBadRequest("invalid JSON body")
	}
	return nil
}

func decodeOptionalJSONBody(r *http.Request, out any) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return errBadRequest("failed to read body")
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errBadRequest("invalid JSON body")
	}
	return nil
}

func validateApprovalPolicy(raw json.RawMessage) error {
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return errBadRequest("invalid approval policy: expected object")
	}
	checkLevel := func(v any) error {
		s, ok := v.(string)
		if !ok || (s != "allow" && s != "ask" && s != "never") {
			return errBadRequest("invalid approval policy: expected allow, ask or never")
		}
		return nil
	}
	if def, ok := obj["default"]; ok && def != nil {
		if err := checkLevel(def); err != nil {
			return err
		}
	}
	if ov, ok := obj["overrides"]; ok && ov != nil {
		m, ok := ov.(map[string]any)
		if !ok {
			return errBadRequest("invalid approval policy: overrides must be a map")
		}
		for _, v := range m {
			if err := checkLevel(v); err != nil {
				return err
			}
		}
	}
	return nil
}
