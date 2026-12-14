package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// User represents a Guild user row loaded from PostgreSQL.
type User struct {
	ID                string
	OrgID             string
	Email             string
	Role              string
	IdentityType      string
	DisplayName       *string
	AvatarURL         *string
	OnboardedAt       *time.Time
	AuthGeneration    int64
	SessionGeneration *int64
	OIDCIssuer        *string
	OIDCSubject       *string
	OIDCRoles         []string
	Active            bool
	ExternalID        *string
	GivenName         *string
	FamilyName        *string
	Title             *string
	Department        *string
	SCIMManaged       bool
}

// UserInfo is the wire representation returned by /api/v1/auth/me and /api/v1/auth/pair.
type UserInfo struct {
	ID          string  `json:"id"`
	Email       string  `json:"email"`
	OrgID       string  `json:"org_id"`
	Role        string  `json:"role"`
	DisplayName *string `json:"display_name"`
	AvatarURL   *string `json:"avatar_url"`
	Onboarded   bool    `json:"onboarded"`
}

// Info converts a User to its public UserInfo wire payload.
func (u *User) Info() UserInfo {
	return UserInfo{
		ID:          u.ID,
		Email:       u.Email,
		OrgID:       u.OrgID,
		Role:        u.Role,
		DisplayName: u.DisplayName,
		AvatarURL:   u.AvatarURL,
		Onboarded:   u.OnboardedAt != nil,
	}
}

// UserListRow is returned by GET /api/v1/admin/users and GET /api/v1/admin/teams/{id}/members.
type UserListRow struct {
	ID                    string   `json:"id"`
	Email                 string   `json:"email"`
	DisplayName           *string  `json:"display_name,omitempty"`
	AvatarURL             *string  `json:"avatar_url,omitempty"`
	Role                  string   `json:"role"`
	IdentityType          string   `json:"identity_type"`
	Active                bool     `json:"active"`
	ExternalID            *string  `json:"external_id,omitempty"`
	GivenName             *string  `json:"given_name,omitempty"`
	FamilyName            *string  `json:"family_name,omitempty"`
	Title                 *string  `json:"title,omitempty"`
	Department            *string  `json:"department,omitempty"`
	SCIMManaged           bool     `json:"scim_managed"`
	Teams                 []string `json:"teams"`
	OIDCRoles             []string `json:"oidc_roles"`
	ConnectedIntegrations int      `json:"connected_integrations"`
	LastActiveAt          *string  `json:"last_active_at,omitempty"`
	CreatedAt             string   `json:"created_at"`
}

// TeamRow is returned by GET /api/v1/admin/teams.
type TeamRow struct {
	ID          string  `json:"id"`
	OrgID       string  `json:"org_id"`
	Name        string  `json:"name"`
	ExternalID  *string `json:"external_id,omitempty"`
	SCIMManaged bool    `json:"scim_managed"`
	CreatedAt   string  `json:"created_at"`
	MemberCount int64   `json:"member_count"`
}

// Team is an alias for TeamRow representing a directory/IdP-synced team.
type Team = TeamRow

// APIKeyRow represents one row from api_keys.
type APIKeyRow struct {
	ID        string  `json:"id"`
	OrgID     string  `json:"org_id"`
	CreatedBy string  `json:"created_by"`
	Name      string  `json:"name"`
	Prefix    string  `json:"prefix"`
	CreatedAt string  `json:"created_at"`
	RevokedAt *string `json:"revoked_at"`
	UserID    *string `json:"user_id"`
}

// APIKeyIdentity describes the verified caller resolved from a Guild API key.
type APIKeyIdentity struct {
	KeyID     string
	OrgID     string
	CreatedBy string
	UserID    string
	Email     string
	Role      string
	Roles     []string
	Teams     []string
	IsBot     bool
}

// PairingTokenRow represents one row from pairing_tokens.
type PairingTokenRow struct {
	ID        string  `json:"id"`
	OrgID     string  `json:"org_id"`
	UserID    string  `json:"user_id"`
	CreatedAt string  `json:"created_at"`
	ExpiresAt string  `json:"expires_at"`
	UsedAt    *string `json:"used_at,omitempty"`
}

// OIDCIdentity represents one row from oidc_identities.
type OIDCIdentity struct {
	UserID                string
	TokenEndpoint         string
	EncryptedRefreshToken string
	ProviderKey           *string
	EncryptedIDToken      *string
	IDTokenExpiresAt      *time.Time
}

// AdmissionIdentity carries a verified ID token and canonical principal for kagent admission.
type AdmissionIdentity struct {
	Token     string
	Principal string
}

// APIError is a structured HTTP error carrying status, machine code, and user message.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string      { return e.Message }
func (e *APIError) HTTPStatus() int    { return e.Status }
func (e *APIError) ErrorCode() string  { return e.Code }

func errBadRequest(msg string) *APIError   { return &APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: msg} }
func errUnauthorized(msg string) *APIError { return &APIError{Status: http.StatusUnauthorized, Code: "unauthorized", Message: msg} }
func errForbidden(msg string) *APIError    { return &APIError{Status: http.StatusForbidden, Code: "forbidden", Message: msg} }
func errAccountDeactivated() *APIError {
	return &APIError{Status: http.StatusForbidden, Code: "account_deactivated", Message: "account deactivated"}
}
func errNotFound(msg string) *APIError     { return &APIError{Status: http.StatusNotFound, Code: "not_found", Message: msg} }
func errConflict(code, msg string) *APIError {
	return &APIError{Status: http.StatusConflict, Code: code, Message: msg}
}
func errMethodNotAllowed(msg string) *APIError {
	return &APIError{Status: http.StatusMethodNotAllowed, Code: "method_not_allowed", Message: msg}
}
func errServiceUnavailable(code, msg string) *APIError {
	return &APIError{Status: http.StatusServiceUnavailable, Code: code, Message: msg}
}
func errInternal(msg string) *APIError {
	return &APIError{Status: http.StatusInternalServerError, Code: "internal", Message: msg}
}

type userContextKey struct{}

// WithUser attaches an authenticated User to ctx.
func WithUser(ctx context.Context, u *User) context.Context {
	return context.WithValue(ctx, userContextKey{}, u)
}

// UserFromContext retrieves the authenticated User from ctx, or nil if absent.
func UserFromContext(ctx context.Context) *User {
	u, _ := ctx.Value(userContextKey{}).(*User)
	return u
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var apiErr *APIError
	if e, ok := err.(*APIError); ok {
		apiErr = e
	} else {
		apiErr = errInternal("internal server error")
	}
	writeJSON(w, apiErr.Status, map[string]any{
		"error": map[string]string{
			"code":    apiErr.Code,
			"message": apiErr.Message,
		},
	})
}
