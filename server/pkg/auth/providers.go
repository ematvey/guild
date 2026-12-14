package auth

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

const (
	ProtocolOIDC = "oidc"
	ProtocolSAML = "saml"

	ProviderSourceDB  = "db"
	ProviderSourceEnv = "env"

	EnvDefaultProviderID   = "env-default"
	EnvDefaultProviderSlug = "default"
	DefaultOIDCScopes      = "openid email profile offline_access"
)

var reProviderSlug = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`)

// AuthProvider represents an upstream OIDC 1.0 or SAML 2.0 identity provider configured
// in PostgreSQL or via environment variables. Secrets are never serialized to JSON.
type AuthProvider struct {
	ID        string             `json:"id"`
	OrgID     string             `json:"org_id"`
	Slug      string             `json:"slug"`
	Name      string             `json:"name"`
	Protocol  string             `json:"protocol"`
	Enabled   bool               `json:"enabled"`
	IsDefault bool               `json:"is_default"`
	Source    string             `json:"source"`
	Config    AuthProviderConfig `json:"config"`
	HasSecret bool               `json:"has_secret"`
	CreatedAt string             `json:"created_at"`
	UpdatedAt string             `json:"updated_at"`

	secretEnc *string
}

// SecretEnc returns the encrypted secret ciphertext (empty string if unset).
func (p *AuthProvider) SecretEnc() string {
	if p == nil || p.secretEnc == nil {
		return ""
	}
	return *p.secretEnc
}

// DecryptSecret decrypts this provider's stored client secret using masterKey.
func (p *AuthProvider) DecryptSecret(masterKey []byte) (string, error) {
	if p == nil || p.secretEnc == nil || *p.secretEnc == "" {
		return "", nil
	}
	return crypto.DecryptSecret(masterKey, *p.secretEnc)
}

// PublicAuthProvider is the unauthenticated login-page projection of an enabled provider.
type PublicAuthProvider struct {
	ID           string `json:"id"`
	Slug         string `json:"slug"`
	Name         string `json:"name"`
	Protocol     string `json:"protocol"`
	IsDefault    bool   `json:"is_default"`
	AutoRedirect bool   `json:"auto_redirect"`
	LoginURL     string `json:"login_url"`
	MetadataURL  string `json:"metadata_url,omitempty"`
}

// OIDCProviderConfig holds protocol-specific configuration for an OIDC 1.0 provider.
type OIDCProviderConfig struct {
	Issuer       string `json:"issuer,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	Scopes       string `json:"scopes,omitempty"`
	GroupsClaim  string `json:"groups_claim,omitempty"`
	RolesClaim   string `json:"roles_claim,omitempty"`
	AdminRole    string `json:"admin_role,omitempty"`
	EmailClaim   string `json:"email_claim,omitempty"`
	NameClaim    string `json:"name_claim,omitempty"`
	PictureClaim string `json:"picture_claim,omitempty"`
	JWKSURL      string `json:"jwks_url,omitempty"`
	AutoRedirect bool   `json:"auto_redirect,omitempty"`
}

// EffectiveScopes returns the configured scopes or the standard OIDC default.
func (c *OIDCProviderConfig) EffectiveScopes() string {
	if c != nil && strings.TrimSpace(c.Scopes) != "" {
		return strings.TrimSpace(c.Scopes)
	}
	return DefaultOIDCScopes
}

// EffectiveRolesClaim returns the configured roles claim path or the default.
func (c *OIDCProviderConfig) EffectiveRolesClaim() string {
	if c != nil && strings.TrimSpace(c.RolesClaim) != "" {
		return strings.TrimSpace(c.RolesClaim)
	}
	return config.DefaultOIDCRolesClaim
}

// EffectiveAdminRole returns the configured admin role name or the default.
func (c *OIDCProviderConfig) EffectiveAdminRole() string {
	if c != nil && strings.TrimSpace(c.AdminRole) != "" {
		return strings.TrimSpace(c.AdminRole)
	}
	return config.DefaultOIDCAdminRole
}

// EffectiveGroupsClaim returns the configured groups claim path or the default.
func (c *OIDCProviderConfig) EffectiveGroupsClaim() string {
	if c != nil && strings.TrimSpace(c.GroupsClaim) != "" {
		return strings.TrimSpace(c.GroupsClaim)
	}
	return config.DefaultOIDCGroupsClaim
}

// SAMLProviderConfig holds protocol-specific configuration for a SAML 2.0 IdP.
type SAMLProviderConfig struct {
	IDPEntityID          string `json:"idp_entity_id,omitempty"`
	IDPSSOURL            string `json:"idp_sso_url,omitempty"`
	IDPCertificatePEM    string `json:"idp_certificate_pem,omitempty"`
	SPEntityID           string `json:"sp_entity_id,omitempty"`
	NameIDFormat         string `json:"name_id_format,omitempty"`
	WantAssertionsSigned *bool  `json:"want_assertions_signed,omitempty"`
	EmailAttr            string `json:"email_attr,omitempty"`
	NameAttr             string `json:"name_attr,omitempty"`
	GivenNameAttr        string `json:"given_name_attr,omitempty"`
	FamilyNameAttr       string `json:"family_name_attr,omitempty"`
	PictureAttr          string `json:"picture_attr,omitempty"`
	GroupsAttr           string `json:"groups_attr,omitempty"`
	RolesAttr            string `json:"roles_attr,omitempty"`
	AdminRole            string `json:"admin_role,omitempty"`
	TitleAttr            string `json:"title_attr,omitempty"`
	DepartmentAttr       string `json:"department_attr,omitempty"`
}

// WantSignedAssertions reports whether signed assertions are required (defaults to true).
func (c *SAMLProviderConfig) WantSignedAssertions() bool {
	if c == nil || c.WantAssertionsSigned == nil {
		return true
	}
	return *c.WantAssertionsSigned
}

// AuthProviderConfig wraps either an OIDC or SAML provider configuration.
// It serializes as flat JSON for the active protocol and accepts both flat and
// nested ({"oidc":{...}} / {"saml":{...}}) JSON on unmarshal.
type AuthProviderConfig struct {
	OIDC *OIDCProviderConfig `json:"oidc,omitempty"`
	SAML *SAMLProviderConfig `json:"saml,omitempty"`
}

// MarshalJSON serializes the populated protocol config as flat JSON.
func (c AuthProviderConfig) MarshalJSON() ([]byte, error) {
	if c.OIDC != nil && c.SAML == nil {
		return json.Marshal(c.OIDC)
	}
	if c.SAML != nil && c.OIDC == nil {
		return json.Marshal(c.SAML)
	}
	if c.OIDC == nil && c.SAML == nil {
		return []byte("{}"), nil
	}
	type alias AuthProviderConfig
	return json.Marshal(alias(c))
}

// UnmarshalJSON decodes either nested ({"oidc":...} / {"saml":...}) or flat config JSON.
func (c *AuthProviderConfig) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		*c = AuthProviderConfig{}
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if oidcRaw, hasOIDC := raw["oidc"]; hasOIDC {
		var cfg OIDCProviderConfig
		if err := json.Unmarshal(oidcRaw, &cfg); err != nil {
			return err
		}
		c.OIDC = &cfg
	}
	if samlRaw, hasSAML := raw["saml"]; hasSAML {
		var cfg SAMLProviderConfig
		if err := json.Unmarshal(samlRaw, &cfg); err != nil {
			return err
		}
		c.SAML = &cfg
	}
	if c.OIDC != nil || c.SAML != nil {
		return nil
	}
	if looksLikeSAMLConfig(raw) {
		var cfg SAMLProviderConfig
		if err := json.Unmarshal(data, &cfg); err != nil {
			return err
		}
		c.SAML = &cfg
		return nil
	}
	var cfg OIDCProviderConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	c.OIDC = &cfg
	return nil
}

func looksLikeSAMLConfig(raw map[string]json.RawMessage) bool {
	samlKeys := []string{
		"idp_entity_id", "idp_sso_url", "idp_certificate_pem", "sp_entity_id",
		"name_id_format", "want_assertions_signed", "email_attr", "name_attr",
		"given_name_attr", "family_name_attr", "picture_attr", "groups_attr",
		"roles_attr", "title_attr", "department_attr",
	}
	for _, k := range samlKeys {
		if _, ok := raw[k]; ok {
			return true
		}
	}
	return false
}

func decodeProviderConfigForProtocol(protocol string, raw []byte) (AuthProviderConfig, error) {
	if len(strings.TrimSpace(string(raw))) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return AuthProviderConfig{}, nil
	}
	// Support both flat JSON and nested {"oidc": ...} / {"saml": ...}.
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(raw, &outer); err != nil {
		return AuthProviderConfig{}, err
	}
	switch protocol {
	case ProtocolOIDC:
		target := raw
		if nested, ok := outer["oidc"]; ok {
			target = nested
		}
		var cfg OIDCProviderConfig
		if err := json.Unmarshal(target, &cfg); err != nil {
			return AuthProviderConfig{}, err
		}
		return AuthProviderConfig{OIDC: &cfg}, nil
	case ProtocolSAML:
		target := raw
		if nested, ok := outer["saml"]; ok {
			target = nested
		}
		var cfg SAMLProviderConfig
		if err := json.Unmarshal(target, &cfg); err != nil {
			return AuthProviderConfig{}, err
		}
		return AuthProviderConfig{SAML: &cfg}, nil
	default:
		var c AuthProviderConfig
		if err := json.Unmarshal(raw, &c); err != nil {
			return AuthProviderConfig{}, err
		}
		return c, nil
	}
}

// AuthProviderInput is the create/update payload for an upstream identity provider.
type AuthProviderInput struct {
	Slug         string             `json:"slug"`
	Name         string             `json:"name"`
	Protocol     string             `json:"protocol"`
	Enabled      *bool              `json:"enabled,omitempty"`
	IsDefault    *bool              `json:"is_default,omitempty"`
	Config       AuthProviderConfig `json:"config"`
	ClientSecret string             `json:"client_secret,omitempty"`
}

// UnmarshalJSON ensures Config is decoded strictly according to Protocol when both are present.
func (in *AuthProviderInput) UnmarshalJSON(data []byte) error {
	var wire struct {
		Slug         string          `json:"slug"`
		Name         string          `json:"name"`
		Protocol     string          `json:"protocol"`
		Enabled      *bool           `json:"enabled,omitempty"`
		IsDefault    *bool           `json:"is_default,omitempty"`
		Config       json.RawMessage `json:"config"`
		ClientSecret string          `json:"client_secret,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	in.Slug = wire.Slug
	in.Name = wire.Name
	in.Protocol = wire.Protocol
	in.Enabled = wire.Enabled
	in.IsDefault = wire.IsDefault
	in.ClientSecret = wire.ClientSecret
	if len(wire.Config) > 0 {
		proto := strings.ToLower(strings.TrimSpace(wire.Protocol))
		cfg, err := decodeProviderConfigForProtocol(proto, wire.Config)
		if err != nil {
			return err
		}
		in.Config = cfg
	}
	return nil
}

// AuthProviderTestResult reports live connectivity/configuration checks for an IdP.
type AuthProviderTestResult struct {
	OK       bool           `json:"ok"`
	Protocol string         `json:"protocol"`
	Message  string         `json:"message"`
	Details  map[string]any `json:"details,omitempty"`
}

func validateProviderURL(raw, field string, allowQuery bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errBadRequest(fmt.Sprintf("%s is required", field))
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return "", errBadRequest(fmt.Sprintf("%s is not a valid URL", field))
	}
	if u.User != nil || u.Fragment != "" || (!allowQuery && u.RawQuery != "") {
		return "", errBadRequest(fmt.Sprintf("%s contains disallowed URL components", field))
	}
	host := u.Hostname()
	if isBlockedMetadataHost(host) {
		return "", errBadRequest(fmt.Sprintf("%s points to a disallowed metadata or link-local address", field))
	}
	loopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback) {
		return "", errBadRequest(fmt.Sprintf("%s must use HTTPS (HTTP is only allowed on loopback)", field))
	}
	return u.String(), nil
}

// parseSAMLCertificates parses one or more X.509 certificates from a PEM bundle.
func parseSAMLCertificates(pemData string) ([]*x509.Certificate, error) {
	rest := []byte(strings.TrimSpace(pemData))
	if len(rest) == 0 {
		return nil, errBadRequest("idp_certificate_pem is required")
	}
	var certs []*x509.Certificate
	for len(rest) > 0 {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errBadRequest(fmt.Sprintf("invalid X.509 certificate in idp_certificate_pem: %v", err))
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		return nil, errBadRequest("idp_certificate_pem must contain a valid PEM-encoded X.509 certificate")
	}
	return certs, nil
}

func normalizeAndValidateProvider(slug, name, protocol string, cfg AuthProviderConfig) (string, string, string, AuthProviderConfig, error) {
	cleanSlug := strings.ToLower(strings.TrimSpace(slug))
	if !reProviderSlug.MatchString(cleanSlug) {
		return "", "", "", AuthProviderConfig{}, errBadRequest("slug must contain only lowercase letters, digits, and hyphens (1-64 chars, no leading/trailing hyphen)")
	}
	cleanName := strings.TrimSpace(name)
	if cleanName == "" || len(cleanName) > 128 {
		return "", "", "", AuthProviderConfig{}, errBadRequest("name is required and must be at most 128 characters")
	}
	cleanProto := strings.ToLower(strings.TrimSpace(protocol))
	switch cleanProto {
	case ProtocolOIDC:
		if cfg.OIDC == nil {
			return "", "", "", AuthProviderConfig{}, errBadRequest("oidc config is required")
		}
		oc := *cfg.OIDC
		issuer, err := validateProviderURL(oc.Issuer, "config.issuer", false)
		if err != nil {
			return "", "", "", AuthProviderConfig{}, err
		}
		oc.Issuer = strings.TrimRight(issuer, "/")
		oc.ClientID = strings.TrimSpace(oc.ClientID)
		if oc.ClientID == "" {
			return "", "", "", AuthProviderConfig{}, errBadRequest("config.client_id is required")
		}
		oc.Scopes = strings.TrimSpace(oc.Scopes)
		oc.GroupsClaim = strings.TrimSpace(oc.GroupsClaim)
		oc.RolesClaim = strings.TrimSpace(oc.RolesClaim)
		oc.AdminRole = strings.TrimSpace(oc.AdminRole)
		oc.EmailClaim = strings.TrimSpace(oc.EmailClaim)
		oc.NameClaim = strings.TrimSpace(oc.NameClaim)
		oc.PictureClaim = strings.TrimSpace(oc.PictureClaim)
		if strings.TrimSpace(oc.JWKSURL) != "" {
			jwks, err := validateProviderURL(oc.JWKSURL, "config.jwks_url", true)
			if err != nil {
				return "", "", "", AuthProviderConfig{}, err
			}
			oc.JWKSURL = jwks
		} else {
			oc.JWKSURL = ""
		}
		return cleanSlug, cleanName, cleanProto, AuthProviderConfig{OIDC: &oc}, nil

	case ProtocolSAML:
		if cfg.SAML == nil {
			return "", "", "", AuthProviderConfig{}, errBadRequest("saml config is required")
		}
		sc := *cfg.SAML
		sc.IDPEntityID = strings.TrimSpace(sc.IDPEntityID)
		if sc.IDPEntityID == "" {
			return "", "", "", AuthProviderConfig{}, errBadRequest("config.idp_entity_id is required")
		}
		ssoURL, err := validateProviderURL(sc.IDPSSOURL, "config.idp_sso_url", true)
		if err != nil {
			return "", "", "", AuthProviderConfig{}, err
		}
		sc.IDPSSOURL = ssoURL
		sc.IDPCertificatePEM = strings.TrimSpace(sc.IDPCertificatePEM)
		if _, err := parseSAMLCertificates(sc.IDPCertificatePEM); err != nil {
			return "", "", "", AuthProviderConfig{}, err
		}
		sc.SPEntityID = strings.TrimSpace(sc.SPEntityID)
		sc.NameIDFormat = strings.TrimSpace(sc.NameIDFormat)
		if sc.WantAssertionsSigned == nil {
			t := true
			sc.WantAssertionsSigned = &t
		}
		sc.EmailAttr = strings.TrimSpace(sc.EmailAttr)
		sc.NameAttr = strings.TrimSpace(sc.NameAttr)
		sc.GivenNameAttr = strings.TrimSpace(sc.GivenNameAttr)
		sc.FamilyNameAttr = strings.TrimSpace(sc.FamilyNameAttr)
		sc.PictureAttr = strings.TrimSpace(sc.PictureAttr)
		sc.GroupsAttr = strings.TrimSpace(sc.GroupsAttr)
		sc.RolesAttr = strings.TrimSpace(sc.RolesAttr)
		sc.AdminRole = strings.TrimSpace(sc.AdminRole)
		sc.TitleAttr = strings.TrimSpace(sc.TitleAttr)
		sc.DepartmentAttr = strings.TrimSpace(sc.DepartmentAttr)
		return cleanSlug, cleanName, cleanProto, AuthProviderConfig{SAML: &sc}, nil

	default:
		return "", "", "", AuthProviderConfig{}, errBadRequest("protocol must be 'oidc' or 'saml'")
	}
}

// ---------- Store Methods ----------

const authProviderCols = `id::text, org_id::text, slug, name, protocol, enabled, is_default, config, secret_enc, created_at, updated_at`

func scanAuthProvider(row pgx.Row) (*AuthProvider, error) {
	var p AuthProvider
	var configRaw []byte
	var createdAt, updatedAt time.Time
	err := row.Scan(
		&p.ID, &p.OrgID, &p.Slug, &p.Name, &p.Protocol, &p.Enabled, &p.IsDefault,
		&configRaw, &p.secretEnc, &createdAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	cfg, err := decodeProviderConfigForProtocol(p.Protocol, configRaw)
	if err != nil {
		return nil, fmt.Errorf("decode auth_provider config: %w", err)
	}
	p.Config = cfg
	p.Source = ProviderSourceDB
	p.HasSecret = p.secretEnc != nil && *p.secretEnc != ""
	p.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	p.UpdatedAt = updatedAt.UTC().Format(time.RFC3339Nano)
	return &p, nil
}

// ListAuthProviders lists all database-configured auth providers for orgID.
func (s *Store) ListAuthProviders(ctx context.Context, orgID string) ([]AuthProvider, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT `+authProviderCols+`
		 FROM auth_providers
		 WHERE org_id = $1
		 ORDER BY is_default DESC, created_at ASC`,
		orgID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AuthProvider, 0)
	for rows.Next() {
		p, err := scanAuthProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// GetAuthProviderByID fetches a database auth provider by (orgID, id).
func (s *Store) GetAuthProviderByID(ctx context.Context, orgID, id string) (*AuthProvider, error) {
	p, err := scanAuthProvider(s.pool.QueryRow(ctx,
		`SELECT `+authProviderCols+`
		 FROM auth_providers
		 WHERE org_id = $1 AND id = $2`,
		orgID, id,
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("auth provider not found")
	}
	return p, err
}

// GetAuthProviderBySlug fetches a database auth provider by (orgID, slug).
func (s *Store) GetAuthProviderBySlug(ctx context.Context, orgID, slug string) (*AuthProvider, error) {
	p, err := scanAuthProvider(s.pool.QueryRow(ctx,
		`SELECT `+authProviderCols+`
		 FROM auth_providers
		 WHERE org_id = $1 AND slug = $2`,
		orgID, strings.ToLower(strings.TrimSpace(slug)),
	))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("auth provider not found")
	}
	return p, err
}

// parseProviderKey parses a JSON-encoded [issuer, client_id] provider_key stored in oidc_identities.
func parseProviderKey(raw string) (issuer, clientID string, ok bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false
	}
	var parts []string
	if err := json.Unmarshal([]byte(raw), &parts); err != nil || len(parts) < 1 {
		return "", "", false
	}
	issuer = normalizeIssuer(parts[0])
	if issuer == "" {
		return "", "", false
	}
	if len(parts) >= 2 {
		clientID = strings.TrimSpace(parts[1])
	}
	return issuer, clientID, true
}

// GetAuthProviderByIssuer finds an enabled OIDC provider in orgID matching issuer.
func (s *Store) GetAuthProviderByIssuer(ctx context.Context, orgID, issuer string) (*AuthProvider, error) {
	return s.GetAuthProviderByIssuerAndClient(ctx, orgID, issuer, "")
}

// GetAuthProviderByIssuerAndClient finds an enabled OIDC provider in orgID matching
// issuer (trailing-slash-normalized) and, when clientID is non-empty, exact client_id.
func (s *Store) GetAuthProviderByIssuerAndClient(ctx context.Context, orgID, issuer, clientID string) (*AuthProvider, error) {
	targetIssuer := normalizeIssuer(issuer)
	if targetIssuer == "" {
		return nil, nil
	}
	targetClientID := strings.TrimSpace(clientID)
	providers, err := s.ListAuthProviders(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for i := range providers {
		p := &providers[i]
		if !p.Enabled || p.Protocol != ProtocolOIDC || p.Config.OIDC == nil {
			continue
		}
		if normalizeIssuer(p.Config.OIDC.Issuer) != targetIssuer {
			continue
		}
		if targetClientID != "" && p.Config.OIDC.ClientID != targetClientID {
			continue
		}
		return p, nil
	}
	return nil, nil
}

// CreateAuthProvider validates and inserts a new OIDC or SAML identity provider.
// If is_default is true, any previous default provider for orgID is cleared atomically.
func (s *Store) CreateAuthProvider(ctx context.Context, orgID string, masterKey []byte, input AuthProviderInput) (*AuthProvider, error) {
	slug, name, proto, cfg, err := normalizeAndValidateProvider(input.Slug, input.Name, input.Protocol, input.Config)
	if err != nil {
		return nil, err
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	isDefault := false
	if input.IsDefault != nil {
		isDefault = *input.IsDefault
	}
	var secretEnc *string
	if input.ClientSecret != "" {
		enc, err := crypto.EncryptSecret(masterKey, input.ClientSecret)
		if err != nil {
			return nil, errInternal("failed to encrypt provider secret")
		}
		secretEnc = &enc
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		return nil, errInternal("failed to encode provider config")
	}

	var created *AuthProvider
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if isDefault {
			if _, err := tx.Exec(ctx,
				`UPDATE auth_providers SET is_default = false, updated_at = now()
				 WHERE org_id = $1 AND is_default = true`,
				orgID,
			); err != nil {
				return err
			}
		}
		p, err := scanAuthProvider(tx.QueryRow(ctx,
			`INSERT INTO auth_providers (id, org_id, slug, name, protocol, enabled, is_default, config, secret_enc)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9)
			 RETURNING `+authProviderCols,
			crypto.UUIDv7(), orgID, slug, name, proto, enabled, isDefault, string(cfgBytes), secretEnc,
		))
		if err != nil {
			return mapAuthProviderConflict(err)
		}
		created = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// UpdateAuthProvider updates an existing auth provider. An empty ClientSecret preserves the
// previously encrypted secret_enc. Setting is_default=true atomically clears any prior default.
func (s *Store) UpdateAuthProvider(ctx context.Context, orgID, id string, masterKey []byte, input AuthProviderInput) (*AuthProvider, error) {
	var updated *AuthProvider
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		existing, err := scanAuthProvider(tx.QueryRow(ctx,
			`SELECT `+authProviderCols+`
			 FROM auth_providers
			 WHERE org_id = $1 AND id = $2
			 FOR UPDATE`,
			orgID, id,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotFound("auth provider not found")
		}
		if err != nil {
			return err
		}

		slug := input.Slug
		if strings.TrimSpace(slug) == "" {
			slug = existing.Slug
		}
		name := input.Name
		if strings.TrimSpace(name) == "" {
			name = existing.Name
		}
		proto := input.Protocol
		if strings.TrimSpace(proto) == "" {
			proto = existing.Protocol
		}
		cfgIn := input.Config
		if cfgIn.OIDC == nil && cfgIn.SAML == nil {
			cfgIn = existing.Config
		}

		cleanSlug, cleanName, cleanProto, cleanCfg, err := normalizeAndValidateProvider(slug, name, proto, cfgIn)
		if err != nil {
			return err
		}

		enabled := existing.Enabled
		if input.Enabled != nil {
			enabled = *input.Enabled
		}
		isDefault := existing.IsDefault
		if input.IsDefault != nil {
			isDefault = *input.IsDefault
		}

		secretEnc := existing.secretEnc
		if input.ClientSecret != "" {
			enc, err := crypto.EncryptSecret(masterKey, input.ClientSecret)
			if err != nil {
				return errInternal("failed to encrypt provider secret")
			}
			secretEnc = &enc
		}

		cfgBytes, err := json.Marshal(cleanCfg)
		if err != nil {
			return errInternal("failed to encode provider config")
		}

		if isDefault {
			if _, err := tx.Exec(ctx,
				`UPDATE auth_providers SET is_default = false, updated_at = now()
				 WHERE org_id = $1 AND is_default = true AND id <> $2`,
				orgID, id,
			); err != nil {
				return err
			}
		}

		p, err := scanAuthProvider(tx.QueryRow(ctx,
			`UPDATE auth_providers
			 SET slug = $3,
			     name = $4,
			     protocol = $5,
			     enabled = $6,
			     is_default = $7,
			     config = $8::jsonb,
			     secret_enc = $9,
			     updated_at = now()
			 WHERE org_id = $1 AND id = $2
			 RETURNING `+authProviderCols,
			orgID, id, cleanSlug, cleanName, cleanProto, enabled, isDefault, string(cfgBytes), secretEnc,
		))
		if err != nil {
			return mapAuthProviderConflict(err)
		}
		updated = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// DeleteAuthProvider removes a database auth provider by (orgID, id).
func (s *Store) DeleteAuthProvider(ctx context.Context, orgID, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM auth_providers WHERE org_id = $1 AND id = $2`, orgID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound("auth provider not found")
	}
	return nil
}

// DecryptProviderSecret decrypts an AES-256-GCM encrypted provider client secret.
func (s *Store) DecryptProviderSecret(masterKey []byte, secretEnc string) (string, error) {
	if secretEnc == "" {
		return "", nil
	}
	return crypto.DecryptSecret(masterKey, secretEnc)
}

func mapAuthProviderConflict(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return errConflict("slug_taken", "an auth provider with this slug already exists")
	}
	return err
}

// ---------- Effective Provider Resolution on Handler ----------

type resolvedOIDCProvider struct {
	Provider   AuthProvider
	OIDCConfig *config.OIDCConfig
	OIDCExtra  *OIDCProviderConfig
}

func (h *Handler) effectiveAuthProviders(ctx context.Context, orgID string) ([]AuthProvider, error) {
	dbProviders, err := h.store.ListAuthProviders(ctx, orgID)
	if err != nil {
		return nil, err
	}
	if h.cfg == nil || h.cfg.OIDC == nil {
		return dbProviders, nil
	}

	envIssuer := strings.TrimRight(h.cfg.OIDC.Issuer, "/")
	hasDefault := false
	shadowed := false
	for _, p := range dbProviders {
		if p.IsDefault {
			hasDefault = true
		}
		if p.Slug == EnvDefaultProviderSlug {
			shadowed = true
		}
		if p.Protocol == ProtocolOIDC && p.Config.OIDC != nil && strings.TrimRight(p.Config.OIDC.Issuer, "/") == envIssuer {
			shadowed = true
		}
	}
	if shadowed {
		return dbProviders, nil
	}

	envProvider := AuthProvider{
		ID:        EnvDefaultProviderID,
		OrgID:     orgID,
		Slug:      EnvDefaultProviderSlug,
		Name:      "OIDC SSO",
		Protocol:  ProtocolOIDC,
		Enabled:   true,
		IsDefault: !hasDefault,
		Source:    ProviderSourceEnv,
		HasSecret: h.cfg.OIDC.ClientSecret != "",
		Config: AuthProviderConfig{
			OIDC: &OIDCProviderConfig{
				Issuer:       envIssuer,
				ClientID:     h.cfg.OIDC.ClientID,
				Scopes:       DefaultOIDCScopes,
				GroupsClaim:  h.cfg.OIDC.GroupsClaim,
				RolesClaim:   h.cfg.OIDC.RolesClaim,
				AdminRole:    h.cfg.OIDC.AdminRole,
				AutoRedirect: true,
			},
		},
	}
	return append(dbProviders, envProvider), nil
}

func (h *Handler) publicAuthProviders(ctx context.Context, orgID string) ([]PublicAuthProvider, error) {
	all, err := h.effectiveAuthProviders(ctx, orgID)
	if err != nil {
		return nil, err
	}
	out := make([]PublicAuthProvider, 0, len(all))
	for _, p := range all {
		if !p.Enabled {
			continue
		}
		pub := PublicAuthProvider{
			ID:        p.ID,
			Slug:      p.Slug,
			Name:      p.Name,
			Protocol:  p.Protocol,
			IsDefault: p.IsDefault,
		}
		switch p.Protocol {
		case ProtocolOIDC:
			if p.Config.OIDC != nil {
				pub.AutoRedirect = p.Config.OIDC.AutoRedirect
			}
			pub.LoginURL = "/api/v1/auth/oidc/login?provider=" + url.QueryEscape(p.Slug)
		case ProtocolSAML:
			pub.LoginURL = "/api/v1/auth/saml/login?provider=" + url.QueryEscape(p.Slug)
			pub.MetadataURL = "/api/v1/auth/saml/metadata?provider=" + url.QueryEscape(p.Slug)
		}
		out = append(out, pub)
	}
	if len(out) == 1 {
		out[0].AutoRedirect = true
	}
	return out, nil
}

func (h *Handler) resolveOIDCProvider(ctx context.Context, orgID, slug string) (*resolvedOIDCProvider, error) {
	all, err := h.effectiveAuthProviders(ctx, orgID)
	if err != nil {
		return nil, err
	}
	wantSlug := strings.ToLower(strings.TrimSpace(slug))
	var chosen *AuthProvider
	for i := range all {
		p := &all[i]
		if !p.Enabled || p.Protocol != ProtocolOIDC || p.Config.OIDC == nil {
			continue
		}
		if wantSlug != "" {
			if p.Slug == wantSlug {
				chosen = p
				break
			}
			continue
		}
		if p.IsDefault {
			chosen = p
			break
		}
		if chosen == nil {
			chosen = p
		}
	}
	if chosen == nil {
		return nil, errNotFound("no oidc config for org")
	}

	oc := chosen.Config.OIDC
	var secret string
	if chosen.Source == ProviderSourceEnv && h.cfg.OIDC != nil {
		secret = h.cfg.OIDC.ClientSecret
	} else if chosen.secretEnc != nil && *chosen.secretEnc != "" {
		dec, err := h.store.DecryptProviderSecret(h.masterKey, *chosen.secretEnc)
		if err != nil {
			return nil, errInternal("failed to decrypt oidc provider secret")
		}
		secret = dec
	}

	oidcCfg := &config.OIDCConfig{
		Issuer:       strings.TrimRight(oc.Issuer, "/"),
		ClientID:     oc.ClientID,
		ClientSecret: secret,
		RolesClaim:   oc.EffectiveRolesClaim(),
		AdminRole:    oc.EffectiveAdminRole(),
		GroupsClaim:  oc.EffectiveGroupsClaim(),
	}
	if chosen.Source == ProviderSourceEnv && h.cfg.OIDC != nil {
		oidcCfg.MCPExchange = h.cfg.OIDC.MCPExchange
		oidcCfg.MCPApprovals = h.cfg.OIDC.MCPApprovals
	}
	return &resolvedOIDCProvider{
		Provider:   *chosen,
		OIDCConfig: oidcCfg,
		OIDCExtra:  oc,
	}, nil
}

func (h *Handler) resolveSAMLProvider(ctx context.Context, orgID, slug string) (*AuthProvider, error) {
	all, err := h.effectiveAuthProviders(ctx, orgID)
	if err != nil {
		return nil, err
	}
	wantSlug := strings.ToLower(strings.TrimSpace(slug))
	var chosen *AuthProvider
	for i := range all {
		p := &all[i]
		if !p.Enabled || p.Protocol != ProtocolSAML || p.Config.SAML == nil {
			continue
		}
		if wantSlug != "" {
			if p.Slug == wantSlug {
				chosen = p
				break
			}
			continue
		}
		if p.IsDefault {
			chosen = p
			break
		}
		if chosen == nil {
			chosen = p
		}
	}
	if chosen == nil {
		return nil, errNotFound("no saml config for org")
	}
	cp := *chosen
	return &cp, nil
}

// ---------- Admin Provider Test & HTTP Handlers ----------

// TestAuthProvider validates connectivity and configuration for an OIDC or SAML provider.
func (h *Handler) TestAuthProvider(ctx context.Context, orgID, providerID string) (*AuthProviderTestResult, error) {
	var p *AuthProvider
	if providerID == EnvDefaultProviderID {
		all, err := h.effectiveAuthProviders(ctx, orgID)
		if err != nil {
			return nil, err
		}
		for i := range all {
			if all[i].ID == EnvDefaultProviderID {
				cp := all[i]
				p = &cp
				break
			}
		}
		if p == nil {
			return nil, errNotFound("auth provider not found")
		}
	} else {
		if !crypto.IsUUID(providerID) {
			return nil, errBadRequest("invalid provider id")
		}
		var err error
		p, err = h.store.GetAuthProviderByID(ctx, orgID, providerID)
		if err != nil {
			return nil, err
		}
	}

	switch p.Protocol {
	case ProtocolOIDC:
		if p.Config.OIDC == nil {
			return &AuthProviderTestResult{OK: false, Protocol: ProtocolOIDC, Message: "missing OIDC configuration"}, nil
		}
		disc, err := fetchDiscovery(ctx, h.httpClient, p.Config.OIDC.Issuer)
		if err != nil {
			return &AuthProviderTestResult{
				OK:       false,
				Protocol: ProtocolOIDC,
				Message:  err.Error(),
			}, nil
		}
		jwksURL := strings.TrimSpace(p.Config.OIDC.JWKSURL)
		if jwksURL == "" {
			jwksURL = disc.JWKSURI
		}
		details := map[string]any{
			"issuer":                 disc.Issuer,
			"authorization_endpoint": disc.AuthorizationEndpoint,
			"token_endpoint":         disc.TokenEndpoint,
			"userinfo_endpoint":      disc.UserinfoEndpoint,
			"jwks_uri":               jwksURL,
		}
		if jwksURL != "" {
			validJWKS, err := validateIdentityEndpoint(jwksURL)
			if err != nil {
				return &AuthProviderTestResult{OK: false, Protocol: ProtocolOIDC, Message: err.Error(), Details: details}, nil
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, validJWKS, nil)
			if err != nil {
				return &AuthProviderTestResult{OK: false, Protocol: ProtocolOIDC, Message: "failed to construct JWKS request", Details: details}, nil
			}
			resp, err := h.httpClient.Do(req)
			if err != nil {
				return &AuthProviderTestResult{OK: false, Protocol: ProtocolOIDC, Message: fmt.Sprintf("JWKS fetch failed: %v", err), Details: details}, nil
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return &AuthProviderTestResult{OK: false, Protocol: ProtocolOIDC, Message: fmt.Sprintf("JWKS endpoint returned HTTP %d", resp.StatusCode), Details: details}, nil
			}
			var jwksDoc struct {
				Keys []json.RawMessage `json:"keys"`
			}
			if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&jwksDoc); err != nil {
				return &AuthProviderTestResult{OK: false, Protocol: ProtocolOIDC, Message: "JWKS response is not valid JSON", Details: details}, nil
			}
			details["jwks_key_count"] = len(jwksDoc.Keys)
		}
		return &AuthProviderTestResult{
			OK:       true,
			Protocol: ProtocolOIDC,
			Message:  "OIDC discovery and JWKS verified",
			Details:  details,
		}, nil

	case ProtocolSAML:
		if p.Config.SAML == nil {
			return &AuthProviderTestResult{OK: false, Protocol: ProtocolSAML, Message: "missing SAML configuration"}, nil
		}
		sc := p.Config.SAML
		ssoURL, err := validateProviderURL(sc.IDPSSOURL, "config.idp_sso_url", true)
		if err != nil {
			return &AuthProviderTestResult{OK: false, Protocol: ProtocolSAML, Message: err.Error()}, nil
		}
		certs, err := parseSAMLCertificates(sc.IDPCertificatePEM)
		if err != nil {
			return &AuthProviderTestResult{OK: false, Protocol: ProtocolSAML, Message: err.Error()}, nil
		}
		now := time.Now().UTC()
		validCount := 0
		expiredCount := 0
		notYetValidCount := 0
		var primary *x509.Certificate
		for _, c := range certs {
			switch {
			case now.After(c.NotAfter):
				expiredCount++
			case now.Before(c.NotBefore):
				notYetValidCount++
			default:
				validCount++
				if primary == nil {
					primary = c
				}
			}
		}
		if primary == nil {
			primary = certs[0]
		}
		allInvalid := validCount == 0
		appOrigin := strings.TrimRight(h.cfg.APIURL, "/")
		spEntityID := h.samlSPEntityID(p)
		metadataURL := appOrigin + "/api/v1/auth/saml/metadata?provider=" + url.QueryEscape(p.Slug)
		acsURL := appOrigin + "/api/v1/auth/saml/acs"
		details := map[string]any{
			"idp_entity_id":                   sc.IDPEntityID,
			"idp_sso_url":                     ssoURL,
			"certificate_count":               len(certs),
			"valid_certificate_count":         validCount,
			"expired_certificate_count":       expiredCount,
			"not_yet_valid_certificate_count": notYetValidCount,
			"certificate_subject":             primary.Subject.String(),
			"certificate_issuer":              primary.Issuer.String(),
			"certificate_not_before":          primary.NotBefore.UTC().Format(time.RFC3339),
			"certificate_not_after":           primary.NotAfter.UTC().Format(time.RFC3339),
			"certificate_expired":             allInvalid,
			"sp_entity_id":                    spEntityID,
			"sp_metadata_url":                 metadataURL,
			"sp_acs_url":                      acsURL,
		}
		if allInvalid {
			return &AuthProviderTestResult{
				OK:       false,
				Protocol: ProtocolSAML,
				Message:  "No currently valid SAML IdP X.509 certificate found (all certificates are expired or not yet valid)",
				Details:  details,
			}, nil
		}
		msg := "SAML IdP certificate and endpoints verified"
		if expiredCount > 0 || notYetValidCount > 0 {
			msg = fmt.Sprintf("SAML IdP certificate verified (%d active, %d expired, %d not yet valid)", validCount, expiredCount, notYetValidCount)
		}
		return &AuthProviderTestResult{
			OK:       true,
			Protocol: ProtocolSAML,
			Message:  msg,
			Details:  details,
		}, nil

	default:
		return &AuthProviderTestResult{OK: false, Protocol: p.Protocol, Message: "unsupported protocol"}, nil
	}
}

// RegisterAdminProviderRoutes registers admin CRUD & test routes for upstream identity providers.
func (h *Handler) RegisterAdminProviderRoutes(mux *http.ServeMux) {
	mux.Handle("GET /api/v1/admin/auth/providers", h.RequireAdmin(http.HandlerFunc(h.HandleListAuthProviders)))
	mux.Handle("POST /api/v1/admin/auth/providers", h.RequireAdmin(http.HandlerFunc(h.HandleCreateAuthProvider)))
	mux.Handle("PUT /api/v1/admin/auth/providers/{id}", h.RequireAdmin(http.HandlerFunc(h.HandleUpdateAuthProvider)))
	mux.Handle("DELETE /api/v1/admin/auth/providers/{id}", h.RequireAdmin(http.HandlerFunc(h.HandleDeleteAuthProvider)))
	mux.Handle("POST /api/v1/admin/auth/providers/{id}/test", h.RequireAdmin(http.HandlerFunc(h.HandleTestAuthProvider)))
}

// HandleListAuthProviders serves GET /api/v1/admin/auth/providers.
func (h *Handler) HandleListAuthProviders(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	providers, err := h.effectiveAuthProviders(r.Context(), admin.OrgID)
	if err != nil {
		writeError(w, errInternal("failed to list auth providers"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": providers})
}

// HandleCreateAuthProvider serves POST /api/v1/admin/auth/providers.
func (h *Handler) HandleCreateAuthProvider(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	var input AuthProviderInput
	if err := decodeJSONBody(r, &input); err != nil {
		writeError(w, err)
		return
	}
	created, err := h.store.CreateAuthProvider(r.Context(), admin.OrgID, h.masterKey, input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"provider": created})
}

// HandleUpdateAuthProvider serves PUT /api/v1/admin/auth/providers/{id}.
func (h *Handler) HandleUpdateAuthProvider(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	id := r.PathValue("id")
	if id == EnvDefaultProviderID {
		writeError(w, errMethodNotAllowed("environment-configured OIDC provider is read-only; create a database provider to override it"))
		return
	}
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid provider id"))
		return
	}
	var input AuthProviderInput
	if err := decodeJSONBody(r, &input); err != nil {
		writeError(w, err)
		return
	}
	updated, err := h.store.UpdateAuthProvider(r.Context(), admin.OrgID, id, h.masterKey, input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"provider": updated})
}

// HandleDeleteAuthProvider serves DELETE /api/v1/admin/auth/providers/{id}.
func (h *Handler) HandleDeleteAuthProvider(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	id := r.PathValue("id")
	if id == EnvDefaultProviderID {
		writeError(w, errMethodNotAllowed("environment-configured OIDC provider is read-only"))
		return
	}
	if !crypto.IsUUID(id) {
		writeError(w, errBadRequest("invalid provider id"))
		return
	}
	if err := h.store.DeleteAuthProvider(r.Context(), admin.OrgID, id); err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// HandleTestAuthProvider serves POST /api/v1/admin/auth/providers/{id}/test.
func (h *Handler) HandleTestAuthProvider(w http.ResponseWriter, r *http.Request) {
	admin := UserFromContext(r.Context())
	id := r.PathValue("id")
	res, err := h.TestAuthProvider(r.Context(), admin.OrgID, id)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
