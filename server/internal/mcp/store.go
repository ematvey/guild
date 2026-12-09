package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/internal/crypto"
	"guild.dev/server/internal/db"
)

// ServerRow represents one row from user_mcp_servers.
type ServerRow struct {
	ID         string
	OrgID      string
	UserID     string
	Name       string
	URL        string
	HeadersEnc []byte
	OAuthEnc   []byte
	Enabled    bool
	CreatedAt  string
	UpdatedAt  string
}

// HeaderPreview is the masked view of a stored HTTP header returned by list/detail endpoints.
type HeaderPreview struct {
	Name   string `json:"name"`
	Masked string `json:"masked"`
}

// ServerView is the public wire shape returned by GET/POST/PATCH /api/v1/mcp/servers.
type ServerView struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	URL       string          `json:"url"`
	Enabled   bool            `json:"enabled"`
	OAuth     bool            `json:"oauth"`
	CreatedAt string          `json:"created_at"`
	UpdatedAt string          `json:"updated_at"`
	Headers   []HeaderPreview `json:"headers"`
}

// OAuthTokenState holds the encrypted OAuth client and token credentials for a personal MCP server.
type OAuthTokenState struct {
	ClientID      string `json:"clientId"`
	TokenEndpoint string `json:"tokenEndpoint"`
	Resource      string `json:"resource"`
	AccessToken   string `json:"accessToken"`
	RefreshToken  string `json:"refreshToken,omitempty"`
	ExpiresAt     *int64 `json:"expiresAt"`
}

// OAuthDraft holds an in-progress personal MCP OAuth authorization attempt.
type OAuthDraft struct {
	Name        string          `json:"name,omitempty"`
	URL         string          `json:"url"`
	RedirectURI string          `json:"redirectUri"`
	Verifier    string          `json:"verifier"`
	Issuer      string          `json:"issuer"`
	Code        string          `json:"code,omitempty"`
	Client      OAuthTokenState `json:"client"`
}

// PendingOAuth is the decrypted state returned by ConsumeOAuth.
type PendingOAuth struct {
	OrgID  string
	UserID string
	Draft  OAuthDraft
}

// UpdatePatch holds optional fields for PATCH /api/v1/mcp/servers/{id}.
type UpdatePatch struct {
	Name       *string
	URL        *string
	HeadersSet bool
	Headers    map[string]string
	Enabled    *bool
}

// APIError is a structured HTTP error for personal MCP endpoints.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string     { return e.Message }
func (e *APIError) HTTPStatus() int   { return e.Status }
func (e *APIError) ErrorCode() string { return e.Code }

func errBadRequest(msg string) *APIError   { return &APIError{http.StatusBadRequest, "bad_request", msg} }
func errUnauthorized(msg string) *APIError { return &APIError{http.StatusUnauthorized, "unauthorized", msg} }
func errNotFound(msg string) *APIError     { return &APIError{http.StatusNotFound, "not_found", msg} }
func errConflict(code, msg string) *APIError {
	return &APIError{http.StatusConflict, code, msg}
}
func errInternal(msg string) *APIError { return &APIError{http.StatusInternalServerError, "internal", msg} }

// MaskHeaderValue hides secret header values while preserving a short auth scheme prefix.
func MaskHeaderValue(value string) string {
	maskLen := func(n int) string {
		if n <= 0 {
			return "••••"
		}
		if n > 8 {
			n = 8
		}
		return strings.Repeat("•", n)
	}
	if idx := strings.IndexByte(value, ' '); idx > 0 && idx <= 16 {
		rest := len([]rune(value[idx+1:]))
		return value[:idx] + " " + maskLen(rest)
	}
	return maskLen(len([]rune(value)))
}

// Store persists user-owned MCP servers and encrypted credentials/OAuth attempts in PostgreSQL.
type Store struct {
	pool      *pgxpool.Pool
	masterKey []byte
}

// NewStore creates a personal MCP Store.
func NewStore(pool *pgxpool.Pool, masterKey []byte) *Store {
	cp := make([]byte, len(masterKey))
	copy(cp, masterKey)
	return &Store{pool: pool, masterKey: cp}
}

func (s *Store) seal(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	enc, err := crypto.EncryptSecret(s.masterKey, string(b))
	if err != nil {
		return nil, err
	}
	return []byte(enc), nil
}

func (s *Store) unseal(enc []byte, out any) error {
	plain, err := crypto.DecryptSecret(s.masterKey, string(enc))
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(plain), out)
}

func (s *Store) encodeHeaders(headers map[string]string) ([]byte, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	return s.seal(headers)
}

// ResolveHeaders decrypts stored custom HTTP headers.
func (s *Store) ResolveHeaders(enc []byte) map[string]string {
	if len(enc) == 0 {
		return map[string]string{}
	}
	var parsed map[string]string
	if err := s.unseal(enc, &parsed); err != nil || parsed == nil {
		return map[string]string{}
	}
	return parsed
}

// Previews returns masked header previews in deterministic name order.
func (s *Store) Previews(enc []byte) []HeaderPreview {
	hdrs := s.ResolveHeaders(enc)
	if len(hdrs) == 0 {
		return []HeaderPreview{}
	}
	names := make([]string, 0, len(hdrs))
	for k := range hdrs {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]HeaderPreview, 0, len(names))
	for _, k := range names {
		out = append(out, HeaderPreview{Name: k, Masked: MaskHeaderValue(hdrs[k])})
	}
	return out
}

// View converts a ServerRow to its safe API representation (no plaintext secrets).
func (s *Store) View(r ServerRow) ServerView {
	return ServerView{
		ID:        r.ID,
		Name:      r.Name,
		URL:       r.URL,
		Enabled:   r.Enabled,
		OAuth:     len(r.OAuthEnc) > 0,
		CreatedAt: r.CreatedAt,
		UpdatedAt: r.UpdatedAt,
		Headers:   s.Previews(r.HeadersEnc),
	}
}

const serverSelectCols = `id::text, org_id::text, user_id::text, name, url, headers_enc, oauth_enc, enabled,
	to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS created_at,
	to_char(updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS updated_at`

func scanServerRow(row pgx.Row) (ServerRow, error) {
	var r ServerRow
	err := row.Scan(
		&r.ID, &r.OrgID, &r.UserID, &r.Name, &r.URL,
		&r.HeadersEnc, &r.OAuthEnc, &r.Enabled, &r.CreatedAt, &r.UpdatedAt,
	)
	return r, err
}

// List returns all personal MCP servers belonging to (orgID, userID).
func (s *Store) List(ctx context.Context, orgID, userID string) ([]ServerRow, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT "+serverSelectCols+" FROM user_mcp_servers WHERE org_id = $1 AND user_id = $2 ORDER BY created_at, name",
		orgID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ServerRow, 0)
	for rows.Next() {
		r, err := scanServerRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListEnabled returns enabled personal MCP servers belonging to (orgID, userID) in name order.
func (s *Store) ListEnabled(ctx context.Context, orgID, userID string) ([]ServerRow, error) {
	rows, err := s.pool.Query(ctx,
		"SELECT "+serverSelectCols+" FROM user_mcp_servers WHERE org_id = $1 AND user_id = $2 AND enabled = true ORDER BY name",
		orgID, userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ServerRow, 0)
	for rows.Next() {
		r, err := scanServerRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Get returns a single personal MCP server scoped strictly to (orgID, userID, id).
func (s *Store) Get(ctx context.Context, orgID, userID, id string) (*ServerRow, error) {
	r, err := scanServerRow(s.pool.QueryRow(ctx,
		"SELECT "+serverSelectCols+" FROM user_mcp_servers WHERE org_id = $1 AND user_id = $2 AND id = $3",
		orgID, userID, id,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// GetByName returns a single personal MCP server scoped strictly to (orgID, userID, name).
func (s *Store) GetByName(ctx context.Context, orgID, userID, name string) (*ServerRow, error) {
	r, err := scanServerRow(s.pool.QueryRow(ctx,
		"SELECT "+serverSelectCols+" FROM user_mcp_servers WHERE org_id = $1 AND user_id = $2 AND name = $3",
		orgID, userID, name,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Create inserts a new personal MCP server for (orgID, userID).
func (s *Store) Create(
	ctx context.Context,
	orgID, userID, name, rawURL string,
	headers map[string]string,
	enabled bool,
	oauth *OAuthTokenState,
) (*ServerRow, error) {
	return s.createWithQuerier(ctx, s.pool, orgID, userID, name, rawURL, headers, enabled, oauth)
}

func (s *Store) createWithQuerier(
	ctx context.Context,
	q db.Querier,
	orgID, userID, name, rawURL string,
	headers map[string]string,
	enabled bool,
	oauth *OAuthTokenState,
) (*ServerRow, error) {
	hdrEnc, err := s.encodeHeaders(headers)
	if err != nil {
		return nil, err
	}
	var oauthEnc []byte
	if oauth != nil {
		oauthEnc, err = s.seal(oauth)
		if err != nil {
			return nil, err
		}
	}
	r, err := scanServerRow(q.QueryRow(ctx,
		"INSERT INTO user_mcp_servers (id, org_id, user_id, name, url, headers_enc, enabled, oauth_enc) "+
			"VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING "+serverSelectCols,
		crypto.UUIDv7(), orgID, userID, name, rawURL, hdrEnc, enabled, oauthEnc,
	))
	if err != nil {
		if strings.Contains(err.Error(), "23505") {
			return nil, errConflict("name_taken", fmt.Sprintf("a server named %s already exists", name))
		}
		return nil, err
	}
	return &r, nil
}

// Update modifies any subset of fields on an existing personal MCP server.
func (s *Store) Update(ctx context.Context, orgID, userID, id string, patch UpdatePatch) (*ServerRow, error) {
	existing, err := s.Get(ctx, orgID, userID, id)
	if err != nil || existing == nil {
		return nil, err
	}
	if len(existing.OAuthEnc) > 0 && ((patch.URL != nil && *patch.URL != existing.URL) || patch.HeadersSet) {
		return nil, errBadRequest("OAuth MCP server URL and headers are managed by OAuth; reconnect to change them")
	}
	name := existing.Name
	if patch.Name != nil {
		name = *patch.Name
	}
	rawURL := existing.URL
	if patch.URL != nil {
		rawURL = *patch.URL
	}
	enabled := existing.Enabled
	if patch.Enabled != nil {
		enabled = *patch.Enabled
	}
	hdrEnc := existing.HeadersEnc
	if patch.HeadersSet {
		hdrEnc, err = s.encodeHeaders(patch.Headers)
		if err != nil {
			return nil, err
		}
	}
	r, err := scanServerRow(s.pool.QueryRow(ctx,
		"UPDATE user_mcp_servers SET name = $4, url = $5, headers_enc = $6, enabled = $7, updated_at = now() "+
			"WHERE org_id = $1 AND user_id = $2 AND id = $3 RETURNING "+serverSelectCols,
		orgID, userID, id, name, rawURL, hdrEnc, enabled,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		if strings.Contains(err.Error(), "23505") {
			return nil, errConflict("name_taken", fmt.Sprintf("a server named %s already exists", name))
		}
		return nil, err
	}
	return &r, nil
}

// Delete removes (revokes) a personal MCP server scoped strictly to (orgID, userID, id).
func (s *Store) Delete(ctx context.Context, orgID, userID, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		"DELETE FROM user_mcp_servers WHERE org_id = $1 AND user_id = $2 AND id = $3",
		orgID, userID, id,
	)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// BeginOAuth stores an encrypted short-lived OAuth attempt keyed by SHA-256(state).
func (s *Store) BeginOAuth(ctx context.Context, orgID, userID, state string, draft OAuthDraft, ttl time.Duration) error {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	enc, err := s.seal(draft)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO user_mcp_oauth_attempts (state_hash, org_id, user_id, draft_enc, expires_at)
		 VALUES ($1, $2, $3, $4, $5)
		 ON CONFLICT (state_hash) DO UPDATE SET draft_enc = EXCLUDED.draft_enc, expires_at = EXCLUDED.expires_at`,
		crypto.SHA256HexString(state), orgID, userID, enc, time.Now().UTC().Add(ttl),
	)
	return err
}

// ConsumeOAuth atomically deletes and returns a valid non-expired OAuth attempt.
func (s *Store) ConsumeOAuth(ctx context.Context, state string) (*PendingOAuth, error) {
	var orgID, userID string
	var draftEnc []byte
	err := s.pool.QueryRow(ctx,
		`DELETE FROM user_mcp_oauth_attempts
		 WHERE state_hash = $1 AND expires_at > now()
		 RETURNING org_id::text, user_id::text, draft_enc`,
		crypto.SHA256HexString(state),
	).Scan(&orgID, &userID, &draftEnc)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var draft OAuthDraft
	if err := s.unseal(draftEnc, &draft); err != nil {
		return nil, err
	}
	return &PendingOAuth{OrgID: orgID, UserID: userID, Draft: draft}, nil
}

// ExchangeOAuthCompletion exchanges a callback completion code for OAuth tokens and updates
// the stored attempt so the caller can probe the server before finalizing creation.
func (s *Store) ExchangeOAuthCompletion(
	ctx context.Context,
	completion, orgID, userID string,
	httpClient *http.Client,
	policy URLPolicy,
) (*OAuthDraft, error) {
	var out *OAuthDraft
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var draftEnc []byte
		err := tx.QueryRow(ctx,
			`SELECT draft_enc FROM user_mcp_oauth_attempts
			 WHERE state_hash = $1 AND org_id = $2 AND user_id = $3 AND expires_at > now()
			 FOR UPDATE`,
			crypto.SHA256HexString(completion), orgID, userID,
		).Scan(&draftEnc)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var draft OAuthDraft
		if err := s.unseal(draftEnc, &draft); err != nil {
			return err
		}
		if draft.Client.AccessToken == "" {
			if draft.Code == "" {
				return errors.New("authorization attempt is missing authorization code")
			}
			form := url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {draft.Code},
				"redirect_uri":  {draft.RedirectURI},
				"client_id":     {draft.Client.ClientID},
				"code_verifier": {draft.Verifier},
				"resource":      {draft.Client.Resource},
			}
			tokens, err := OAuthPostForm(ctx, draft.Client.TokenEndpoint, form, httpClient, policy)
			if err != nil {
				return err
			}
			updated, err := ApplyOAuthTokens(draft.Client, tokens)
			if err != nil {
				return err
			}
			draft.Client = updated
			draft.Code = ""
			newEnc, err := s.seal(draft)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx,
				"UPDATE user_mcp_oauth_attempts SET draft_enc = $2 WHERE state_hash = $1",
				crypto.SHA256HexString(completion), newEnc,
			); err != nil {
				return err
			}
		}
		out = &draft
		return nil
	})
	return out, err
}

// SaveOAuthCompletion consumes the completion attempt and saves the newly authorized MCP server.
func (s *Store) SaveOAuthCompletion(ctx context.Context, completion, orgID, userID, name string) (*ServerRow, error) {
	var created *ServerRow
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var draftEnc []byte
		err := tx.QueryRow(ctx,
			`DELETE FROM user_mcp_oauth_attempts
			 WHERE state_hash = $1 AND org_id = $2 AND user_id = $3 AND expires_at > now()
			 RETURNING draft_enc`,
			crypto.SHA256HexString(completion), orgID, userID,
		).Scan(&draftEnc)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var draft OAuthDraft
		if err := s.unseal(draftEnc, &draft); err != nil {
			return err
		}
		row, err := s.createWithQuerier(ctx, tx, orgID, userID, name, draft.URL, nil, true, &draft.Client)
		if err != nil {
			return err
		}
		created = row
		return nil
	})
	return created, err
}

// ResolveAuthHeaders returns the plaintext headers to send to row's MCP endpoint.
// For OAuth servers, expired tokens (or a token rejected with HTTP 401) are refreshed
// atomically under a row lock and persisted back to oauth_enc.
func (s *Store) ResolveAuthHeaders(
	ctx context.Context,
	row *ServerRow,
	httpClient *http.Client,
	policy URLPolicy,
	rejectedAuth string,
) (map[string]string, error) {
	if len(row.OAuthEnc) == 0 {
		return s.ResolveHeaders(row.HeadersEnc), nil
	}
	var authHeader string
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var enc []byte
		err := tx.QueryRow(ctx,
			`SELECT oauth_enc FROM user_mcp_servers
			 WHERE id = $1 AND org_id = $2 AND user_id = $3 AND enabled = true
			 FOR UPDATE`,
			row.ID, row.OrgID, row.UserID,
		).Scan(&enc)
		if errors.Is(err, pgx.ErrNoRows) || len(enc) == 0 {
			return errors.New("MCP OAuth connection was removed or disabled")
		}
		if err != nil {
			return err
		}
		var oauth OAuthTokenState
		if err := s.unseal(enc, &oauth); err != nil {
			return err
		}
		needsRefresh := shouldRefreshToken(oauth) || (rejectedAuth != "" && rejectedAuth == "Bearer "+oauth.AccessToken)
		if needsRefresh {
			if oauth.RefreshToken == "" {
				return errors.New("MCP authorization expired; reconnect the server")
			}
			form := url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {oauth.RefreshToken},
				"client_id":     {oauth.ClientID},
				"resource":      {oauth.Resource},
			}
			tokens, err := OAuthPostForm(ctx, oauth.TokenEndpoint, form, httpClient, policy)
			if err != nil {
				return err
			}
			oauth, err = ApplyOAuthTokens(oauth, tokens)
			if err != nil {
				return err
			}
			newEnc, err := s.seal(oauth)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE user_mcp_servers SET oauth_enc = $2, updated_at = now() WHERE id = $1", row.ID, newEnc); err != nil {
				return err
			}
		}
		authHeader = "Bearer " + oauth.AccessToken
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]string{"Authorization": authHeader}, nil
}

func shouldRefreshToken(oauth OAuthTokenState) bool {
	if oauth.ExpiresAt == nil {
		return false
	}
	return *oauth.ExpiresAt <= time.Now().Add(30*time.Second).UnixMilli()
}

// ApplyOAuthTokens validates an OAuth token response and merges updated tokens into state.
func ApplyOAuthTokens(prev OAuthTokenState, tokens map[string]any) (OAuthTokenState, error) {
	accessToken, _ := tokens["access_token"].(string)
	tokenType, _ := tokens["token_type"].(string)
	if accessToken == "" || !strings.EqualFold(tokenType, "bearer") {
		return prev, errors.New("MCP OAuth server did not return a bearer token")
	}
	next := prev
	next.AccessToken = accessToken
	if rt, ok := tokens["refresh_token"].(string); ok && rt != "" {
		next.RefreshToken = rt
	}
	if expSec, ok := tokens["expires_in"].(float64); ok && expSec > 0 {
		expMs := time.Now().Add(time.Duration(expSec * float64(time.Second))).UnixMilli()
		next.ExpiresAt = &expMs
	} else {
		next.ExpiresAt = nil
	}
	return next, nil
}
