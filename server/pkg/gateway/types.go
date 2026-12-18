package gateway

import (
	"encoding/json"
	"time"
)

// CatalogToolPreview describes a representative tool preview from an imported catalog entry.
type CatalogToolPreview struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// CatalogEntry describes one installable MCP integration from the embedded catalog.
type CatalogEntry struct {
	Key                      string               `json:"key"`
	Name                     string               `json:"name"`
	ShortDescription         string               `json:"short_description"`
	Category                 string               `json:"category"`
	Runtime                  string               `json:"runtime"`
	DefaultMode              string               `json:"default_mode"` // "shared" | "per_user_oauth"
	FixedURL                 string               `json:"fixed_url,omitempty"`
	StaticOAuthRequired      bool                 `json:"static_oauth_required"`
	Headers                  []string             `json:"headers,omitempty"`
	ToolPreview              []CatalogToolPreview `json:"tool_preview,omitempty"`
	Source                   string               `json:"source"`
	IconURL                  string               `json:"icon_url,omitempty"`
	AllowMemberAuth          bool                 `json:"allow_member_auth"`
	SupportedMemberAuthModes []string             `json:"supported_member_auth_modes,omitempty"` // subset of "oauth_dcr" | "oauth_static" | "personal_token"
	AuthSummary              string               `json:"auth_summary,omitempty"`                // e.g. "App-less OAuth" | "OAuth App required" | "Personal token" | "Shared only"
}

// TeamGrant controls one Keycloak Team's access ceiling and whether Members of
// that Team are required to connect their own personal OAuth account.
type TeamGrant struct {
	Ceiling  string `json:"ceiling"`            // "read" | "write"
	Required bool   `json:"required,omitempty"` // true for required per-user OAuth onboarding
}

// ToolCuration holds admin curation overrides for one discovered tool.
type ToolCuration struct {
	Enabled   *bool  `json:"enabled,omitempty"`
	Class     string `json:"class,omitempty"` // "read" | "write" | "admin"
	AlwaysAsk bool   `json:"always_ask,omitempty"`
}

// DiscoveredTool is a cached live MCP tool definition stored on an Integration.
type DiscoveredTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Class       string          `json:"class"` // effective default class: "read" | "write" | "admin"
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
}

// OAuthClientConfig holds non-secret OAuth 2.1 client configuration for an Integration.
// Client secrets are stored encrypted in integration_secrets (name = "oauth_client_secret").
type OAuthClientConfig struct {
	ClientID            string   `json:"client_id,omitempty"`
	Scopes              []string `json:"scopes,omitempty"`
	AuthorizationURL    string   `json:"authorization_url,omitempty"`
	TokenURL            string   `json:"token_url,omitempty"`
	StaticOAuthRequired bool     `json:"static_oauth_required,omitempty"`
}

// SharedConnectionRow represents one named org-managed shared credential tier on an Integration
// (e.g. "default", "basic", "extended"). Always ordered by Priority DESC, Name ASC.
type SharedConnectionRow struct {
	Name            string           `json:"name"`
	Label           string           `json:"label"`
	Priority        int              `json:"priority"`
	Enabled         bool             `json:"enabled"`
	URLOverride     string           `json:"url_override,omitempty"`
	Ceiling         string           `json:"ceiling"`         // "read" | "write" | "admin"
	AudienceMode    string           `json:"audience_mode"`   // "org" | "roles" | "admins"
	AllowedRoles    []string         `json:"allowed_roles"`   // explicit IdP roles or Guild Team names; empty uses default role
	EffectiveRoles  []string         `json:"effective_roles"` // computed: AllowedRoles or default role when AudienceMode=="roles"
	AllowAutonomous bool             `json:"allow_autonomous"`
	ToolOverrides   map[string]bool  `json:"tool_overrides"` // optional per-tool allow/deny overrides
	Config          map[string]any   `json:"config"`
	SecretKeys      []string         `json:"secret_keys"` // names only, never values
	DiscoveredTools []DiscoveredTool `json:"discovered_tools"`
	LastProbeStatus string           `json:"last_probe_status,omitempty"`
	LastProbeError  string           `json:"last_probe_error,omitempty"`
	LastProbedAt    *time.Time       `json:"last_probed_at,omitempty"`
	UpdatedAt       time.Time        `json:"updated_at"`
}

// MemberAuthConfig configures optional per-user (Personal) authentication on an Integration.
// When enabled and connected for a human caller, Personal always takes Priority #0 (highest).
type MemberAuthConfig struct {
	Enabled        bool              `json:"enabled"`
	Method         string            `json:"method"` // "oauth_dcr" | "oauth_static" | "personal_token"
	URLOverride    string            `json:"url_override,omitempty"`
	Ceiling        string            `json:"ceiling"`         // "read" | "write" | "admin"
	AudienceMode   string            `json:"audience_mode"`   // "org" | "roles" | "admins"
	AllowedRoles   []string          `json:"allowed_roles"`   // explicit IdP roles or Guild Team names; empty uses default role
	EffectiveRoles []string          `json:"effective_roles"` // computed: AllowedRoles or default mcp:<slug>:personal
	OAuthConfig    OAuthClientConfig `json:"oauth_config"`
	TokenHeader    string            `json:"token_header,omitempty"` // custom HTTP header for personal_token (default "Authorization")
	TokenPrefix    *string           `json:"token_prefix,omitempty"` // custom value prefix for personal_token (default "Bearer " for Authorization, "" for custom header)
	RequiredTeams  []string          `json:"required_teams"`
	SecretKeys     []string          `json:"secret_keys"` // names only (e.g. "oauth_client_secret"), never values
}

// IntegrationRow represents one configured org-level Integration instance owned by guild-gateway.
type IntegrationRow struct {
	OrgID                    string                  `json:"org_id"`
	Name                     string                  `json:"name"` // slug
	Kind                     string                  `json:"kind"` // catalog entry key
	Label                    string                  `json:"label"`
	Mode                     string                  `json:"mode"` // "shared" | "per_user_oauth" | "both"
	URL                      string                  `json:"url"`
	Enabled                  bool                    `json:"enabled"`
	Config                   map[string]any          `json:"config"`
	OAuthConfig              OAuthClientConfig       `json:"oauth_config"`
	AudienceMode             string                  `json:"audience_mode"`    // legacy: "admins" | "org" | "team"
	AudienceCeiling          string                  `json:"audience_ceiling"` // legacy: "read" | "write"
	TeamGrants               map[string]TeamGrant    `json:"team_grants"`      // legacy: keyed by Keycloak Team name
	ToolCuration             map[string]ToolCuration `json:"tool_curation"`
	DiscoveredTools          []DiscoveredTool        `json:"discovered_tools"`
	SecretKeys               []string                `json:"secret_keys"` // names only, never values
	SharedConnections        []SharedConnectionRow   `json:"shared_connections"`
	MemberAuth               MemberAuthConfig        `json:"member_auth"`
	AllowMemberAuth          bool                    `json:"allow_member_auth"`
	SupportedMemberAuthModes []string                `json:"supported_member_auth_modes,omitempty"`
	AuthSummary              string                  `json:"auth_summary,omitempty"`
	LastProbeStatus          string                  `json:"last_probe_status"`
	LastProbeError           string                  `json:"last_probe_error,omitempty"`
	LastProbedAt             *time.Time              `json:"last_probed_at,omitempty"`
	UpdatedAt                time.Time               `json:"updated_at"`
}

// MemberConnectionRow stores one Member's personal connection state for a per-user Integration.
type MemberConnectionRow struct {
	OrgID           string           `json:"org_id"`
	UserID          string           `json:"user_id"`
	IntegrationName string           `json:"integration_name"`
	Status          string           `json:"status"` // "connected" | "expired" | "error" | "disconnected"
	AccountLabel    string           `json:"account_label,omitempty"`
	OAuthEnc        []byte           `json:"-"`
	HeadersEnc      []byte           `json:"-"`
	DiscoveredTools []DiscoveredTool `json:"discovered_tools,omitempty"`
	LastError       string           `json:"last_error,omitempty"`
	ConnectedAt     *time.Time       `json:"connected_at,omitempty"`
	UpdatedAt       time.Time        `json:"updated_at"`
}

// MemberConnectionView is the Member-facing view of one Integration for Onboarding & Connections UI.
type MemberConnectionView struct {
	Integration         string     `json:"integration"`
	Kind                string     `json:"kind"`
	Label               string     `json:"label"`
	Mode                string     `json:"mode"`                  // "per_user_oauth" | "shared"
	AuthMethod          string     `json:"auth_method,omitempty"` // "oauth_dcr" | "oauth_static" | "personal_token" | "shared"
	IconURL             string     `json:"icon_url,omitempty"`
	Description         string     `json:"description,omitempty"`
	Required            bool       `json:"required"`
	RequiredTeams       []string   `json:"required_teams,omitempty"`
	Status              string     `json:"status"` // "connected" | "not_connected" | "expired" | "error" | "org_managed"
	AccountLabel        string     `json:"account_label,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	ConnectedAt         *time.Time `json:"connected_at,omitempty"`
	Ceiling             string     `json:"ceiling"`
	ToolCount           int        `json:"tool_count"`
	ConnectionName      string     `json:"connection_name,omitempty"`
	ConnectionLabel     string     `json:"connection_label,omitempty"`
	ConnectionSource    string     `json:"connection_source,omitempty"`
	StaticOAuthRequired bool       `json:"static_oauth_required,omitempty"`
	OAuthConfigured     bool       `json:"oauth_configured"`
}

// MemberConnectionsSummary is pushed over the member WebSocket (`member_connections` frame)
// and served by GET /api/v1/connections.
type MemberConnectionsSummary struct {
	RequiredMissingCount int                    `json:"required_missing_count"`
	Connections          []MemberConnectionView `json:"connections"`
}

// MemberConnectionTool describes one tool reachable by a Member on an Integration connection.
type MemberConnectionTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Class       string `json:"class"`
	AlwaysAsk   bool   `json:"always_ask,omitempty"`
}

// MemberConnectionDetail extends MemberConnectionView with the resolved tool list for one connection.
type MemberConnectionDetail struct {
	MemberConnectionView
	Tools []MemberConnectionTool `json:"tools"`
}

// AccessibleTool describes one tool reachable by a specific Member in the Access Matrix.
type AccessibleTool struct {
	Integration      string `json:"integration"`
	IntegrationLabel string `json:"integration_label"`
	Tool             string `json:"tool"`
	Class            string `json:"class"`
	AlwaysAsk        bool   `json:"always_ask,omitempty"`
	Mode             string `json:"mode"`
	ConnectionStatus string `json:"connection_status"` // "connected" | "not_connected" | "expired" | "org_managed"
}

// AccessMatrixEntry displays one Member's Keycloak Teams/Role and every Tool they can access.
type AccessMatrixEntry struct {
	UserID          string           `json:"user_id"`
	Email           string           `json:"email"`
	DisplayName     string           `json:"display_name,omitempty"`
	AvatarURL       string           `json:"avatar_url,omitempty"`
	Role            string           `json:"role"`
	Teams           []string         `json:"teams"`
	OIDCRoles       []string         `json:"oidc_roles"`
	MissingRequired []string         `json:"missing_required"`
	Tools           []AccessibleTool `json:"tools"`
}

// AccessTestUser describes a selectable user in the Access Tester directory.
type AccessTestUser struct {
	ID          string   `json:"id"`
	Email       string   `json:"email"`
	DisplayName string   `json:"display_name,omitempty"`
	AvatarURL   string   `json:"avatar_url,omitempty"`
	Role        string   `json:"role"`
	Teams       []string `json:"teams"`
	OIDCRoles   []string `json:"oidc_roles"`
}

// AccessTestTeam describes a selectable Keycloak team in the Access Tester directory.
type AccessTestTeam struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	MemberCount int    `json:"member_count"`
}

// AccessTestDirectoryResponse is returned by GET /api/v1/gateway/integrations/{slug}/access-test
// when neither user_id nor team is specified.
type AccessTestDirectoryResponse struct {
	Integration string           `json:"integration"`
	RolePrefix  string           `json:"role_prefix"`
	Users       []AccessTestUser `json:"users"`
	Teams       []AccessTestTeam `json:"teams"`
}

// AccessTestConnectionResult describes one candidate connection's evaluation in the Access Tester.
type AccessTestConnectionResult struct {
	Name             string   `json:"name"`
	Kind             string   `json:"kind"` // "personal" | "shared"
	Label            string   `json:"label"`
	Priority         int      `json:"priority"`
	Enabled          bool     `json:"enabled"`
	Ceiling          string   `json:"ceiling"`
	AudienceMode     string   `json:"audience_mode"`
	EffectiveRoles   []string `json:"effective_roles"`
	AllowAutonomous  bool     `json:"allow_autonomous,omitempty"`
	Qualified        bool     `json:"qualified"`
	AdminOverride    bool     `json:"admin_override,omitempty"`
	Connected        bool     `json:"connected"`
	Status           string   `json:"status"` // "connected" | "not_connected" | "expired" | "error" | "org_managed" | "disabled"
	IsWinner         bool     `json:"is_winner"`
	WinningToolCount int      `json:"winning_tool_count"`
	Reason           string   `json:"reason"`
}

// AccessTestToolResult describes one discovered tool's evaluation in the Access Tester.
type AccessTestToolResult struct {
	Name              string `json:"name"`
	Class             string `json:"class"`
	Enabled           bool   `json:"enabled"`
	AlwaysAsk         bool   `json:"always_ask,omitempty"`
	Allowed           bool   `json:"allowed"`
	WinningConnection string `json:"winning_connection,omitempty"` // "personal" | "shared:<name>"
	Reason            string `json:"reason"`
}

// AccessTestMemberSummary summarizes personal connection status across a team's members.
type AccessTestMemberSummary struct {
	Total     int `json:"total"`
	Connected int `json:"connected"`
	Missing   int `json:"missing"`
}

// AccessTestEvalResponse is returned by GET /api/v1/gateway/integrations/{slug}/access-test
// when user_id or team is specified.
type AccessTestEvalResponse struct {
	Integration             string                       `json:"integration"`
	RolePrefix              string                       `json:"role_prefix"`
	SubjectType             string                       `json:"subject_type"` // "user" | "team"
	User                    *AccessTestUser              `json:"user,omitempty"`
	Team                    *AccessTestTeam              `json:"team,omitempty"`
	Roles                   []string                     `json:"roles"`
	CommonRoles             []string                     `json:"common_roles,omitempty"`
	Teams                   []string                     `json:"teams"`
	Connections             []AccessTestConnectionResult `json:"connections"`
	OnboardingRequired      bool                         `json:"onboarding_required"`
	OnboardingRequiredTeams []string                     `json:"onboarding_required_teams,omitempty"`
	PersonalStatus          string                       `json:"personal_status"` // "connected" | "not_connected" | "expired" | "error" | "not_applicable" | "all_connected" | "partial"
	MemberSummary           *AccessTestMemberSummary     `json:"member_summary,omitempty"`
	Tools                   []AccessTestToolResult       `json:"tools"`
}

// TeamOnboardingOption represents one Member-Auth-enabled integration for team onboarding configuration.
type TeamOnboardingOption struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Kind     string `json:"kind"`
	Method   string `json:"method"`
	Required bool   `json:"required"`
}

// TeamOnboardingResponse is returned by GET/PUT /api/v1/gateway/teams/{team}/onboarding.
type TeamOnboardingResponse struct {
	Team                  string                 `json:"team"`
	Integrations          []string               `json:"integrations"`
	AvailableIntegrations []TeamOnboardingOption `json:"available_integrations"`
}

// ToolCheckFailure names one tool blocking an App for a viewer or simulated Team.
type ToolCheckFailure struct {
	Integration string `json:"integration"`
	Tool        string `json:"tool"`
	Reason      string `json:"reason"`
}

// TeamAppSimulation is one Keycloak Team's simulated ability to run an App's safe data functions.
type TeamAppSimulation struct {
	TeamID              string             `json:"team_id"`
	TeamName            string             `json:"team_name"`
	MemberCount         int                `json:"member_count"`
	Status              string             `json:"status"` // "ready" | "requires_user_connection" | "blocked"
	RequiredConnections []string           `json:"required_connections"`
	BlockingTools       []ToolCheckFailure `json:"blocking_tools"`
}

// AuditEventRow records one integration.tool_called invocation.
type AuditEventRow struct {
	ID              string    `json:"id"`
	OrgID           string    `json:"org_id"`
	UserID          *string   `json:"user_id,omitempty"`
	UserEmail       string    `json:"user_email,omitempty"`
	IntegrationName string    `json:"integration_name"`
	ConnectionName  string    `json:"connection_name,omitempty"`
	ToolName        string    `json:"tool_name"`
	Via             string    `json:"via"` // "mcp" | "actor_mcp" | "app"
	Outcome         string    `json:"outcome"`
	LatencyMs       int       `json:"latency_ms"`
	ErrorText       string    `json:"error_text,omitempty"`
	CreatedAt       time.Time `json:"created_at"`
}

// LLMProviderRow represents one upstream LLM provider configured in Guild Gateway.
type LLMProviderRow struct {
	ID        string    `json:"id"`
	OrgID     string    `json:"org_id"`
	Provider  string    `json:"provider"` // e.g. "openai", "anthropic", "local-vllm"
	Protocol  string    `json:"protocol"` // "openai" | "anthropic"
	BaseURL   string    `json:"base_url"`
	HasKey    bool      `json:"has_key"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// LLMModelRouteRow maps a public model alias to an upstream LLMProviderRow with pricing and spend caps.
type LLMModelRouteRow struct {
	OrgID                string   `json:"org_id"`
	Model                string   `json:"model"`
	OriginalModel        string   `json:"original_model,omitempty"`
	Alias                string   `json:"alias"`
	UpstreamModel        string   `json:"upstream_model"`
	Provider             string   `json:"provider"`
	Enabled              bool     `json:"enabled"`
	ContextWindow        int      `json:"context_window"`
	PricePerMTokInUSD    float64  `json:"price_per_mtok_in_usd"`
	PricePerMTokOutUSD   float64  `json:"price_per_mtok_out_usd"`
	MonthlySpendLimitUSD *float64 `json:"monthly_spend_limit_usd,omitempty"`
	Reasoning            bool     `json:"reasoning"`
	Modalities           []string `json:"modalities"`
	MaxOutputTokens      *int     `json:"max_output_tokens,omitempty"`
	Temperature          *float64 `json:"temperature,omitempty"`
}

// CallerIdentity identifies the verified user or bot calling Guild Gateway.
type CallerIdentity struct {
	OrgID         string
	UserID        string
	Email         string
	Role          string   // "admin" | "member" | "bot"
	Teams         []string // Keycloak groups synced as Guild Teams
	Roles         []string // Keycloak OIDC roles (e.g. "mcp:hubspot", "mcp:hubspot:extended")
	IsBot         bool
	ActorUID      string
	ChatID        string
	ProfileID     string
	SubagentRunID string
	ToolAllowlist []string
	ToolDenylist  []string
	internalRunID string
}
