package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/crypto"
)

var reIntegrationSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Store persists Guild Gateway integrations, isolated secrets, per-user OAuth connections,
// audit logs, LLM providers/routes, and authoritative usage records in PostgreSQL.
type Store struct {
	pool      *pgxpool.Pool
	masterKey []byte
}

// NewStore creates a Gateway Store bound to its own AES-256 master key.
func NewStore(pool *pgxpool.Pool, masterKey []byte) *Store {
	return &Store{pool: pool, masterKey: append([]byte(nil), masterKey...)}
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
	if toolClass == "admin" {
		return isAdmin
	}
	if isAdmin {
		return true
	}
	return classRank(toolClass) <= classRank(ceiling)
}

// AudienceCeilingFor computes whether a Member (with role and Keycloak teams) can reach an Integration,
// their highest granted ceiling, and whether any of their Teams requires connecting this Integration.
func AudienceCeilingFor(row *IntegrationRow, role string, teams []string) (allowed bool, ceiling string, required bool, reqTeams []string) {
	isAdmin := role == "admin"
	teamSet := make(map[string]struct{}, len(teams))
	for _, t := range teams {
		if clean := strings.TrimSpace(t); clean != "" {
			teamSet[strings.ToLower(clean)] = struct{}{}
		}
	}

	// Collect any Team-level required flags regardless of audience mode.
	for teamName, grant := range row.TeamGrants {
		if _, inTeam := teamSet[strings.ToLower(strings.TrimSpace(teamName))]; inTeam {
			if grant.Required && row.Mode == "per_user_oauth" {
				required = true
				reqTeams = append(reqTeams, teamName)
			}
		}
	}
	sort.Strings(reqTeams)

	if isAdmin {
		return true, "admin", required, reqTeams
	}

	switch row.AudienceMode {
	case "org":
		c := row.AudienceCeiling
		if c != "read" && c != "write" {
			c = "read"
		}
		return true, c, required, reqTeams
	case "team":
		best := ""
		for teamName, grant := range row.TeamGrants {
			if _, inTeam := teamSet[strings.ToLower(strings.TrimSpace(teamName))]; !inTeam {
				continue
			}
			c := grant.Ceiling
			if c != "read" && c != "write" {
				c = "read"
			}
			if best == "" || classRank(c) > classRank(best) {
				best = c
			}
		}
		if best != "" {
			return true, best, required, reqTeams
		}
		return false, "", required, reqTeams
	default: // "admins"
		return false, "", false, nil
	}
}

// ListIntegrations lists all Integration instances for an Org, including secret key names (never values).
func (s *Store) ListIntegrations(ctx context.Context, orgID string) ([]IntegrationRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT org_id::text, name, kind, label, mode, url, enabled, config,
		       oauth_config, audience_mode, audience_ceiling, team_grants,
		       tool_curation, discovered_tools, last_probe_status, last_probe_error,
		       last_probed_at, updated_at
		FROM integrations
		WHERE org_id = $1::uuid
		ORDER BY name ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []IntegrationRow
	for rows.Next() {
		r, err := scanIntegration(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Populate stored secret key names (never values).
	secRows, err := s.pool.Query(ctx, `
		SELECT integration, name FROM integration_secrets WHERE org_id = $1::uuid ORDER BY name ASC
	`, orgID)
	if err == nil {
		defer secRows.Close()
		bySlug := map[string][]string{}
		for secRows.Next() {
			var slug, k string
			if secRows.Scan(&slug, &k) == nil {
				bySlug[slug] = append(bySlug[slug], k)
			}
		}
		for i := range out {
			out[i].SecretKeys = bySlug[out[i].Name]
			if out[i].SecretKeys == nil {
				out[i].SecretKeys = []string{}
			}
		}
	}
	if out == nil {
		out = []IntegrationRow{}
	}
	return out, nil
}

// GetIntegration fetches one Integration by slug.
func (s *Store) GetIntegration(ctx context.Context, orgID, name string) (*IntegrationRow, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT org_id::text, name, kind, label, mode, url, enabled, config,
		       oauth_config, audience_mode, audience_ceiling, team_grants,
		       tool_curation, discovered_tools, last_probe_status, last_probe_error,
		       last_probed_at, updated_at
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
	secRows, err := s.pool.Query(ctx, `
		SELECT name FROM integration_secrets WHERE org_id = $1::uuid AND integration = $2 ORDER BY name ASC
	`, orgID, name)
	if err == nil {
		defer secRows.Close()
		for secRows.Next() {
			var k string
			if secRows.Scan(&k) == nil {
				it.SecretKeys = append(it.SecretKeys, k)
			}
		}
	}
	if it.SecretKeys == nil {
		it.SecretKeys = []string{}
	}
	return it, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanIntegration(sc scanner) (*IntegrationRow, error) {
	var r IntegrationRow
	var cfgRaw, oauthRaw, teamRaw, curRaw, toolsRaw []byte
	err := sc.Scan(
		&r.OrgID, &r.Name, &r.Kind, &r.Label, &r.Mode, &r.URL, &r.Enabled, &cfgRaw,
		&oauthRaw, &r.AudienceMode, &r.AudienceCeiling, &teamRaw,
		&curRaw, &toolsRaw, &r.LastProbeStatus, &r.LastProbeError,
		&r.LastProbedAt, &r.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.Config = map[string]any{}
	if len(cfgRaw) > 0 {
		_ = json.Unmarshal(cfgRaw, &r.Config)
	}
	if len(oauthRaw) > 0 {
		_ = json.Unmarshal(oauthRaw, &r.OAuthConfig)
	}
	r.TeamGrants = map[string]TeamGrant{}
	if len(teamRaw) > 0 {
		_ = json.Unmarshal(teamRaw, &r.TeamGrants)
	}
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
	return &r, nil
}

// UpsertIntegrationInput defines fields editable by an Org admin.
type UpsertIntegrationInput struct {
	OrgID           string
	Name            string
	Kind            string
	Label           string
	Mode            string
	URL             string
	Enabled         bool
	Config          map[string]any
	OAuthConfig     OAuthClientConfig
	AudienceMode    string
	AudienceCeiling string
	TeamGrants      map[string]TeamGrant
	ToolCuration    map[string]ToolCuration
	Secrets         map[string]string // write-only secret updates; empty string leaves existing secret unchanged, "__delete__" deletes
}

// UpsertIntegration atomically saves Integration settings, policy, and encrypted secrets.
func (s *Store) UpsertIntegration(ctx context.Context, in UpsertIntegrationInput) (*IntegrationRow, error) {
	if err := ValidateSlug(in.Name); err != nil {
		return nil, err
	}
	if in.Mode == "" {
		in.Mode = "shared"
	}
	if in.Mode != "shared" && in.Mode != "per_user_oauth" {
		return nil, fmt.Errorf("invalid mode %q", in.Mode)
	}
	if in.AudienceMode == "" {
		in.AudienceMode = "admins"
	}
	if in.AudienceMode != "admins" && in.AudienceMode != "org" && in.AudienceMode != "team" {
		return nil, fmt.Errorf("invalid audience_mode %q", in.AudienceMode)
	}
	if in.AudienceCeiling == "" {
		in.AudienceCeiling = "read"
	}
	if in.AudienceCeiling != "read" && in.AudienceCeiling != "write" {
		return nil, fmt.Errorf("invalid audience_ceiling %q", in.AudienceCeiling)
	}
	if in.Label == "" {
		in.Label = in.Name
	}
	if in.Config == nil {
		in.Config = map[string]any{}
	}
	if in.TeamGrants == nil {
		in.TeamGrants = map[string]TeamGrant{}
	}
	if in.ToolCuration == nil {
		in.ToolCuration = map[string]ToolCuration{}
	}

	cfgJSON, _ := json.Marshal(in.Config)
	oauthJSON, _ := json.Marshal(in.OAuthConfig)
	teamJSON, _ := json.Marshal(in.TeamGrants)
	curJSON, _ := json.Marshal(in.ToolCuration)

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, `
		INSERT INTO integrations (
			org_id, name, kind, label, mode, url, enabled, config,
			oauth_config, audience_mode, audience_ceiling, team_grants,
			tool_curation, updated_at
		)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8::jsonb, $9::jsonb, $10, $11, $12::jsonb, $13::jsonb, now())
		ON CONFLICT (org_id, name) DO UPDATE SET
			kind = EXCLUDED.kind,
			label = EXCLUDED.label,
			mode = EXCLUDED.mode,
			url = EXCLUDED.url,
			enabled = EXCLUDED.enabled,
			config = EXCLUDED.config,
			oauth_config = EXCLUDED.oauth_config,
			audience_mode = EXCLUDED.audience_mode,
			audience_ceiling = EXCLUDED.audience_ceiling,
			team_grants = EXCLUDED.team_grants,
			tool_curation = EXCLUDED.tool_curation,
			updated_at = now()
	`, in.OrgID, in.Name, in.Kind, in.Label, in.Mode, strings.TrimSpace(in.URL), in.Enabled,
		cfgJSON, oauthJSON, in.AudienceMode, in.AudienceCeiling, teamJSON, curJSON)
	if err != nil {
		return nil, err
	}

	for key, val := range in.Secrets {
		k := strings.TrimSpace(key)
		if k == "" || val == "" {
			continue
		}
		if val == "__delete__" {
			if _, err := tx.Exec(ctx, `
				DELETE FROM integration_secrets WHERE org_id = $1::uuid AND integration = $2 AND name = $3
			`, in.OrgID, in.Name, k); err != nil {
				return nil, err
			}
			continue
		}
		enc, err := crypto.EncryptSecret(s.masterKey, val)
		if err != nil {
			return nil, fmt.Errorf("encrypt secret %q: %w", k, err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO integration_secrets (org_id, integration, name, secret_enc, updated_at)
			VALUES ($1::uuid, $2, $3, $4, now())
			ON CONFLICT (org_id, integration, name) DO UPDATE SET
				secret_enc = EXCLUDED.secret_enc,
				updated_at = now()
		`, in.OrgID, in.Name, k, enc); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetIntegration(ctx, in.OrgID, in.Name)
}

// DeleteIntegration removes an Integration and its secrets / member connections.
func (s *Store) DeleteIntegration(ctx context.Context, orgID, name string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	_, _ = tx.Exec(ctx, `DELETE FROM integration_secrets WHERE org_id = $1::uuid AND integration = $2`, orgID, name)
	_, err = tx.Exec(ctx, `DELETE FROM integrations WHERE org_id = $1::uuid AND name = $2`, orgID, name)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// LoadIntegrationSecrets decrypts all stored org secrets for one Integration inside guild-gateway.
func (s *Store) LoadIntegrationSecrets(ctx context.Context, orgID, name string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT name, secret_enc FROM integration_secrets WHERE org_id = $1::uuid AND integration = $2
	`, orgID, name)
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
			return nil, fmt.Errorf("decrypt integration secret %s/%s: %w", name, k, err)
		}
		out[k] = plain
	}
	return out, rows.Err()
}

// UpdateProbeResult persists live discovered tools and health status after probing an Integration.
func (s *Store) UpdateProbeResult(ctx context.Context, orgID, name, status, errMsg string, tools []DiscoveredTool) error {
	if tools == nil {
		tools = []DiscoveredTool{}
	}
	toolsJSON, _ := json.Marshal(tools)
	_, err := s.pool.Exec(ctx, `
		UPDATE integrations
		SET discovered_tools = CASE WHEN $4 = 'ok' THEN $5::jsonb ELSE discovered_tools END,
		    last_probe_status = $4,
		    last_probe_error = $3,
		    last_probed_at = now(),
		    updated_at = now()
		WHERE org_id = $1::uuid AND name = $2
	`, orgID, name, errMsg, status, toolsJSON)
	return err
}

// UpsertMemberConnection saves one Member's encrypted per-user OAuth or header credentials.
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
			oauth_enc = COALESCE(EXCLUDED.oauth_enc, member_integration_connections.oauth_enc),
			headers_enc = COALESCE(EXCLUDED.headers_enc, member_integration_connections.headers_enc),
			last_error = EXCLUDED.last_error,
			connected_at = CASE WHEN EXCLUDED.status = 'connected' THEN now() ELSE member_integration_connections.connected_at END,
			updated_at = now()
	`, orgID, userID, integrationName, status, accountLabel, oauthEnc, headersEnc, lastError)
	return err
}

// DeleteMemberConnection disconnects a Member's personal account for an Integration.
func (s *Store) DeleteMemberConnection(ctx context.Context, orgID, userID, integrationName string) error {
	_, err := s.pool.Exec(ctx, `
		DELETE FROM member_integration_connections
		WHERE org_id = $1::uuid AND user_id = $2::uuid AND integration_name = $3
	`, orgID, userID, integrationName)
	return err
}

// GetMemberConnection returns a Member's connection row for one Integration.
func (s *Store) GetMemberConnection(ctx context.Context, orgID, userID, integrationName string) (*MemberConnectionRow, error) {
	var r MemberConnectionRow
	err := s.pool.QueryRow(ctx, `
		SELECT org_id::text, user_id::text, integration_name, status, account_label,
		       oauth_enc, headers_enc, last_error, connected_at, updated_at
		FROM member_integration_connections
		WHERE org_id = $1::uuid AND user_id = $2::uuid AND integration_name = $3
	`, orgID, userID, integrationName).Scan(
		&r.OrgID, &r.UserID, &r.IntegrationName, &r.Status, &r.AccountLabel,
		&r.OAuthEnc, &r.HeadersEnc, &r.LastError, &r.ConnectedAt, &r.UpdatedAt,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ListMemberConnections returns all personal connection rows for one Member keyed by integration slug.
func (s *Store) ListMemberConnections(ctx context.Context, orgID, userID string) (map[string]MemberConnectionRow, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT org_id::text, user_id::text, integration_name, status, account_label,
		       oauth_enc, headers_enc, last_error, connected_at, updated_at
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
		if err := rows.Scan(
			&r.OrgID, &r.UserID, &r.IntegrationName, &r.Status, &r.AccountLabel,
			&r.OAuthEnc, &r.HeadersEnc, &r.LastError, &r.ConnectedAt, &r.UpdatedAt,
		); err != nil {
			return nil, err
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

// BuildMemberConnectionsSummary builds the live Onboarding & Connections summary for one Member.
func (s *Store) BuildMemberConnectionsSummary(ctx context.Context, orgID, userID, role string, teams []string) (*MemberConnectionsSummary, error) {
	if teams == nil {
		var err error
		teams, err = s.MemberTeams(ctx, orgID, userID)
		if err != nil {
			return nil, err
		}
	}
	integrations, err := s.ListIntegrations(ctx, orgID)
	if err != nil {
		return nil, err
	}
	conns, err := s.ListMemberConnections(ctx, orgID, userID)
	if err != nil {
		return nil, err
	}

	summary := &MemberConnectionsSummary{
		Connections: make([]MemberConnectionView, 0, len(integrations)),
	}
	for i := range integrations {
		it := &integrations[i]
		if !it.Enabled {
			continue
		}
		allowed, ceiling, required, reqTeams := AudienceCeilingFor(it, role, teams)
		if !allowed {
			continue
		}
		catEntry, _ := LookupCatalog(it.Kind)
		toolCount := 0
		for _, dt := range it.DiscoveredTools {
			en, cls, _ := EffectiveToolPolicy(it, dt)
			if en && ClassAllowed(cls, ceiling, role == "admin") {
				toolCount++
			}
		}

		view := MemberConnectionView{
			Integration:         it.Name,
			Kind:                it.Kind,
			Label:               it.Label,
			Mode:                it.Mode,
			IconURL:             catEntry.IconURL,
			Description:         catEntry.ShortDescription,
			Required:            required,
			RequiredTeams:       reqTeams,
			Ceiling:             ceiling,
			ToolCount:           toolCount,
			StaticOAuthRequired: it.OAuthConfig.StaticOAuthRequired,
			OAuthConfigured:     !it.OAuthConfig.StaticOAuthRequired || it.OAuthConfig.ClientID != "",
		}
		if it.Mode == "shared" {
			view.Status = "org_managed"
		} else {
			if mc, ok := conns[it.Name]; ok && mc.Status != "disconnected" {
				view.Status = mc.Status
				view.AccountLabel = mc.AccountLabel
				view.LastError = mc.LastError
				view.ConnectedAt = mc.ConnectedAt
			} else {
				view.Status = "not_connected"
			}
			if required && view.Status != "connected" {
				summary.RequiredMissingCount++
			}
		}
		summary.Connections = append(summary.Connections, view)
	}
	// Sort required unconnected first, then required connected, then optional personal, then shared.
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

// ComputeAccessMatrix returns the full Member -> Tools visibility matrix for Control Center.
func (s *Store) ComputeAccessMatrix(ctx context.Context, orgID string) ([]AccessMatrixEntry, error) {
	integrations, err := s.ListIntegrations(ctx, orgID)
	if err != nil {
		return nil, err
	}

	// Load all Org users.
	uRows, err := s.pool.Query(ctx, `
		SELECT id::text, email, COALESCE(display_name, ''), role
		FROM users
		WHERE org_id = $1::uuid
		ORDER BY email ASC
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer uRows.Close()

	type memberInfo struct {
		id, email, displayName, role string
	}
	var members []memberInfo
	for uRows.Next() {
		var m memberInfo
		if err := uRows.Scan(&m.id, &m.email, &m.displayName, &m.role); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	if err := uRows.Err(); err != nil {
		return nil, err
	}

	// Load all Team memberships in one query.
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

	// Load all personal connection statuses in one query.
	cRows, err := s.pool.Query(ctx, `
		SELECT user_id::text, integration_name, status
		FROM member_integration_connections
		WHERE org_id = $1::uuid
	`, orgID)
	if err != nil {
		return nil, err
	}
	defer cRows.Close()
	connByUser := map[string]map[string]string{}
	for cRows.Next() {
		var uid, iname, st string
		if cRows.Scan(&uid, &iname, &st) == nil {
			if connByUser[uid] == nil {
				connByUser[uid] = map[string]string{}
			}
			connByUser[uid][iname] = st
		}
	}

	out := make([]AccessMatrixEntry, 0, len(members))
	for _, m := range members {
		teams := teamsByUser[m.id]
		if teams == nil {
			teams = []string{}
		}
		entry := AccessMatrixEntry{
			UserID:          m.id,
			Email:           m.email,
			DisplayName:     m.displayName,
			Role:            m.role,
			Teams:           teams,
			MissingRequired: []string{},
			Tools:           []AccessibleTool{},
		}
		for i := range integrations {
			it := &integrations[i]
			if !it.Enabled {
				continue
			}
			allowed, ceiling, required, _ := AudienceCeilingFor(it, m.role, teams)
			if !allowed {
				continue
			}
			connStatus := "org_managed"
			if it.Mode == "per_user_oauth" {
				connStatus = "not_connected"
				if st := connByUser[m.id][it.Name]; st != "" && st != "disconnected" {
					connStatus = st
				}
				if required && connStatus != "connected" {
					entry.MissingRequired = append(entry.MissingRequired, it.Name)
				}
			}
			for _, dt := range it.DiscoveredTools {
				en, cls, ask := EffectiveToolPolicy(it, dt)
				if !en || !ClassAllowed(cls, ceiling, m.role == "admin") {
					continue
				}
				entry.Tools = append(entry.Tools, AccessibleTool{
					Integration:      it.Name,
					IntegrationLabel: it.Label,
					Tool:             dt.Name,
					Class:            cls,
					AlwaysAsk:        ask,
					Mode:             it.Mode,
					ConnectionStatus: connStatus,
				})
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

// SimulateAppTeams evaluates every Keycloak Team in the Org against an App's required tools.
// Used by App owners/editors/admins to preview which Teams can run the App.
func (s *Store) SimulateAppTeams(ctx context.Context, orgID string, reqs []AppToolRequirement) ([]TeamAppSimulation, error) {
	integrations, err := s.ListIntegrations(ctx, orgID)
	if err != nil {
		return nil, err
	}
	bySlug := make(map[string]*IntegrationRow, len(integrations))
	for i := range integrations {
		bySlug[integrations[i].Name] = &integrations[i]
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

	var out []TeamAppSimulation
	for tRows.Next() {
		var tid, tname string
		var count int
		if err := tRows.Scan(&tid, &tname, &count); err != nil {
			return nil, err
		}
		sim := TeamAppSimulation{
			TeamID:              tid,
			TeamName:            tname,
			MemberCount:         count,
			Status:              "ready",
			RequiredConnections: []string{},
			BlockingTools:       []ToolCheckFailure{},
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
			allowed, ceiling, _, _ := AudienceCeilingFor(it, "member", []string{tname})
			if !allowed {
				sim.BlockingTools = append(sim.BlockingTools, ToolCheckFailure{
					Integration: req.Integration,
					Tool:        req.Tool,
					Reason:      "team does not have access to this integration",
				})
				continue
			}
			// Find tool metadata and verify it is enabled, safe (read-only, !always_ask), and within ceiling.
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
			if !ClassAllowed(cls, ceiling, false) {
				sim.BlockingTools = append(sim.BlockingTools, ToolCheckFailure{
					Integration: req.Integration,
					Tool:        req.Tool,
					Reason:      "team ceiling does not allow this tool",
				})
				continue
			}
			if it.Mode == "per_user_oauth" {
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
	if out == nil {
		out = []TeamAppSimulation{}
	}
	return out, tRows.Err()
}

// RecordAudit writes one integration.tool_called event.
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
	_, _ = s.pool.Exec(ctx, `
		INSERT INTO integration_audit_events (
			id, org_id, user_id, integration_name, tool_name, via, outcome, latency_ms, error_text
		)
		VALUES ($1::uuid, $2::uuid, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, $9)
	`, ev.ID, ev.OrgID, derefStr(ev.UserID), ev.IntegrationName, ev.ToolName, ev.Via, ev.Outcome, ev.LatencyMs, ev.ErrorText)
}

// ListAudit returns recent integration.tool_called audit events for an Org or one Integration.
func (s *Store) ListAudit(ctx context.Context, orgID, integration string, limit int) ([]AuditEventRow, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	query := `
		SELECT e.id::text, e.org_id::text, e.user_id::text, COALESCE(u.email, ''),
		       e.integration_name, e.tool_name, e.via, e.outcome, e.latency_ms, e.error_text, e.created_at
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
			&r.IntegrationName, &r.ToolName, &r.Via, &r.Outcome, &r.LatencyMs, &r.ErrorText, &r.CreatedAt,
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
	_, err := s.pool.Exec(ctx, `
		INSERT INTO provider_keys (id, org_id, name, provider, protocol, base_url, encrypted_key, updated_at)
		VALUES ($1::uuid, $2::uuid, $3, $3, $4, $5, $6, now())
		ON CONFLICT (org_id, provider) DO UPDATE SET
			name = COALESCE(NULLIF(provider_keys.name, ''), EXCLUDED.name),
			protocol = EXCLUDED.protocol,
			base_url = EXCLUDED.base_url,
			encrypted_key = CASE WHEN EXCLUDED.encrypted_key <> '' THEN EXCLUDED.encrypted_key ELSE provider_keys.encrypted_key END,
			updated_at = now()
	`, id, orgID, provider, protocol, baseURL, encKey)
	if err != nil {
		return nil, err
	}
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
	_, err := s.pool.Exec(ctx, `DELETE FROM provider_keys WHERE org_id = $1::uuid AND provider = $2`, orgID, provider)
	return err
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
		       monthly_spend_limit_usd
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
		var r LLMModelRouteRow
		if err := rows.Scan(
			&r.OrgID, &r.Model, &r.Alias, &r.UpstreamModel, &r.Provider,
			&r.Enabled, &r.ContextWindow, &r.PricePerMTokInUSD, &r.PricePerMTokOutUSD,
			&r.MonthlySpendLimitUSD,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpsertModelRoute creates or updates one model route in Guild Gateway.
func (s *Store) UpsertModelRoute(ctx context.Context, r LLMModelRouteRow) (*LLMModelRouteRow, error) {
	r.Model = strings.TrimSpace(r.Model)
	r.Provider = strings.TrimSpace(r.Provider)
	if r.Model == "" || r.Provider == "" {
		return nil, errors.New("model and provider are required")
	}
	if r.Alias == "" {
		r.Alias = r.Model
	}
	if r.UpstreamModel == "" {
		r.UpstreamModel = r.Model
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO model_routes (
			org_id, model, alias, upstream_model, provider, enabled,
			context_window, price_per_mtok_in_usd, price_per_mtok_out_usd, monthly_spend_limit_usd
		)
		VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (org_id, model) DO UPDATE SET
			alias = EXCLUDED.alias,
			upstream_model = EXCLUDED.upstream_model,
			provider = EXCLUDED.provider,
			enabled = EXCLUDED.enabled,
			context_window = EXCLUDED.context_window,
			price_per_mtok_in_usd = EXCLUDED.price_per_mtok_in_usd,
			price_per_mtok_out_usd = EXCLUDED.price_per_mtok_out_usd,
			monthly_spend_limit_usd = EXCLUDED.monthly_spend_limit_usd
	`, r.OrgID, r.Model, r.Alias, r.UpstreamModel, r.Provider, r.Enabled,
		r.ContextWindow, r.PricePerMTokInUSD, r.PricePerMTokOutUSD, r.MonthlySpendLimitUSD)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// DeleteModelRoute removes a model route.
func (s *Store) DeleteModelRoute(ctx context.Context, orgID, model string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM model_routes WHERE org_id = $1::uuid AND model = $2`, orgID, model)
	return err
}

// FindModelRoute matches a requested model by model name or alias.
func (s *Store) FindModelRoute(ctx context.Context, orgID, requested string) (*LLMModelRouteRow, error) {
	routes, err := s.ListModelRoutes(ctx, orgID, true)
	if err != nil {
		return nil, err
	}
	for i := range routes {
		if routes[i].Model == requested || routes[i].Alias == requested {
			return &routes[i], nil
		}
	}
	return nil, nil
}

// MonthlySpendUSD sums the current calendar month's recorded gateway spend for an Org and model.
func (s *Store) MonthlySpendUSD(ctx context.Context, orgID, model string) (float64, error) {
	var total float64
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(cost_usd), 0)
		FROM usage_events
		WHERE org_id = $1::uuid
		  AND model = $2
		  AND created_at >= date_trunc('month', now())
	`, orgID, model).Scan(&total)
	return total, err
}

// RecordLLMUsage records one authoritative LLM request usage and cost row in PostgreSQL.
func (s *Store) RecordLLMUsage(
	ctx context.Context,
	orgID, userID, provider, model string,
	inTok, outTok *int64,
	costUSD *float64,
) error {
	tokenKnown := inTok != nil || outTok != nil
	_, err := s.pool.Exec(ctx, `
		INSERT INTO usage_events (
			id, org_id, user_id, model, provider, source,
			input_tokens, output_tokens, cost_usd, token_known
		)
		VALUES ($1::uuid, $2::uuid, NULLIF($3, '')::uuid, $4, $5, 'gateway', $6, $7, $8, $9)
	`, uuid.NewString(), orgID, userID, model, provider, inTok, outTok, costUSD, tokenKnown)
	return err
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
