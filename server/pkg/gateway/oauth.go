package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/mcp"
)

const (
	oauthStateVersion             = "v1."
	oauthStartVersion             = "h1."
	oauthStateTTL                 = 10 * time.Minute
	oauthStateClockSkew           = 10 * time.Second
	OAuthBrowserNonceCookie       = "guild_oauth_nonce"
	OAuthBrowserNonceCookiePrefix = OAuthBrowserNonceCookie + "_"
	oauthCallbackPath             = "/oauth/mcp/callback"
	oauthStartPath                = "/oauth/mcp/start"
	DefaultOAuthKeepAliveInterval = 4 * time.Hour
	oauthRefreshPersistTimeout    = 20 * time.Second
)

// MemberOAuthBundle is stored AES-256-GCM encrypted in member_integration_connections.oauth_enc.
type MemberOAuthBundle struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	TokenURL     string `json:"token_url"`
	Resource     string `json:"resource,omitempty"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	Scope        string `json:"scope,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"`
}

// pendingOAuthState is serialized and AES-256-GCM encrypted into the OAuth state parameter.
// Static OAuth client secrets are never stored in pendingOAuthState; they are loaded from
// the gateway Store during CompleteOAuth.
type pendingOAuthState struct {
	OrgID            string `json:"org_id"`
	UserID           string `json:"user_id"`
	IntegrationName  string `json:"integration_name"`
	CodeVerifier     string `json:"code_verifier"`
	ClientID         string `json:"client_id"`
	StaticClient     bool   `json:"static_client,omitempty"`
	DCRClientSecret  string `json:"dcr_client_secret,omitempty"`
	TokenURL         string `json:"token_url"`
	Resource         string `json:"resource,omitempty"`
	RedirectURI      string `json:"redirect_uri"`
	ReturnTo         string `json:"return_to,omitempty"`
	BrowserNonceHash string `json:"browser_nonce_hash,omitempty"`
	Exp              int64  `json:"exp"`
}

// browserStartState is encrypted into the handoff URL opened in the external browser.
// The browser must enter the user code shown in Guild before it receives the nonce cookie
// and continues to the provider authorization URL.
type browserStartState struct {
	AuthorizeURL    string `json:"authorize_url"`
	BrowserNonce    string `json:"browser_nonce"`
	UserCodeHash    string `json:"user_code_hash"`
	IntegrationName string `json:"integration_name,omitempty"`
	UserEmail       string `json:"user_email,omitempty"`
	Exp             int64  `json:"exp"`
}

// OAuthManager coordinates per-user OAuth 2.1 (PKCE + DCR or Static OAuth) and token refresh.
type OAuthManager struct {
	store       *Store
	mcpClient   *mcp.Client
	httpClient  *http.Client
	policy      mcp.URLPolicy
	stateSecret string
	publicBase  string
	now         func() time.Time

	refreshMu sync.Mutex
	inFlight  map[string]*sync.Mutex
}

// NewOAuthManager creates an OAuthManager backed by the Gateway's isolated Store.
func NewOAuthManager(store *Store, mcpClient *mcp.Client, policy mcp.URLPolicy, stateSecret, publicBase string) *OAuthManager {
	if mcpClient == nil {
		mcpClient = mcp.NewClient(policy)
	}
	return &OAuthManager{
		store:       store,
		mcpClient:   mcpClient,
		httpClient:  mcp.SafeHTTPClient(policy, 20*time.Second),
		policy:      policy,
		stateSecret: stateSecret,
		publicBase:  strings.TrimRight(publicBase, "/"),
		now:         time.Now,
		inFlight:    make(map[string]*sync.Mutex),
	}
}

func (m *OAuthManager) nowTime() time.Time {
	if m.now != nil {
		return m.now()
	}
	return time.Now()
}

func (m *OAuthManager) stateEncryptionKey() ([]byte, error) {
	var ikm []byte
	if m.store != nil && len(m.store.masterKey) == crypto.MasterKeyLen {
		ikm = append(ikm, m.store.masterKey...)
	}
	if m.stateSecret != "" {
		ikm = append(ikm, 0x00)
		ikm = append(ikm, []byte(m.stateSecret)...)
	}
	if len(ikm) == 0 {
		return nil, errors.New("OAuth state encryption key is not configured")
	}
	return crypto.HMACSHA256(ikm, []byte("guild-gateway-oauth-state-v1")), nil
}

func (m *OAuthManager) encryptState(st pendingOAuthState) (string, error) {
	key, err := m.stateEncryptionKey()
	if err != nil {
		return "", err
	}
	rawJSON, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	hexCT, err := crypto.EncryptSecret(key, string(rawJSON))
	if err != nil {
		return "", err
	}
	ctBytes, err := hex.DecodeString(hexCT)
	if err != nil {
		return "", err
	}
	return oauthStateVersion + crypto.Base64URLEncode(ctBytes), nil
}

func (m *OAuthManager) decryptState(stateToken string) (*pendingOAuthState, error) {
	if !strings.HasPrefix(stateToken, oauthStateVersion) {
		return nil, errors.New("invalid OAuth state format")
	}
	key, err := m.stateEncryptionKey()
	if err != nil {
		return nil, err
	}
	ctBytes, err := crypto.Base64URLDecode(strings.TrimPrefix(stateToken, oauthStateVersion))
	if err != nil {
		return nil, errors.New("invalid OAuth state encoding")
	}
	plain, err := crypto.DecryptSecret(key, hex.EncodeToString(ctBytes))
	if err != nil {
		return nil, errors.New("invalid OAuth state")
	}
	var st pendingOAuthState
	if err := json.Unmarshal([]byte(plain), &st); err != nil {
		return nil, errors.New("invalid OAuth state payload")
	}
	if st.Exp <= 0 || m.nowTime().After(time.Unix(st.Exp, 0).Add(oauthStateClockSkew)) {
		return nil, errors.New("expired OAuth state")
	}
	return &st, nil
}

func (m *OAuthManager) callbackURL(reqOrigin string) string {
	base := m.publicBase
	if base == "" {
		base = strings.TrimRight(reqOrigin, "/")
	}
	return base + "/oauth/mcp/callback"
}

func (m *OAuthManager) encryptBrowserStart(st browserStartState) (string, error) {
	key, err := m.stateEncryptionKey()
	if err != nil {
		return "", err
	}
	rawJSON, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	hexCT, err := crypto.EncryptSecret(key, string(rawJSON))
	if err != nil {
		return "", err
	}
	ctBytes, err := hex.DecodeString(hexCT)
	if err != nil {
		return "", err
	}
	return oauthStartVersion + crypto.Base64URLEncode(ctBytes), nil
}

// BrowserStartURL returns a public URL for the external browser. The browser shows a user-code
// confirmation page and only then sets the browser-bound nonce cookie and redirects to authorizeURL.
func (m *OAuthManager) BrowserStartURL(reqOrigin, authorizeURL, browserNonce, userCodeHash, integrationName, userEmail string) (string, error) {
	base := m.publicBase
	if base == "" {
		base = strings.TrimRight(reqOrigin, "/")
	}
	token, err := m.encryptBrowserStart(browserStartState{
		AuthorizeURL:    authorizeURL,
		BrowserNonce:    browserNonce,
		UserCodeHash:    userCodeHash,
		IntegrationName: integrationName,
		UserEmail:       userEmail,
		Exp:             m.nowTime().Add(oauthStateTTL).Unix(),
	})
	if err != nil {
		return "", err
	}
	return base + oauthStartPath + "?token=" + url.QueryEscape(token), nil
}

// decryptBrowserStart decrypts a browser start token.
func (m *OAuthManager) decryptBrowserStart(token string) (*browserStartState, error) {
	if !strings.HasPrefix(token, oauthStartVersion) {
		return nil, errors.New("invalid OAuth start token format")
	}
	key, err := m.stateEncryptionKey()
	if err != nil {
		return nil, err
	}
	ctBytes, err := crypto.Base64URLDecode(strings.TrimPrefix(token, oauthStartVersion))
	if err != nil {
		return nil, errors.New("invalid OAuth start token encoding")
	}
	plain, err := crypto.DecryptSecret(key, hex.EncodeToString(ctBytes))
	if err != nil {
		return nil, errors.New("invalid OAuth start token")
	}
	var st browserStartState
	if err := json.Unmarshal([]byte(plain), &st); err != nil {
		return nil, errors.New("invalid OAuth start token payload")
	}
	if st.Exp <= 0 || m.nowTime().After(time.Unix(st.Exp, 0).Add(oauthStateClockSkew)) {
		return nil, errors.New("expired OAuth start token")
	}
	if st.AuthorizeURL == "" || st.BrowserNonce == "" || st.UserCodeHash == "" {
		return nil, errors.New("incomplete OAuth start token")
	}
	return &st, nil
}

func randomURLToken(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return base64.RawURLEncoding.EncodeToString(buf)
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func hashOAuthNonce(nonce string) string {
	sum := sha256.Sum256([]byte(nonce))
	return hex.EncodeToString(sum[:])
}

// OAuthBrowserNonceCookieName returns the flow-scoped cookie name bound to nonce so parallel
// authorization tabs do not overwrite each other's browser binding cookie.
func OAuthBrowserNonceCookieName(nonce string) string {
	if nonce == "" {
		return OAuthBrowserNonceCookie
	}
	return OAuthBrowserNonceCookiePrefix + hashOAuthNonce(nonce)[:16]
}

// IsOAuthBrowserNonceCookie reports whether name is an OAuth browser nonce cookie.
func IsOAuthBrowserNonceCookie(name string) bool {
	return name == OAuthBrowserNonceCookie || strings.HasPrefix(name, OAuthBrowserNonceCookiePrefix)
}

// CallbackNonceCookieName derives the flow-scoped browser nonce cookie name from stateToken,
// or returns "" if stateToken cannot be decrypted.
func (m *OAuthManager) CallbackNonceCookieName(stateToken string) string {
	st, err := m.decryptState(stateToken)
	if err != nil || len(st.BrowserNonceHash) < 16 {
		return ""
	}
	return OAuthBrowserNonceCookiePrefix + st.BrowserNonceHash[:16]
}

const oauthUserCodeAlphabet = "ABCDEFGH" + "JKLMNPQR" + "STUVWXYZ" + "23456789"

func normalizeOAuthUserCode(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	code = strings.NewReplacer("-", "", " ", "", "_", "").Replace(code)
	return code
}

func newOAuthUserCode() (code, hash string, err error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	var b strings.Builder
	for i, v := range buf {
		if i == 4 {
			b.WriteByte('-')
		}
		b.WriteByte(oauthUserCodeAlphabet[int(v)%len(oauthUserCodeAlphabet)])
	}
	code = b.String()
	return code, hashOAuthNonce(normalizeOAuthUserCode(code)), nil
}

// StartOAuth begins an OAuth 2.1 PKCE authorization flow (Static OAuth or Dynamic Client Registration)
// for a Member connecting their personal account to an Integration.
// It returns the provider authorizeURL and a cryptographically random browserNonce whose SHA-256
// hash is bound inside the encrypted state parameter so callbacks can only be completed by the
// browser that initiated the flow.
func (m *OAuthManager) StartOAuth(
	ctx context.Context,
	orgID, userID, integrationName, reqOrigin, returnTo string,
) (authorizeURL string, browserNonce string, err error) {
	it, err := m.store.CachedIntegration(ctx, orgID, integrationName)
	if err != nil {
		return "", "", err
	}
	if it == nil || !it.Enabled {
		return "", "", errors.New("integration is not enabled")
	}
	if !integrationAllowsMemberAuth(it) {
		return "", "", errors.New("This integration only supports shared organization connections")
	}
	if !it.MemberAuth.Enabled {
		return "", "", errors.New("integration does not have personal authentication enabled")
	}
	if it.MemberAuth.Method == "personal_token" {
		return "", "", errors.New("integration uses personal access tokens rather than OAuth")
	}
	targetURL := firstNonEmpty(it.MemberAuth.URLOverride, it.URL)
	oauthCfg := it.MemberAuth.OAuthConfig
	if oauthCfg.ClientID == "" && oauthCfg.AuthorizationURL == "" && oauthCfg.TokenURL == "" && len(oauthCfg.Scopes) == 0 {
		oauthCfg = it.OAuthConfig
	}
	if targetURL == "" && oauthCfg.AuthorizationURL == "" {
		return "", "", errors.New("integration has no upstream URL or OAuth authorization endpoint configured")
	}

	redirectURI := m.callbackURL(reqOrigin)
	authEndpoint := strings.TrimSpace(oauthCfg.AuthorizationURL)
	tokenEndpoint := strings.TrimSpace(oauthCfg.TokenURL)
	resource := ""
	scope := strings.Join(oauthCfg.Scopes, " ")
	var regEndpoint string

	if authEndpoint == "" || tokenEndpoint == "" {
		meta, derr := mcp.DiscoverOAuth(ctx, targetURL, m.mcpClient, m.policy)
		if derr != nil {
			slog.Warn("oauth metadata discovery failed",
				"integration", integrationName,
				"org_id", orgID,
				"user_id", userID,
				"reason", mcp.OAuthDiscoveryReason(derr),
			)
			return "", "", fmt.Errorf("discover OAuth metadata: %w", derr)
		}
		if meta == nil {
			return "", "", errors.New("MCP server does not require OAuth; use shared mode instead")
		}
		if authEndpoint == "" {
			authEndpoint = meta.AuthorizationEndpoint
		}
		if tokenEndpoint == "" {
			tokenEndpoint = meta.TokenEndpoint
		}
		resource = meta.Resource
		if scope == "" {
			scope = meta.Scope
		}
		regEndpoint = meta.RegistrationEndpoint
	}

	clientID := strings.TrimSpace(oauthCfg.ClientID)
	staticClient := clientID != ""
	dcrClientSecret := ""
	if !staticClient {
		if it.MemberAuth.Method == "oauth_static" || oauthCfg.StaticOAuthRequired {
			return "", "", errors.New("administrator must configure static OAuth client credentials before connecting")
		}
		if regEndpoint == "" {
			return "", "", errors.New("OAuth server does not advertise dynamic client registration; configure static client_id")
		}
		clientID, dcrClientSecret, err = m.resolveOrRegisterDCRClient(ctx, orgID, it.Name, regEndpoint, redirectURI)
		if err != nil {
			return "", "", err
		}
	}

	verifier := randomURLToken(32)
	browserNonce = randomURLToken(32)
	statePayload := pendingOAuthState{
		OrgID:            orgID,
		UserID:           userID,
		IntegrationName:  it.Name,
		CodeVerifier:     verifier,
		ClientID:         clientID,
		StaticClient:     staticClient,
		DCRClientSecret:  dcrClientSecret,
		TokenURL:         tokenEndpoint,
		Resource:         resource,
		RedirectURI:      redirectURI,
		ReturnTo:         returnTo,
		BrowserNonceHash: hashOAuthNonce(browserNonce),
		Exp:              m.nowTime().Add(oauthStateTTL).Unix(),
	}
	stateToken, err := m.encryptState(statePayload)
	if err != nil {
		return "", "", fmt.Errorf("encrypt OAuth state: %w", err)
	}

	u, err := url.Parse(authEndpoint)
	if err != nil {
		return "", "", fmt.Errorf("invalid authorization endpoint: %w", err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("code_challenge", pkceChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	q.Set("state", stateToken)
	if scope != "" {
		q.Set("scope", scope)
	}
	if resource != "" {
		q.Set("resource", resource)
	}
	if strings.EqualFold(u.Hostname(), "accounts.google.com") {
		if q.Get("access_type") == "" {
			q.Set("access_type", "offline")
		}
		if q.Get("prompt") == "" {
			q.Set("prompt", "consent")
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), browserNonce, nil
}

// CompleteOAuth decrypts and verifies the encrypted OAuth state and initiating browser nonce,
// exchanges the authorization code for tokens, stores the encrypted bundle in
// member_integration_connections, and returns the redirect path, integration slug, orgID, and userID.
func (m *OAuthManager) CompleteOAuth(ctx context.Context, stateToken, code, oauthErr, browserNonce string) (returnTo string, integrationName string, orgID string, userID string, err error) {
	if stateToken == "" {
		return "", "", "", "", errors.New("missing OAuth state")
	}
	st, err := m.decryptState(stateToken)
	if err != nil {
		return "", "", "", "", errors.New("invalid or expired OAuth state")
	}
	returnTo = st.ReturnTo
	if returnTo == "" || !strings.HasPrefix(returnTo, "/") || (len(returnTo) > 1 && (returnTo[1] == '/' || returnTo[1] == '\\')) {
		returnTo = "/connections"
	}
	browserNonce = strings.TrimSpace(browserNonce)
	if st.BrowserNonceHash == "" || browserNonce == "" ||
		subtle.ConstantTimeCompare([]byte(hashOAuthNonce(browserNonce)), []byte(st.BrowserNonceHash)) != 1 {
		return returnTo, st.IntegrationName, "", "", errors.New("session_mismatch")
	}
	if oauthErr != "" {
		if !st.StaticClient && isInvalidDCRClientOAuthCode(oauthErr) {
			_ = m.store.DeleteDCRClientByClientID(ctx, st.OrgID, st.IntegrationName, st.ClientID)
		}
		_ = m.store.UpsertMemberConnection(ctx, st.OrgID, st.UserID, st.IntegrationName, "error", "", oauthErr, nil, nil)
		return returnTo, st.IntegrationName, st.OrgID, st.UserID, fmt.Errorf("OAuth provider rejected authorization: %s", oauthErr)
	}
	if code == "" {
		return returnTo, st.IntegrationName, st.OrgID, st.UserID, errors.New("missing OAuth authorization code")
	}

	clientID := st.ClientID
	clientSecret := ""
	if st.StaticClient {
		it, ierr := m.store.CachedIntegration(ctx, st.OrgID, st.IntegrationName)
		if ierr != nil {
			return returnTo, st.IntegrationName, st.OrgID, st.UserID, ierr
		}
		if it == nil || !it.Enabled || !integrationAllowsMemberAuth(it) || !it.MemberAuth.Enabled {
			return returnTo, st.IntegrationName, st.OrgID, st.UserID, errors.New("integration is not enabled")
		}
		oauthCfg := it.MemberAuth.OAuthConfig
		if oauthCfg.ClientID == "" && oauthCfg.AuthorizationURL == "" && oauthCfg.TokenURL == "" && len(oauthCfg.Scopes) == 0 {
			oauthCfg = it.OAuthConfig
		}
		if cfgClientID := strings.TrimSpace(oauthCfg.ClientID); cfgClientID != "" {
			clientID = cfgClientID
		}
		var serr error
		clientSecret, serr = m.store.CachedMemberOAuthSecret(ctx, st.OrgID, st.IntegrationName)
		if serr != nil {
			return returnTo, st.IntegrationName, st.OrgID, st.UserID, serr
		}
	} else {
		clientSecret = st.DCRClientSecret
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", st.RedirectURI)
	form.Set("client_id", clientID)
	form.Set("code_verifier", st.CodeVerifier)
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	if st.Resource != "" {
		form.Set("resource", st.Resource)
	}

	tokResp, err := mcp.OAuthPostForm(ctx, st.TokenURL, form, m.httpClient, m.policy)
	if err != nil {
		if !st.StaticClient && isInvalidDCRClientError(err) {
			_ = m.store.DeleteDCRClientByClientID(ctx, st.OrgID, st.IntegrationName, clientID)
		}
		_ = m.store.UpsertMemberConnection(ctx, st.OrgID, st.UserID, st.IntegrationName, "error", "", err.Error(), nil, nil)
		return returnTo, st.IntegrationName, st.OrgID, st.UserID, fmt.Errorf("OAuth token exchange failed: %w", err)
	}
	accessToken, _ := tokResp["access_token"].(string)
	if accessToken == "" {
		return returnTo, st.IntegrationName, st.OrgID, st.UserID, errors.New("OAuth token response missing access_token")
	}
	refreshToken, _ := tokResp["refresh_token"].(string)
	tokenType := normalizeOAuthTokenType(stringField(tokResp, "token_type"))
	scope, _ := tokResp["scope"].(string)
	expiresAt := parseOAuthExpiresAt(m.nowTime(), tokResp)

	bundle := MemberOAuthBundle{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		TokenURL:     st.TokenURL,
		Resource:     st.Resource,
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    tokenType,
		Scope:        scope,
		ExpiresAt:    expiresAt,
	}
	rawBundle, _ := json.Marshal(bundle)
	if err := m.store.UpsertMemberConnection(ctx, st.OrgID, st.UserID, st.IntegrationName, "connected", "", "", rawBundle, nil); err != nil {
		return returnTo, st.IntegrationName, st.OrgID, st.UserID, err
	}
	return returnTo, st.IntegrationName, st.OrgID, st.UserID, nil
}

// memberCredentialVersion captures the encrypted credential bytes of the exact
// member_integration_connections row used to build upstream headers so subsequent
// probe writes can compare-and-swap without clobbering replaced credentials.
type memberCredentialVersion struct {
	oauthEnc   []byte
	headersEnc []byte
}

func credentialVersionFromRow(conn *MemberConnectionRow) memberCredentialVersion {
	if conn == nil {
		return memberCredentialVersion{}
	}
	return memberCredentialVersion{
		oauthEnc:   append([]byte(nil), conn.OAuthEnc...),
		headersEnc: append([]byte(nil), conn.HeadersEnc...),
	}
}

// ResolveMemberHeaders returns decrypted Authorization / custom headers for one Member's personal connection,
// automatically refreshing expired OAuth access tokens under a per-(org, user, integration) lock
// (in-process mutex plus PostgreSQL advisory lock when a DB pool is available).
func (m *OAuthManager) ResolveMemberHeaders(
	ctx context.Context,
	orgID, userID, integrationName string,
	forceRefresh bool,
) (map[string]string, error) {
	headers, _, err := m.resolveMemberHeaders(ctx, orgID, userID, integrationName, forceRefresh, "")
	return headers, err
}

func (m *OAuthManager) resolveMemberHeadersWithVersion(
	ctx context.Context,
	orgID, userID, integrationName string,
	forceRefresh bool,
) (map[string]string, memberCredentialVersion, error) {
	return m.resolveMemberHeaders(ctx, orgID, userID, integrationName, forceRefresh, "")
}

// ResolveMemberHeadersIfStale refreshes a Member's OAuth token after an upstream 401 ONLY if
// the persisted access token still matches failedAuthHeader. When another concurrent caller or
// replica has already rotated the token before this caller acquires the lock (or even before it
// reads PostgreSQL), it returns the newly persisted credentials without re-sending a single-use
// refresh token.
func (m *OAuthManager) ResolveMemberHeadersIfStale(
	ctx context.Context,
	orgID, userID, integrationName, failedAuthHeader string,
) (map[string]string, error) {
	failedToken := extractAuthHeaderToken(failedAuthHeader)
	headers, _, err := m.resolveMemberHeaders(ctx, orgID, userID, integrationName, true, failedToken)
	return headers, err
}

func (m *OAuthManager) resolveMemberHeadersIfStaleWithVersion(
	ctx context.Context,
	orgID, userID, integrationName, failedAuthHeader string,
) (map[string]string, memberCredentialVersion, error) {
	failedToken := extractAuthHeaderToken(failedAuthHeader)
	return m.resolveMemberHeaders(ctx, orgID, userID, integrationName, true, failedToken)
}

func extractAuthHeaderToken(authHeader string) string {
	authHeader = strings.TrimSpace(authHeader)
	if authHeader == "" {
		return ""
	}
	if _, token, ok := strings.Cut(authHeader, " "); ok {
		return strings.TrimSpace(token)
	}
	return authHeader
}

func (m *OAuthManager) resolveMemberHeaders(
	ctx context.Context,
	orgID, userID, integrationName string,
	forceRefresh bool,
	failedAccessToken string,
) (map[string]string, memberCredentialVersion, error) {
	var (
		conn *MemberConnectionRow
		err  error
	)
	if forceRefresh {
		conn, err = m.store.GetMemberConnection(ctx, orgID, userID, integrationName)
	} else {
		conn, err = m.store.GetCachedMemberConnection(ctx, orgID, userID, integrationName)
	}
	if err != nil {
		return nil, memberCredentialVersion{}, err
	}
	if conn == nil || conn.Status == "disconnected" {
		return nil, memberCredentialVersion{}, fmt.Errorf("personal connection required for %s", integrationName)
	}
	if conn.Status == "expired" || conn.Status == "error" {
		if len(conn.OAuthEnc) == 0 {
			return nil, memberCredentialVersion{}, fmt.Errorf("reconnect personal %s", integrationName)
		}
	}
	creds := credentialVersionFromRow(conn)

	headers, err := m.decodeMemberHeaders(conn)
	if err != nil {
		return nil, memberCredentialVersion{}, err
	}
	if len(conn.OAuthEnc) == 0 {
		if len(headers) == 0 {
			return nil, memberCredentialVersion{}, fmt.Errorf("no credentials stored for %q", integrationName)
		}
		return headers, creds, nil
	}

	bundle, err := m.decodeMemberOAuthBundle(conn)
	if err != nil {
		return nil, memberCredentialVersion{}, err
	}
	origAccessToken := bundle.AccessToken
	origRefreshToken := bundle.RefreshToken
	if failedAccessToken != "" {
		// If a concurrent caller already rotated the token before our initial read,
		// reuse the fresh persisted token immediately without acquiring a refresh lock.
		if conn.Status == "connected" && bundle.AccessToken != "" && bundle.AccessToken != failedAccessToken && !m.bundleExpiring(bundle) {
			origAccessToken = failedAccessToken
			forceRefresh = false
		} else {
			origAccessToken = failedAccessToken
		}
	}
	needsRefresh := forceRefresh || m.bundleExpiring(bundle)
	if needsRefresh && bundle.RefreshToken != "" && bundle.TokenURL != "" {
		refreshedHeaders, refreshedBundle, refreshedCreds, err := m.refreshMemberBundle(
			ctx,
			orgID,
			userID,
			integrationName,
			forceRefresh,
			origAccessToken,
			origRefreshToken,
		)
		if err != nil {
			return nil, memberCredentialVersion{}, err
		}
		headers = refreshedHeaders
		bundle = refreshedBundle
		creds = refreshedCreds
	}
	if bundle == nil {
		if len(headers) == 0 {
			return nil, memberCredentialVersion{}, fmt.Errorf("no credentials stored for %q", integrationName)
		}
		return headers, creds, nil
	}
	if bundle.AccessToken == "" {
		return nil, memberCredentialVersion{}, fmt.Errorf("personal connection for %q needs re-authorization", integrationName)
	}
	headers["Authorization"] = normalizeOAuthTokenType(bundle.TokenType) + " " + bundle.AccessToken
	return headers, creds, nil
}

func normalizeOAuthTokenType(tt string) string {
	tt = strings.TrimSpace(tt)
	if tt == "" || strings.EqualFold(tt, "bearer") {
		return "Bearer"
	}
	return tt
}

func stringField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

func parsePositiveInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		if x > 0 {
			return int64(x), true
		}
	case int64:
		if x > 0 {
			return x, true
		}
	case int:
		if x > 0 {
			return int64(x), true
		}
	case json.Number:
		if n, err := x.Int64(); err == nil && n > 0 {
			return n, true
		}
		if f, err := x.Float64(); err == nil && f > 0 {
			return int64(f), true
		}
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			return n, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			return int64(f), true
		}
	}
	return 0, false
}

// parseOAuthExpiresAt extracts the access token expiration Unix timestamp from an
// OAuth token response, accepting numeric or string expires_in (and falling back
// to an absolute Unix timestamp in expires, as returned by Bitrix24).
func parseOAuthExpiresAt(now time.Time, tokResp map[string]any) int64 {
	if expIn, ok := parsePositiveInt64(tokResp["expires_in"]); ok {
		return now.Unix() + expIn
	}
	if expTs, ok := parsePositiveInt64(tokResp["expires"]); ok {
		return expTs
	}
	return 0
}

func (m *OAuthManager) bundleExpiring(bundle *MemberOAuthBundle) bool {
	return bundle != nil && bundle.ExpiresAt > 0 && m.nowTime().Unix() >= bundle.ExpiresAt-60
}

func (m *OAuthManager) decodeMemberHeaders(conn *MemberConnectionRow) (map[string]string, error) {
	headers := map[string]string{}
	if conn == nil || len(conn.HeadersEnc) == 0 {
		return headers, nil
	}
	plain, err := m.store.DecryptMemberSecret(conn.HeadersEnc)
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(plain), &headers)
	return headers, nil
}

func (m *OAuthManager) decodeMemberOAuthBundle(conn *MemberConnectionRow) (*MemberOAuthBundle, error) {
	if conn == nil || len(conn.OAuthEnc) == 0 {
		return nil, nil
	}
	plain, err := m.store.DecryptMemberSecret(conn.OAuthEnc)
	if err != nil {
		return nil, err
	}
	var bundle MemberOAuthBundle
	if err := json.Unmarshal([]byte(plain), &bundle); err != nil {
		return nil, err
	}
	return &bundle, nil
}

func (m *OAuthManager) acquireAdvisoryLock(ctx context.Context, prefix, key string) (*pgxpool.Conn, func(), error) {
	if m.store == nil || m.store.Pool() == nil {
		return nil, func() {}, nil
	}
	pgConn, err := m.store.Pool().Acquire(ctx)
	if err != nil {
		return nil, nil, err
	}
	lockKey := prefix + key
	if _, err := pgConn.Exec(ctx, "SELECT pg_advisory_lock(hashtextextended($1, 0))", lockKey); err != nil {
		pgConn.Release()
		return nil, nil, err
	}
	return pgConn, func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, uerr := pgConn.Exec(unlockCtx, "SELECT pg_advisory_unlock(hashtextextended($1, 0))", lockKey); uerr != nil {
			_ = pgConn.Conn().Close(unlockCtx)
		}
		pgConn.Release()
	}, nil
}

func (m *OAuthManager) acquireRefreshAdvisoryLock(ctx context.Context, key string) (*pgxpool.Conn, func(), error) {
	return m.acquireAdvisoryLock(ctx, "guild-gateway-oauth-refresh:", key)
}

func dcrClientCacheKey(regEndpoint, redirectURI string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(regEndpoint) + "\x00" + strings.TrimSpace(redirectURI)))
	return "dcr:" + hex.EncodeToString(sum[:])
}

func (m *OAuthManager) dcrClientValid(c *CachedDCRClient, regEndpoint, redirectURI string) bool {
	if c == nil || strings.TrimSpace(c.ClientID) == "" {
		return false
	}
	if c.RegistrationEndpoint != regEndpoint || c.RedirectURI != redirectURI {
		return false
	}
	if c.ClientSecretExpiresAt > 0 && m.nowTime().Unix() >= c.ClientSecretExpiresAt-60 {
		return false
	}
	return true
}

// resolveOrRegisterDCRClient returns a cached RFC 7591 dynamic client registration for
// (org, integration, registration_endpoint, redirect_uri), registering once under a
// per-key mutex and PostgreSQL advisory lock when no valid cached registration exists.
func (m *OAuthManager) resolveOrRegisterDCRClient(
	ctx context.Context,
	orgID, integrationName, regEndpoint, redirectURI string,
) (string, string, error) {
	cacheKey := dcrClientCacheKey(regEndpoint, redirectURI)
	lockKey := orgID + ":" + integrationName + ":" + cacheKey
	mu := m.lockFor("dcr:" + lockKey)
	mu.Lock()
	defer mu.Unlock()

	pgConn, unlockAdvisory, err := m.acquireAdvisoryLock(ctx, "guild-gateway-oauth-dcr:", lockKey)
	if err != nil {
		return "", "", fmt.Errorf("acquire OAuth DCR lock: %w", err)
	}
	defer unlockAdvisory()

	if cached, gerr := m.store.GetDCRClientOnConn(ctx, pgConn, orgID, integrationName, cacheKey); gerr == nil && m.dcrClientValid(cached, regEndpoint, redirectURI) {
		return cached.ClientID, cached.ClientSecret, nil
	}

	regResp, err := mcp.OAuthPostJSON(ctx, regEndpoint, map[string]any{
		"client_name":                "Guild",
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	}, m.httpClient, m.policy)
	if err != nil {
		return "", "", fmt.Errorf("OAuth dynamic client registration failed: %w", err)
	}
	clientID, _ := regResp["client_id"].(string)
	clientSecret, _ := regResp["client_secret"].(string)
	if strings.TrimSpace(clientID) == "" {
		return "", "", errors.New("OAuth registration response missing client_id")
	}
	var secretExpiresAt int64
	if expVal, ok := regResp["client_secret_expires_at"].(float64); ok && expVal > 0 {
		secretExpiresAt = int64(expVal)
	}
	record := CachedDCRClient{
		ClientID:              clientID,
		ClientSecret:          clientSecret,
		ClientSecretExpiresAt: secretExpiresAt,
		RegistrationEndpoint:  regEndpoint,
		RedirectURI:           redirectURI,
	}
	persistCtx, cancelPersist := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelPersist()
	if perr := m.store.PutDCRClientOnConn(persistCtx, pgConn, orgID, integrationName, cacheKey, record); perr != nil {
		slog.Warn("failed to persist cached OAuth DCR client", "integration", integrationName, "err", perr)
	}
	return clientID, clientSecret, nil
}

func (m *OAuthManager) refreshMemberBundle(
	ctx context.Context,
	orgID, userID, integrationName string,
	forceRefresh bool,
	origAccessToken, origRefreshToken string,
) (map[string]string, *MemberOAuthBundle, memberCredentialVersion, error) {
	key := orgID + ":" + userID + ":" + integrationName
	mu := m.lockFor(key)
	mu.Lock()
	defer mu.Unlock()

	pgConn, unlockAdvisory, err := m.acquireRefreshAdvisoryLock(ctx, key)
	if err != nil {
		return nil, nil, memberCredentialVersion{}, fmt.Errorf("acquire OAuth refresh lock: %w", err)
	}
	defer unlockAdvisory()

	// Re-read the latest persisted credentials from PostgreSQL on the SAME advisory-lock
	// connection so concurrent callers or replicas reuse a newly refreshed token instead of
	// replaying an already-rotated single-use refresh token, and without borrowing a second
	// pool connection.
	conn, err := m.store.GetMemberConnectionOnConn(ctx, pgConn, orgID, userID, integrationName)
	if err != nil {
		return nil, nil, memberCredentialVersion{}, err
	}
	if conn == nil || conn.Status == "disconnected" {
		return nil, nil, memberCredentialVersion{}, fmt.Errorf("personal connection required for %s", integrationName)
	}
	if (conn.Status == "expired" || conn.Status == "error") && len(conn.OAuthEnc) == 0 {
		return nil, nil, memberCredentialVersion{}, fmt.Errorf("reconnect personal %s", integrationName)
	}
	creds := credentialVersionFromRow(conn)

	headers, err := m.decodeMemberHeaders(conn)
	if err != nil {
		return nil, nil, memberCredentialVersion{}, err
	}
	if len(conn.OAuthEnc) == 0 {
		return headers, nil, creds, nil
	}
	observedOAuthEnc := append([]byte(nil), conn.OAuthEnc...)

	bundle, err := m.decodeMemberOAuthBundle(conn)
	if err != nil {
		return nil, nil, memberCredentialVersion{}, err
	}

	latestExpiring := m.bundleExpiring(bundle)
	alreadyRefreshed := conn.Status == "connected" &&
		bundle.AccessToken != "" &&
		!latestExpiring &&
		(bundle.AccessToken != origAccessToken ||
			(origRefreshToken != "" && bundle.RefreshToken != origRefreshToken))

	stillNeedsRefresh := latestExpiring || (forceRefresh && !alreadyRefreshed)
	if !stillNeedsRefresh || bundle.RefreshToken == "" || bundle.TokenURL == "" {
		if !stillNeedsRefresh {
			m.store.InvalidateMemberConnections(orgID, userID)
		}
		return headers, bundle, creds, nil
	}

	return m.executeRefreshLocked(ctx, pgConn, orgID, userID, integrationName, conn, headers, bundle, observedOAuthEnc)
}

// executeRefreshLocked performs the upstream refresh_token grant and persists the
// rotated bundle under a detached timeout context so caller cancellation cannot
// burn a single-use rotating refresh token (e.g. Atlassian, GitLab) mid-flight.
func (m *OAuthManager) executeRefreshLocked(
	ctx context.Context,
	pgConn *pgxpool.Conn,
	orgID, userID, integrationName string,
	conn *MemberConnectionRow,
	headers map[string]string,
	bundle *MemberOAuthBundle,
	observedOAuthEnc []byte,
) (map[string]string, *MemberOAuthBundle, memberCredentialVersion, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, memberCredentialVersion{}, err
	}
	refreshCtx, cancelRefresh := context.WithTimeout(context.WithoutCancel(ctx), oauthRefreshPersistTimeout)
	defer cancelRefresh()

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", bundle.RefreshToken)
	form.Set("client_id", bundle.ClientID)
	if bundle.ClientSecret != "" {
		form.Set("client_secret", bundle.ClientSecret)
	}
	if bundle.Resource != "" {
		form.Set("resource", bundle.Resource)
	}
	tokResp, rerr := mcp.OAuthPostForm(refreshCtx, bundle.TokenURL, form, m.httpClient, m.policy)
	if rerr != nil {
		if isInvalidDCRClientError(rerr) {
			_ = m.store.DeleteDCRClientByClientIDOnConn(refreshCtx, pgConn, orgID, integrationName, bundle.ClientID)
		}
		if isTerminalOAuthRefreshError(rerr) {
			_, _ = m.store.UpdateMemberConnectionIfUnchangedOnConn(
				refreshCtx, pgConn, orgID, userID, integrationName, observedOAuthEnc,
				"expired", conn.AccountLabel, rerr.Error(), nil, nil,
			)
			return nil, nil, memberCredentialVersion{}, fmt.Errorf("OAuth token refresh failed for %q (reconnect required): %w", integrationName, rerr)
		}
		// Keep status='connected' on transient provider/network errors (429, 5xx, timeouts)
		// so subsequent tool calls retry token refresh automatically once the provider recovers.
		return nil, nil, memberCredentialVersion{}, fmt.Errorf("OAuth token refresh temporarily failed for %q: %w", integrationName, rerr)
	}
	if newAT, _ := tokResp["access_token"].(string); newAT != "" {
		bundle.AccessToken = newAT
		if newRT, _ := tokResp["refresh_token"].(string); newRT != "" {
			bundle.RefreshToken = newRT
		}
		if newTT, _ := tokResp["token_type"].(string); newTT != "" {
			bundle.TokenType = normalizeOAuthTokenType(newTT)
		}
		bundle.ExpiresAt = parseOAuthExpiresAt(m.nowTime(), tokResp)
		raw, _ := json.Marshal(bundle)
		_, uerr := m.store.UpdateMemberConnectionIfUnchangedOnConn(
			refreshCtx, pgConn, orgID, userID, integrationName, observedOAuthEnc,
			"connected", conn.AccountLabel, "", raw, nil,
		)
		if uerr != nil {
			return nil, nil, memberCredentialVersion{}, uerr
		}
		latest, lerr := m.store.GetMemberConnectionOnConn(refreshCtx, pgConn, orgID, userID, integrationName)
		if lerr != nil {
			return nil, nil, memberCredentialVersion{}, lerr
		}
		if latest == nil || latest.Status == "disconnected" {
			return nil, nil, memberCredentialVersion{}, fmt.Errorf("personal connection required for %s", integrationName)
		}
		latestHeaders, herr := m.decodeMemberHeaders(latest)
		if herr != nil {
			return nil, nil, memberCredentialVersion{}, herr
		}
		latestBundle, berr := m.decodeMemberOAuthBundle(latest)
		if berr != nil {
			return nil, nil, memberCredentialVersion{}, berr
		}
		return latestHeaders, latestBundle, credentialVersionFromRow(latest), nil
	}
	return nil, nil, memberCredentialVersion{}, fmt.Errorf("OAuth token refresh response for %q missing access_token", integrationName)
}

// keepAliveMemberBundle refreshes one connected OAuth grant under the shared
// advisory lock only if it is still expiring or older than maxAge after re-reading
// from PostgreSQL, preventing duplicate rotations across replicas.
func (m *OAuthManager) keepAliveMemberBundle(
	ctx context.Context,
	orgID, userID, integrationName string,
	maxAge time.Duration,
) (bool, error) {
	key := orgID + ":" + userID + ":" + integrationName
	mu := m.lockFor(key)
	mu.Lock()
	defer mu.Unlock()

	pgConn, unlockAdvisory, err := m.acquireRefreshAdvisoryLock(ctx, key)
	if err != nil {
		return false, fmt.Errorf("acquire OAuth keep-alive lock: %w", err)
	}
	defer unlockAdvisory()

	conn, err := m.store.GetMemberConnectionOnConn(ctx, pgConn, orgID, userID, integrationName)
	if err != nil || conn == nil || conn.Status != "connected" || len(conn.OAuthEnc) == 0 {
		return false, err
	}
	bundle, err := m.decodeMemberOAuthBundle(conn)
	if err != nil || bundle == nil || bundle.RefreshToken == "" || bundle.TokenURL == "" {
		return false, err
	}
	if !m.bundleExpiring(bundle) && m.nowTime().Sub(conn.UpdatedAt) < maxAge {
		return false, nil
	}
	headers, err := m.decodeMemberHeaders(conn)
	if err != nil {
		return false, err
	}
	observedOAuthEnc := append([]byte(nil), conn.OAuthEnc...)
	if _, _, _, err := m.executeRefreshLocked(ctx, pgConn, orgID, userID, integrationName, conn, headers, bundle, observedOAuthEnc); err != nil {
		return false, err
	}
	return true, nil
}

// KeepAlivePass refreshes all connected OAuth member connections that have not
// been refreshed within maxAge. Safe across multiple gateway replicas.
func (m *OAuthManager) KeepAlivePass(ctx context.Context, maxAge time.Duration) (refreshed, failed int) {
	if m == nil || m.store == nil || maxAge <= 0 {
		return 0, 0
	}
	candidates, err := m.store.ListConnectedOAuthMemberConnections(ctx, maxAge)
	if err != nil {
		return 0, 1
	}
	for _, conn := range candidates {
		if ctx.Err() != nil {
			break
		}
		bundle, berr := m.decodeMemberOAuthBundle(&conn)
		if berr != nil || bundle == nil || bundle.RefreshToken == "" || bundle.TokenURL == "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, oauthRefreshPersistTimeout)
		ok, rerr := m.keepAliveMemberBundle(callCtx, conn.OrgID, conn.UserID, conn.IntegrationName, maxAge)
		cancel()
		if rerr != nil {
			failed++
		} else if ok {
			refreshed++
		}
		select {
		case <-ctx.Done():
			return refreshed, failed
		case <-time.After(200 * time.Millisecond):
		}
	}
	return refreshed, failed
}

// StartKeepAlive starts a background loop that keeps connected personal OAuth
// grants refreshed at least once every interval (e.g. 4h), ticking frequently
// enough (every 30m for a 4h window) that stale grants refresh promptly.
func (m *OAuthManager) StartKeepAlive(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	if m == nil || m.store == nil || interval <= 0 {
		return
	}
	tickInterval := interval / 8
	if tickInterval > 30*time.Minute {
		tickInterval = 30 * time.Minute
	}
	if tickInterval < 5*time.Minute && interval >= 5*time.Minute {
		tickInterval = 5 * time.Minute
	}
	if tickInterval <= 0 {
		tickInterval = interval
	}
	go func() {
		initialDelay := time.Minute
		if tickInterval < initialDelay {
			initialDelay = tickInterval
		}
		timer := time.NewTimer(initialDelay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		run := func() {
			refreshed, failed := m.KeepAlivePass(ctx, interval)
			if logger != nil && (refreshed > 0 || failed > 0) {
				logger.Info("oauth keep-alive pass complete", "refreshed", refreshed, "failed", failed, "max_age", interval)
			}
		}
		run()
		ticker := time.NewTicker(tickInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				run()
			}
		}
	}()
}

func (m *OAuthManager) lockFor(key string) *sync.Mutex {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	if m.inFlight[key] == nil {
		m.inFlight[key] = &sync.Mutex{}
	}
	return m.inFlight[key]
}

// isTerminalOAuthRefreshError returns true ONLY when the OAuth token endpoint
// explicitly rejected the stored credentials (e.g. HTTP 400/401/403 with
// invalid_grant / invalid_client / unauthorized_client / invalid_token).
// Transient network errors, timeouts, HTTP 408/429/5xx, and RFC 6749 transient
// error codes (temporarily_unavailable, server_error, slow_down) return false so
// the connection remains status='connected' and retries automatically.
func isTerminalOAuthRefreshError(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *mcp.OAuthHTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	if httpErr.StatusCode == http.StatusRequestTimeout ||
		httpErr.StatusCode == http.StatusTooManyRequests ||
		httpErr.StatusCode >= 500 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(httpErr.OAuthError)) {
	case "temporarily_unavailable", "server_error", "slow_down":
		return false
	case "invalid_grant", "invalid_client", "unauthorized_client", "invalid_token", "access_denied", "revoked", "wrong_client", "expired_token", "not_installed":
		return true
	}
	return httpErr.StatusCode == http.StatusBadRequest ||
		httpErr.StatusCode == http.StatusUnauthorized ||
		httpErr.StatusCode == http.StatusForbidden
}

func isInvalidDCRClientOAuthCode(code string) bool {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "invalid_client", "unauthorized_client":
		return true
	default:
		return false
	}
}

func isInvalidDCRClientError(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *mcp.OAuthHTTPError
	if !errors.As(err, &httpErr) {
		return false
	}
	return isInvalidDCRClientOAuthCode(httpErr.OAuthError)
}
