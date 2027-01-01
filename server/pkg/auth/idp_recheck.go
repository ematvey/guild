package auth

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
)

const (
	idpRecheckTimeout = 10 * time.Second
	idTokenSkew       = 60 * time.Second
)

type inflightRefresh struct {
	done chan struct{}
	res  *AdmissionIdentity
	err  error
}

// IDPRecheck performs single-flight per-user OIDC refresh-token replay, ID token caching,
// Keycloak role/group re-synchronization, and revocation on invalid_grant.
type IDPRecheck struct {
	store      *Store
	cfg        *config.Config
	masterKey  []byte
	httpClient *http.Client
	logger     *slog.Logger

	mu          sync.Mutex
	nextAttempt map[string]time.Time
	inflight    map[string]*inflightRefresh
}

// NewIDPRecheck constructs an IDPRecheck service.
func NewIDPRecheck(store *Store, cfg *config.Config, masterKey []byte, logger *slog.Logger) *IDPRecheck {
	if logger == nil {
		logger = slog.Default()
	}
	return &IDPRecheck{
		store:       store,
		cfg:         cfg,
		masterKey:   masterKey,
		httpClient:  newOIDCHTTPClient(idpRecheckTimeout),
		logger:      logger,
		nextAttempt: make(map[string]time.Time),
		inflight:    make(map[string]*inflightRefresh),
	}
}

// NoteActivity schedules a background IdP recheck when the per-user interval has elapsed.
func (r *IDPRecheck) NoteActivity(user *User) {
	if r == nil || r.cfg.NativeDirectory || r.cfg.IDPRecheckSeconds <= 0 || user == nil || !user.Active || user.IdentityType != ProtocolOIDC {
		return
	}
	now := time.Now()
	r.mu.Lock()
	if due, ok := r.nextAttempt[user.ID]; ok && due.After(now) {
		r.mu.Unlock()
		return
	}
	r.nextAttempt[user.ID] = now.Add(time.Duration(r.cfg.IDPRecheckSeconds) * time.Second)
	r.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), idpRecheckTimeout+5*time.Second)
		defer cancel()
		if _, err := r.refresh(ctx, user, r.cfg.IDPRecheckSeconds, false, false); err != nil {
			r.logger.Warn("background idp recheck failed", "user_id", user.ID, "err", err)
		}
	}()
}

// AdmissionIDToken returns a valid decrypted OIDC ID token and canonical principal for
// admission, refreshing via the stored refresh token when near expiry.
func (r *IDPRecheck) AdmissionIDToken(ctx context.Context, user *User) (*AdmissionIdentity, error) {
	return r.singleFlight(ctx, user, func() (*AdmissionIdentity, error) {
		return r.refresh(ctx, user, 0, true, false)
	})
}

// RefreshAndSync forces a refresh-token exchange against the IdP, persists rotated tokens,
// re-syncs Keycloak roles and groups, and revokes all user credentials on invalid_grant.
func (r *IDPRecheck) RefreshAndSync(ctx context.Context, user *User) (*AdmissionIdentity, error) {
	return r.singleFlight(ctx, user, func() (*AdmissionIdentity, error) {
		return r.refresh(ctx, user, 0, true, true)
	})
}

func (r *IDPRecheck) singleFlight(ctx context.Context, user *User, fn func() (*AdmissionIdentity, error)) (*AdmissionIdentity, error) {
	r.mu.Lock()
	if call, ok := r.inflight[user.ID]; ok {
		r.mu.Unlock()
		select {
		case <-call.done:
			return call.res, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &inflightRefresh{done: make(chan struct{})}
	r.inflight[user.ID] = call
	r.mu.Unlock()

	call.res, call.err = fn()
	close(call.done)

	r.mu.Lock()
	delete(r.inflight, user.ID)
	r.mu.Unlock()
	return call.res, call.err
}

func (r *IDPRecheck) resolveProviderForUser(ctx context.Context, user *User, link *OIDCIdentity) (*config.OIDCConfig, error) {
	if user == nil || link == nil || link.ProviderKey == nil {
		return nil, nil
	}
	linkIssuer, linkClientID, ok := parseProviderKey(*link.ProviderKey)
	if !ok || linkClientID == "" {
		return nil, nil
	}
	if user.OIDCIssuer != nil {
		if userIssuer := normalizeIssuer(*user.OIDCIssuer); userIssuer != "" && userIssuer != linkIssuer {
			return nil, nil
		}
	}
	if r.store != nil {
		p, err := r.store.GetAuthProviderByIssuerAndClient(ctx, user.OrgID, linkIssuer, linkClientID)
		if err != nil {
			return nil, err
		}
		if p != nil && p.Config.OIDC != nil {
			secret, err := p.DecryptSecret(r.masterKey)
			if err != nil {
				return nil, err
			}
			oc := p.Config.OIDC
			return &config.OIDCConfig{
				Issuer:       normalizeIssuer(oc.Issuer),
				ClientID:     oc.ClientID,
				ClientSecret: secret,
				RolesClaim:   oc.EffectiveRolesClaim(),
				AdminRole:    oc.EffectiveAdminRole(),
				GroupsClaim:  oc.EffectiveGroupsClaim(),
			}, nil
		}
	}
	if r.cfg != nil && r.cfg.OIDC != nil {
		envIssuer := normalizeIssuer(r.cfg.OIDC.Issuer)
		if envIssuer == linkIssuer && r.cfg.OIDC.ClientID == linkClientID {
			cp := *r.cfg.OIDC
			cp.Issuer = envIssuer
			return &cp, nil
		}
	}
	return nil, nil
}

func oidcProviderKeyMatches(link *OIDCIdentity, provider *config.OIDCConfig) bool {
	if link == nil || provider == nil || link.ProviderKey == nil {
		return false
	}
	if *link.ProviderKey == provider.ProviderKey() {
		return true
	}
	linkIssuer, linkClientID, ok := parseProviderKey(*link.ProviderKey)
	if !ok || linkClientID == "" {
		return false
	}
	return linkIssuer == normalizeIssuer(provider.Issuer) && linkClientID == provider.ClientID
}

func (r *IDPRecheck) refresh(ctx context.Context, user *User, claimIntervalSec int, waitLock bool, forceRefresh bool) (*AdmissionIdentity, error) {
	if r.cfg.NativeDirectory || user == nil || user.IdentityType != ProtocolOIDC {
		return nil, errUnauthorized("OIDC authentication is required")
	}
	if !user.Active {
		return nil, errAccountDeactivated()
	}

	var outcome *AdmissionIdentity
	var refusedLink *OIDCIdentity
	var unavailable bool
	var reauth bool
	var skipped bool

	acquired, err := r.store.WithRefreshLock(ctx, user.ID, waitLock, func(conn *pgxpool.Conn) error {
		link, err := r.store.GetOIDCIdentity(ctx, conn, user.ID)
		if err != nil {
			return err
		}
		if link == nil || link.ProviderKey == nil {
			reauth = true
			return nil
		}
		provider, err := r.resolveProviderForUser(ctx, user, link)
		if err != nil {
			return err
		}
		if provider == nil || !oidcProviderKeyMatches(link, provider) {
			reauth = true
			return nil
		}

		// Return cached ID token if still valid beyond skew and not forced.
		if !forceRefresh && claimIntervalSec == 0 && link.EncryptedIDToken != nil && link.IDTokenExpiresAt != nil && link.IDTokenExpiresAt.After(time.Now().Add(idTokenSkew)) {
			if cached, decErr := crypto.DecryptSecret(r.masterKey, *link.EncryptedIDToken); decErr == nil {
				if verified, ok := r.verifyBoundIDToken(ctx, provider, user, cached, time.Now().Add(idTokenSkew)); ok {
					outcome = verified
					return nil
				}
			}
		}

		if claimIntervalSec > 0 {
			claimed, err := r.store.ClaimRecheck(ctx, conn, link.UserID, link.EncryptedRefreshToken, claimIntervalSec)
			if err != nil {
				return err
			}
			if !claimed {
				skipped = true
				return nil
			}
		}

		refreshToken, err := crypto.DecryptSecret(r.masterKey, link.EncryptedRefreshToken)
		if err != nil {
			reauth = true
			return nil
		}

		form := url.Values{
			"grant_type":    {"refresh_token"},
			"refresh_token": {refreshToken},
			"client_id":     {provider.ClientID},
		}
		if provider.ClientSecret != "" {
			form.Set("client_secret", provider.ClientSecret)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, link.TokenEndpoint, strings.NewReader(form.Encode()))
		if err != nil {
			unavailable = true
			return nil
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := r.httpClient.Do(req)
		if err != nil {
			r.logger.Warn("OIDC token endpoint unreachable", "err", err)
			unavailable = true
			return nil
		}
		defer resp.Body.Close()
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if isGrantRefused(string(bodyBytes)) {
				refusedLink = link
				return nil
			}
			r.logger.Warn("OIDC refresh failed", "status", resp.StatusCode)
			unavailable = true
			return nil
		}

		var payload struct {
			RefreshToken string `json:"refresh_token"`
			AccessToken  string `json:"access_token"`
			IDToken      string `json:"id_token"`
		}
		if err := json.Unmarshal(bodyBytes, &payload); err != nil {
			reauth = true
			return nil
		}

		if payload.RefreshToken != "" {
			encRefresh, encErr := crypto.EncryptSecret(r.masterKey, payload.RefreshToken)
			if encErr != nil {
				return encErr
			}
			if err := r.store.RotateRefreshToken(ctx, conn, link.UserID, link.EncryptedRefreshToken, encRefresh); err != nil {
				return err
			}
		}

		if payload.IDToken == "" {
			reauth = true
			return nil
		}

		parsed, parseErr := ParseAndValidateIDToken(provider, payload.IDToken, time.Now())
		if parseErr != nil {
			reauth = true
			return nil
		}
		bound, err := r.store.FindByOIDCSubject(ctx, user.OrgID, provider.Issuer, parsed.Subject)
		if err != nil {
			return err
		}
		if bound == nil || bound.ID != user.ID {
			reauth = true
			return nil
		}

		encID, err := crypto.EncryptSecret(r.masterKey, payload.IDToken)
		if err != nil {
			return err
		}
		if err := r.store.SaveIDToken(ctx, conn, user.ID, encID, parsed.ExpiresAt); err != nil {
			return err
		}

		// Re-sync Keycloak roles and groups from the refreshed ID token, JWT access token, and optional userinfo.
		var userinfo map[string]any
		var accessClaims map[string]any
		if payload.AccessToken != "" {
			accessClaims = ParseAccessTokenClaims(provider, payload.AccessToken, parsed.Subject, time.Now())
			if ui := r.fetchUserinfoBestEffort(ctx, provider.Issuer, payload.AccessToken); ui != nil {
				userinfo = ui
			}
		}
		role := ExtractRole(provider.RolesClaim, provider.AdminRole, parsed.Raw, accessClaims, userinfo)
		oidcRoles := ExtractAllRoles(provider.RolesClaim, parsed.Raw, accessClaims, userinfo)
		groups, hasGroups := ExtractGroups(provider.GroupsClaim, parsed.Raw, accessClaims, userinfo)
		if err := r.store.SyncRoleAndGroups(ctx, user.OrgID, user.ID, role, groups, hasGroups, oidcRoles); err != nil {
			r.logger.Warn("failed to sync roles/groups on token refresh", "user_id", user.ID, "err", err)
		} else {
			user.Role = role
			user.OIDCRoles = oidcRoles
		}

		outcome = &AdmissionIdentity{
			Token:     payload.IDToken,
			Principal: "human|" + provider.Issuer + "|" + parsed.Subject,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !acquired || skipped {
		return nil, nil
	}

	if refusedLink != nil {
		revoked, revErr := r.store.RevokeCredentialsForOIDCLink(ctx, user.ID, refusedLink.EncryptedRefreshToken)
		if revErr != nil {
			return nil, revErr
		}
		if revoked {
			r.mu.Lock()
			delete(r.nextAttempt, user.ID)
			r.mu.Unlock()
			r.logger.Info("idp rejected refresh token; user credentials revoked", "user_id", user.ID)
		}
		return nil, errUnauthorized("Session authentication expired; please sign in again")
	}
	if unavailable {
		return nil, errServiceUnavailable("idp_unavailable", "Identity provider unavailable")
	}
	if reauth || outcome == nil {
		return nil, errUnauthorized("Session authentication expired; please sign in again")
	}
	return outcome, nil
}

func (r *IDPRecheck) verifyBoundIDToken(ctx context.Context, provider *config.OIDCConfig, user *User, token string, minExp time.Time) (*AdmissionIdentity, bool) {
	parsed, err := ParseAndValidateIDToken(provider, token, minExp)
	if err != nil {
		return nil, false
	}
	bound, err := r.store.FindByOIDCSubject(ctx, user.OrgID, provider.Issuer, parsed.Subject)
	if err != nil || bound == nil || bound.ID != user.ID {
		return nil, false
	}
	return &AdmissionIdentity{
		Token:     token,
		Principal: "human|" + provider.Issuer + "|" + parsed.Subject,
	}, true
}

func (r *IDPRecheck) fetchUserinfoBestEffort(ctx context.Context, issuer, accessToken string) map[string]any {
	disc, err := fetchDiscovery(ctx, r.httpClient, issuer)
	if err != nil || disc.UserinfoEndpoint == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, disc.UserinfoEndpoint, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	var out map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil
	}
	return out
}

func isGrantRefused(body string) bool {
	var parsed struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err == nil && parsed.Error != "" {
		return parsed.Error == "invalid_grant"
	}
	return strings.Contains(body, "invalid_grant")
}
