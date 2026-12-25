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
	Ceiling         string           `json:"ceiling"`       // "" (no ceiling) | "read" | "write" | "admin"
	AudienceMode    string           `json:"audience_mode"` // "org" | "teams" | "admins"
	AllowedTeams    []string         `json:"allowed_teams"` // Guild Team names when AudienceMode == "teams"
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
	Enabled       bool              `json:"enabled"`
	Method        string            `json:"method"` // "oauth_dcr" | "oauth_static" | "personal_token"
	URLOverride   string            `json:"url_override,omitempty"`
	Ceiling       string            `json:"ceiling"`       // "" (no ceiling) | "read" | "write" | "admin"
	AudienceMode  string            `json:"audience_mode"` // "org" | "teams" | "admins"
	AllowedTeams  []string          `json:"allowed_teams"` // Guild Team names when AudienceMode == "teams"
	OAuthConfig   OAuthClientConfig `json:"oauth_config"`
	TokenHeader   string            `json:"token_header,omitempty"` // custom HTTP header for personal_token (default "Authorization")
	TokenPrefix   *string           `json:"token_prefix,omitempty"` // custom value prefix for personal_token (default "Bearer " for Authorization, "" for custom header)
	RequiredTeams []string          `json:"required_teams"`
	SecretKeys    []string          `json:"secret_keys"` // names only (e.g. "oauth_client_secret"), never values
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

// AccessMatrixEntry displays one Member's Guild Teams/Role and every Tool they can access.
type AccessMatrixEntry struct {
	UserID          string           `json:"user_id"`
	Email           string           `json:"email"`
	DisplayName     string           `json:"display_name,omitempty"`
	AvatarURL       string           `json:"avatar_url,omitempty"`
	Role            string           `json:"role"`
	Teams           []string         `json:"teams"`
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
}

// AccessTestTeam describes a selectable Guild team in the Access Tester directory.
type AccessTestTeam struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	MemberCount int    `json:"member_count"`
}

// AccessTestDirectoryResponse is returned by GET /api/v1/gateway/integrations/{slug}/access-test
// when neither user_id nor team is specified.
type AccessTestDirectoryResponse struct {
	Integration string           `json:"integration"`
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
	AllowedTeams     []string `json:"allowed_teams"`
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
	SubjectType             string                       `json:"subject_type"` // "user" | "team"
	User                    *AccessTestUser              `json:"user,omitempty"`
	Team                    *AccessTestTeam              `json:"team,omitempty"`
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

// IntegrationUsageTotals aggregates tool-call volume, errors, latency percentiles, and active callers.
type IntegrationUsageTotals struct {
	Calls  int  `json:"calls"`
	Errors int  `json:"errors"`
	P50Ms  *int `json:"p50_ms"`
	P95Ms  *int `json:"p95_ms"`
	People int  `json:"people"`
}

// IntegrationUsageDay is one UTC calendar day bucket of tool calls.
type IntegrationUsageDay struct {
	Day    string `json:"day"` // YYYY-MM-DD
	Calls  int    `json:"calls"`
	Errors int    `json:"errors"`
}

// IntegrationUsageTool aggregates calls, errors, and p95 latency for one tool.
type IntegrationUsageTool struct {
	Tool   string `json:"tool"`
	Calls  int    `json:"calls"`
	Errors int    `json:"errors"`
	P95Ms  *int   `json:"p95_ms"`
}

// IntegrationUsagePerson aggregates calls, errors, last call timestamp, and personal connection status for one member.
type IntegrationUsagePerson struct {
	UserID           string     `json:"user_id,omitempty"`
	Email            string     `json:"email"`
	DisplayName      string     `json:"display_name,omitempty"`
	AvatarURL        string     `json:"avatar_url,omitempty"`
	Calls            int        `json:"calls"`
	Errors           int        `json:"errors"`
	LastCallAt       *time.Time `json:"last_call_at,omitempty"`
	ConnectionStatus string     `json:"connection_status,omitempty"`
}

// IntegrationUsageFailure is one recent failed tool call surfaced on the Usage tab.
type IntegrationUsageFailure struct {
	ID             string    `json:"id"`
	At             time.Time `json:"at"`
	UserEmail      string    `json:"user_email,omitempty"`
	DisplayName    string    `json:"display_name,omitempty"`
	Tool           string    `json:"tool"`
	ConnectionName string    `json:"connection_name,omitempty"`
	Via            string    `json:"via"`
	Outcome        string    `json:"outcome"`
	Error          string    `json:"error"`
}

// IntegrationUsageResponse is returned by GET /api/v1/gateway/integrations/{slug}/usage.
type IntegrationUsageResponse struct {
	Integration    string                    `json:"integration"`
	Days           int                       `json:"days"`
	Totals         IntegrationUsageTotals    `json:"totals"`
	ByDay          []IntegrationUsageDay     `json:"by_day"`
	ByTool         []IntegrationUsageTool    `json:"by_tool"`
	ByPerson       []IntegrationUsagePerson  `json:"by_person"`
	RecentFailures []IntegrationUsageFailure `json:"recent_failures"`
}

// IntegrationUsageSummaryItem is one integration's windowed summary for the Integrations index.
type IntegrationUsageSummaryItem struct {
	Slug   string                `json:"slug"`
	Calls  int                   `json:"calls"`
	Errors int                   `json:"errors"`
	People int                   `json:"people"`
	P50Ms  *int                  `json:"p50_ms"`
	P95Ms  *int                  `json:"p95_ms"`
	ByDay  []IntegrationUsageDay `json:"by_day"`
}

// UsageSummaryResponse is returned by GET /api/v1/gateway/usage-summary.
type UsageSummaryResponse struct {
	Days   int                           `json:"days"`
	Totals IntegrationUsageTotals        `json:"totals"`
	Items  []IntegrationUsageSummaryItem `json:"items"`
}

// AdoptionTeamRow summarizes personal connection compliance for one Guild team.
type AdoptionTeamRow struct {
	Team            string `json:"team"`
	Required        bool   `json:"required"`
	ActiveTotal     int    `json:"active_total"`
	ActiveConnected int    `json:"active_connected"`
	ActiveExpired   int    `json:"active_expired"`
	AllTotal        int    `json:"all_total"`
	AllConnected    int    `json:"all_connected"`
	AllExpired      int    `json:"all_expired"`
}

// AdoptionMemberRow describes one member's personal connection compliance state for an integration.
type AdoptionMemberRow struct {
	UserID         string     `json:"user_id"`
	Email          string     `json:"email"`
	DisplayName    string     `json:"display_name,omitempty"`
	AvatarURL      string     `json:"avatar_url,omitempty"`
	Role           string     `json:"role"`
	Teams          []string   `json:"teams"`
	Required       bool       `json:"required"`
	RequiredTeams  []string   `json:"required_teams,omitempty"`
	Status         string     `json:"status"` // "connected" | "expired" | "error" | "not_connected"
	LastError      string     `json:"last_error,omitempty"`
	ConnectedAt    *time.Time `json:"connected_at,omitempty"`
	LastActiveAt   *time.Time `json:"last_active_at,omitempty"`
	IsActive       bool       `json:"is_active"`
	Calls30d       int        `json:"calls_30d"`
	FailedCalls30d int        `json:"failed_calls_30d"`
}

// IntegrationAdoptionResponse is returned by GET /api/v1/gateway/integrations/{slug}/adoption.
type IntegrationAdoptionResponse struct {
	Integration             string              `json:"integration"`
	Label                   string              `json:"label"`
	ActiveDays              int                 `json:"active_days"`
	MemberAuthEnabled       bool                `json:"member_auth_enabled"`
	RequiredActiveTotal     int                 `json:"required_active_total"`
	RequiredActiveConnected int                 `json:"required_active_connected"`
	RequiredActiveExpired   int                 `json:"required_active_expired"`
	RequiredActiveMissing   int                 `json:"required_active_missing"`
	RequiredAllTotal        int                 `json:"required_all_total"`
	RequiredAllConnected    int                 `json:"required_all_connected"`
	RequiredAllExpired      int                 `json:"required_all_expired"`
	RequiredAllMissing      int                 `json:"required_all_missing"`
	OptionalActiveTotal     int                 `json:"optional_active_total"`
	OptionalActiveConnected int                 `json:"optional_active_connected"`
	OptionalAllTotal        int                 `json:"optional_all_total"`
	OptionalAllConnected    int                 `json:"optional_all_connected"`
	Teams                   []AdoptionTeamRow   `json:"teams"`
	Members                 []AdoptionMemberRow `json:"members"`
}

// OrgComplianceIntegrationSummary summarizes required personal connection compliance for one integration.
type OrgComplianceIntegrationSummary struct {
	Slug                    string   `json:"slug"`
	Label                   string   `json:"label"`
	Kind                    string   `json:"kind"`
	RequiredTeams           []string `json:"required_teams"`
	RequiredActiveTotal     int      `json:"required_active_total"`
	RequiredActiveConnected int      `json:"required_active_connected"`
	RequiredActiveExpired   int      `json:"required_active_expired"`
	RequiredActiveMissing   int      `json:"required_active_missing"`
	RequiredAllTotal        int      `json:"required_all_total"`
	RequiredAllConnected    int      `json:"required_all_connected"`
	RequiredAllExpired      int      `json:"required_all_expired"`
	RequiredAllMissing      int      `json:"required_all_missing"`
}

// OrgComplianceIssue names one non-compliant required personal connection for a member.
type OrgComplianceIssue struct {
	Integration      string `json:"integration"`
	IntegrationLabel string `json:"integration_label"`
	Status           string `json:"status"` // "not_connected" | "expired" | "error"
	LastError        string `json:"last_error,omitempty"`
}

// OrgComplianceMemberRow lists one member with at least one missing or expired required integration.
type OrgComplianceMemberRow struct {
	UserID       string               `json:"user_id"`
	Email        string               `json:"email"`
	DisplayName  string               `json:"display_name,omitempty"`
	AvatarURL    string               `json:"avatar_url,omitempty"`
	Teams        []string             `json:"teams"`
	LastActiveAt *time.Time           `json:"last_active_at,omitempty"`
	IsActive     bool                 `json:"is_active"`
	Issues       []OrgComplianceIssue `json:"issues"`
}

// OrgComplianceResponse is returned by GET /api/v1/gateway/compliance and pushed over admin_compliance WS frames.
type OrgComplianceResponse struct {
	ActiveDays              int                                     `json:"active_days"`
	TotalRequiredActive     int                                     `json:"total_required_active"`
	ConnectedRequiredActive int                                     `json:"connected_required_active"`
	TotalRequiredAll        int                                     `json:"total_required_all"`
	ConnectedRequiredAll    int                                     `json:"connected_required_all"`
	ActiveMembersNeeding    int                                     `json:"active_members_needing"`
	AllMembersNeeding       int                                     `json:"all_members_needing"`
	Integrations            []OrgComplianceIntegrationSummary       `json:"integrations"`
	Members                 []OrgComplianceMemberRow                `json:"members"`
	Adoptions               map[string]*IntegrationAdoptionResponse `json:"adoptions,omitempty"`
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
	// MCPOnly marks a Guild OAuth access token issued for the /mcp resource.
	// Gateway routes outside MCP reject it.
	MCPOnly       bool
	internalRunID string
}
