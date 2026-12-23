package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
)

var reIntegrationSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// NotifyChannelAdminIntegrations is the PostgreSQL NOTIFY channel emitted whenever
// org-level integration configuration, shared connections, priorities, or probe results change.
const NotifyChannelAdminIntegrations = "guild_admin_integrations"

// NotifyChannelAdminCompliance is emitted whenever member activity or connection state
// changes in a way that can affect admin connection compliance views.
const NotifyChannelAdminCompliance = "guild_admin_compliance"

// NotifyChannelAdminLLMConfig is the PostgreSQL NOTIFY channel emitted whenever
// org-level Hosted LLM Gateway providers or model routes change.
const NotifyChannelAdminLLMConfig = "guild_admin_llm_config"

// NotifyChannelMemberConnections is emitted whenever org integrations, shared connections,
// or a member's personal OAuth/header connections change.
const NotifyChannelMemberConnections = "guild_member_connections"

func notifyAdminIntegrations(ctx context.Context, exec db.Querier, orgID, slug, action string) error {
	if exec == nil || strings.TrimSpace(orgID) == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]string{
		"org_id": orgID,
		"slug":   slug,
		"action": action,
	})
	if err != nil {
		return err
	}
	return db.Notify(ctx, exec, NotifyChannelAdminIntegrations, string(payload))
}

func notifyAdminCompliance(ctx context.Context, exec db.Querier, orgID string) error {
	if exec == nil || strings.TrimSpace(orgID) == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]string{
		"org_id": orgID,
	})
	if err != nil {
		return err
	}
	return db.Notify(ctx, exec, NotifyChannelAdminCompliance, string(payload))
}

func notifyMemberConnections(ctx context.Context, exec db.Querier, orgID, userID string) error {
	if exec == nil || strings.TrimSpace(orgID) == "" {
		return nil
	}
	fields := map[string]string{"org_id": orgID}
	if strings.TrimSpace(userID) != "" {
		fields["user_id"] = userID
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return db.Notify(ctx, exec, NotifyChannelMemberConnections, string(payload))
}

func notifyAgents(ctx context.Context, exec db.Querier, orgID string) error {
	if exec == nil || strings.TrimSpace(orgID) == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]string{"org_id": orgID})
	if err != nil {
		return err
	}
	return db.Notify(ctx, exec, "guild_agents", string(payload))
}

func notifyAdminLLMConfig(ctx context.Context, exec db.Querier, orgID, target, action string) error {
	if exec == nil || strings.TrimSpace(orgID) == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]string{
		"org_id": orgID,
		"target": target,
		"action": action,
	})
	if err != nil {
		return err
	}
	return db.Notify(ctx, exec, NotifyChannelAdminLLMConfig, string(payload))
}

// Store persists Guild Gateway integrations, isolated secrets, per-user OAuth connections,
// audit logs, LLM providers/routes, and authoritative usage records in PostgreSQL,
// backed by an atomic in-RAM RuntimeCache for hot-path reads.
type Store struct {
	pool      *pgxpool.Pool
	masterKey []byte
	cache     *RuntimeCache
}

// NewStore creates a Gateway Store bound to its own AES-256 master key.
func NewStore(pool *pgxpool.Pool, masterKey []byte) *Store {
	return &Store{
		pool:      pool,
		masterKey: append([]byte(nil), masterKey...),
		cache:     newRuntimeCache(),
	}
}

// Pool exposes the underlying pgx pool for read queries.
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// ValidateSlug checks that name is a valid Integration slug and not a reserved Control Center address.
func ValidateSlug(name string) error {
	if !reIntegrationSlug.MatchString(name) {
		return fmt.Errorf("integration slug %q must match %s", name, reIntegrationSlug.String())
	}
	switch name {
	case "catalog", "connect", "sources", "access", "llm":
		return fmt.Errorf("integration slug %q is reserved", name)
	}
	return nil
}

func classRank(c string) int {
	switch c {
	case "read":
		return 0
	case "write":
		return 1
	case "admin":
		return 2
	default:
		return 1
	}
}

// EffectiveToolPolicy returns the admin-curated enabled state, class, and always_ask rule for a tool.
func EffectiveToolPolicy(row *IntegrationRow, t DiscoveredTool) (enabled bool, class string, alwaysAsk bool) {
	enabled = true
	class = t.Class
	if class != "read" && class != "write" && class != "admin" {
		class = "write"
	}
	if cur, ok := row.ToolCuration[t.Name]; ok {
		if cur.Enabled != nil {
			enabled = *cur.Enabled
		}
		if cur.Class == "read" || cur.Class == "write" || cur.Class == "admin" {
			class = cur.Class
		}
		alwaysAsk = cur.AlwaysAsk
	}
	return enabled, class, alwaysAsk
}

// ClassAllowed reports whether a caller with ceiling/isAdmin may invoke a tool of toolClass.
func ClassAllowed(toolClass, ceiling string, isAdmin bool) bool {
	if isAdmin {
		return true
	}
	return ceilingAllows(toolClass, ceiling)
}

// ListIntegrations lists all Integration instances for an Org, including named shared connections
// and secret key names (never values).
func (s *Store) ListIntegrations(ctx context.Context, orgID string) ([]IntegrationRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT org_id::text, name, kind, label, mode, url, enabled, config,
		       oauth_config,
		       tool_curation, discovered_tools, last_probe_status, last_probe_error,
		       last_probed_at, updated_at,
		       member_auth_enabled, member_auth_method, member_url_override,
		       COALESCE(member_ceiling, ''), member_audience_mode, COALESCE(member_allowed_teams, '{}'),
		       COALESCE(required_teams, '{}')
		FROM integrations
		WHERE org_id = $1::uuid
		ORDER BY name ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []IntegrationRow
	bySlug := map[string]int{}
	for rows.Next() {
		r, err := scanIntegration(rows)
		if err != nil {
			return nil, err
		}
		bySlug[r.Name] = len(out)
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Load named shared connections ordered by priority DESC, name ASC.
	connRows, err := s.pool.Query(ctx, `
		SELECT integration_name, name, label, priority, enabled, url_override,
		       COALESCE(ceiling, ''), audience_mode, COALESCE(allowed_teams, '{}'), allow_autonomous,
		       tool_overrides, config,
		       discovered_tools, last_probe_status, last_probe_error, last_probed_at,
		       updated_at
		FROM integration_connections
		WHERE org_id = $1::uuid
		ORDER BY integration_name ASC, priority DESC, name ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer connRows.Close()
	for connRows.Next() {
		var slug string
		sc, err := scanSharedConnectionWithSlug(connRows, &slug)
		if err != nil {
			return nil, err
		}
		if idx, ok := bySlug[slug]; ok {
			out[idx].SharedConnections = append(out[idx].SharedConnections, *sc)
		}
	}
	if err := connRows.Err(); err != nil {
		return nil, err
	}

	// Populate stored secret key names scoped by (integration, connection_name).
	secRows, err := s.pool.Query(ctx, `
		SELECT integration, connection_name, name
		FROM integration_secrets
		WHERE org_id = $1::uuid
		ORDER BY integration ASC, connection_name ASC, name ASC
	`, orgID)
	if err == nil {
		defer secRows.Close()
		sharedKeys := map[string]map[string][]string{}
		memberKeys := map[string][]string{}
		hasDefaultOAuthSecret := map[string]bool{}
		for secRows.Next() {
			var slug, connName, k string
			if secRows.Scan(&slug, &connName, &k) != nil {
				continue
			}
			if connName == MemberDCRSecretScope {
				continue
			}
			if connName == MemberSecretScope {
				memberKeys[slug] = append(memberKeys[slug], k)
				continue
			}
			if sharedKeys[slug] == nil {
				sharedKeys[slug] = map[string][]string{}
			}
			sharedKeys[slug][connName] = append(sharedKeys[slug][connName], k)
			if connName == DefaultSharedConnName && k == "oauth_client_secret" {
				hasDefaultOAuthSecret[slug] = true
			}
		}
		for i := range out {
			slug := out[i].Name
			if defKeys := sharedKeys[slug][DefaultSharedConnName]; len(defKeys) > 0 {
				out[i].SecretKeys = defKeys
			} else {
				out[i].SecretKeys = []string{}
			}
			for j := range out[i].SharedConnections {
				cname := out[i].SharedConnections[j].Name
				if keys := sharedKeys[slug][cname]; len(keys) > 0 {
					out[i].SharedConnections[j].SecretKeys = keys
				} else {
					out[i].SharedConnections[j].SecretKeys = []string{}
				}
			}
			if mKeys := memberKeys[slug]; len(mKeys) > 0 {
				out[i].MemberAuth.SecretKeys = mKeys
			} else if hasDefaultOAuthSecret[slug] {
				out[i].MemberAuth.SecretKeys = []string{"oauth_client_secret"}
			} else {
				out[i].MemberAuth.SecretKeys = []string{}
			}
		}
	}

	for i := range out {
		normalizeIntegration(&out[i])
	}
	if out == nil {
		out = []IntegrationRow{}
	}
	return out, nil
}

// GetIntegration fetches one Integration by slug, including named shared connections and secret key names.
func (s *Store) GetIntegration(ctx context.Context, orgID, name string) (*IntegrationRow, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT org_id::text, name, kind, label, mode, url, enabled, config,
		       oauth_config,
		       tool_curation, discovered_tools, last_probe_status, last_probe_error,
		       last_probed_at, updated_at,
		       member_auth_enabled, member_auth_method, member_url_override,
		       COALESCE(member_ceiling, ''), member_audience_mode, COALESCE(member_allowed_teams, '{}'),
		       COALESCE(required_teams, '{}')
		FROM integrations
		WHERE org_id = $1::uuid AND name = $2
	`, orgID, name)
	it, err := scanIntegration(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	connRows, err := s.pool.Query(ctx, `
		SELECT name, label, priority, enabled, url_override,
		       COALESCE(ceiling, ''), audience_mode, COALESCE(allowed_teams, '{}'), allow_autonomous,
		       tool_overrides, config,
		       discovered_tools, last_probe_status, last_probe_error, last_probed_at,
		       updated_at
		FROM integration_connections
		WHERE org_id = $1::uuid AND integration_name = $2
		ORDER BY priority DESC, name ASC
	`, orgID, name)
	if err != nil {
		return nil, err
	}
	defer connRows.Close()
	for connRows.Next() {
		sc, err := scanSharedConnection(connRows)
		if err != nil {
			return nil, err
		}
		it.SharedConnections = append(it.SharedConnections, *sc)
	}
	if err := connRows.Err(); err != nil {
		return nil, err
	}

	secRows, err := s.pool.Query(ctx, `
		SELECT connection_name, name
		FROM integration_secrets
		WHERE org_id = $1::uuid AND integration = $2
		ORDER BY connection_name ASC, name ASC
	`, orgID, name)
	if err == nil {
		defer secRows.Close()
		byConn := map[string][]string{}
		var memberKeys []string
		hasDefaultOAuthSecret := false
		for secRows.Next() {
			var cname, k string
			if secRows.Scan(&cname, &k) != nil {
				continue
			}
			if cname == MemberDCRSecretScope {
				continue
			}
			if cname == MemberSecretScope {
				memberKeys = append(memberKeys, k)
				continue
			}
			byConn[cname] = append(byConn[cname], k)
			if cname == DefaultSharedConnName && k == "oauth_client_secret" {
				hasDefaultOAuthSecret = true
			}
		}
		if defKeys := byConn[DefaultSharedConnName]; len(defKeys) > 0 {
			it.SecretKeys = defKeys
		} else {
			it.SecretKeys = []string{}
		}
		for i := range it.SharedConnections {
			if keys := byConn[it.SharedConnections[i].Name]; len(keys) > 0 {
				it.SharedConnections[i].SecretKeys = keys
			} else {
				it.SharedConnections[i].SecretKeys = []string{}
			}
		}
		if len(memberKeys) > 0 {
			it.MemberAuth.SecretKeys = memberKeys
		} else if hasDefaultOAuthSecret {
			it.MemberAuth.SecretKeys = []string{"oauth_client_secret"}
		} else {
			it.MemberAuth.SecretKeys = []string{}
		}
	}

	normalizeIntegration(it)
	return it, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanIntegration(sc scanner) (*IntegrationRow, error) {
	var r IntegrationRow
	var cfgRaw, oauthRaw, curRaw, toolsRaw []byte
	err := sc.Scan(
		&r.OrgID, &r.Name, &r.Kind, &r.Label, &r.Mode, &r.URL, &r.Enabled, &cfgRaw,
		&oauthRaw,
		&curRaw, &toolsRaw, &r.LastProbeStatus, &r.LastProbeError,
		&r.LastProbedAt, &r.UpdatedAt,
		&r.MemberAuth.Enabled, &r.MemberAuth.Method, &r.MemberAuth.URLOverride,
		&r.MemberAuth.Ceiling, &r.MemberAuth.AudienceMode, &r.MemberAuth.AllowedTeams,
		&r.MemberAuth.RequiredTeams,
	)
	if err != nil {
		return nil, err
	}
	r.Config = map[string]any{}
	if len(cfgRaw) > 0 {
		_ = json.Unmarshal(cfgRaw, &r.Config)
	}
	if hdr, ok := r.Config["member_token_header"].(string); ok && strings.TrimSpace(hdr) != "" {
		r.MemberAuth.TokenHeader = strings.TrimSpace(hdr)
	}
	if pfx, ok := r.Config["member_token_prefix"].(string); ok {
		p := pfx
		r.MemberAuth.TokenPrefix = &p
	}
	if len(oauthRaw) > 0 {
		_ = json.Unmarshal(oauthRaw, &r.OAuthConfig)
	}
	r.MemberAuth.OAuthConfig = r.OAuthConfig
	r.ToolCuration = map[string]ToolCuration{}
	if len(curRaw) > 0 {
		_ = json.Unmarshal(curRaw, &r.ToolCuration)
	}
	r.DiscoveredTools = []DiscoveredTool{}
	if len(toolsRaw) > 0 {
		_ = json.Unmarshal(toolsRaw, &r.DiscoveredTools)
	}
	if r.Label == "" {
		r.Label = r.Name
	}
	if r.SecretKeys == nil {
		r.SecretKeys = []string{}
	}
	if r.SharedConnections == nil {
		r.SharedConnections = []SharedConnectionRow{}
	}
	if r.MemberAuth.AllowedTeams == nil {
		r.MemberAuth.AllowedTeams = []string{}
	}
	if r.MemberAuth.RequiredTeams == nil {
		r.MemberAuth.RequiredTeams = []string{}
	}
	if r.MemberAuth.SecretKeys == nil {
		r.MemberAuth.SecretKeys = []string{}
	}
	return &r, nil
}

func scanSharedConnection(sc scanner) (*SharedConnectionRow, error) {
	var r SharedConnectionRow
	var ovRaw, cfgRaw, toolsRaw []byte
	err := sc.Scan(
		&r.Name, &r.Label, &r.Priority, &r.Enabled, &r.URLOverride,
		&r.Ceiling, &r.AudienceMode, &r.AllowedTeams, &r.AllowAutonomous,
		&ovRaw, &cfgRaw,
		&toolsRaw, &r.LastProbeStatus, &r.LastProbeError, &r.LastProbedAt,
		&r.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.ToolOverrides = map[string]bool{}
	if len(ovRaw) > 0 {
		_ = json.Unmarshal(ovRaw, &r.ToolOverrides)
	}
	r.Config = map[string]any{}
	if len(cfgRaw) > 0 {
		_ = json.Unmarshal(cfgRaw, &r.Config)
	}
	r.DiscoveredTools = []DiscoveredTool{}
	if len(toolsRaw) > 0 {
		_ = json.Unmarshal(toolsRaw, &r.DiscoveredTools)
	}
	if r.Label == "" {
		r.Label = r.Name
	}
	if r.AllowedTeams == nil {
		r.AllowedTeams = []string{}
	}
	if r.SecretKeys == nil {
		r.SecretKeys = []string{}
	}
	return &r, nil
}

func scanSharedConnectionWithSlug(sc scanner, slug *string) (*SharedConnectionRow, error) {
	var r SharedConnectionRow
	var ovRaw, cfgRaw, toolsRaw []byte
	err := sc.Scan(
		slug, &r.Name, &r.Label, &r.Priority, &r.Enabled, &r.URLOverride,
		&r.Ceiling, &r.AudienceMode, &r.AllowedTeams, &r.AllowAutonomous,
		&ovRaw, &cfgRaw,
		&toolsRaw, &r.LastProbeStatus, &r.LastProbeError, &r.LastProbedAt,
		&r.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.ToolOverrides = map[string]bool{}
	if len(ovRaw) > 0 {
		_ = json.Unmarshal(ovRaw, &r.ToolOverrides)
	}
	r.Config = map[string]any{}
	if len(cfgRaw) > 0 {
		_ = json.Unmarshal(cfgRaw, &r.Config)
	}
	r.DiscoveredTools = []DiscoveredTool{}
	if len(toolsRaw) > 0 {
		_ = json.Unmarshal(toolsRaw, &r.DiscoveredTools)
	}
	if r.Label == "" {
		r.Label = r.Name
	}
	if r.AllowedTeams == nil {
		r.AllowedTeams = []string{}
	}
	if r.SecretKeys == nil {
		r.SecretKeys = []string{}
	}
	return &r, nil
}

// MemberAuthInput defines admin-editable per-user Member Auth settings on an Integration.
type MemberAuthInput struct {
	Enabled       bool               `json:"enabled"`
	Method        string             `json:"method"` // "oauth_dcr" | "oauth_static" | "personal_token"
	URLOverride   string             `json:"url_override"`
	Ceiling       string             `json:"ceiling"`       // "" (no ceiling) | "read" | "write" | "admin"
	AudienceMode  string             `json:"audience_mode"` // "org" | "teams" | "admins"
	AllowedTeams  []string           `json:"allowed_teams"`
	OAuthConfig   *OAuthClientConfig `json:"oauth_config,omitempty"`
	TokenHeader   string             `json:"token_header,omitempty"`
	TokenPrefix   *string            `json:"token_prefix,omitempty"`
	RequiredTeams []string           `json:"required_teams"`
	Secrets       map[string]string  `json:"secrets"` // write-only (e.g. "oauth_client_secret"); "__delete__" deletes
}

// UpsertSharedConnectionInput defines admin-editable fields for one named shared connection.
type UpsertSharedConnectionInput struct {
	Name            string            `json:"name"`
	Label           string            `json:"label"`
	Priority        *int              `json:"priority"`
	Enabled         *bool             `json:"enabled"`
	URLOverride     string            `json:"url_override"`
	Ceiling         string            `json:"ceiling"`       // "" (no ceiling) | "read" | "write" | "admin"
	AudienceMode    string            `json:"audience_mode"` // "org" | "teams" | "admins"
	AllowedTeams    []string          `json:"allowed_teams"`
	AllowAutonomous bool              `json:"allow_autonomous"`
	ToolOverrides   map[string]bool   `json:"tool_overrides"`
	Config          map[string]any    `json:"config"`
	Secrets         map[string]string `json:"secrets"` // write-only; empty leaves unchanged, "__delete__" deletes
}

// UpsertIntegrationInput defines fields editable by an Org admin.
type UpsertIntegrationInput struct {
	OrgID             string
	Name              string
	Kind              string
	Label             string
	Mode              string
	URL               string
	Enabled           bool
	Config            map[string]any
	OAuthConfig       OAuthClientConfig
	ToolCuration      map[string]ToolCuration
	Secrets           map[string]string // write-only default/member secret updates
	MemberAuth        *MemberAuthInput
	SharedConnections []UpsertSharedConnectionInput // optional initial/bulk shared connections
}

func upsertScopedSecretsTx(
	ctx context.Context,
	tx pgx.Tx,
	masterKey []byte,
	orgID, integrationName, connName string,
	secrets map[string]string,
) error {
	for key, val := range secrets {
		k := strings.TrimSpace(key)
		if k == "" || val == "" {
			continue
		}
		if val == "__delete__" {
			if _, err := tx.Exec(ctx, `
				DELETE FROM integration_secrets
				WHERE org_id = $1::uuid AND integration = $2 AND connection_name = $3 AND name = $4
			`, orgID, integrationName, connName, k); err != nil {
				return err
			}
			continue
		}
		enc, err := crypto.EncryptSecret(masterKey, val)
		if err != nil {
			return fmt.Errorf("encrypt secret %q: %w", k, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO integration_secrets (org_id, integration, connection_name, name, secret_enc, updated_at)
			VALUES ($1::uuid, $2, $3, $4, $5, now())
			ON CONFLICT (org_id, integration, connection_name, name) DO UPDATE SET
				secret_enc = EXCLUDED.secret_enc,
				updated_at = now()
		`, orgID, integrationName, connName, k, enc); err != nil {
			return err
		}
	}
	return nil
}

func upsertSharedConnectionTx(
	ctx context.Context,
	tx pgx.Tx,
	masterKey []byte,
	orgID, integrationName string,
	in UpsertSharedConnectionInput,
) error {
	if err := ValidateConnectionName(in.Name); err != nil {
		return err
	}
	priority := 100
	if in.Priority != nil {
		priority = *in.Priority
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	ceiling := in.Ceiling
	if ceiling != "" && ceiling != "read" && ceiling != "write" && ceiling != "admin" {
		return fmt.Errorf("invalid ceiling %q", ceiling)
	}
	audMode := in.AudienceMode
	if audMode == "" {
		audMode = "teams"
	}
	if audMode != "org" && audMode != "teams" && audMode != "admins" {
		return fmt.Errorf("invalid audience_mode %q", audMode)
	}
	label := strings.TrimSpace(in.Label)
	if label == "" {
		label = in.Name
	}
	allowedTeams := cleanStringSlice(in.AllowedTeams)
	if allowedTeams == nil {
		allowedTeams = []string{}
	}
	overrides := in.ToolOverrides
	if overrides == nil {
		overrides = map[string]bool{}
	}
	cfg := in.Config
	if cfg == nil {
		cfg = map[string]any{}
	}
	ovJSON, _ := json.Marshal(overrides)
	cfgJSON, _ := json.Marshal(cfg)

	if _, err := tx.Exec(ctx, `
		INSERT INTO integration_connections (
			org_id, integration_name, name, label, priority, enabled, url_override,
			ceiling, audience_mode, allowed_teams, allow_autonomous, tool_overrides, config, updated_at
		)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, $10, $11, $12::jsonb, $13::jsonb, now())
		ON CONFLICT (org_id, integration_name, name) DO UPDATE SET
			label = EXCLUDED.label,
			priority = EXCLUDED.priority,
			enabled = EXCLUDED.enabled,
			url_override = EXCLUDED.url_override,
			ceiling = EXCLUDED.ceiling,
			audience_mode = EXCLUDED.audience_mode,
			allowed_teams = EXCLUDED.allowed_teams,
			allow_autonomous = EXCLUDED.allow_autonomous,
			tool_overrides = EXCLUDED.tool_overrides,
			config = EXCLUDED.config,
			updated_at = now()
	`, orgID, integrationName, in.Name, label, priority, enabled, strings.TrimSpace(in.URLOverride),
		ceiling, audMode, allowedTeams, in.AllowAutonomous, ovJSON, cfgJSON); err != nil {
		return err
	}

	return upsertScopedSecretsTx(ctx, tx, masterKey, orgID, integrationName, in.Name, in.Secrets)
}

// UpsertIntegration atomically saves Integration settings, Member Auth config, optional Shared Connections,
// policy, and encrypted secrets, and refreshes the in-RAM RuntimeCache.
func (s *Store) UpsertIntegration(ctx context.Context, in UpsertIntegrationInput) (*IntegrationRow, error) {
	if err := ValidateSlug(in.Name); err != nil {
		return nil, err
	}
	// Resolve DB-compatible mode ('shared' | 'per_user_oauth').
	dbMode := in.Mode
	if dbMode == "both" {
		dbMode = "shared"
	}
	if dbMode == "" {
		if in.MemberAuth != nil && in.MemberAuth.Enabled && len(in.SharedConnections) == 0 {
			dbMode = "per_user_oauth"
		} else {
			dbMode = "shared"
		}
	}
	if dbMode != "shared" && dbMode != "per_user_oauth" {
		return nil, fmt.Errorf("invalid mode %q", in.Mode)
	}

	if in.Label == "" {
		in.Label = in.Name
	}
	if in.Config == nil {
		in.Config = map[string]any{}
	}
	if in.ToolCuration == nil {
		in.ToolCuration = map[string]ToolCuration{}
	}

	caps := ResolveIntegrationCapabilities(in.Kind, in.Name)

	// Resolve Member Auth columns.
	maEnabled := false
	maMethod := "oauth_dcr"
	if len(caps.SupportedMemberAuthModes) > 0 {
		maMethod = caps.SupportedMemberAuthModes[0]
	}
	maURLOverride := ""
	maCeiling := ""
	maAudMode := "org"
	maAllowedTeams := []string{}
	maRequiredTeams := []string{}
	var memberSecrets map[string]string

	if in.MemberAuth != nil {
		maEnabled = in.MemberAuth.Enabled
		if in.MemberAuth.Method != "" {
			if in.MemberAuth.Method != "oauth_dcr" && in.MemberAuth.Method != "oauth_static" && in.MemberAuth.Method != "personal_token" {
				return nil, fmt.Errorf("invalid member_auth.method %q", in.MemberAuth.Method)
			}
			maMethod = in.MemberAuth.Method
		}
		maURLOverride = strings.TrimSpace(in.MemberAuth.URLOverride)
		if in.MemberAuth.Ceiling != "" {
			if in.MemberAuth.Ceiling != "read" && in.MemberAuth.Ceiling != "write" && in.MemberAuth.Ceiling != "admin" {
				return nil, fmt.Errorf("invalid member_auth.ceiling %q", in.MemberAuth.Ceiling)
			}
			maCeiling = in.MemberAuth.Ceiling
		}
		if in.MemberAuth.AudienceMode != "" {
			if in.MemberAuth.AudienceMode != "org" && in.MemberAuth.AudienceMode != "teams" && in.MemberAuth.AudienceMode != "admins" {
				return nil, fmt.Errorf("invalid member_auth.audience_mode %q", in.MemberAuth.AudienceMode)
			}
			maAudMode = in.MemberAuth.AudienceMode
		}
		maAllowedTeams = cleanStringSlice(in.MemberAuth.AllowedTeams)
		maRequiredTeams = cleanStringSlice(in.MemberAuth.RequiredTeams)
		sort.Strings(maRequiredTeams)
		if in.MemberAuth.OAuthConfig != nil {
			in.OAuthConfig = *in.MemberAuth.OAuthConfig
		}
		if maMethod == "oauth_static" {
			in.OAuthConfig.StaticOAuthRequired = true
		}
		if hdr := strings.TrimSpace(in.MemberAuth.TokenHeader); hdr != "" {
			in.Config["member_token_header"] = hdr
		} else {
			delete(in.Config, "member_token_header")
		}
		if in.MemberAuth.TokenPrefix != nil {
			in.Config["member_token_prefix"] = *in.MemberAuth.TokenPrefix
		} else {
			delete(in.Config, "member_token_prefix")
		}
		memberSecrets = in.MemberAuth.Secrets
	} else if dbMode == "per_user_oauth" {
		maEnabled = true
		if in.OAuthConfig.StaticOAuthRequired {
			maMethod = "oauth_static"
		} else {
			maMethod = "oauth_dcr"
		}
	}

	if maEnabled {
		if !caps.AllowMemberAuth {
			return nil, errors.New("This integration only supports shared organization connections")
		}
		if len(caps.SupportedMemberAuthModes) > 0 && !slices.Contains(caps.SupportedMemberAuthModes, maMethod) {
			return nil, fmt.Errorf("Auth method %q is not supported by this integration (supported: %s)", maMethod, strings.Join(caps.SupportedMemberAuthModes, ", "))
		}
	} else if !caps.AllowMemberAuth && len(maRequiredTeams) > 0 {
		return nil, errors.New("This integration only supports shared organization connections")
	}

	cfgJSON, _ := json.Marshal(in.Config)
	oauthJSON, _ := json.Marshal(in.OAuthConfig)
	curJSON, _ := json.Marshal(in.ToolCuration)

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
		INSERT INTO integrations (
			org_id, name, kind, label, mode, url, enabled, config,
			oauth_config, tool_curation,
			member_auth_enabled, member_auth_method, member_url_override,
			member_ceiling, member_audience_mode, member_allowed_teams, required_teams,
			updated_at
		)
		VALUES (
			$1::uuid, $2, $3, $4, $5, $6, $7, $8::jsonb,
			$9::jsonb, $10::jsonb,
			$11, $12, $13,
			NULLIF($14, ''), $15, $16, $17,
			now()
		)
		ON CONFLICT (org_id, name) DO UPDATE SET
			kind = EXCLUDED.kind,
			label = EXCLUDED.label,
			mode = EXCLUDED.mode,
			url = EXCLUDED.url,
			enabled = EXCLUDED.enabled,
			config = EXCLUDED.config,
			oauth_config = EXCLUDED.oauth_config,
			tool_curation = EXCLUDED.tool_curation,
			member_auth_enabled = EXCLUDED.member_auth_enabled,
			member_auth_method = EXCLUDED.member_auth_method,
			member_url_override = EXCLUDED.member_url_override,
			member_ceiling = EXCLUDED.member_ceiling,
			member_audience_mode = EXCLUDED.member_audience_mode,
			member_allowed_teams = EXCLUDED.member_allowed_teams,
			required_teams = EXCLUDED.required_teams,
			updated_at = now()
	`, in.OrgID, in.Name, in.Kind, in.Label, dbMode, strings.TrimSpace(in.URL), in.Enabled,
			cfgJSON, oauthJSON, curJSON,
			maEnabled, maMethod, maURLOverride, maCeiling, maAudMode, maAllowedTeams, maRequiredTeams)
		if err != nil {
			return err
		}

		// Upsert member auth secrets under '__member__'.
		if len(memberSecrets) > 0 {
			if err := upsertScopedSecretsTx(ctx, tx, s.masterKey, in.OrgID, in.Name, MemberSecretScope, memberSecrets); err != nil {
				return err
			}
		}

		// Handle explicit initial/bulk shared connections if provided.
		if len(in.SharedConnections) > 0 {
			for _, sc := range in.SharedConnections {
				if err := upsertSharedConnectionTx(ctx, tx, s.masterKey, in.OrgID, in.Name, sc); err != nil {
					return err
				}
			}
		} else if in.MemberAuth == nil && dbMode == "shared" {
			// Ensure a 'default' shared connection exists if none are present yet.
			var existingConns int
			_ = tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM integration_connections WHERE org_id = $1::uuid AND integration_name = $2
		`, in.OrgID, in.Name).Scan(&existingConns)
			if existingConns == 0 {
				prio := 100
				en := true
				if err := upsertSharedConnectionTx(ctx, tx, s.masterKey, in.OrgID, in.Name, UpsertSharedConnectionInput{
					Name:         DefaultSharedConnName,
					Label:        "Default",
					Priority:     &prio,
					Enabled:      &en,
					Ceiling:      "",
					AudienceMode: "admins",
					AllowedTeams: []string{},
				}); err != nil {
					return err
				}
			}
		}

		// Handle legacy top-level Secrets map.
		if len(in.Secrets) > 0 {
			defaultSecrets := map[string]string{}
			oauthSec := map[string]string{}
			for k, v := range in.Secrets {
				if k == "oauth_client_secret" {
					oauthSec[k] = v
				} else {
					defaultSecrets[k] = v
				}
			}
			if len(defaultSecrets) > 0 {
				if err := upsertScopedSecretsTx(ctx, tx, s.masterKey, in.OrgID, in.Name, DefaultSharedConnName, defaultSecrets); err != nil {
					return err
				}
			}
			if len(oauthSec) > 0 {
				if err := upsertScopedSecretsTx(ctx, tx, s.masterKey, in.OrgID, in.Name, MemberSecretScope, oauthSec); err != nil {
					return err
				}
			}
		}

		if err := notifyAdminIntegrations(ctx, tx, in.OrgID, in.Name, "upsert_integration"); err != nil {
			return err
		}
		if err := notifyMemberConnections(ctx, tx, in.OrgID, ""); err != nil {
			return err
		}
		return notifyAgents(ctx, tx, in.OrgID)
	})
	if err != nil {
		return nil, err
	}
	_ = s.RefreshCache(ctx)
	return s.GetIntegration(ctx, in.OrgID, in.Name)
}

// UpsertSharedConnection creates or updates one named shared connection on an existing Integration.
func (s *Store) UpsertSharedConnection(
	ctx context.Context,
	orgID, integrationName string,
	in UpsertSharedConnectionInput,
) (*SharedConnectionRow, *IntegrationRow, error) {
	if err := ValidateConnectionName(in.Name); err != nil {
		return nil, nil, err
	}
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM integrations WHERE org_id = $1::uuid AND name = $2)
	`, orgID, integrationName).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("integration %q not found", integrationName)
		}

		if err := upsertSharedConnectionTx(ctx, tx, s.masterKey, orgID, integrationName, in); err != nil {
			return err
		}
		if err := notifyAdminIntegrations(ctx, tx, orgID, integrationName, "upsert_shared_connection"); err != nil {
			return err
		}
		return notifyMemberConnections(ctx, tx, orgID, "")
	})
	if err != nil {
		return nil, nil, err
	}
	_ = s.RefreshCache(ctx)

	it, err := s.GetIntegration(ctx, orgID, integrationName)
	if err != nil {
		return nil, nil, err
	}
	var saved *SharedConnectionRow
	if it != nil {
		for i := range it.SharedConnections {
			if it.SharedConnections[i].Name == in.Name {
				cp := it.SharedConnections[i]
				saved = &cp
				break
			}
		}
	}
	return saved, it, nil
}

// DeleteSharedConnection removes one named shared connection and its scoped secrets.
func (s *Store) DeleteSharedConnection(ctx context.Context, orgID, integrationName, connName string) (*IntegrationRow, error) {
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		_, _ = tx.Exec(ctx, `
		DELETE FROM integration_secrets
		WHERE org_id = $1::uuid AND integration = $2 AND connection_name = $3
	`, orgID, integrationName, connName)
		tag, err := tx.Exec(ctx, `
		DELETE FROM integration_connections
		WHERE org_id = $1::uuid AND integration_name = $2 AND name = $3
	`, orgID, integrationName, connName)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("connection %q not found", connName)
		}
		if err := notifyAdminIntegrations(ctx, tx, orgID, integrationName, "delete_shared_connection"); err != nil {
			return err
		}
		return notifyMemberConnections(ctx, tx, orgID, "")
	})
	if err != nil {
		return nil, err
	}
	_ = s.RefreshCache(ctx)
	return s.GetIntegration(ctx, orgID, integrationName)
}

// ReorderSharedConnections atomically sets descending priorities for an Integration's shared connections
// matching the order slice (index 0 gets highest priority).
func (s *Store) ReorderSharedConnections(ctx context.Context, orgID, integrationName string, order []string) (*IntegrationRow, error) {
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		// Load existing connection names in current priority order so any unlisted connections keep relative order below.
		rows, err := tx.Query(ctx, `
		SELECT name FROM integration_connections
		WHERE org_id = $1::uuid AND integration_name = $2
		ORDER BY priority DESC, name ASC
	`, orgID, integrationName)
		if err != nil {
			return err
		}
		var existing []string
		existingSet := map[string]bool{}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				rows.Close()
				return err
			}
			existing = append(existing, n)
			existingSet[n] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		finalOrder := make([]string, 0, len(existing))
		seen := map[string]bool{}
		for _, n := range order {
			clean := strings.TrimSpace(n)
			if existingSet[clean] && !seen[clean] {
				seen[clean] = true
				finalOrder = append(finalOrder, clean)
			}
		}
		for _, n := range existing {
			if !seen[n] {
				finalOrder = append(finalOrder, n)
			}
		}

		total := len(finalOrder)
		for i, name := range finalOrder {
			prio := (total - i) * 100
			if _, err := tx.Exec(ctx, `
			UPDATE integration_connections
			SET priority = $4, updated_at = now()
			WHERE org_id = $1::uuid AND integration_name = $2 AND name = $3
		`, orgID, integrationName, name, prio); err != nil {
				return err
			}
		}

		if err := notifyAdminIntegrations(ctx, tx, orgID, integrationName, "reorder_shared_connections"); err != nil {
			return err
		}
		return notifyMemberConnections(ctx, tx, orgID, "")
	})
	if err != nil {
		return nil, err
	}
	_ = s.RefreshCache(ctx)
	return s.GetIntegration(ctx, orgID, integrationName)
}

// DeleteIntegration removes an Integration and its connections, secrets, and member connections.
func (s *Store) DeleteIntegration(ctx context.Context, orgID, name string) error {
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		_, _ = tx.Exec(ctx, `DELETE FROM integration_secrets WHERE org_id = $1::uuid AND integration = $2`, orgID, name)
		_, err := tx.Exec(ctx, `DELETE FROM integrations WHERE org_id = $1::uuid AND name = $2`, orgID, name)
		if err != nil {
			return err
		}
		if err := notifyAdminIntegrations(ctx, tx, orgID, name, "delete_integration"); err != nil {
			return err
		}
		if err := notifyMemberConnections(ctx, tx, orgID, ""); err != nil {
			return err
		}
		return notifyAgents(ctx, tx, orgID)
	})
	if err != nil {
		return err
	}
	_ = s.RefreshCache(ctx)
	return nil
}

// LoadConnectionSecrets decrypts all stored secrets for one named connection (or '__member__' for Member Auth).
func (s *Store) LoadConnectionSecrets(ctx context.Context, orgID, integrationName, connName string) (map[string]string, error) {
	if connName == "" {
		connName = DefaultSharedConnName
	}
	rows, err := s.pool.Query(ctx, `
		SELECT name, secret_enc
		FROM integration_secrets
		WHERE org_id = $1::uuid AND integration = $2 AND connection_name = $3
	`, orgID, integrationName, connName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, enc string
		if err := rows.Scan(&k, &enc); err != nil {
			return nil, err
		}
		plain, err := crypto.DecryptSecret(s.masterKey, enc)
		if err != nil {
			return nil, fmt.Errorf("decrypt integration secret %s/%s/%s: %w", integrationName, connName, k, err)
		}
		out[k] = plain
	}
	return out, rows.Err()
}

// CachedDCRClient holds a dynamically registered OAuth 2.0 client (RFC 7591) cached per
// (org, integration, registration_endpoint, redirect_uri) in integration_secrets under MemberDCRSecretScope.
type CachedDCRClient struct {
	ClientID              string `json:"client_id"`
	ClientSecret          string `json:"client_secret,omitempty"`
	ClientSecretExpiresAt int64  `json:"client_secret_expires_at,omitempty"`
	RegistrationEndpoint  string `json:"registration_endpoint"`
	RedirectURI           string `json:"redirect_uri"`
}

// GetDCRClientOnConn reads and decrypts one cached DCR client registration.
// Returns (nil, nil) when no cached registration exists or the stored payload cannot be decoded.
func (s *Store) GetDCRClientOnConn(
	ctx context.Context,
	pgConn *pgxpool.Conn,
	orgID, integrationName, cacheKey string,
) (*CachedDCRClient, error) {
	const q = `
		SELECT secret_enc
		FROM integration_secrets
		WHERE org_id = $1::uuid AND integration = $2 AND connection_name = $3 AND name = $4
	`
	var row pgx.Row
	if pgConn != nil {
		row = pgConn.QueryRow(ctx, q, orgID, integrationName, MemberDCRSecretScope, cacheKey)
	} else {
		if s.pool == nil {
			return nil, nil
		}
		row = s.pool.QueryRow(ctx, q, orgID, integrationName, MemberDCRSecretScope, cacheKey)
	}
	var enc string
	if err := row.Scan(&enc); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	plain, err := crypto.DecryptSecret(s.masterKey, enc)
	if err != nil {
		return nil, nil
	}
	var client CachedDCRClient
	if err := json.Unmarshal([]byte(plain), &client); err != nil || strings.TrimSpace(client.ClientID) == "" {
		return nil, nil
	}
	return &client, nil
}

// PutDCRClientOnConn encrypts and persists one cached DCR client registration in integration_secrets.
func (s *Store) PutDCRClientOnConn(
	ctx context.Context,
	pgConn *pgxpool.Conn,
	orgID, integrationName, cacheKey string,
	client CachedDCRClient,
) error {
	raw, err := json.Marshal(client)
	if err != nil {
		return err
	}
	enc, err := crypto.EncryptSecret(s.masterKey, string(raw))
	if err != nil {
		return err
	}
	const q = `
		INSERT INTO integration_secrets (org_id, integration, connection_name, name, secret_enc, updated_at)
		VALUES ($1::uuid, $2, $3, $4, $5, now())
		ON CONFLICT (org_id, integration, connection_name, name) DO UPDATE SET
			secret_enc = EXCLUDED.secret_enc,
			updated_at = now()
	`
	if pgConn != nil {
		_, err = pgConn.Exec(ctx, q, orgID, integrationName, MemberDCRSecretScope, cacheKey, enc)
		return err
	}
	if s.pool == nil {
		return nil
	}
	_, err = s.pool.Exec(ctx, q, orgID, integrationName, MemberDCRSecretScope, cacheKey, enc)
	return err
}

// DeleteDCRClientByClientID removes cached DCR registration rows for (orgID, integrationName)
// whose stored client_id matches clientID using compare-and-delete on secret_enc so a concurrent
// replacement registration is never clobbered.
func (s *Store) DeleteDCRClientByClientID(ctx context.Context, orgID, integrationName, clientID string) error {
	return s.DeleteDCRClientByClientIDOnConn(ctx, nil, orgID, integrationName, clientID)
}

// DeleteDCRClientByClientIDOnConn is like DeleteDCRClientByClientID but runs on pgConn when non-nil.
func (s *Store) DeleteDCRClientByClientIDOnConn(
	ctx context.Context,
	pgConn *pgxpool.Conn,
	orgID, integrationName, clientID string,
) error {
	if strings.TrimSpace(clientID) == "" {
		return nil
	}
	const selectQ = `
		SELECT name, secret_enc
		FROM integration_secrets
		WHERE org_id = $1::uuid AND integration = $2 AND connection_name = $3
	`
	var (
		rows pgx.Rows
		err  error
	)
	if pgConn != nil {
		rows, err = pgConn.Query(ctx, selectQ, orgID, integrationName, MemberDCRSecretScope)
	} else {
		if s.pool == nil {
			return nil
		}
		rows, err = s.pool.Query(ctx, selectQ, orgID, integrationName, MemberDCRSecretScope)
	}
	if err != nil {
		return err
	}
	type match struct {
		key string
		enc string
	}
	var toDelete []match
	for rows.Next() {
		var key, enc string
		if err := rows.Scan(&key, &enc); err != nil {
			rows.Close()
			return err
		}
		plain, derr := crypto.DecryptSecret(s.masterKey, enc)
		if derr != nil {
			continue
		}
		var client CachedDCRClient
		if json.Unmarshal([]byte(plain), &client) == nil && client.ClientID == clientID {
			toDelete = append(toDelete, match{key: key, enc: enc})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	const deleteQ = `
		DELETE FROM integration_secrets
		WHERE org_id = $1::uuid AND integration = $2 AND connection_name = $3 AND name = $4 AND secret_enc = $5
	`
	for _, m := range toDelete {
		if pgConn != nil {
			_, err = pgConn.Exec(ctx, deleteQ, orgID, integrationName, MemberDCRSecretScope, m.key, m.enc)
		} else {
			_, err = s.pool.Exec(ctx, deleteQ, orgID, integrationName, MemberDCRSecretScope, m.key, m.enc)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// LoadIntegrationSecrets decrypts stored secrets for the 'default' connection (and oauth_client_secret from '__member__').
func (s *Store) LoadIntegrationSecrets(ctx context.Context, orgID, name string) (map[string]string, error) {
	out, err := s.LoadConnectionSecrets(ctx, orgID, name, DefaultSharedConnName)
	if err != nil {
		return nil, err
	}
	if _, ok := out["oauth_client_secret"]; !ok {
		mSec, merr := s.LoadConnectionSecrets(ctx, orgID, name, MemberSecretScope)
		if merr == nil && mSec["oauth_client_secret"] != "" {
			out["oauth_client_secret"] = mSec["oauth_client_secret"]
		}
	}
	return out, nil
}

// UpdateProbeResult persists live discovered tools and health status after probing an Integration.
// last_probed_at is always updated; notifications and cache refreshes fire only when tools or health changed.
func (s *Store) UpdateProbeResult(ctx context.Context, orgID, name, status, errMsg string, tools []DiscoveredTool) error {
	if tools == nil {
		tools = []DiscoveredTool{}
	}
	toolsJSON, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	var changed bool
	err = s.pool.QueryRow(ctx, `
		WITH prev AS (
			SELECT discovered_tools,
			       COALESCE(last_probe_status, '') AS last_probe_status,
			       COALESCE(last_probe_error, '') AS last_probe_error
			FROM integrations
			WHERE org_id = $1::uuid AND name = $2
		)
		UPDATE integrations i
		SET discovered_tools = CASE WHEN $4 = 'ok' THEN $5::jsonb ELSE i.discovered_tools END,
		    last_probe_status = $4,
		    last_probe_error = $3,
		    last_probed_at = now(),
		    updated_at = CASE
		        WHEN ($4 = 'ok' AND prev.discovered_tools IS DISTINCT FROM $5::jsonb)
		          OR prev.last_probe_status IS DISTINCT FROM $4
		          OR prev.last_probe_error IS DISTINCT FROM $3
		        THEN now()
		        ELSE i.updated_at
		    END
		FROM prev
		WHERE i.org_id = $1::uuid AND i.name = $2
		RETURNING (
		    ($4 = 'ok' AND prev.discovered_tools IS DISTINCT FROM $5::jsonb)
		    OR prev.last_probe_status IS DISTINCT FROM $4
		    OR prev.last_probe_error IS DISTINCT FROM $3
		)
	`, orgID, name, errMsg, status, toolsJSON).Scan(&changed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !changed {
		return nil
	}
	if nerr := notifyAdminIntegrations(ctx, s.pool, orgID, name, "probe_integration"); nerr != nil {
		slog.Warn("notify admin integrations after probe failed", "org_id", orgID, "slug", name, "err", nerr)
	}
	if nerr := notifyMemberConnections(ctx, s.pool, orgID, ""); nerr != nil {
		slog.Warn("notify member connections after probe failed", "org_id", orgID, "slug", name, "err", nerr)
	}
	flushCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	if ferr := db.FlushBus(flushCtx, s.pool); ferr != nil {
		slog.Warn("flush notification bus after probe failed", "org_id", orgID, "slug", name, "err", ferr)
	}
	cancel()
	_ = s.RefreshCache(ctx)
	return nil
}

// UpdateSharedConnectionProbeResult persists live discovered tools and probe health on a specific
// named shared connection row, keeps the parent integration's summary probe state updated,
// and refreshes the in-RAM RuntimeCache and WS subscribers when tools or probe health changed.
func (s *Store) UpdateSharedConnectionProbeResult(
	ctx context.Context,
	orgID, slug, connName, status, errMsg string,
	tools []DiscoveredTool,
) error {
	if tools == nil {
		tools = []DiscoveredTool{}
	}
	toolsJSON, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	var anyChanged bool
	err = db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		var connChanged bool
		err := tx.QueryRow(ctx, `
		WITH prev AS (
			SELECT discovered_tools,
			       COALESCE(last_probe_status, '') AS last_probe_status,
			       COALESCE(last_probe_error, '') AS last_probe_error
			FROM integration_connections
			WHERE org_id = $1::uuid AND integration_name = $2 AND name = $3
		)
		UPDATE integration_connections ic
		SET discovered_tools = CASE WHEN $5 = 'ok' THEN $6::jsonb ELSE ic.discovered_tools END,
		    last_probe_status = $5,
		    last_probe_error = $4,
		    last_probed_at = now(),
		    updated_at = CASE
		        WHEN ($5 = 'ok' AND prev.discovered_tools IS DISTINCT FROM $6::jsonb)
		          OR prev.last_probe_status IS DISTINCT FROM $5
		          OR prev.last_probe_error IS DISTINCT FROM $4
		        THEN now()
		        ELSE ic.updated_at
		    END
		FROM prev
		WHERE ic.org_id = $1::uuid AND ic.integration_name = $2 AND ic.name = $3
		RETURNING (
		    ($5 = 'ok' AND prev.discovered_tools IS DISTINCT FROM $6::jsonb)
		    OR prev.last_probe_status IS DISTINCT FROM $5
		    OR prev.last_probe_error IS DISTINCT FROM $4
		)
	`, orgID, slug, connName, errMsg, status, toolsJSON).Scan(&connChanged)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		// Keep integrations.discovered_tools updated as the priority-ordered union of probed shared
		// connections for Control Center summary & curation visibility.
		summaryJSON := toolsJSON
		if status == "ok" {
			rows, qerr := tx.Query(ctx, `
			SELECT discovered_tools
			FROM integration_connections
			WHERE org_id = $1::uuid AND integration_name = $2
			ORDER BY priority DESC, name ASC
		`, orgID, slug)
			if qerr == nil {
				var union []DiscoveredTool
				seen := map[string]bool{}
				for rows.Next() {
					var raw []byte
					if rows.Scan(&raw) != nil || len(raw) == 0 {
						continue
					}
					var list []DiscoveredTool
					if json.Unmarshal(raw, &list) != nil {
						continue
					}
					for _, dt := range list {
						if dt.Name == "" || seen[dt.Name] {
							continue
						}
						seen[dt.Name] = true
						union = append(union, dt)
					}
				}
				rows.Close()
				if len(union) > 0 {
					if b, merr := json.Marshal(union); merr == nil {
						summaryJSON = b
					}
				}
			}
		}

		var intChanged bool
		err = tx.QueryRow(ctx, `
		WITH prev AS (
			SELECT discovered_tools,
			       COALESCE(last_probe_status, '') AS last_probe_status,
			       COALESCE(last_probe_error, '') AS last_probe_error
			FROM integrations
			WHERE org_id = $1::uuid AND name = $2
		)
		UPDATE integrations i
		SET discovered_tools = CASE WHEN $4 = 'ok' THEN $5::jsonb ELSE i.discovered_tools END,
		    last_probe_status = $4,
		    last_probe_error = $3,
		    last_probed_at = now(),
		    updated_at = CASE
		        WHEN ($4 = 'ok' AND prev.discovered_tools IS DISTINCT FROM $5::jsonb)
		          OR prev.last_probe_status IS DISTINCT FROM $4
		          OR prev.last_probe_error IS DISTINCT FROM $3
		        THEN now()
		        ELSE i.updated_at
		    END
		FROM prev
		WHERE i.org_id = $1::uuid AND i.name = $2
		RETURNING (
		    ($4 = 'ok' AND prev.discovered_tools IS DISTINCT FROM $5::jsonb)
		    OR prev.last_probe_status IS DISTINCT FROM $4
		    OR prev.last_probe_error IS DISTINCT FROM $3
		)
	`, orgID, slug, errMsg, status, summaryJSON).Scan(&intChanged)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		anyChanged = connChanged || intChanged
		if !anyChanged {
			return nil
		}
		if err := notifyAdminIntegrations(ctx, tx, orgID, slug, "probe_shared_connection"); err != nil {
			return err
		}
		return notifyMemberConnections(ctx, tx, orgID, "")
	})
	if err != nil {
		return err
	}
	if !anyChanged {
		return nil
	}
	flushCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	if ferr := db.FlushBus(flushCtx, s.pool); ferr != nil {
		slog.Warn("flush notification bus after shared probe failed", "org_id", orgID, "slug", slug, "err", ferr)
	}
	cancel()
	_ = s.RefreshCache(ctx)
	return nil
}

// UpsertMemberConnection saves one Member's encrypted per-user OAuth or header credentials
// and immediately invalidates the Member's short-TTL RAM connection cache.
func (s *Store) UpsertMemberConnection(
	ctx context.Context,
	orgID, userID, integrationName, status, accountLabel, lastError string,
	oauthJSON []byte,
	headers map[string]string,
) error {
	var oauthEnc, headersEnc []byte
	if len(oauthJSON) > 0 {
		enc, err := crypto.EncryptSecret(s.masterKey, string(oauthJSON))
		if err != nil {
			return err
		}
		oauthEnc = []byte(enc)
	}
	if len(headers) > 0 {
		raw, _ := json.Marshal(headers)
		enc, err := crypto.EncryptSecret(s.masterKey, string(raw))
		if err != nil {
			return err
		}
		headersEnc = []byte(enc)
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO member_integration_connections (
			org_id, user_id, integration_name, status, account_label,
			oauth_enc, headers_enc, last_error, connected_at, updated_at
		)
		VALUES (
			$1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8,
			CASE WHEN $4 = 'connected' THEN now() ELSE NULL END, now()
		)
		ON CONFLICT (org_id, user_id, integration_name) DO UPDATE SET
			status = EXCLUDED.status,
			account_label = COALESCE(NULLIF(EXCLUDED.account_label, ''), member_integration_connections.account_label),
			oauth_enc = CASE
				WHEN EXCLUDED.oauth_enc IS NOT NULL THEN EXCLUDED.oauth_enc
				WHEN EXCLUDED.headers_enc IS NOT NULL THEN NULL
				ELSE member_integration_connections.oauth_enc
			END,
			headers_enc = CASE
				WHEN EXCLUDED.headers_enc IS NOT NULL THEN EXCLUDED.headers_enc
				WHEN EXCLUDED.oauth_enc IS NOT NULL THEN NULL
				ELSE member_integration_connections.headers_enc
			END,
			last_error = EXCLUDED.last_error,
			connected_at = CASE WHEN EXCLUDED.status = 'connected' THEN now() ELSE member_integration_connections.connected_at END,
			updated_at = now()
	`, orgID, userID, integrationName, status, accountLabel, oauthEnc, headersEnc, lastError)
	if err == nil {
		s.InvalidateMemberConnections(orgID, userID)
		_ = notifyMemberConnections(ctx, s.pool, orgID, userID)
	}
	return err
}

func (s *Store) memberConnExecer(conn *pgxpool.Conn) db.Querier {
	if conn != nil {
		return conn
	}
	return s.pool
}

// UpdateMemberConnectionIfUnchangedOnConn updates an existing Member personal connection row
// ONLY if it still exists (not disconnected) and still holds expectedOAuthEnc (the encrypted
// OAuth payload observed before an in-flight refresh). It never inserts a new row, preventing
// an in-flight refresh from recreating a disconnected account or overwriting a re-authenticated
// one. When conn is non-nil, the UPDATE runs on that connection so advisory-lock holders do not
// borrow a second pool connection.
func (s *Store) UpdateMemberConnectionIfUnchangedOnConn(
	ctx context.Context,
	conn *pgxpool.Conn,
	orgID, userID, integrationName string,
	expectedOAuthEnc []byte,
	status, accountLabel, lastError string,
	oauthJSON []byte,
	headers map[string]string,
) (bool, error) {
	var oauthEnc, headersEnc []byte
	if len(oauthJSON) > 0 {
		enc, err := crypto.EncryptSecret(s.masterKey, string(oauthJSON))
		if err != nil {
			return false, err
		}
		oauthEnc = []byte(enc)
	}
	if len(headers) > 0 {
		raw, _ := json.Marshal(headers)
		enc, err := crypto.EncryptSecret(s.masterKey, string(raw))
		if err != nil {
			return false, err
		}
		headersEnc = []byte(enc)
	}
	var (
		prevStatus, prevLabel, prevErr string
		statusChanged                  bool
	)
	err := s.memberConnExecer(conn).QueryRow(ctx, `
		WITH prev AS (
			SELECT status, COALESCE(account_label, '') AS account_label, COALESCE(last_error, '') AS last_error
			FROM member_integration_connections
			WHERE org_id = $1::uuid
			  AND user_id = $2::uuid
			  AND integration_name = $3
			  AND status <> 'disconnected'
			  AND oauth_enc IS NOT DISTINCT FROM $4
		),
		upd AS (
			UPDATE member_integration_connections
			SET status = $5,
			    account_label = COALESCE(NULLIF($6, ''), account_label),
			    oauth_enc = COALESCE($7, oauth_enc),
			    headers_enc = COALESCE($8, headers_enc),
			    last_error = $9,
			    connected_at = CASE WHEN $5 = 'connected' THEN now() ELSE connected_at END,
			    updated_at = now()
			WHERE org_id = $1::uuid
			  AND user_id = $2::uuid
			  AND integration_name = $3
			  AND status <> 'disconnected'
			  AND oauth_enc IS NOT DISTINCT FROM $4
			RETURNING status, COALESCE(account_label, '') AS account_label, COALESCE(last_error, '') AS last_error
		)
		SELECT prev.status, prev.account_label, prev.last_error,
		       (prev.status IS DISTINCT FROM upd.status
		        OR prev.account_label IS DISTINCT FROM upd.account_label
		        OR prev.last_error IS DISTINCT FROM upd.last_error)
		FROM prev, upd
	`, orgID, userID, integrationName, expectedOAuthEnc, status, accountLabel, oauthEnc, headersEnc, lastError).Scan(&prevStatus, &prevLabel, &prevErr, &statusChanged)
	if errors.Is(err, pgx.ErrNoRows) {
		s.InvalidateMemberConnections(orgID, userID)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s.InvalidateMemberConnections(orgID, userID)
	if statusChanged {
		_ = notifyMemberConnections(ctx, s.pool, orgID, userID)
	}
	return true, nil
}

// ListConnectedOAuthMemberConnections returns connected OAuth member connections
// on enabled member-auth integrations whose updated_at is at least olderThan old.
// Used by the periodic OAuth keep-alive refresher to keep idle rotating grants alive.
func (s *Store) ListConnectedOAuthMemberConnections(ctx context.Context, olderThan time.Duration) ([]MemberConnectionRow, error) {
	if s.pool == nil {
		return nil, nil
	}
	ageMS := olderThan.Milliseconds()
	if ageMS < 0 {
		ageMS = 0
	}
	rows, err := s.pool.Query(ctx, `
		SELECT mic.org_id::text, mic.user_id::text, mic.integration_name, mic.status,
		       COALESCE(mic.account_label, ''), mic.oauth_enc, mic.headers_enc,
		       COALESCE(mic.last_error, ''), mic.connected_at, mic.updated_at
		FROM member_integration_connections mic
		JOIN integrations i
		  ON i.org_id = mic.org_id
		 AND i.name = mic.integration_name
		JOIN users u
		  ON u.id = mic.user_id
		 AND u.org_id = mic.org_id
		WHERE mic.status = 'connected'
		  AND mic.oauth_enc IS NOT NULL
		  AND i.enabled = true
		  AND i.member_auth_enabled = true
		  AND u.active = true
		  AND mic.updated_at <= now() - ($1::bigint * interval '1 millisecond')
		ORDER BY mic.updated_at ASC
	`, ageMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MemberConnectionRow
	for rows.Next() {
		var r MemberConnectionRow
		if err := rows.Scan(
			&r.OrgID, &r.UserID, &r.IntegrationName, &r.Status,
			&r.AccountLabel, &r.OAuthEnc, &r.HeadersEnc,
			&r.LastError, &r.ConnectedAt, &r.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListEnabledIntegrationsForToolSync lists all enabled integrations across orgs along with
// their shared connections so the periodic tool-sync loop can refresh stale tool catalogs.
func (s *Store) ListEnabledIntegrationsForToolSync(ctx context.Context) ([]IntegrationRow, error) {
	if s.pool == nil {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT org_id::text, name, kind, label, mode, url, enabled, config,
		       oauth_config,
		       tool_curation, discovered_tools, last_probe_status, last_probe_error,
		       last_probed_at, updated_at,
		       member_auth_enabled, member_auth_method, member_url_override,
		       COALESCE(member_ceiling, ''), member_audience_mode, COALESCE(member_allowed_teams, '{}'),
		       COALESCE(required_teams, '{}')
		FROM integrations
		WHERE enabled = true
		ORDER BY last_probed_at ASC NULLS FIRST, name ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []IntegrationRow
	byKey := map[string]int{}
	for rows.Next() {
		r, err := scanIntegration(rows)
		if err != nil {
			return nil, err
		}
		byKey[r.OrgID+":"+r.Name] = len(out)
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	connRows, err := s.pool.Query(ctx, `
		SELECT ic.org_id::text, ic.integration_name, ic.name, ic.label, ic.priority, ic.enabled, ic.url_override,
		       COALESCE(ic.ceiling, ''), ic.audience_mode, COALESCE(ic.allowed_teams, '{}'), ic.allow_autonomous,
		       ic.tool_overrides, ic.config,
		       ic.discovered_tools, ic.last_probe_status, ic.last_probe_error, ic.last_probed_at,
		       ic.updated_at
		FROM integration_connections ic
		JOIN integrations i ON i.org_id = ic.org_id AND i.name = ic.integration_name
		WHERE i.enabled = true AND ic.enabled = true
		ORDER BY ic.org_id ASC, ic.integration_name ASC, ic.priority DESC, ic.name ASC
	`)
	if err != nil {
		return nil, err
	}
	defer connRows.Close()
	for connRows.Next() {
		var orgID, slug string
		var r SharedConnectionRow
		var ovRaw, cfgRaw, toolsRaw []byte
		if err := connRows.Scan(
			&orgID, &slug, &r.Name, &r.Label, &r.Priority, &r.Enabled, &r.URLOverride,
			&r.Ceiling, &r.AudienceMode, &r.AllowedTeams, &r.AllowAutonomous,
			&ovRaw, &cfgRaw,
			&toolsRaw, &r.LastProbeStatus, &r.LastProbeError, &r.LastProbedAt,
			&r.UpdatedAt,
		); err != nil {
			return nil, err
		}
		r.ToolOverrides = map[string]bool{}
		if len(ovRaw) > 0 {
			_ = json.Unmarshal(ovRaw, &r.ToolOverrides)
		}
		r.Config = map[string]any{}
		if len(cfgRaw) > 0 {
			_ = json.Unmarshal(cfgRaw, &r.Config)
		}
		r.DiscoveredTools = []DiscoveredTool{}
		if len(toolsRaw) > 0 {
			_ = json.Unmarshal(toolsRaw, &r.DiscoveredTools)
		}
		if idx, ok := byKey[orgID+":"+slug]; ok {
			out[idx].SharedConnections = append(out[idx].SharedConnections, r)
		}
	}
	if err := connRows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		normalizeIntegration(&out[i])
	}
	return out, nil
}

// FindHealthyConnectedMemberUserID returns one active connected member's user ID for a
// personal integration so background org catalog refreshes can sync tools without a shared key.
func (s *Store) FindHealthyConnectedMemberUserID(ctx context.Context, orgID, integrationName string) (string, error) {
	if s.pool == nil {
		return "", nil
	}
	var userID string
	err := s.pool.QueryRow(ctx, `
		SELECT mic.user_id::text
		FROM member_integration_connections mic
		JOIN users u ON u.id = mic.user_id AND u.org_id = mic.org_id
		WHERE mic.org_id = $1::uuid
		  AND mic.integration_name = $2
		  AND mic.status = 'connected'
		  AND u.active = true
		ORDER BY (u.role = 'admin') DESC, mic.updated_at DESC
		LIMIT 1
	`, orgID, integrationName).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return userID, err
}

// DeleteMemberConnection disconnects a Member's personal account for an Integration
// and immediately invalidates the Member's RAM connection cache.
func (s *Store) DeleteMemberConnection(ctx context.Context, orgID, userID, integrationName string) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM member_integration_connections
		WHERE org_id = $1::uuid AND user_id = $2::uuid AND integration_name = $3
	`, orgID, userID, integrationName)
	if err == nil {
		s.InvalidateMemberConnections(orgID, userID)
		_ = notifyMemberConnections(ctx, s.pool, orgID, userID)
	}
	return err
}

// UpdateMemberConnectionTools persists the live MCP tools discovered on a Member's personal connection
// and immediately invalidates the Member's RAM connection cache.
func (s *Store) UpdateMemberConnectionTools(ctx context.Context, orgID, userID, integrationName string, tools []DiscoveredTool) error {
	return s.updateMemberConnectionTools(ctx, orgID, userID, integrationName, false, nil, nil, tools)
}

// UpdateMemberConnectionToolsIfUnchanged persists discovered tools only when the row's encrypted
// credentials still match expectedOAuthEnc/expectedHeadersEnc so a delayed probe cannot overwrite
// a replacement credential or disconnect.
func (s *Store) UpdateMemberConnectionToolsIfUnchanged(
	ctx context.Context,
	orgID, userID, integrationName string,
	expectedOAuthEnc, expectedHeadersEnc []byte,
	tools []DiscoveredTool,
) error {
	return s.updateMemberConnectionTools(ctx, orgID, userID, integrationName, true, expectedOAuthEnc, expectedHeadersEnc, tools)
}

func (s *Store) updateMemberConnectionTools(
	ctx context.Context,
	orgID, userID, integrationName string,
	checkCreds bool,
	expectedOAuthEnc, expectedHeadersEnc []byte,
	tools []DiscoveredTool,
) error {
	if tools == nil {
		tools = []DiscoveredTool{}
	}
	toolsJSON, err := json.Marshal(tools)
	if err != nil {
		return err
	}
	var tag pgconn.CommandTag
	if checkCreds {
		tag, err = s.pool.Exec(ctx, `
			UPDATE member_integration_connections
			SET discovered_tools = $4::jsonb,
			    status = 'connected',
			    last_error = '',
			    updated_at = now()
			WHERE org_id = $1::uuid
			  AND user_id = $2::uuid
			  AND integration_name = $3
			  AND status <> 'disconnected'
			  AND COALESCE(oauth_enc, ''::bytea) = COALESCE($5::bytea, ''::bytea)
			  AND COALESCE(headers_enc, ''::bytea) = COALESCE($6::bytea, ''::bytea)
			  AND (
			      discovered_tools IS DISTINCT FROM $4::jsonb
			      OR status IS DISTINCT FROM 'connected'
			      OR COALESCE(last_error, '') <> ''
			  )
		`, orgID, userID, integrationName, toolsJSON, expectedOAuthEnc, expectedHeadersEnc)
	} else {
		tag, err = s.pool.Exec(ctx, `
			UPDATE member_integration_connections
			SET discovered_tools = $4::jsonb,
			    status = 'connected',
			    last_error = '',
			    updated_at = now()
			WHERE org_id = $1::uuid
			  AND user_id = $2::uuid
			  AND integration_name = $3
			  AND status <> 'disconnected'
			  AND (
			      discovered_tools IS DISTINCT FROM $4::jsonb
			      OR status IS DISTINCT FROM 'connected'
			      OR COALESCE(last_error, '') <> ''
			  )
		`, orgID, userID, integrationName, toolsJSON)
	}
	if err == nil && tag.RowsAffected() > 0 {
		s.InvalidateMemberConnections(orgID, userID)
		_ = notifyMemberConnections(ctx, s.pool, orgID, userID)
	}
	return err
}

// RecordMemberConnectionProbeError persists a failed personal MCP probe's error
// and notifies the Member's sockets, guarded by expectedOAuthEnc/expectedHeadersEnc
// so a delayed failure from superseded credentials never clobbers a newly saved token.
//
// When markExpired is true (e.g. HTTP 401 after refresh retry), status transitions
// to "expired" and discovered_tools is cleared so the member is prompted to
// re-authorize. When markExpired is false (transient network/5xx errors), status
// and previously discovered tools are preserved so automatic retries and OAuth
// keep-alive continue recovering without forcing re-authorization.
func (s *Store) RecordMemberConnectionProbeError(
	ctx context.Context,
	orgID, userID, integrationName string,
	expectedOAuthEnc, expectedHeadersEnc []byte,
	markExpired bool,
	errMsg string,
) error {
	errMsg = strings.TrimSpace(errMsg)
	if len(errMsg) > 512 {
		errMsg = errMsg[:512]
	}
	var (
		tag pgconn.CommandTag
		err error
	)
	if markExpired {
		tag, err = s.pool.Exec(ctx, `
			UPDATE member_integration_connections
			SET status = 'expired',
			    last_error = $4,
			    discovered_tools = '[]'::jsonb,
			    updated_at = now()
			WHERE org_id = $1::uuid
			  AND user_id = $2::uuid
			  AND integration_name = $3
			  AND status <> 'disconnected'
			  AND COALESCE(oauth_enc, ''::bytea) = COALESCE($5::bytea, ''::bytea)
			  AND COALESCE(headers_enc, ''::bytea) = COALESCE($6::bytea, ''::bytea)
			  AND (
			      status IS DISTINCT FROM 'expired'
			      OR COALESCE(last_error, '') IS DISTINCT FROM $4
			      OR discovered_tools IS DISTINCT FROM '[]'::jsonb
			  )
		`, orgID, userID, integrationName, errMsg, expectedOAuthEnc, expectedHeadersEnc)
	} else {
		tag, err = s.pool.Exec(ctx, `
			UPDATE member_integration_connections
			SET last_error = $4,
			    updated_at = now()
			WHERE org_id = $1::uuid
			  AND user_id = $2::uuid
			  AND integration_name = $3
			  AND status <> 'disconnected'
			  AND COALESCE(oauth_enc, ''::bytea) = COALESCE($5::bytea, ''::bytea)
			  AND COALESCE(headers_enc, ''::bytea) = COALESCE($6::bytea, ''::bytea)
			  AND COALESCE(last_error, '') IS DISTINCT FROM $4
		`, orgID, userID, integrationName, errMsg, expectedOAuthEnc, expectedHeadersEnc)
	}
	if err == nil && tag.RowsAffected() > 0 {
		s.InvalidateMemberConnections(orgID, userID)
		_ = notifyMemberConnections(ctx, s.pool, orgID, userID)
	}
	return err
}

// GetMemberConnection returns a Member's connection row for one Integration from PostgreSQL.
func (s *Store) GetMemberConnection(ctx context.Context, orgID, userID, integrationName string) (*MemberConnectionRow, error) {
	return s.GetMemberConnectionOnConn(ctx, nil, orgID, userID, integrationName)
}

// GetMemberConnectionOnConn returns a Member's connection row using conn when non-nil so callers
// holding a session-level advisory lock reuse that connection without borrowing a second one.
func (s *Store) GetMemberConnectionOnConn(ctx context.Context, conn *pgxpool.Conn, orgID, userID, integrationName string) (*MemberConnectionRow, error) {
	var r MemberConnectionRow
	var toolsRaw []byte
	err := s.memberConnExecer(conn).QueryRow(ctx, `
		SELECT org_id::text, user_id::text, integration_name, status, account_label,
		       oauth_enc, headers_enc, discovered_tools, last_error, connected_at, updated_at
		FROM member_integration_connections
		WHERE org_id = $1::uuid AND user_id = $2::uuid AND integration_name = $3
	`, orgID, userID, integrationName).Scan(
		&r.OrgID, &r.UserID, &r.IntegrationName, &r.Status, &r.AccountLabel,
		&r.OAuthEnc, &r.HeadersEnc, &toolsRaw, &r.LastError, &r.ConnectedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(toolsRaw) > 0 {
		_ = json.Unmarshal(toolsRaw, &r.DiscoveredTools)
	}
	return &r, nil
}

// ListMemberConnections returns all personal connection rows for one Member keyed by integration slug.
func (s *Store) ListMemberConnections(ctx context.Context, orgID, userID string) (map[string]MemberConnectionRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT org_id::text, user_id::text, integration_name, status, account_label,
		       oauth_enc, headers_enc, discovered_tools, last_error, connected_at, updated_at
		FROM member_integration_connections
		WHERE org_id = $1::uuid AND user_id = $2::uuid
	`, orgID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]MemberConnectionRow{}
	for rows.Next() {
		var r MemberConnectionRow
		var toolsRaw []byte
		if err := rows.Scan(
			&r.OrgID, &r.UserID, &r.IntegrationName, &r.Status, &r.AccountLabel,
			&r.OAuthEnc, &r.HeadersEnc, &toolsRaw, &r.LastError, &r.ConnectedAt, &r.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if len(toolsRaw) > 0 {
			_ = json.Unmarshal(toolsRaw, &r.DiscoveredTools)
		}
		out[r.IntegrationName] = r
	}
	return out, rows.Err()
}

// DecryptMemberSecret decrypts a BYTEA ciphertext from member_integration_connections.
func (s *Store) DecryptMemberSecret(enc []byte) (string, error) {
	if len(enc) == 0 {
		return "", nil
	}
	return crypto.DecryptSecret(s.masterKey, string(enc))
}

// MemberTeams loads a Member's Keycloak-synced Team names from PostgreSQL.
func (s *Store) MemberTeams(ctx context.Context, orgID, userID string) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT t.name
		FROM team_members tm
		JOIN teams t ON t.id = tm.team_id
		WHERE t.org_id = $1::uuid AND tm.user_id = $2::uuid
		ORDER BY t.name ASC
	`, orgID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// MemberOIDCRoles loads a Member's persisted Keycloak OIDC roles from users.oidc_roles.
func (s *Store) MemberOIDCRoles(ctx context.Context, orgID, userID string) ([]string, error) {
	if orgID == "" || userID == "" {
		return nil, nil
	}
	var roles []string
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(oidc_roles, '{}')
		FROM users
		WHERE org_id = $1::uuid AND id = $2::uuid
	`, orgID, userID).Scan(&roles)
	if errors.Is(err, pgx.ErrNoRows) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	if roles == nil {
		roles = []string{}
	}
	return roles, nil
}

// BuildMemberConnectionsSummary builds the live Onboarding & Connections summary for one Member.
func (s *Store) BuildMemberConnectionsSummary(ctx context.Context, orgID, userID, role string, teams []string) (*MemberConnectionsSummary, error) {
	roles, _ := s.MemberOIDCRoles(ctx, orgID, userID)
	return s.BuildMemberConnectionsSummaryForCaller(ctx, &CallerIdentity{
		OrgID:  orgID,
		UserID: userID,
		Role:   role,
		Teams:  teams,
		Roles:  roles,
	})
}

type evaluatedMemberConn struct {
	view             MemberConnectionView
	tools            []MemberConnectionTool
	connectionSource string
}

func resolveMemberConnectionTools(it *IntegrationRow, win WinningConnection, evalTools []DiscoveredTool) []MemberConnectionTool {
	tools := make([]MemberConnectionTool, 0, len(evalTools))
	for _, dt := range evalTools {
		res := ResolveToolForWinner(it, win, dt)
		if res.Allowed {
			tools = append(tools, MemberConnectionTool{
				Name:        dt.Name,
				Description: dt.Description,
				Class:       res.ToolClass,
				AlwaysAsk:   res.AlwaysAsk,
			})
		}
	}
	sort.Slice(tools, func(i, j int) bool {
		return tools[i].Name < tools[j].Name
	})
	return tools
}

// evaluatePersonalConnectionView evaluates ONLY the Member's personal connection entry for it,
// strictly isolated from any shared connections (ceiling, status, and discovered tools).
func evaluatePersonalConnectionView(
	it *IntegrationRow,
	evalCaller *CallerIdentity,
	conns map[string]MemberConnectionRow,
) (evaluatedMemberConn, bool) {
	if it == nil || !it.Enabled || !integrationAllowsMemberAuth(it) || !it.MemberAuth.Enabled {
		return evaluatedMemberConn{}, false
	}
	mQual, mCeil, _, mAdminOvr := EvaluateMemberAuth(it, evalCaller)
	if !mQual {
		return evaluatedMemberConn{}, false
	}
	effCeil := mCeil

	var actualMC *MemberConnectionRow
	if row, ok := conns[it.Name]; ok && row.Status != "disconnected" {
		cp := row
		actualMC = &cp
	}

	// Only a connected personal connection exposes discovered tools; unconnected, expired, or errored
	// personal connections strictly report 0 tools and NEVER inherit shared integration tools.
	var tools []MemberConnectionTool
	if actualMC != nil && actualMC.Status == "connected" {
		personalWin := WinningConnection{
			HasWinner:       true,
			UsePersonal:     true,
			ConnectionLabel: "personal",
			UpstreamURL:     firstNonEmpty(it.MemberAuth.URLOverride, it.URL),
			Ceiling:         effCeil,
			AdminOverride:   mAdminOvr,
		}
		tools = resolveMemberConnectionTools(it, personalWin, actualMC.DiscoveredTools)
	} else {
		tools = []MemberConnectionTool{}
	}

	required, reqTeams := RequiredTeamsForMember(it, evalCaller.Teams)
	catEntry, _ := LookupCatalog(it.Kind)
	authMethod := normalizeMemberAuthMethod(it.MemberAuth.Method)
	staticReq := authMethod == "oauth_static" || it.MemberAuth.OAuthConfig.StaticOAuthRequired

	view := MemberConnectionView{
		Integration:         it.Name,
		Kind:                it.Kind,
		Label:               it.Label,
		IconURL:             catEntry.IconURL,
		Description:         catEntry.ShortDescription,
		Mode:                "per_user_oauth",
		AuthMethod:          authMethod,
		Ceiling:             effCeil,
		Required:            required,
		RequiredTeams:       reqTeams,
		StaticOAuthRequired: staticReq,
		OAuthConfigured:     authMethod == "personal_token" || !staticReq || it.MemberAuth.OAuthConfig.ClientID != "",
		ToolCount:           len(tools),
		ConnectionSource:    "personal",
		Status:              "not_connected",
	}
	if actualMC != nil {
		view.Status = actualMC.Status
		view.AccountLabel = actualMC.AccountLabel
		view.LastError = actualMC.LastError
		view.ConnectedAt = actualMC.ConnectedAt
	}
	return evaluatedMemberConn{
		view:             view,
		tools:            tools,
		connectionSource: "personal",
	}, true
}

// evaluateSharedConnectionViews evaluates every enabled shared org connection the Member qualifies
// for on it, returning each connection as its own strictly isolated entry in priority order.
func evaluateSharedConnectionViews(
	it *IntegrationRow,
	evalCaller *CallerIdentity,
) []evaluatedMemberConn {
	if it == nil || !it.Enabled || len(it.SharedConnections) == 0 {
		return nil
	}
	catEntry, _ := LookupCatalog(it.Kind)
	out := make([]evaluatedMemberConn, 0, len(it.SharedConnections))
	for i := range it.SharedConnections {
		sc := &it.SharedConnections[i]
		if !sc.Enabled {
			continue
		}
		sq, scCeil, reason, sAdminOvr := EvaluateSharedConnection(it, sc, evalCaller)
		if !sq {
			continue
		}
		effCeil := scCeil
		connSource := "shared:" + sc.Name
		scCopy := *sc
		win := WinningConnection{
			HasWinner:       true,
			UsePersonal:     false,
			SharedConn:      &scCopy,
			ConnectionLabel: connSource,
			UpstreamURL:     firstNonEmpty(sc.URLOverride, it.URL),
			Ceiling:         effCeil,
			AdminOverride:   sAdminOvr,
			Reason:          reason,
		}
		evalTools := sc.DiscoveredTools
		if len(evalTools) == 0 && len(it.SharedConnections) == 1 {
			evalTools = it.DiscoveredTools
		}
		tools := resolveMemberConnectionTools(it, win, evalTools)
		view := MemberConnectionView{
			Integration:      it.Name,
			Kind:             it.Kind,
			Label:            it.Label,
			IconURL:          catEntry.IconURL,
			Description:      catEntry.ShortDescription,
			Mode:             "shared",
			AuthMethod:       "shared",
			Ceiling:          effCeil,
			Status:           "org_managed",
			OAuthConfigured:  true,
			ToolCount:        len(tools),
			ConnectionName:   sc.Name,
			ConnectionLabel:  sc.Label,
			ConnectionSource: connSource,
		}
		out = append(out, evaluatedMemberConn{
			view:             view,
			tools:            tools,
			connectionSource: connSource,
		})
	}
	return out
}

// BuildMemberConnectionsSummaryForCaller builds the live Onboarding & Connections summary for a verified CallerIdentity.
func (s *Store) BuildMemberConnectionsSummaryForCaller(ctx context.Context, caller *CallerIdentity) (*MemberConnectionsSummary, error) {
	if caller == nil || caller.OrgID == "" {
		return &MemberConnectionsSummary{Connections: []MemberConnectionView{}}, nil
	}
	evalCaller, err := s.enrichCallerForEval(ctx, caller)
	if err != nil {
		return nil, err
	}

	// Read committed integration & member connection state directly from Postgres
	// so multi-replica live WebSocket snapshots (triggered by guild_member_connections
	// NOTIFY) and member UI reads never push stale replica-local cache entries.
	integrationRows, err := s.ListIntegrations(ctx, caller.OrgID)
	if err != nil {
		return nil, err
	}
	var conns map[string]MemberConnectionRow
	if caller.UserID != "" {
		conns, err = s.ListMemberConnections(ctx, caller.OrgID, caller.UserID)
		if err != nil {
			return nil, err
		}
		s.storeMemberConnectionsCache(caller.OrgID, caller.UserID, conns)
	} else {
		conns = map[string]MemberConnectionRow{}
	}

	summary := &MemberConnectionsSummary{
		Connections: make([]MemberConnectionView, 0, len(integrationRows)),
	}
	for idx := range integrationRows {
		it := &integrationRows[idx]
		if personal, ok := evaluatePersonalConnectionView(it, evalCaller, conns); ok {
			if personal.view.Required && personal.view.Status != "connected" {
				summary.RequiredMissingCount++
			}
			summary.Connections = append(summary.Connections, personal.view)
		}
		for _, shared := range evaluateSharedConnectionViews(it, evalCaller) {
			summary.Connections = append(summary.Connections, shared.view)
		}
	}

	// Sort required unconnected first, then required connected, then optional personal, then shared.
	// Preserve priority ordering across shared connections of the same integration via SliceStable.
	sort.SliceStable(summary.Connections, func(i, j int) bool {
		a, b := summary.Connections[i], summary.Connections[j]
		rank := func(v MemberConnectionView) int {
			if v.Required && v.Status != "connected" {
				return 0
			}
			if v.Required {
				return 1
			}
			if v.Mode == "per_user_oauth" {
				return 2
			}
			return 3
		}
		ra, rb := rank(a), rank(b)
		if ra != rb {
			return ra < rb
		}
		return strings.ToLower(a.Label) < strings.ToLower(b.Label)
	})
	return summary, nil
}

// BuildMemberConnectionDetailForCaller returns one connection's metadata and resolved tool list for a Member.
// scope may be "personal", "shared", "shared:<name>", or "" (auto: personal if qualified, else highest-priority shared).
func (s *Store) BuildMemberConnectionDetailForCaller(ctx context.Context, caller *CallerIdentity, slug string, scope ...string) (*MemberConnectionDetail, error) {
	if caller == nil || caller.OrgID == "" || strings.TrimSpace(slug) == "" {
		return nil, nil
	}
	evalCaller, err := s.enrichCallerForEval(ctx, caller)
	if err != nil {
		return nil, err
	}
	it, err := s.GetIntegration(ctx, caller.OrgID, slug)
	if err != nil {
		return nil, err
	}
	if it == nil || !it.Enabled {
		return nil, nil
	}
	wantScope := ""
	if len(scope) > 0 {
		wantScope = strings.TrimSpace(scope[0])
	}
	wantScopeLower := strings.ToLower(wantScope)
	if wantScopeLower == "shared" || strings.HasPrefix(wantScopeLower, "shared:") {
		sharedList := evaluateSharedConnectionViews(it, evalCaller)
		if len(sharedList) == 0 {
			return nil, nil
		}
		if strings.HasPrefix(wantScopeLower, "shared:") {
			wantConn := strings.TrimSpace(wantScope[len("shared:"):])
			for _, sh := range sharedList {
				if sh.view.ConnectionName == wantConn {
					return &MemberConnectionDetail{
						MemberConnectionView: sh.view,
						Tools:                sh.tools,
					}, nil
				}
			}
			return nil, nil
		}
		return &MemberConnectionDetail{
			MemberConnectionView: sharedList[0].view,
			Tools:                sharedList[0].tools,
		}, nil
	}
	conns := map[string]MemberConnectionRow{}
	if caller.UserID != "" {
		mc, err := s.GetMemberConnection(ctx, caller.OrgID, caller.UserID, slug)
		if err != nil {
			return nil, err
		}
		if mc != nil {
			conns[it.Name] = *mc
		}
	}
	if personal, ok := evaluatePersonalConnectionView(it, evalCaller, conns); ok {
		return &MemberConnectionDetail{
			MemberConnectionView: personal.view,
			Tools:                personal.tools,
		}, nil
	}
	if wantScopeLower == "personal" {
		return nil, nil
	}
	sharedList := evaluateSharedConnectionViews(it, evalCaller)
	if len(sharedList) == 0 {
		return nil, nil
	}
	return &MemberConnectionDetail{
		MemberConnectionView: sharedList[0].view,
		Tools:                sharedList[0].tools,
	}, nil
}

func (s *Store) enrichCallerForEval(ctx context.Context, caller *CallerIdentity) (*CallerIdentity, error) {
	teams := caller.Teams
	if teams == nil && caller.UserID != "" {
		var err error
		teams, err = s.MemberTeams(ctx, caller.OrgID, caller.UserID)
		if err != nil {
			return nil, err
		}
	}
	roles := caller.Roles
	if roles == nil && caller.UserID != "" {
		roles, _ = s.MemberOIDCRoles(ctx, caller.OrgID, caller.UserID)
	}
	return &CallerIdentity{
		OrgID:  caller.OrgID,
		UserID: caller.UserID,
		Email:  caller.Email,
		Role:   caller.Role,
		Teams:  teams,
		Roles:  roles,
		IsBot:  caller.IsBot,
	}, nil
}

// ComputeAccessMatrix returns the full Member -> Tools visibility matrix for Control Center.
func (s *Store) ComputeAccessMatrix(ctx context.Context, orgID string) ([]AccessMatrixEntry, error) {
	integrationRows, err := s.ListIntegrations(ctx, orgID)
	if err != nil {
		return nil, err
	}
	integrations := make([]*IntegrationRow, len(integrationRows))
	for i := range integrationRows {
		integrations[i] = &integrationRows[i]
	}

	uRows, err := s.pool.Query(ctx, `
		SELECT id::text, email, COALESCE(display_name, ''), COALESCE(avatar_url, ''), role
		FROM users
		WHERE org_id = $1::uuid
		ORDER BY email ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer uRows.Close()

	type memberInfo struct {
		id, email, displayName, avatarURL, role string
	}
	var members []memberInfo
	for uRows.Next() {
		var m memberInfo
		if err := uRows.Scan(&m.id, &m.email, &m.displayName, &m.avatarURL, &m.role); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	if err := uRows.Err(); err != nil {
		return nil, err
	}

	tmRows, err := s.pool.Query(ctx, `
		SELECT tm.user_id::text, t.name
		FROM team_members tm
		JOIN teams t ON t.id = tm.team_id
		WHERE t.org_id = $1::uuid
		ORDER BY t.name ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer tmRows.Close()
	teamsByUser := map[string][]string{}
	for tmRows.Next() {
		var uid, tname string
		if tmRows.Scan(&uid, &tname) == nil {
			teamsByUser[uid] = append(teamsByUser[uid], tname)
		}
	}

	cRows, err := s.pool.Query(ctx, `
		SELECT user_id::text, integration_name, status, discovered_tools
		FROM member_integration_connections
		WHERE org_id = $1::uuid
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer cRows.Close()
	connByUser := map[string]map[string]MemberConnectionRow{}
	for cRows.Next() {
		var uid, iname, st string
		var toolsRaw []byte
		if cRows.Scan(&uid, &iname, &st, &toolsRaw) == nil {
			if connByUser[uid] == nil {
				connByUser[uid] = map[string]MemberConnectionRow{}
			}
			var dTools []DiscoveredTool
			if len(toolsRaw) > 0 {
				_ = json.Unmarshal(toolsRaw, &dTools)
			}
			connByUser[uid][iname] = MemberConnectionRow{
				OrgID:           orgID,
				UserID:          uid,
				IntegrationName: iname,
				Status:          st,
				DiscoveredTools: dTools,
			}
		}
	}

	out := make([]AccessMatrixEntry, 0, len(members))
	for _, m := range members {
		teams := teamsByUser[m.id]
		if teams == nil {
			teams = []string{}
		}
		caller := &CallerIdentity{
			OrgID:  orgID,
			UserID: m.id,
			Email:  m.email,
			Role:   m.role,
			Teams:  teams,
		}
		entry := AccessMatrixEntry{
			UserID:          m.id,
			Email:           m.email,
			DisplayName:     m.displayName,
			AvatarURL:       m.avatarURL,
			Role:            m.role,
			Teams:           teams,
			MissingRequired: []string{},
			Tools:           []AccessibleTool{},
		}
		for _, it := range integrations {
			if !it.Enabled {
				continue
			}
			var mc *MemberConnectionRow
			if row, ok := connByUser[m.id][it.Name]; ok {
				cp := row
				mc = &cp
			}
			req, _ := RequiredTeamsForMember(it, teams)
			mQual, _, _, _ := EvaluateMemberAuth(it, caller)
			if mQual && req && memberConnStatus(mc) != "connected" {
				entry.MissingRequired = append(entry.MissingRequired, it.Name)
			}

			win := SelectWinningConnection(it, caller, mc)
			evalTools := winningConnectionToolsForEval(it, win, mc)
			for _, dt := range evalTools {
				res := ResolveToolForWinner(it, win, dt)
				if res.Allowed {
					connStatus := "org_managed"
					mode := "shared"
					if res.UsePersonal {
						connStatus = "connected"
						mode = "per_user_oauth"
					}
					entry.Tools = append(entry.Tools, AccessibleTool{
						Integration:      it.Name,
						IntegrationLabel: it.Label,
						Tool:             dt.Name,
						Class:            res.ToolClass,
						AlwaysAsk:        res.AlwaysAsk,
						Mode:             mode,
						ConnectionStatus: connStatus,
					})
				} else if res.NeedsConnection || res.NeedsReconnect {
					entry.Tools = append(entry.Tools, AccessibleTool{
						Integration:      it.Name,
						IntegrationLabel: it.Label,
						Tool:             dt.Name,
						Class:            res.ToolClass,
						AlwaysAsk:        res.AlwaysAsk,
						Mode:             "per_user_oauth",
						ConnectionStatus: memberConnStatus(mc),
					})
				}
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

// AppToolRequirement names one (integration, tool) pair declared by an App data function.
type AppToolRequirement struct {
	Integration string `json:"integration"`
	Tool        string `json:"tool"`
}

// SimulateAppTeams evaluates every Keycloak Team in the Org (using synced members' OIDC roles
// against layered shared + personal connections) for an App's required safe tools.
func (s *Store) SimulateAppTeams(ctx context.Context, orgID string, reqs []AppToolRequirement) ([]TeamAppSimulation, error) {
	integrations, err := s.CachedIntegrations(ctx, orgID)
	if err != nil {
		return nil, err
	}
	bySlug := make(map[string]*IntegrationRow, len(integrations))
	for _, it := range integrations {
		bySlug[it.Name] = it
	}

	tRows, err := s.pool.Query(ctx, `
		SELECT t.id::text, t.name, COUNT(tm.user_id)::int
		FROM teams t
		LEFT JOIN team_members tm ON tm.team_id = t.id
		WHERE t.org_id = $1::uuid
		GROUP BY t.id, t.name
		ORDER BY t.name ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer tRows.Close()

	type teamInfo struct {
		id, name string
		count    int
	}
	var teams []teamInfo
	for tRows.Next() {
		var ti teamInfo
		if err := tRows.Scan(&ti.id, &ti.name, &ti.count); err != nil {
			return nil, err
		}
		teams = append(teams, ti)
	}
	if err := tRows.Err(); err != nil {
		return nil, err
	}

	// Load all team members in one query so team simulations reflect every member's org role.
	mRows, err := s.pool.Query(ctx, `
		SELECT tm.team_id::text, u.id::text, u.email, u.role
		FROM team_members tm
		JOIN teams t ON t.id = tm.team_id
		JOIN users u ON u.id = tm.user_id
		WHERE t.org_id = $1::uuid
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer mRows.Close()

	membersByTeam := map[string][]*CallerIdentity{}
	for mRows.Next() {
		var tid, uid, email, role string
		if err := mRows.Scan(&tid, &uid, &email, &role); err != nil {
			return nil, err
		}
		membersByTeam[tid] = append(membersByTeam[tid], &CallerIdentity{
			OrgID:  orgID,
			UserID: uid,
			Email:  email,
			Role:   role,
		})
	}
	if err := mRows.Err(); err != nil {
		return nil, err
	}

	connectedMC := &MemberConnectionRow{Status: "connected"}
	out := make([]TeamAppSimulation, 0, len(teams))

	for _, ti := range teams {
		sim := TeamAppSimulation{
			TeamID:              ti.id,
			TeamName:            ti.name,
			MemberCount:         ti.count,
			Status:              "ready",
			RequiredConnections: []string{},
			BlockingTools:       []ToolCheckFailure{},
		}
		callers := membersByTeam[ti.id]
		if len(callers) == 0 {
			callers = []*CallerIdentity{{
				OrgID: orgID,
				Role:  "member",
				Teams: []string{ti.name},
			}}
		} else {
			for _, c := range callers {
				c.Teams = []string{ti.name}
			}
		}

		reqConnSet := map[string]struct{}{}
		for _, req := range reqs {
			it := bySlug[req.Integration]
			if it == nil || !it.Enabled {
				sim.BlockingTools = append(sim.BlockingTools, ToolCheckFailure{
					Integration: req.Integration,
					Tool:        req.Tool,
					Reason:      "integration is not enabled",
				})
				continue
			}
			var found *DiscoveredTool
			for j := range it.DiscoveredTools {
				if it.DiscoveredTools[j].Name == req.Tool {
					found = &it.DiscoveredTools[j]
					break
				}
			}
			if found == nil {
				sim.BlockingTools = append(sim.BlockingTools, ToolCheckFailure{
					Integration: req.Integration,
					Tool:        req.Tool,
					Reason:      "tool not found in integration",
				})
				continue
			}
			en, cls, ask := EffectiveToolPolicy(it, *found)
			if !en {
				sim.BlockingTools = append(sim.BlockingTools, ToolCheckFailure{
					Integration: req.Integration,
					Tool:        req.Tool,
					Reason:      "tool is disabled by admin curation",
				})
				continue
			}
			if cls != "read" || ask {
				sim.BlockingTools = append(sim.BlockingTools, ToolCheckFailure{
					Integration: req.Integration,
					Tool:        req.Tool,
					Reason:      "tool is not a safe read-only tool",
				})
				continue
			}

			// Evaluate every member of the team.
			blockedReason := ""
			needsPersonal := false
			for _, c := range callers {
				sharedRes := ResolveToolCandidate(it, *found, c, nil)
				if sharedRes.Allowed {
					continue
				}
				personalRes := ResolveToolCandidate(it, *found, c, connectedMC)
				if personalRes.Allowed {
					needsPersonal = true
					continue
				}
				blockedReason = personalRes.Reason
				if blockedReason == "" {
					blockedReason = "team members lack access or connection ceiling"
				}
				break
			}
			if blockedReason != "" {
				sim.BlockingTools = append(sim.BlockingTools, ToolCheckFailure{
					Integration: req.Integration,
					Tool:        req.Tool,
					Reason:      blockedReason,
				})
				continue
			}
			if needsPersonal {
				if _, seen := reqConnSet[it.Name]; !seen {
					reqConnSet[it.Name] = struct{}{}
					sim.RequiredConnections = append(sim.RequiredConnections, it.Name)
				}
			}
		}

		sort.Strings(sim.RequiredConnections)
		if len(sim.BlockingTools) > 0 {
			sim.Status = "blocked"
		} else if len(sim.RequiredConnections) > 0 {
			sim.Status = "requires_user_connection"
		}
		out = append(out, sim)
	}
	return out, nil
}

// --- Team Onboarding APIs ---

// GetTeamOnboarding returns which integrations require personal onboarding for a Keycloak team.
func (s *Store) GetTeamOnboarding(ctx context.Context, orgID, team string) (*TeamOnboardingResponse, error) {
	team = strings.TrimSpace(team)
	integrations, err := s.CachedIntegrations(ctx, orgID)
	if err != nil {
		return nil, err
	}
	reqSlugs := []string{}
	avail := []TeamOnboardingOption{}
	teamLow := strings.ToLower(team)
	for _, it := range integrations {
		if !integrationAllowsMemberAuth(it) {
			continue
		}
		isReq := false
		for _, rt := range it.MemberAuth.RequiredTeams {
			if strings.ToLower(strings.TrimSpace(rt)) == teamLow {
				isReq = true
				break
			}
		}
		if isReq {
			reqSlugs = append(reqSlugs, it.Name)
		}
		if it.MemberAuth.Enabled {
			avail = append(avail, TeamOnboardingOption{
				Name:     it.Name,
				Label:    it.Label,
				Kind:     it.Kind,
				Method:   normalizeMemberAuthMethod(it.MemberAuth.Method),
				Required: isReq,
			})
		}
	}
	sort.Strings(reqSlugs)
	return &TeamOnboardingResponse{
		Team:                  team,
		Integrations:          reqSlugs,
		AvailableIntegrations: avail,
	}, nil
}

// SetTeamOnboarding atomically updates which integrations require personal onboarding for a Guild team.
func (s *Store) SetTeamOnboarding(ctx context.Context, orgID, team string, requiredIntegrations []string) (*TeamOnboardingResponse, error) {
	team = strings.TrimSpace(team)
	if team == "" {
		return nil, errors.New("team name is required")
	}
	wanted := map[string]bool{}
	for _, slug := range requiredIntegrations {
		if clean := strings.TrimSpace(slug); clean != "" {
			wanted[clean] = true
		}
	}
	teamLow := strings.ToLower(team)

	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
		SELECT name, kind, COALESCE(required_teams, '{}')
		FROM integrations
		WHERE org_id = $1::uuid
		FOR UPDATE
	`, orgID)
		if err != nil {
			return err
		}
		type intRow struct {
			name          string
			kind          string
			requiredTeams []string
		}
		var all []intRow
		byName := map[string]intRow{}
		for rows.Next() {
			var ir intRow
			if err := rows.Scan(&ir.name, &ir.kind, &ir.requiredTeams); err != nil {
				rows.Close()
				return err
			}
			all = append(all, ir)
			byName[ir.name] = ir
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		// Reject any requested integration that does not support member authentication.
		for slug := range wanted {
			var caps IntegrationCapabilities
			if ir, ok := byName[slug]; ok {
				caps = ResolveIntegrationCapabilities(ir.kind, ir.name)
			} else {
				caps = ResolveIntegrationCapabilities("", slug)
			}
			if !caps.AllowMemberAuth {
				return fmt.Errorf("integration %q only supports shared organization connections and cannot require personal onboarding", slug)
			}
		}

		for _, ir := range all {
			nextTeams := make([]string, 0, len(ir.requiredTeams)+1)
			for _, rt := range ir.requiredTeams {
				if strings.ToLower(strings.TrimSpace(rt)) != teamLow && strings.TrimSpace(rt) != "" {
					nextTeams = append(nextTeams, strings.TrimSpace(rt))
				}
			}
			if wanted[ir.name] {
				nextTeams = append(nextTeams, team)
			}
			sort.Strings(nextTeams)

			if _, err := tx.Exec(ctx, `
				UPDATE integrations
				SET required_teams = $3, updated_at = now()
				WHERE org_id = $1::uuid AND name = $2
			`, orgID, ir.name, nextTeams); err != nil {
				return err
			}
		}

		if err := notifyAdminIntegrations(ctx, tx, orgID, "", "set_team_onboarding"); err != nil {
			return err
		}
		return notifyMemberConnections(ctx, tx, orgID, "")
	})
	if err != nil {
		return nil, err
	}
	_ = s.RefreshCache(ctx)
	return s.GetTeamOnboarding(ctx, orgID, team)
}

// --- Access Tester APIs ---

// ListAccessTestDirectory returns available Org users (with teams) and Guild teams.
func (s *Store) ListAccessTestDirectory(ctx context.Context, orgID, slug string) (*AccessTestDirectoryResponse, error) {
	uRows, err := s.pool.Query(ctx, `
		SELECT id::text, email, COALESCE(display_name, ''), COALESCE(avatar_url, ''), role
		FROM users
		WHERE org_id = $1::uuid
		ORDER BY email ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer uRows.Close()

	users := []AccessTestUser{}
	for uRows.Next() {
		var u AccessTestUser
		if err := uRows.Scan(&u.ID, &u.Email, &u.DisplayName, &u.AvatarURL, &u.Role); err != nil {
			return nil, err
		}
		u.Teams = []string{}
		users = append(users, u)
	}
	if err := uRows.Err(); err != nil {
		return nil, err
	}

	tmRows, err := s.pool.Query(ctx, `
		SELECT tm.user_id::text, t.name
		FROM team_members tm
		JOIN teams t ON t.id = tm.team_id
		WHERE t.org_id = $1::uuid
		ORDER BY t.name ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer tmRows.Close()
	teamsByUser := map[string][]string{}
	for tmRows.Next() {
		var uid, tname string
		if tmRows.Scan(&uid, &tname) == nil {
			teamsByUser[uid] = append(teamsByUser[uid], tname)
		}
	}
	for i := range users {
		if ts := teamsByUser[users[i].ID]; len(ts) > 0 {
			users[i].Teams = ts
		}
	}

	tRows, err := s.pool.Query(ctx, `
		SELECT t.id::text, t.name, COUNT(tm.user_id)::int
		FROM teams t
		LEFT JOIN team_members tm ON tm.team_id = t.id
		WHERE t.org_id = $1::uuid
		GROUP BY t.id, t.name
		ORDER BY t.name ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer tRows.Close()
	teams := []AccessTestTeam{}
	for tRows.Next() {
		var tm AccessTestTeam
		if err := tRows.Scan(&tm.ID, &tm.Name, &tm.MemberCount); err != nil {
			return nil, err
		}
		teams = append(teams, tm)
	}
	if err := tRows.Err(); err != nil {
		return nil, err
	}

	return &AccessTestDirectoryResponse{
		Integration: slug,
		Users:       users,
		Teams:       teams,
	}, nil
}

// EvaluateAccessTestUser evaluates one specific Org user against an Integration.
func (s *Store) EvaluateAccessTestUser(ctx context.Context, orgID, slug, userID string) (*AccessTestEvalResponse, error) {
	it, err := s.CachedIntegration(ctx, orgID, slug)
	if err != nil {
		return nil, err
	}
	if it == nil {
		return nil, fmt.Errorf("integration %q not found", slug)
	}

	var u AccessTestUser
	err = s.pool.QueryRow(ctx, `
		SELECT id::text, email, COALESCE(display_name, ''), COALESCE(avatar_url, ''), role
		FROM users
		WHERE org_id = $1::uuid AND id = $2::uuid
	`, orgID, userID).Scan(&u.ID, &u.Email, &u.DisplayName, &u.AvatarURL, &u.Role)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("user %q not found", userID)
	}
	if err != nil {
		return nil, err
	}
	teams, err := s.MemberTeams(ctx, orgID, u.ID)
	if err != nil {
		return nil, err
	}
	if teams == nil {
		teams = []string{}
	}
	u.Teams = teams

	mc, err := s.GetCachedMemberConnection(ctx, orgID, u.ID, slug)
	if err != nil {
		return nil, err
	}

	caller := &CallerIdentity{
		OrgID:  orgID,
		UserID: u.ID,
		Email:  u.Email,
		Role:   u.Role,
		Teams:  teams,
	}
	conns, tools, personalStatus := EvaluateIntegrationForCaller(it, caller, mc)
	req, reqTeams := RequiredTeamsForMember(it, teams)

	return &AccessTestEvalResponse{
		Integration:             slug,
		SubjectType:             "user",
		User:                    &u,
		Teams:                   teams,
		Connections:             conns,
		OnboardingRequired:      req,
		OnboardingRequiredTeams: reqTeams,
		PersonalStatus:          personalStatus,
		Tools:                   tools,
	}, nil
}

// EvaluateAccessTestTeam evaluates a Guild Team (by name or UUID) against an Integration.
func (s *Store) EvaluateAccessTestTeam(ctx context.Context, orgID, slug, teamQuery string) (*AccessTestEvalResponse, error) {
	it, err := s.CachedIntegration(ctx, orgID, slug)
	if err != nil {
		return nil, err
	}
	if it == nil {
		return nil, fmt.Errorf("integration %q not found", slug)
	}

	var team AccessTestTeam
	err = s.pool.QueryRow(ctx, `
		SELECT t.id::text, t.name, COUNT(tm.user_id)::int
		FROM teams t
		LEFT JOIN team_members tm ON tm.team_id = t.id
		WHERE t.org_id = $1::uuid AND (lower(t.name) = lower($2) OR t.id::text = $2)
		GROUP BY t.id, t.name
		LIMIT 1
	`, orgID, strings.TrimSpace(teamQuery)).Scan(&team.ID, &team.Name, &team.MemberCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("team %q not found", teamQuery)
	}
	if err != nil {
		return nil, err
	}

	mRows, err := s.pool.Query(ctx, `
		SELECT u.id::text, u.email, u.role,
		       COALESCE(mc.status, 'not_connected')
		FROM team_members tm
		JOIN users u ON u.id = tm.user_id
		LEFT JOIN member_integration_connections mc
		  ON mc.org_id = $1::uuid AND mc.user_id = u.id AND mc.integration_name = $3
		WHERE tm.team_id = $2::uuid
		ORDER BY u.email ASC
	`, orgID, team.ID, slug)
	if err != nil {
		return nil, err
	}
	defer mRows.Close()

	type teamMember struct {
		caller *CallerIdentity
		mc     *MemberConnectionRow
	}
	var members []teamMember
	connectedCount := 0
	for mRows.Next() {
		var uid, email, role, mcStatus string
		if err := mRows.Scan(&uid, &email, &role, &mcStatus); err != nil {
			return nil, err
		}
		var mc *MemberConnectionRow
		if mcStatus != "" && mcStatus != "not_connected" && mcStatus != "disconnected" {
			mc = &MemberConnectionRow{Status: mcStatus}
			if mcStatus == "connected" {
				connectedCount++
			}
		}
		members = append(members, teamMember{
			caller: &CallerIdentity{
				OrgID:  orgID,
				UserID: uid,
				Email:  email,
				Role:   role,
				Teams:  []string{team.Name},
			},
			mc: mc,
		})
	}
	if err := mRows.Err(); err != nil {
		return nil, err
	}

	req, reqTeams := RequiredTeamsForMember(it, []string{team.Name})

	// Evaluate representative member belonging to this Guild Team.
	repCaller := &CallerIdentity{
		OrgID: orgID,
		Role:  "member",
		Teams: []string{team.Name},
	}
	var repMC *MemberConnectionRow
	personalStatus := "not_applicable"
	var summary *AccessTestMemberSummary
	if integrationAllowsMemberAuth(it) && it.MemberAuth.Enabled {
		summary = &AccessTestMemberSummary{
			Total:     len(members),
			Connected: connectedCount,
			Missing:   len(members) - connectedCount,
		}
		switch {
		case len(members) == 0:
			personalStatus = "not_connected"
		case connectedCount == len(members):
			personalStatus = "all_connected"
			repMC = &MemberConnectionRow{Status: "connected"}
		case connectedCount > 0:
			personalStatus = "partial"
		default:
			personalStatus = "not_connected"
		}
	}

	conns, tools, _ := EvaluateIntegrationForCaller(it, repCaller, repMC)

	// Annotate partial member qualification when some (not all) team members qualify (e.g. org admins).
	if len(members) > 0 {
		for i := range conns {
			if conns[i].Kind == "personal" {
				conns[i].Status = personalStatus
				if !conns[i].Qualified {
					qCount := 0
					for _, m := range members {
						if q, _, _, _ := EvaluateMemberAuth(it, m.caller); q {
							qCount++
						}
					}
					if qCount > 0 {
						conns[i].Reason = fmt.Sprintf("partial (%d/%d members qualify)", qCount, len(members))
					}
				}
				continue
			}
			var sc *SharedConnectionRow
			for j := range it.SharedConnections {
				if it.SharedConnections[j].Name == conns[i].Name {
					sc = &it.SharedConnections[j]
					break
				}
			}
			if sc != nil && !conns[i].Qualified {
				qCount := 0
				for _, m := range members {
					if q, _, _, _ := EvaluateSharedConnection(it, sc, m.caller); q {
						qCount++
					}
				}
				if qCount > 0 {
					conns[i].Reason = fmt.Sprintf("partial (%d/%d members qualify)", qCount, len(members))
				}
			}
		}
	}

	return &AccessTestEvalResponse{
		Integration:             slug,
		SubjectType:             "team",
		Team:                    &team,
		Teams:                   []string{team.Name},
		Connections:             conns,
		OnboardingRequired:      req,
		OnboardingRequiredTeams: reqTeams,
		PersonalStatus:          personalStatus,
		MemberSummary:           summary,
		Tools:                   tools,
	}, nil
}

// RecordAudit writes one integration.tool_called event including the winning connection_name.
func (s *Store) RecordAudit(ctx context.Context, ev AuditEventRow) {
	if ev.ID == "" {
		ev.ID = uuid.NewString()
	}
	if ev.Via == "" {
		ev.Via = "mcp"
	}
	if ev.Outcome == "" {
		ev.Outcome = "ok"
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO integration_audit_events (
			id, org_id, user_id, integration_name, connection_name, tool_name, via, outcome, latency_ms, error_text
		)
		VALUES ($1::uuid, $2::uuid, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, $9, $10)
	`, ev.ID, ev.OrgID, derefStr(ev.UserID), ev.IntegrationName, ev.ConnectionName, ev.ToolName, ev.Via, ev.Outcome, ev.LatencyMs, ev.ErrorText); err == nil {
		if strings.TrimSpace(ev.OrgID) != "" && strings.TrimSpace(derefStr(ev.UserID)) != "" {
			_ = notifyAdminCompliance(ctx, s.pool, ev.OrgID)
		}
	}
}

// ListAudit returns recent integration.tool_called audit events for an Org or one Integration.
func (s *Store) ListAudit(ctx context.Context, orgID, integration string, limit int) ([]AuditEventRow, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	query := `
		SELECT e.id::text, e.org_id::text, e.user_id::text, COALESCE(u.email, ''),
		       e.integration_name, COALESCE(e.connection_name, ''), e.tool_name, e.via, e.outcome, e.latency_ms, e.error_text, e.created_at
		FROM integration_audit_events e
		LEFT JOIN users u ON u.id = e.user_id
		WHERE e.org_id = $1::uuid
	`
	args := []any{orgID}
	if integration != "" {
		query += ` AND e.integration_name = $2 ORDER BY e.created_at DESC LIMIT $3`
		args = append(args, integration, limit)
	} else {
		query += ` ORDER BY e.created_at DESC LIMIT $2`
		args = append(args, limit)
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEventRow{}
	for rows.Next() {
		var r AuditEventRow
		if err := rows.Scan(
			&r.ID, &r.OrgID, &r.UserID, &r.UserEmail,
			&r.IntegrationName, &r.ConnectionName, &r.ToolName, &r.Via, &r.Outcome, &r.LatencyMs, &r.ErrorText, &r.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// --- Hosted LLM Gateway persistence ---

// ListProviders returns all configured LLM providers for an Org (never returning API keys).
func (s *Store) ListProviders(ctx context.Context, orgID string) ([]LLMProviderRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, org_id::text, provider, COALESCE(protocol, 'openai'), base_url,
		       (encrypted_key <> ''), created_at, COALESCE(updated_at, created_at)
		FROM provider_keys
		WHERE org_id = $1::uuid
		ORDER BY provider ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LLMProviderRow{}
	for rows.Next() {
		var r LLMProviderRow
		if err := rows.Scan(&r.ID, &r.OrgID, &r.Provider, &r.Protocol, &r.BaseURL, &r.HasKey, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpsertProvider creates or updates an upstream LLM provider and encrypts its API key if provided.
func (s *Store) UpsertProvider(ctx context.Context, orgID, provider, protocol, baseURL, apiKey string) (*LLMProviderRow, error) {
	provider = strings.TrimSpace(provider)
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if provider == "" || baseURL == "" {
		return nil, errors.New("provider and base_url are required")
	}
	if protocol == "" {
		protocol = "openai"
	}
	if protocol != "openai" && protocol != "anthropic" {
		return nil, fmt.Errorf("unsupported protocol %q", protocol)
	}
	encKey := ""
	if apiKey != "" {
		var err error
		encKey, err = crypto.EncryptSecret(s.masterKey, apiKey)
		if err != nil {
			return nil, err
		}
	}
	id := uuid.NewString()
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
		INSERT INTO provider_keys (id, org_id, name, provider, protocol, base_url, encrypted_key, updated_at)
		VALUES ($1::uuid, $2::uuid, $3, $3, $4, $5, $6, now())
		ON CONFLICT (org_id, provider) DO UPDATE SET
			name = COALESCE(NULLIF(provider_keys.name, ''), EXCLUDED.name),
			protocol = EXCLUDED.protocol,
			base_url = EXCLUDED.base_url,
			encrypted_key = CASE WHEN EXCLUDED.encrypted_key <> '' THEN EXCLUDED.encrypted_key ELSE provider_keys.encrypted_key END,
			updated_at = now()
	`, id, orgID, provider, protocol, baseURL, encKey); err != nil {
			return err
		}
		return notifyAdminLLMConfig(ctx, tx, orgID, provider, "upsert_provider")
	})
	if err != nil {
		return nil, err
	}
	_ = s.RefreshCache(ctx)
	list, err := s.ListProviders(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Provider == provider {
			return &list[i], nil
		}
	}
	return nil, errors.New("provider saved but not found")
}

// DeleteProvider removes an LLM provider.
func (s *Store) DeleteProvider(ctx context.Context, orgID, provider string) error {
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM provider_keys WHERE org_id = $1::uuid AND provider = $2`, orgID, provider); err != nil {
			return err
		}
		return notifyAdminLLMConfig(ctx, tx, orgID, provider, "delete_provider")
	})
	if err != nil {
		return err
	}
	_ = s.RefreshCache(ctx)
	return nil
}

// ResolveProvider fetches a provider's protocol, baseURL, and decrypted API key inside guild-gateway.
func (s *Store) ResolveProvider(ctx context.Context, orgID, provider string) (protocol, baseURL, apiKey string, err error) {
	var enc string
	err = s.pool.QueryRow(ctx, `
		SELECT COALESCE(protocol, 'openai'), base_url, encrypted_key
		FROM provider_keys
		WHERE org_id = $1::uuid AND provider = $2
	`, orgID, provider).Scan(&protocol, &baseURL, &enc)
	if err != nil {
		return "", "", "", err
	}
	if enc != "" {
		apiKey, err = crypto.DecryptSecret(s.masterKey, enc)
		if err != nil {
			return "", "", "", err
		}
	}
	return protocol, baseURL, apiKey, nil
}

// ListModelRoutes lists configured Hosted LLM Gateway model routes.
func (s *Store) ListModelRoutes(ctx context.Context, orgID string, onlyEnabled bool) ([]LLMModelRouteRow, error) {
	q := `
		SELECT org_id::text, model, COALESCE(NULLIF(alias, ''), model),
		       COALESCE(NULLIF(upstream_model, ''), model), provider, enabled,
		       COALESCE(context_window, 0), price_per_mtok_in_usd, price_per_mtok_out_usd,
		       monthly_spend_limit_usd,
		       reasoning, COALESCE(modalities, '{}'), max_output_tokens, temperature
		FROM model_routes
		WHERE org_id = $1::uuid
	`
	if onlyEnabled {
		q += ` AND enabled = true`
	}
	q += ` ORDER BY model ASC`
	rows, err := s.pool.Query(ctx, q, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []LLMModelRouteRow{}
	for rows.Next() {
		r, err := scanModelRoute(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func scanModelRoute(sc scanner) (*LLMModelRouteRow, error) {
	var r LLMModelRouteRow
	var maxOut *int64
	var temp *float32
	if err := sc.Scan(
		&r.OrgID, &r.Model, &r.Alias, &r.UpstreamModel, &r.Provider,
		&r.Enabled, &r.ContextWindow, &r.PricePerMTokInUSD, &r.PricePerMTokOutUSD,
		&r.MonthlySpendLimitUSD,
		&r.Reasoning, &r.Modalities, &maxOut, &temp,
	); err != nil {
		return nil, err
	}
	if r.Modalities == nil {
		r.Modalities = []string{}
	}
	if maxOut != nil {
		v := int(*maxOut)
		r.MaxOutputTokens = &v
	}
	if temp != nil {
		if v, err := strconv.ParseFloat(strconv.FormatFloat(float64(*temp), 'g', -1, 32), 64); err == nil {
			r.Temperature = &v
		}
	}
	return &r, nil
}

// UpsertModelRoute creates or updates one model route in Guild Gateway.
func (s *Store) UpsertModelRoute(ctx context.Context, r LLMModelRouteRow) (*LLMModelRouteRow, error) {
	r.Model = strings.TrimSpace(r.Model)
	r.Provider = strings.TrimSpace(r.Provider)
	origModel := strings.TrimSpace(r.OriginalModel)
	r.OriginalModel = ""
	if r.Model == "" || r.Provider == "" {
		return nil, errors.New("model and provider are required")
	}
	r.Alias = strings.TrimSpace(r.Alias)
	if r.Alias == "" {
		r.Alias = r.Model
	}
	r.UpstreamModel = strings.TrimSpace(r.UpstreamModel)
	if r.UpstreamModel == "" {
		r.UpstreamModel = r.Model
	}
	r.Modalities = cleanStringSlice(r.Modalities)
	if r.Modalities == nil {
		r.Modalities = []string{}
	}
	var maxOutParam *int64
	if r.MaxOutputTokens != nil {
		if *r.MaxOutputTokens < 0 {
			return nil, errors.New("max_output_tokens must be positive")
		}
		if *r.MaxOutputTokens == 0 {
			r.MaxOutputTokens = nil
		} else {
			v := int64(*r.MaxOutputTokens)
			maxOutParam = &v
		}
	}
	var tempParam *float32
	if r.Temperature != nil {
		if *r.Temperature < 0 {
			return nil, errors.New("temperature must be >= 0")
		}
		t := float32(*r.Temperature)
		tempParam = &t
	}

	if origModel != "" && origModel != r.Model {
		err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
			var targetExists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM model_routes WHERE org_id = $1::uuid AND model = $2)`, r.OrgID, r.Model).Scan(&targetExists); err != nil {
				return err
			}
			if targetExists {
				return fmt.Errorf("model route %q already exists", r.Model)
			}
			tag, err := tx.Exec(ctx, `
			UPDATE model_routes SET
				model = $3,
				alias = $4,
				upstream_model = $5,
				provider = $6,
				enabled = $7,
				context_window = $8,
				price_per_mtok_in_usd = $9,
				price_per_mtok_out_usd = $10,
				monthly_spend_limit_usd = $11,
				reasoning = $12,
				modalities = $13,
				max_output_tokens = $14,
				temperature = $15
			WHERE org_id = $1::uuid AND model = $2
		`, r.OrgID, origModel, r.Model, r.Alias, r.UpstreamModel, r.Provider, r.Enabled,
				r.ContextWindow, r.PricePerMTokInUSD, r.PricePerMTokOutUSD, r.MonthlySpendLimitUSD,
				r.Reasoning, r.Modalities, maxOutParam, tempParam)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return fmt.Errorf("original model route %q not found", origModel)
			}
			return notifyAdminLLMConfig(ctx, tx, r.OrgID, r.Model, "upsert_route")
		})
		if err != nil {
			return nil, err
		}
	} else {
		err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `
			INSERT INTO model_routes (
				org_id, model, alias, upstream_model, provider, enabled,
				context_window, price_per_mtok_in_usd, price_per_mtok_out_usd, monthly_spend_limit_usd,
				reasoning, modalities, max_output_tokens, temperature
			)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
			ON CONFLICT (org_id, model) DO UPDATE SET
				alias = EXCLUDED.alias,
				upstream_model = EXCLUDED.upstream_model,
				provider = EXCLUDED.provider,
				enabled = EXCLUDED.enabled,
				context_window = EXCLUDED.context_window,
				price_per_mtok_in_usd = EXCLUDED.price_per_mtok_in_usd,
				price_per_mtok_out_usd = EXCLUDED.price_per_mtok_out_usd,
				monthly_spend_limit_usd = EXCLUDED.monthly_spend_limit_usd,
				reasoning = EXCLUDED.reasoning,
				modalities = EXCLUDED.modalities,
				max_output_tokens = EXCLUDED.max_output_tokens,
				temperature = EXCLUDED.temperature
		`, r.OrgID, r.Model, r.Alias, r.UpstreamModel, r.Provider, r.Enabled,
				r.ContextWindow, r.PricePerMTokInUSD, r.PricePerMTokOutUSD, r.MonthlySpendLimitUSD,
				r.Reasoning, r.Modalities, maxOutParam, tempParam); err != nil {
				return err
			}
			return notifyAdminLLMConfig(ctx, tx, r.OrgID, r.Model, "upsert_route")
		})
		if err != nil {
			return nil, err
		}
	}
	_ = s.RefreshCache(ctx)
	return &r, nil
}

// DeleteModelRoute removes a model route.
func (s *Store) DeleteModelRoute(ctx context.Context, orgID, model string) error {
	err := db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM model_routes WHERE org_id = $1::uuid AND model = $2`, orgID, model); err != nil {
			return err
		}
		return notifyAdminLLMConfig(ctx, tx, orgID, model, "delete_route")
	})
	if err != nil {
		return err
	}
	_ = s.RefreshCache(ctx)
	return nil
}

// FindModelRoute matches a requested model by model name or alias.
func (s *Store) FindModelRoute(ctx context.Context, orgID, requested string) (*LLMModelRouteRow, error) {
	return s.CachedFindModelRoute(ctx, orgID, requested)
}

// MonthlySpendUSD sums the current calendar month's recorded gateway spend for an Org and model.
func (s *Store) MonthlySpendUSD(ctx context.Context, orgID, model string) (float64, error) {
	var total float64
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(cost_usd), 0)
		FROM usage_events
		WHERE org_id = $1::uuid
		  AND model = $2
		  AND created_at >= (date_trunc('month', now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC')
	`, orgID, model).Scan(&total)
	return total, err
}

// RecordLLMUsage records one authoritative LLM request usage and cost row in PostgreSQL.
func (s *Store) RecordLLMUsage(
	ctx context.Context,
	orgID, userID, provider, model string,
	inTok, outTok, reasoningTok, cachedTok *int64,
	costUSD *float64,
) error {
	return s.RecordLLMUsageForChat(ctx, orgID, userID, "", provider, model, inTok, outTok, reasoningTok, cachedTok, costUSD)
}

// RecordLLMUsageForChat records one authoritative LLM request usage and cost row in PostgreSQL,
// associating team_id, chat_id, and the active/recently-settled agent_run (when invoked by a hosted Actor)
// and reconciling any fallback `substrate:<runID>` row written by turn settlement so org/team/conversation
// analytics remain exact without double-counting under any commit ordering.
func (s *Store) RecordLLMUsageForChat(
	ctx context.Context,
	orgID, userID, chatID, provider, model string,
	inTok, outTok, reasoningTok, cachedTok *int64,
	costUSD *float64,
) error {
	return s.RecordLLMUsageForChatRun(ctx, orgID, userID, chatID, "", provider, model, inTok, outTok, reasoningTok, cachedTok, costUSD)
}

// RecordLLMUsageForChatRun records one authoritative LLM request usage and cost row in PostgreSQL.
// When requestedRunID is provided (via X-Guild-Run-Id), it validates that the run belongs to the
// authenticated caller's (org_id, chat_id) and binds usage + `substrate:<runID>` deduplication
// strictly to that issuing run rather than whatever later turn may already be running on the chat.
func (s *Store) RecordLLMUsageForChatRun(
	ctx context.Context,
	orgID, userID, chatID, requestedRunID, provider, model string,
	inTok, outTok, reasoningTok, cachedTok *int64,
	costUSD *float64,
) error {
	tokenKnown := inTok != nil || outTok != nil
	requestedRunID = strings.TrimSpace(requestedRunID)
	var teamID *string
	if crypto.IsUUID(userID) && crypto.IsUUID(orgID) {
		var resolvedTeamID string
		if err := s.pool.QueryRow(ctx, `
			SELECT t.id::text
			FROM teams t
			JOIN team_members m ON m.team_id = t.id
			WHERE m.user_id = $1::uuid AND t.org_id = $2::uuid
			ORDER BY t.created_at ASC, t.id ASC
			LIMIT 1
		`, userID, orgID).Scan(&resolvedTeamID); err == nil && resolvedTeamID != "" {
			teamID = &resolvedTeamID
		}
	}
	var chatPtr *string
	if crypto.IsUUID(chatID) {
		cid := strings.TrimSpace(chatID)
		chatPtr = &cid
	}

	runOnce := func() error {
		return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
			var runPtr *string
			if chatPtr != nil {
				// Lock the chat row BEFORE acquiring usage_reconcile so lock acquisition order
				// strictly matches runtime.settleTurnWithStart (chats -> usage_reconcile),
				// preventing AB/BA deadlocks when SSE flush overlaps turn settlement.
				if _, err := tx.Exec(ctx,
					`SELECT 1 FROM chats WHERE id = $1::uuid FOR KEY SHARE`,
					*chatPtr,
				); err != nil {
					return err
				}
				// Serialize usage reconciliation with runtime turn settlement for this chat
				// so concurrent commits cannot leave both a fallback substrate row and a gateway row.
				if _, err := tx.Exec(ctx,
					`SELECT pg_advisory_xact_lock(hashtextextended('usage_reconcile:' || $1, 0))`,
					*chatPtr,
				); err != nil {
					return err
				}
				if crypto.IsUUID(orgID) {
					if requestedRunID != "" {
						// Validate caller-supplied X-Guild-Run-Id against this exact (org_id, chat_id)
						// so a caller cannot spoof another org/thread's run and late commits for turn N
						// never misattribute to turn N+1.
						if crypto.IsUUID(requestedRunID) {
							var validatedRunID string
							if err := tx.QueryRow(ctx, `
								SELECT id::text FROM agent_runs
								WHERE id = $1::uuid AND org_id = $2::uuid AND chat_id = $3::uuid
								UNION ALL
								SELECT id::text FROM turn_commands
								WHERE id = $1::uuid AND org_id = $2::uuid AND chat_id = $3::uuid
								LIMIT 1
							`, requestedRunID, orgID, *chatPtr).Scan(&validatedRunID); err == nil && validatedRunID != "" {
								runPtr = &validatedRunID
							}
						}
					} else {
						var activeRunID string
						if err := tx.QueryRow(ctx, `
							SELECT id::text
							FROM agent_runs
							WHERE org_id = $1::uuid
							  AND chat_id = $2::uuid
							  AND status IN ('running', 'queued')
							ORDER BY created_at DESC, id DESC
							LIMIT 1
						`, orgID, *chatPtr).Scan(&activeRunID); err == nil && activeRunID != "" {
							runPtr = &activeRunID
						}
						// If turn settlement already completed ahead of this gateway commit,
						// locate the recently-settled run carrying a substrate fallback row (or most recent run).
						if runPtr == nil {
							var settledFallbackRunID string
							if err := tx.QueryRow(ctx, `
								SELECT ar.id::text
								FROM agent_runs ar
								JOIN usage_events ue
								  ON ue.org_id = ar.org_id
								 AND ue.execution_key = 'substrate:' || ar.id::text
								WHERE ar.org_id = $1::uuid
								  AND ar.chat_id = $2::uuid
								  AND ue.created_at >= now() - interval '60 seconds'
								ORDER BY ue.created_at DESC, ar.created_at DESC
								LIMIT 1
							`, orgID, *chatPtr).Scan(&settledFallbackRunID); err == nil && settledFallbackRunID != "" {
								runPtr = &settledFallbackRunID
							}
						}
						if runPtr == nil {
							var recentRunID string
							if err := tx.QueryRow(ctx, `
								SELECT id::text
								FROM agent_runs
								WHERE org_id = $1::uuid
								  AND chat_id = $2::uuid
								  AND created_at >= now() - interval '60 seconds'
								ORDER BY created_at DESC, id DESC
								LIMIT 1
							`, orgID, *chatPtr).Scan(&recentRunID); err == nil && recentRunID != "" {
								runPtr = &recentRunID
							}
						}
					}
					if runPtr != nil && *runPtr != "" {
						if _, err := tx.Exec(ctx, `
							DELETE FROM usage_events
							WHERE org_id = $1::uuid
							  AND execution_key = 'substrate:' || $2
						`, orgID, *runPtr); err != nil {
							return err
						}
					}
				}
			}

			_, err := tx.Exec(ctx, `
				INSERT INTO usage_events (
					id, org_id, user_id, team_id, chat_id, run_id, model, provider, source,
					input_tokens, output_tokens, reasoning_tokens, cached_tokens, cost_usd, token_known
				)
				VALUES ($1::uuid, $2::uuid, NULLIF($3, '')::uuid, $4::uuid, $5::uuid, $6::uuid, $7, $8, 'gateway', $9, $10, $11, $12, $13, $14)
			`, uuid.NewString(), orgID, userID, teamID, chatPtr, runPtr, model, provider, inTok, outTok, reasoningTok, cachedTok, costUSD, tokenKnown)
			return err
		})
	}

	const maxAttempts = 3
	backoff := 25 * time.Millisecond
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		err = runOnce()
		if err == nil {
			if strings.TrimSpace(orgID) != "" && strings.TrimSpace(userID) != "" {
				_ = notifyAdminCompliance(ctx, s.pool, orgID)
			}
			return nil
		}
		var pgErr *pgconn.PgError
		if attempt < maxAttempts && errors.As(err, &pgErr) && (pgErr.Code == "40P01" || pgErr.Code == "40001") {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
			backoff *= 3
			continue
		}
		return err
	}
	return err
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// IsUserDeactivated reports whether userID refers to a persisted Guild user whose
// account has been deactivated (users.active = false).
func (s *Store) IsUserDeactivated(ctx context.Context, orgID, userID string) (bool, error) {
	userID = strings.TrimSpace(userID)
	if !crypto.IsUUID(userID) {
		return false, nil
	}
	var active bool
	var err error
	if crypto.IsUUID(strings.TrimSpace(orgID)) {
		err = s.pool.QueryRow(ctx, `
			SELECT active FROM users WHERE id = $1::uuid AND org_id = $2::uuid
		`, userID, strings.TrimSpace(orgID)).Scan(&active)
	} else {
		err = s.pool.QueryRow(ctx, `
			SELECT active FROM users WHERE id = $1::uuid
		`, userID).Scan(&active)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !active, nil
}

// ResolveActorBinding resolves an active Substrate Actor binding by immutable actor_uid
// (backed by a short-TTL in-RAM cache), rejecting unknown, revoked, or deactivated bindings.
func (s *Store) ResolveActorBinding(ctx context.Context, actorUID string) (*CallerIdentity, error) {
	actorUID = strings.TrimSpace(actorUID)
	if actorUID == "" {
		return nil, errors.New("missing actor_uid")
	}

	now := time.Now()
	s.cache.actorMu.RLock()
	entry, ok := s.cache.actorBindings[actorUID]
	s.cache.actorMu.RUnlock()
	if ok && now.Before(entry.expiresAt) {
		if !entry.caller.IsBot && entry.caller.UserID != "" {
			deactivated, err := s.IsUserDeactivated(ctx, entry.caller.OrgID, entry.caller.UserID)
			if err != nil {
				return nil, err
			}
			if deactivated {
				s.InvalidateActorBinding(actorUID)
				return nil, errAccountDeactivated
			}
		}
		return cloneCallerIdentity(entry.caller), nil
	}

	var (
		orgID         string
		userID        string
		principalKind string
		email         string
		bindingRole   string
		userRole      string
		bindingRoles  []string
		userRoles     []string
		userActive    bool
		chatID        string
		subagentRunID string
		profileID     string
		toolAllowlist []string
		toolDenylist  []string
	)
	err := s.pool.QueryRow(ctx, `
		SELECT b.org_id::text,
		       COALESCE(b.user_id::text, ''),
		       b.principal_kind,
		       COALESCE(NULLIF(b.email, ''), COALESCE(u.email, '')),
		       COALESCE(b.role, ''),
		       COALESCE(u.role, ''),
		       COALESCE(b.oidc_roles, '{}'),
		       COALESCE(u.oidc_roles, '{}'),
		       COALESCE(u.active, true),
		       COALESCE(b.chat_id::text, ''),
		       COALESCE(b.subagent_run_id::text, ''),
		       COALESCE(b.profile_id::text, ''),
		       COALESCE(b.tool_allowlist, '{}'),
		       COALESCE(b.tool_denylist, '{}')
		FROM actor_bindings b
		LEFT JOIN users u ON u.id = b.user_id
		WHERE b.actor_uid = $1
		  AND b.revoked_at IS NULL
		LIMIT 1
	`, actorUID).Scan(
		&orgID, &userID, &principalKind, &email, &bindingRole, &userRole,
		&bindingRoles, &userRoles, &userActive, &chatID, &subagentRunID, &profileID, &toolAllowlist, &toolDenylist,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.InvalidateActorBinding(actorUID)
			return nil, errors.New("actor binding not found or revoked")
		}
		return nil, err
	}

	isBot := strings.ToLower(strings.TrimSpace(principalKind)) != "human"
	if !isBot && userID != "" && !userActive {
		s.InvalidateActorBinding(actorUID)
		return nil, errAccountDeactivated
	}
	var role string
	var roles []string
	var teams []string
	if isBot {
		role = "bot"
		roles = mergeUniqueStrings(bindingRoles)
	} else if userID != "" {
		// Human actor bound to a user row: authorize strictly from current users.role
		// and users.oidc_roles so IdP role revocation or admin demotion takes effect
		// on long-lived thread actors once the binding cache refreshes/expires.
		role = strings.TrimSpace(userRole)
		if role == "" {
			role = "member"
		}
		roles = mergeUniqueStrings(userRoles)
		if orgID != "" {
			teams, _ = s.MemberTeams(ctx, orgID, userID)
		}
	} else {
		role = strings.TrimSpace(bindingRole)
		if role == "" {
			role = "member"
		}
		roles = mergeUniqueStrings(bindingRoles)
	}

	caller := CallerIdentity{
		OrgID:         orgID,
		UserID:        userID,
		Email:         email,
		Role:          role,
		Teams:         teams,
		Roles:         roles,
		IsBot:         isBot,
		ActorUID:      actorUID,
		ChatID:        chatID,
		ProfileID:     profileID,
		SubagentRunID: subagentRunID,
		ToolAllowlist: cleanStringSlice(toolAllowlist),
		ToolDenylist:  cleanStringSlice(toolDenylist),
	}

	s.cache.actorMu.Lock()
	s.cache.actorBindings[actorUID] = actorBindingCacheEntry{
		caller:    *cloneCallerIdentity(caller),
		expiresAt: time.Now().Add(s.cache.actorTTL),
	}
	s.cache.actorMu.Unlock()

	return cloneCallerIdentity(caller), nil
}

// RevokeActorBinding revokes an actor_bindings row in PostgreSQL and immediately evicts
// its in-RAM cache entry.
func (s *Store) RevokeActorBinding(ctx context.Context, actorUID string) error {
	actorUID = strings.TrimSpace(actorUID)
	if actorUID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE actor_bindings
		SET revoked_at = COALESCE(revoked_at, now())
		WHERE actor_uid = $1
	`, actorUID)
	s.InvalidateActorBinding(actorUID)
	return err
}

// ClaimActorToolApproval atomically consumes one unused, approved dispatch_approvals row
// matching the caller's actor/chat scope, tool name, and canonical arguments hash.
// Internally signed worker calls also match the run that issued the approval.
// Returns true iff a fresh single-use approval receipt was claimed.
func (s *Store) ClaimActorToolApproval(
	ctx context.Context,
	caller *CallerIdentity,
	integrationSlug, rawTool, namespacedName, argsHash string,
) (bool, error) {
	if s == nil || s.pool == nil || caller == nil || !crypto.IsUUID(caller.OrgID) || strings.TrimSpace(argsHash) == "" {
		return false, nil
	}
	actorUID := strings.TrimSpace(caller.ActorUID)
	chatID := strings.TrimSpace(caller.ChatID)
	if chatID != "" && !crypto.IsUUID(chatID) {
		chatID = ""
	}
	subRunID := strings.TrimSpace(caller.SubagentRunID)
	if subRunID != "" && !crypto.IsUUID(subRunID) {
		subRunID = ""
	}
	if actorUID == "" && chatID == "" {
		return false, nil
	}

	seen := make(map[string]struct{}, 5)
	candidates := make([]string, 0, 5)
	addCandidate := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, dup := seen[name]; dup {
			return
		}
		seen[name] = struct{}{}
		candidates = append(candidates, name)
	}
	addCandidate(namespacedName)
	if integrationSlug != "" && rawTool != "" {
		addCandidate(integrationSlug + "_" + rawTool)
		addCandidate(integrationSlug + "__" + rawTool)
		addCandidate("guild-gateway__" + integrationSlug + "_" + rawTool)
		addCandidate("guild-gateway." + integrationSlug + "_" + rawTool)
	}
	if len(candidates) == 0 {
		return false, nil
	}

	var claimedID string
	err := s.pool.QueryRow(ctx, `
		UPDATE dispatch_approvals
		SET consumed_at = now()
		WHERE request_event_id = (
			SELECT da.request_event_id
			FROM dispatch_approvals da
			WHERE da.org_id = $1::uuid
			  AND da.approved = true
			  AND da.consumed_at IS NULL
			  AND da.arguments_hash = $2
			  AND da.tool_name = ANY($3::text[])
			  AND (
			    ($4 <> '' AND da.actor_uid = $4)
			    OR ($5 <> '' AND da.chat_id = $5::uuid AND COALESCE(da.actor_uid, '') = '')
			  )
			  AND (
			    $6 = ''
			    OR da.subagent_run_id IS NULL
			    OR da.subagent_run_id = $6::uuid
			  )
			  AND ($7 = '' OR da.runtime_run_id = $7)
			ORDER BY da.created_at DESC
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING request_event_id::text
	`, caller.OrgID, argsHash, candidates, actorUID, chatID, subRunID, caller.internalRunID).Scan(&claimedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return claimedID != "", nil
}
