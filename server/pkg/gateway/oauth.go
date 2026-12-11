package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/mcp"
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

type pendingOAuthState struct {
	OrgID           string `json:"org_id"`
	UserID          string `json:"user_id"`
	IntegrationName string `json:"integration_name"`
	CodeVerifier    string `json:"code_verifier"`
	ClientID        string `json:"client_id"`
	ClientSecret    string `json:"client_secret,omitempty"`
	TokenURL        string `json:"token_url"`
	Resource        string `json:"resource,omitempty"`
	RedirectURI     string `json:"redirect_uri"`
	ReturnTo        string `json:"return_to,omitempty"`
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
		httpClient:  &http.Client{Timeout: 20 * time.Second},
		policy:      policy,
		stateSecret: stateSecret,
		publicBase:  strings.TrimRight(publicBase, "/"),
		inFlight:    make(map[string]*sync.Mutex),
	}
}

func (m *OAuthManager) callbackURL(reqOrigin string) string {
	base := m.publicBase
	if base == "" {
		base = strings.TrimRight(reqOrigin, "/")
	}
	return base + "/oauth/mcp/callback"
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

// StartOAuth begins an OAuth 2.1 PKCE authorization flow (Static OAuth or Dynamic Client Registration)
// for a Member connecting their personal account to an Integration.
func (m *OAuthManager) StartOAuth(
	ctx context.Context,
	orgID, userID, integrationName, reqOrigin, returnTo string,
) (authorizeURL string, err error) {
	it, err := m.store.CachedIntegration(ctx, orgID, integrationName)
	if err != nil {
		return "", err
	}
	if it == nil || !it.Enabled {
		return "", errors.New("integration is not enabled")
	}
	if !integrationAllowsMemberAuth(it) {
		return "", errors.New("This integration only supports shared organization connections")
	}
	if !it.MemberAuth.Enabled {
		return "", errors.New("integration does not have personal authentication enabled")
	}
	if it.MemberAuth.Method == "personal_token" {
		return "", errors.New("integration uses personal access tokens rather than OAuth")
	}
	targetURL := firstNonEmpty(it.MemberAuth.URLOverride, it.URL)
	oauthCfg := it.MemberAuth.OAuthConfig
	if oauthCfg.ClientID == "" && oauthCfg.AuthorizationURL == "" && oauthCfg.TokenURL == "" && len(oauthCfg.Scopes) == 0 {
		oauthCfg = it.OAuthConfig
	}
	if targetURL == "" && oauthCfg.AuthorizationURL == "" {
		return "", errors.New("integration has no upstream URL or OAuth authorization endpoint configured")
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
			return "", fmt.Errorf("discover OAuth metadata: %w", derr)
		}
		if meta == nil {
			return "", errors.New("MCP server does not require OAuth; use shared mode instead")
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
	clientSecret := ""
	if clientID != "" {
		var serr error
		clientSecret, serr = m.store.CachedMemberOAuthSecret(ctx, orgID, it.Name)
		if serr != nil {
			return "", serr
		}
	} else {
		if it.MemberAuth.Method == "oauth_static" || oauthCfg.StaticOAuthRequired {
			return "", errors.New("administrator must configure static OAuth client credentials before connecting")
		}
		if regEndpoint == "" {
			return "", errors.New("OAuth server does not advertise dynamic client registration; configure static client_id")
		}
		regResp, err := mcp.OAuthPostJSON(ctx, regEndpoint, map[string]any{
			"client_name":                "Guild Gateway (" + it.Label + ")",
			"redirect_uris":              []string{redirectURI},
			"grant_types":                []string{"authorization_code", "refresh_token"},
			"response_types":             []string{"code"},
			"token_endpoint_auth_method": "none",
		}, m.httpClient, m.policy)
		if err != nil {
			return "", fmt.Errorf("OAuth dynamic client registration failed: %w", err)
		}
		clientID, _ = regResp["client_id"].(string)
		clientSecret, _ = regResp["client_secret"].(string)
		if clientID == "" {
			return "", errors.New("OAuth registration response missing client_id")
		}
	}

	verifier := randomURLToken(32)
	statePayload := pendingOAuthState{
		OrgID:           orgID,
		UserID:          userID,
		IntegrationName: it.Name,
		CodeVerifier:    verifier,
		ClientID:        clientID,
		ClientSecret:    clientSecret,
		TokenURL:        tokenEndpoint,
		Resource:        resource,
		RedirectURI:     redirectURI,
		ReturnTo:        returnTo,
		Exp:             time.Now().Unix() + 600,
	}
	stateToken, err := crypto.SignHS256JWT(m.stateSecret, statePayload)
	if err != nil {
		return "", fmt.Errorf("sign OAuth state: %w", err)
	}

	u, err := url.Parse(authEndpoint)
	if err != nil {
		return "", fmt.Errorf("invalid authorization endpoint: %w", err)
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
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// CompleteOAuth verifies the signed OAuth state, exchanges the authorization code for tokens,
// stores the encrypted bundle in member_integration_connections, and returns the redirect path,
// integration slug, orgID, and userID.
func (m *OAuthManager) CompleteOAuth(ctx context.Context, stateToken, code, oauthErr string) (returnTo string, integrationName string, orgID string, userID string, err error) {
	if stateToken == "" {
		return "", "", "", "", errors.New("missing OAuth state")
	}
	var st pendingOAuthState
	if err := crypto.VerifyHS256JWT(m.stateSecret, stateToken, 10*time.Second, &st); err != nil {
		return "", "", "", "", errors.New("invalid or expired OAuth state")
	}
	returnTo = st.ReturnTo
	if returnTo == "" || !strings.HasPrefix(returnTo, "/") || strings.HasPrefix(returnTo, "//") {
		returnTo = "/connections"
	}
	if oauthErr != "" {
		_ = m.store.UpsertMemberConnection(ctx, st.OrgID, st.UserID, st.IntegrationName, "error", "", oauthErr, nil, nil)
		return returnTo, st.IntegrationName, st.OrgID, st.UserID, fmt.Errorf("OAuth provider rejected authorization: %s", oauthErr)
	}
	if code == "" {
		return returnTo, st.IntegrationName, st.OrgID, st.UserID, errors.New("missing OAuth authorization code")
	}

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", st.RedirectURI)
	form.Set("client_id", st.ClientID)
	form.Set("code_verifier", st.CodeVerifier)
	if st.ClientSecret != "" {
		form.Set("client_secret", st.ClientSecret)
	}
	if st.Resource != "" {
		form.Set("resource", st.Resource)
	}

	tokResp, err := mcp.OAuthPostForm(ctx, st.TokenURL, form, m.httpClient, m.policy)
	if err != nil {
		_ = m.store.UpsertMemberConnection(ctx, st.OrgID, st.UserID, st.IntegrationName, "error", "", err.Error(), nil, nil)
		return returnTo, st.IntegrationName, st.OrgID, st.UserID, fmt.Errorf("OAuth token exchange failed: %w", err)
	}
	accessToken, _ := tokResp["access_token"].(string)
	if accessToken == "" {
		return returnTo, st.IntegrationName, st.OrgID, st.UserID, errors.New("OAuth token response missing access_token")
	}
	refreshToken, _ := tokResp["refresh_token"].(string)
	tokenType, _ := tokResp["token_type"].(string)
	if tokenType == "" {
		tokenType = "Bearer"
	}
	scope, _ := tokResp["scope"].(string)
	var expiresAt int64
	if expIn, ok := tokResp["expires_in"].(float64); ok && expIn > 0 {
		expiresAt = time.Now().Unix() + int64(expIn)
	}

	bundle := MemberOAuthBundle{
		ClientID:     st.ClientID,
		ClientSecret: st.ClientSecret,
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

// ResolveMemberHeaders returns decrypted Authorization / custom headers for one Member's personal connection,
// automatically refreshing expired OAuth access tokens under a per-(user, integration) mutex.
func (m *OAuthManager) ResolveMemberHeaders(
	ctx context.Context,
	orgID, userID, integrationName string,
	forceRefresh bool,
) (map[string]string, error) {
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
		return nil, err
	}
	if conn == nil || conn.Status == "disconnected" {
		return nil, fmt.Errorf("personal connection required for %s", integrationName)
	}
	if conn.Status == "expired" || conn.Status == "error" {
		if len(conn.OAuthEnc) == 0 {
			return nil, fmt.Errorf("reconnect personal %s", integrationName)
		}
	}

	headers := map[string]string{}
	if len(conn.HeadersEnc) > 0 {
		plain, err := m.store.DecryptMemberSecret(conn.HeadersEnc)
		if err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(plain), &headers)
	}
	if len(conn.OAuthEnc) == 0 {
		if len(headers) == 0 {
			return nil, fmt.Errorf("no credentials stored for %q", integrationName)
		}
		return headers, nil
	}

	plain, err := m.store.DecryptMemberSecret(conn.OAuthEnc)
	if err != nil {
		return nil, err
	}
	var bundle MemberOAuthBundle
	if err := json.Unmarshal([]byte(plain), &bundle); err != nil {
		return nil, err
	}
	needsRefresh := forceRefresh || (bundle.ExpiresAt > 0 && time.Now().Unix() >= bundle.ExpiresAt-60)
	if needsRefresh && bundle.RefreshToken != "" && bundle.TokenURL != "" {
		mu := m.lockFor(orgID + ":" + userID + ":" + integrationName)
		mu.Lock()
		defer mu.Unlock()
		form := url.Values{}
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", bundle.RefreshToken)
		form.Set("client_id", bundle.ClientID)
		if bundle.ClientSecret != "" {
			form.Set("client_secret", bundle.ClientSecret)
		}
		tokResp, rerr := mcp.OAuthPostForm(ctx, bundle.TokenURL, form, m.httpClient, m.policy)
		if rerr != nil {
			_ = m.store.UpsertMemberConnection(ctx, orgID, userID, integrationName, "expired", conn.AccountLabel, rerr.Error(), nil, nil)
			return nil, fmt.Errorf("OAuth token refresh failed for %q (reconnect required): %w", integrationName, rerr)
		}
		if newAT, _ := tokResp["access_token"].(string); newAT != "" {
			bundle.AccessToken = newAT
			if newRT, _ := tokResp["refresh_token"].(string); newRT != "" {
				bundle.RefreshToken = newRT
			}
			if expIn, ok := tokResp["expires_in"].(float64); ok && expIn > 0 {
				bundle.ExpiresAt = time.Now().Unix() + int64(expIn)
			}
			raw, _ := json.Marshal(bundle)
			_ = m.store.UpsertMemberConnection(ctx, orgID, userID, integrationName, "connected", conn.AccountLabel, "", raw, nil)
		}
	}
	if bundle.AccessToken == "" {
		return nil, fmt.Errorf("personal connection for %q needs re-authorization", integrationName)
	}
	tt := bundle.TokenType
	if tt == "" {
		tt = "Bearer"
	}
	headers["Authorization"] = tt + " " + bundle.AccessToken
	return headers, nil
}

func (m *OAuthManager) lockFor(key string) *sync.Mutex {
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()
	if m.inFlight[key] == nil {
		m.inFlight[key] = &sync.Mutex{}
	}
	return m.inFlight[key]
}
