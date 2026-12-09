package testutil

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"guild.dev/server/internal/crypto"
)

// MockOIDCProfile defines the user claims served by MockOIDCServer.
type MockOIDCProfile struct {
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	Picture       string
	Roles         []string
	Groups        []string
}

// MockOIDCServer is a configurable local OIDC/Keycloak test double.
type MockOIDCServer struct {
	Server       *httptest.Server
	ClientID     string
	ClientSecret string

	mu                  sync.Mutex
	Profile             MockOIDCProfile
	OmitRefreshToken    bool
	RefuseRefreshGrant  bool
	RefreshTokenCounter int
	LastAuthCode        string
	LastRefreshToken    string
}

// NewMockOIDCServer starts an httptest.Server implementing OIDC discovery,
// authorization redirect, token exchange/refresh, and userinfo.
func NewMockOIDCServer(clientID, clientSecret string, initial MockOIDCProfile) *MockOIDCServer {
	m := &MockOIDCServer{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Profile:      initial,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", m.handleDiscovery)
	mux.HandleFunc("/authorize", m.handleAuthorize)
	mux.HandleFunc("/token", m.handleToken)
	mux.HandleFunc("/userinfo", m.handleUserinfo)
	m.Server = httptest.NewServer(mux)
	return m
}

// Close shuts down the mock OIDC server.
func (m *MockOIDCServer) Close() {
	m.Server.Close()
}

// Issuer returns the base issuer URL.
func (m *MockOIDCServer) Issuer() string {
	return m.Server.URL
}

// SetProfile replaces the active user claims returned by future token and userinfo calls.
func (m *MockOIDCServer) SetProfile(p MockOIDCProfile) {
	m.mu.Lock()
	m.Profile = p
	m.mu.Unlock()
}

// SetOmitRefreshToken toggles whether /token omits refresh_token on code exchange.
func (m *MockOIDCServer) SetOmitRefreshToken(omit bool) {
	m.mu.Lock()
	m.OmitRefreshToken = omit
	m.mu.Unlock()
}

// SetRefuseRefreshGrant toggles returning 400 invalid_grant on refresh_token requests.
func (m *MockOIDCServer) SetRefuseRefreshGrant(refuse bool) {
	m.mu.Lock()
	m.RefuseRefreshGrant = refuse
	m.mu.Unlock()
}

func (m *MockOIDCServer) handleDiscovery(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"issuer":                 m.Server.URL,
		"authorization_endpoint": m.Server.URL + "/authorize",
		"token_endpoint":         m.Server.URL + "/token",
		"userinfo_endpoint":      m.Server.URL + "/userinfo",
	})
}

func (m *MockOIDCServer) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("mock authorize"))
}

func (m *MockOIDCServer) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if r.Form.Get("client_id") != m.ClientID || r.Form.Get("client_secret") != m.ClientSecret {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	m.mu.Lock()
	profile := m.Profile
	omitRefresh := m.OmitRefreshToken
	refuseRefresh := m.RefuseRefreshGrant
	grantType := r.Form.Get("grant_type")
	if grantType == "refresh_token" && refuseRefresh {
		m.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Token is not active"}`))
		return
	}
	m.RefreshTokenCounter++
	refreshTok := "mock-refresh-token-" + string(rune('0'+m.RefreshTokenCounter%10))
	if m.RefreshTokenCounter >= 10 {
		refreshTok = "mock-refresh-token-next"
	}
	m.LastRefreshToken = refreshTok
	m.mu.Unlock()

	idToken := m.buildIDToken(profile)
	resp := map[string]any{
		"access_token": "mock-access-token",
		"token_type":   "Bearer",
		"id_token":     idToken,
	}
	if grantType != "authorization_code" || !omitRefresh {
		resp["refresh_token"] = refreshTok
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (m *MockOIDCServer) handleUserinfo(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer mock-access-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	m.mu.Lock()
	p := m.Profile
	m.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"sub":            p.Subject,
		"email":          p.Email,
		"email_verified": p.EmailVerified,
		"name":           p.Name,
		"picture":        p.Picture,
		"realm_access":   map[string]any{"roles": p.Roles},
		"groups":         p.Groups,
	})
}

func (m *MockOIDCServer) buildIDToken(p MockOIDCProfile) string {
	claims := map[string]any{
		"iss":            m.Server.URL,
		"sub":            p.Subject,
		"aud":            m.ClientID,
		"azp":            m.ClientID,
		"exp":            time.Now().Add(time.Hour).Unix(),
		"iat":            time.Now().Unix(),
		"email":          p.Email,
		"email_verified": p.EmailVerified,
		"name":           p.Name,
		"realm_access":   map[string]any{"roles": p.Roles},
		"groups":         p.Groups,
	}
	tok, _ := crypto.SignHS256JWT("mock-idp-signing-key", claims)
	return tok
}
