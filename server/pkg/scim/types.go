package scim

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// RFC 7643 / 7644 media type and schema URN constants.
const (
	ContentType = "application/scim+json"

	SchemaUser                  = "urn:ietf:params:scim:schemas:core:2.0:User"
	SchemaEnterpriseUser        = "urn:ietf:params:scim:schemas:extension:enterprise:2.0:User"
	SchemaGroup                 = "urn:ietf:params:scim:schemas:core:2.0:Group"
	SchemaListResponse          = "urn:ietf:params:scim:api:messages:2.0:ListResponse"
	SchemaPatchOp               = "urn:ietf:params:scim:api:messages:2.0:PatchOp"
	SchemaError                 = "urn:ietf:params:scim:api:messages:2.0:Error"
	SchemaServiceProviderConfig = "urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig"
	SchemaResourceType          = "urn:ietf:params:scim:schemas:core:2.0:ResourceType"
	SchemaSchema                = "urn:ietf:params:scim:schemas:core:2.0:Schema"

	// RFC 7644 §3.12 error detail types (scimType).
	ErrorTypeInvalidFilter = "invalidFilter"
	ErrorTypeInvalidSyntax = "invalidSyntax"
	ErrorTypeInvalidValue  = "invalidValue"
	ErrorTypeInvalidPath   = "invalidPath"
	ErrorTypeNoTarget      = "noTarget"
	ErrorTypeUniqueness    = "uniqueness"
	ErrorTypeMutability    = "mutability"
)

// Typed sentinel errors returned by Store and filter/path parsers.
var (
	ErrNotFound      = errors.New("scim: resource not found")
	ErrConflict      = errors.New("scim: uniqueness conflict")
	ErrInvalidFilter = errors.New("scim: invalid filter")
	ErrInvalidValue  = errors.New("scim: invalid value")
	ErrInvalidSyntax = errors.New("scim: invalid syntax")
	ErrInvalidPath   = errors.New("scim: invalid path")
	ErrUnauthorized  = errors.New("scim: unauthorized")
)

// Error represents a structured SCIM protocol error carrying HTTP status,
// RFC 7644 scimType, human-readable detail, and a sentinel cause.
type Error struct {
	Status   int
	SCIMType string
	Detail   string
	Err      error
}

func (e *Error) Error() string {
	if e.Detail != "" {
		return e.Detail
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("scim error %d", e.Status)
}

func (e *Error) Unwrap() error {
	return e.Err
}

func newSCIMError(status int, scimType, detail string, cause error) *Error {
	return &Error{
		Status:   status,
		SCIMType: scimType,
		Detail:   detail,
		Err:      cause,
	}
}

func errNotFound(detail string) *Error {
	return newSCIMError(http.StatusNotFound, "", detail, ErrNotFound)
}

func errConflict(detail string) *Error {
	return newSCIMError(http.StatusConflict, ErrorTypeUniqueness, detail, ErrConflict)
}

func errInvalidFilter(detail string) *Error {
	return newSCIMError(http.StatusBadRequest, ErrorTypeInvalidFilter, detail, ErrInvalidFilter)
}

func errInvalidValue(detail string) *Error {
	return newSCIMError(http.StatusBadRequest, ErrorTypeInvalidValue, detail, ErrInvalidValue)
}

func errInvalidSyntax(detail string) *Error {
	return newSCIMError(http.StatusBadRequest, ErrorTypeInvalidSyntax, detail, ErrInvalidSyntax)
}

func errInvalidPath(detail string) *Error {
	return newSCIMError(http.StatusBadRequest, ErrorTypeInvalidPath, detail, ErrInvalidPath)
}

func errUnauthorized(detail string) *Error {
	return newSCIMError(http.StatusUnauthorized, "", detail, ErrUnauthorized)
}

// Meta holds SCIM resource metadata (RFC 7643 §3.1).
type Meta struct {
	ResourceType string `json:"resourceType,omitempty"`
	Created      string `json:"created,omitempty"`
	LastModified string `json:"lastModified,omitempty"`
	Location     string `json:"location,omitempty"`
}

// Name holds the components of a SCIM User's name (RFC 7643 §4.1.1).
type Name struct {
	Formatted  string `json:"formatted,omitempty"`
	FamilyName string `json:"familyName,omitempty"`
	GivenName  string `json:"givenName,omitempty"`
}

// MultiValuedAttr represents a SCIM multi-valued complex attribute such as emails or photos.
type MultiValuedAttr struct {
	Value   string `json:"value"`
	Type    string `json:"type,omitempty"`
	Primary bool   `json:"primary,omitempty"`
	Display string `json:"display,omitempty"`
}

// EnterpriseUser represents the RFC 7643 §4.3 Enterprise User schema extension.
type EnterpriseUser struct {
	Department string `json:"department,omitempty"`
}

// UserGroupRef represents a read-only group membership entry on a SCIM User resource.
type UserGroupRef struct {
	Value   string `json:"value"`
	Ref     string `json:"$ref,omitempty"`
	Display string `json:"display,omitempty"`
	Type    string `json:"type,omitempty"`
}

// UserResource is the SCIM 2.0 User resource payload (RFC 7643 §4.1 + §4.3).
type UserResource struct {
	Schemas        []string          `json:"schemas"`
	ID             string            `json:"id,omitempty"`
	ExternalID     string            `json:"externalId,omitempty"`
	UserName       string            `json:"userName"`
	Name           *Name             `json:"name,omitempty"`
	DisplayName    string            `json:"displayName,omitempty"`
	Title          string            `json:"title,omitempty"`
	Active         *bool             `json:"active,omitempty"`
	Emails         []MultiValuedAttr `json:"emails,omitempty"`
	Photos         []MultiValuedAttr `json:"photos,omitempty"`
	Groups         []UserGroupRef    `json:"groups,omitempty"`
	EnterpriseUser *EnterpriseUser   `json:"urn:ietf:params:scim:schemas:extension:enterprise:2.0:User,omitempty"`
	Meta           *Meta             `json:"meta,omitempty"`
}

// GroupMember represents a member reference inside a SCIM Group resource.
type GroupMember struct {
	Value   string `json:"value"`
	Ref     string `json:"$ref,omitempty"`
	Display string `json:"display,omitempty"`
	Type    string `json:"type,omitempty"`
}

// GroupResource is the SCIM 2.0 Group resource payload (RFC 7643 §4.2).
type GroupResource struct {
	Schemas     []string      `json:"schemas"`
	ID          string        `json:"id,omitempty"`
	ExternalID  string        `json:"externalId,omitempty"`
	DisplayName string        `json:"displayName"`
	Members     []GroupMember `json:"members,omitempty"`
	Meta        *Meta         `json:"meta,omitempty"`
}

// ListResponse is the RFC 7644 §3.4.2 paginated list envelope.
type ListResponse struct {
	Schemas      []string `json:"schemas"`
	TotalResults int      `json:"totalResults"`
	StartIndex   int      `json:"startIndex"`
	ItemsPerPage int      `json:"itemsPerPage"`
	Resources    []any    `json:"Resources"`
}

// PatchOpRequest is the RFC 7644 §3.5.2 PATCH request body.
type PatchOpRequest struct {
	Schemas    []string         `json:"schemas"`
	Operations []PatchOperation `json:"Operations"`
}

// PatchOperation is a single operation inside a SCIM PatchOp request.
type PatchOperation struct {
	Op    string          `json:"op"`
	Path  string          `json:"path,omitempty"`
	Value json.RawMessage `json:"value,omitempty"`
}

// ErrorResponse is the RFC 7644 §3.12 SCIM error response envelope.
type ErrorResponse struct {
	Schemas  []string `json:"schemas"`
	Status   string   `json:"status"`
	SCIMType string   `json:"scimType,omitempty"`
	Detail   string   `json:"detail,omitempty"`
}

// NewErrorResponse constructs a spec-compliant SCIM ErrorResponse.
func NewErrorResponse(status int, scimType, detail string) ErrorResponse {
	return ErrorResponse{
		Schemas:  []string{SchemaError},
		Status:   strconv.Itoa(status),
		SCIMType: scimType,
		Detail:   detail,
	}
}

// SCIMToken holds metadata for an org-scoped SCIM bearer token (secret hash never exposed).
type SCIMToken struct {
	ID          string     `json:"id"`
	OrgID       string     `json:"org_id"`
	Name        string     `json:"name"`
	TokenPrefix string     `json:"token_prefix"`
	CreatedBy   *string    `json:"created_by,omitempty"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// CreatedSCIMToken embeds SCIMToken with the raw bearer token returned once at creation time.
type CreatedSCIMToken struct {
	SCIMToken
	Token string `json:"token"`
}

// GroupSummary is a lightweight group reference stored on UserRecord.
type GroupSummary struct {
	ID   string
	Name string
}

// UserRecord represents a persisted Guild user row with SCIM metadata and team refs.
type UserRecord struct {
	ID             string
	OrgID          string
	Email          string
	ExternalID     *string
	DisplayName    *string
	GivenName      *string
	FamilyName     *string
	Title          *string
	Department     *string
	AvatarURL      *string
	Role           string
	IdentityType   string
	Active         bool
	SCIMManaged    bool
	AuthGeneration int64
	CreatedAt      time.Time
	UpdatedAt      time.Time
	Groups         []GroupSummary
}

// UserInput holds normalized SCIM attributes for CreateUser and ReplaceUser.
type UserInput struct {
	Email       string
	ExternalID  *string
	DisplayName *string
	GivenName   *string
	FamilyName  *string
	Title       *string
	Department  *string
	AvatarURL   *string
	Active      *bool
}

// GroupMemberRecord represents a team member persisted in team_members.
type GroupMemberRecord struct {
	UserID  string
	Display string
}

// GroupRecord represents a persisted Guild team row with SCIM metadata and members.
type GroupRecord struct {
	ID          string
	OrgID       string
	DisplayName string
	ExternalID  *string
	SCIMManaged bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Members     []GroupMemberRecord
}

// GroupInput holds normalized SCIM attributes for CreateGroup and ReplaceGroup.
type GroupInput struct {
	DisplayName string
	ExternalID  *string
	MemberIDs   []string
}
