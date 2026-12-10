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
	Key                 string               `json:"key"`
	Name                string               `json:"name"`
	ShortDescription    string               `json:"short_description"`
	Category            string               `json:"category"`
	Runtime             string               `json:"runtime"`
	DefaultMode         string               `json:"default_mode"` // "shared" | "per_user_oauth"
	FixedURL            string               `json:"fixed_url,omitempty"`
	StaticOAuthRequired bool                 `json:"static_oauth_required"`
	Headers             []string             `json:"headers,omitempty"`
	ToolPreview         []CatalogToolPreview `json:"tool_preview,omitempty"`
	Source              string               `json:"source"`
	IconURL             string               `json:"icon_url,omitempty"`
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

// IntegrationRow represents one configured org-level Integration instance owned by guild-gateway.
type IntegrationRow struct {
	OrgID           string                  `json:"org_id"`
	Name            string                  `json:"name"` // slug
	Kind            string                  `json:"kind"` // catalog entry key
	Label           string                  `json:"label"`
	Mode            string                  `json:"mode"` // "shared" | "per_user_oauth"
	URL             string                  `json:"url"`
	Enabled         bool                    `json:"enabled"`
	Config          map[string]any          `json:"config"`
	OAuthConfig     OAuthClientConfig       `json:"oauth_config"`
	AudienceMode    string                  `json:"audience_mode"`    // "admins" | "org" | "team"
	AudienceCeiling string                  `json:"audience_ceiling"` // "read" | "write"
	TeamGrants      map[string]TeamGrant    `json:"team_grants"`      // keyed by Keycloak Team name
	ToolCuration    map[string]ToolCuration `json:"tool_curation"`
	DiscoveredTools []DiscoveredTool        `json:"discovered_tools"`
	SecretKeys      []string                `json:"secret_keys"` // names only, never values
	LastProbeStatus string                  `json:"last_probe_status"`
	LastProbeError  string                  `json:"last_probe_error,omitempty"`
	LastProbedAt    *time.Time              `json:"last_probed_at,omitempty"`
	UpdatedAt       time.Time               `json:"updated_at"`
}

// MemberConnectionRow stores one Member's personal connection state for a per-user Integration.
type MemberConnectionRow struct {
	OrgID           string     `json:"org_id"`
	UserID          string     `json:"user_id"`
	IntegrationName string     `json:"integration_name"`
	Status          string     `json:"status"` // "connected" | "expired" | "error" | "disconnected"
	AccountLabel    string     `json:"account_label,omitempty"`
	OAuthEnc        []byte     `json:"-"`
	HeadersEnc      []byte     `json:"-"`
	LastError       string     `json:"last_error,omitempty"`
	ConnectedAt     *time.Time `json:"connected_at,omitempty"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// MemberConnectionView is the Member-facing view of one Integration for Onboarding & Connections UI.
type MemberConnectionView struct {
	Integration         string     `json:"integration"`
	Kind                string     `json:"kind"`
	Label               string     `json:"label"`
	Mode                string     `json:"mode"` // "per_user_oauth" | "shared"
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
	StaticOAuthRequired bool       `json:"static_oauth_required,omitempty"`
	OAuthConfigured     bool       `json:"oauth_configured"`
}

// MemberConnectionsSummary is pushed over the member WebSocket (`member_connections` frame)
// and served by GET /api/v1/connections.
type MemberConnectionsSummary struct {
	RequiredMissingCount int                    `json:"required_missing_count"`
	Connections          []MemberConnectionView `json:"connections"`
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
	Role            string           `json:"role"`
	Teams           []string         `json:"teams"`
	MissingRequired []string         `json:"missing_required"`
	Tools           []AccessibleTool `json:"tools"`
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
	Alias                string   `json:"alias"`
	UpstreamModel        string   `json:"upstream_model"`
	Provider             string   `json:"provider"`
	Enabled              bool     `json:"enabled"`
	ContextWindow        int      `json:"context_window"`
	PricePerMTokInUSD    float64  `json:"price_per_mtok_in_usd"`
	PricePerMTokOutUSD   float64  `json:"price_per_mtok_out_usd"`
	MonthlySpendLimitUSD *float64 `json:"monthly_spend_limit_usd,omitempty"`
}

// CallerIdentity identifies the verified user or bot calling Guild Gateway.
type CallerIdentity struct {
	OrgID  string
	UserID string
	Email  string
	Role   string // "admin" | "member" | "bot"
	Teams  []string
	IsBot  bool
}
