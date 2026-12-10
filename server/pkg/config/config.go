package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const (
	DefaultBindAddr          = "0.0.0.0:8080"
	DefaultLogLevel          = "info"
	DefaultS3URL             = "http://localhost:9000"
	DefaultS3Bucket          = "guild"
	DefaultS3AccessKeyID     = "minioadmin"
	DefaultS3SecretAccessKey = "minioadmin"
	DefaultAPIURL            = "http://localhost:8080"
	DefaultFaroURL           = "http://host.docker.internal:12347/collect"
	DefaultKagentURL         = "http://kagent-controller.kagent.svc.cluster.local:8083"
	DefaultPersonalAgent     = "kagent/guild-assistant"
	DefaultRemoteImages      = "auto"
	DefaultOIDCRolesClaim    = "realm_access.roles"
	DefaultOIDCAdminRole     = "guild-admin"
	DefaultOIDCGroupsClaim   = "groups"
	DefaultOrgName           = "Guild"
)

// RemoteImagesPolicy controls remote image loading in Thread views.
type RemoteImagesPolicy string

const (
	RemoteImagesAuto  RemoteImagesPolicy = "auto"
	RemoteImagesClick RemoteImagesPolicy = "click"
	RemoteImagesNever RemoteImagesPolicy = "never"
)

// IsValidRemoteImagesPolicy reports whether v is an accepted policy value.
func IsValidRemoteImagesPolicy(v string) bool {
	return v == string(RemoteImagesAuto) || v == string(RemoteImagesClick) || v == string(RemoteImagesNever)
}

// MCPExchangeConfig holds RFC 8693 token-exchange settings for org MCP calls.
type MCPExchangeConfig struct {
	Audience   string
	Scope      string
	GatewayKey string
}

// MCPApprovalsConfig holds delegated corporate MCP approval settings.
type MCPApprovalsConfig struct {
	Origin string
	Key    string
	Tools  map[string]string
}

// OIDCConfig holds Keycloak OIDC identity, role, and group sync settings.
type OIDCConfig struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RolesClaim   string
	AdminRole    string
	GroupsClaim  string
	MCPExchange  *MCPExchangeConfig
	MCPApprovals *MCPApprovalsConfig
}

// ProviderKey returns the canonical JSON key identifying the OIDC provider+client pair.
func (o *OIDCConfig) ProviderKey() string {
	b, _ := json.Marshal([]string{o.Issuer, o.ClientID})
	return string(b)
}

// ManagedAgentConfig holds kagent managed Agent provisioning settings.
type ManagedAgentConfig struct {
	Target                string
	Harness               string
	ModelConfig           string
	OrganizationMCPServer string
	OrganizationMCPURL    string
	MachineTools          string
	MachineWriteTools     string
	GuildTools            string
	PersonalMCP           string
	FilesPolicy           string
	FilesOrigin           string
}

// TitleModelConfig holds optional Thread title-generation endpoint settings.
type TitleModelConfig struct {
	URL   string
	Model string
}

// KagentConfig holds kagent controller, agent target, and managed agent settings.
type KagentConfig struct {
	URL               string
	PersonalAgent     string
	ManagedAgent      *ManagedAgentConfig
	HostedFilesOrigin string
	TitleModel        *TitleModelConfig
	Agents            map[string]string
}

// HostedFilesOriginFor returns the hosted-files origin for a kagent agent target.
func (k KagentConfig) HostedFilesOriginFor(agent string) string {
	if k.ManagedAgent != nil && k.ManagedAgent.FilesOrigin != "" {
		if agent == k.ManagedAgent.Target || strings.HasPrefix(agent, k.ManagedAgent.Target+"-") {
			return k.ManagedAgent.FilesOrigin
		}
	}
	return k.HostedFilesOrigin
}

// Config is the complete validated runtime configuration for guild-server.
type Config struct {
	BindAddr            string
	BindHost            string
	BindPort            int
	LogLevel            string
	DevMode             bool
	DatabaseURL         string
	PoolMax             int32
	MasterKeyHex        string
	JWTSecret           string
	APIURL              string
	SelfBaseURL         string
	OrgName             string
	S3URL               string
	S3Bucket            string
	S3AccessKeyID       string
	S3SecretAccessKey   string
	WebDistDir          string
	ControlDistDir      string
	FaroURL             string
	ReleaseRepository   string
	RemoteImages        RemoteImagesPolicy
	AllowShellTools     bool
	ClientToolTimeoutMs int
	ExecPolicyRulesPath string
	IDPRecheckSeconds   int
	AgentMaxDepth       int
	AgentMaxChildren    int
	TracePayloads       bool
	OTLPTraceUserEmail  bool
	OTLPTraceEndpoint   string
	OIDC                *OIDCConfig
	OIDCRolesClaim      string
	OIDCAdminRole       string
	OIDCGroupsClaim     string
	MCPGatewayURL       string
	GatewayURL          string
	GatewayInternalKey  string
	MCPAllowedHosts     []string
	MCPAllowPrivate     bool
	Kagent              KagentConfig
}

var (
	reMasterKey   = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	reBase64Key   = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)
	reK8sName     = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?$`)
	reK8sEndpoint = regexp.MustCompile(`^[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?/[a-z0-9](?:[-a-z0-9.]*[a-z0-9])?$`)
	reUUID        = regexp.MustCompile(`^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	reAppBinding  = regexp.MustCompile(`^[a-z0-9.-]+/[a-z0-9.-]+:[A-Za-z0-9_.-]+$`)
	reAppTarget   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

var placeholderSecrets = map[string]struct{}{
	strings.Repeat("0", 64):  {},
	"change-me":              {},
	"change-me-internal-key": {},
}

// Load parses and validates configuration from the process environment.
func Load() (*Config, error) {
	return LoadFrom(os.LookupEnv)
}

// LoadFrom parses and validates configuration from a custom env lookup function.
func LoadFrom(lookup func(string) (string, bool)) (*Config, error) {
	get := func(name string) string {
		v, _ := lookup(name)
		return v
	}
	getOr := func(name, fallback string) string {
		if v, ok := lookup(name); ok && v != "" {
			return v
		}
		return fallback
	}

	devMode := get("GUILD_DEV_MODE") == "1"

	bindAddr := getOr("GUILD_BIND_ADDR", DefaultBindAddr)
	host, port, err := parseBindAddr(bindAddr)
	if err != nil {
		return nil, err
	}

	dbURL := strings.TrimSpace(get("GUILD_DATABASE_URL"))
	if dbURL == "" {
		return nil, fmt.Errorf("missing required env var GUILD_DATABASE_URL")
	}

	masterKeyRaw := strings.TrimSpace(get("GUILD_MASTER_KEY_HEX"))
	if masterKeyRaw == "" {
		return nil, fmt.Errorf("missing required env var GUILD_MASTER_KEY_HEX")
	}
	if !reMasterKey.MatchString(masterKeyRaw) {
		return nil, fmt.Errorf("GUILD_MASTER_KEY_HEX must be 64 hex chars")
	}
	masterKeyHex := strings.ToLower(masterKeyRaw)

	jwtSecret := get("GUILD_JWT_SECRET")
	if jwtSecret == "" {
		return nil, fmt.Errorf("missing required env var GUILD_JWT_SECRET")
	}

	if !devMode {
		if _, bad := placeholderSecrets[masterKeyHex]; bad {
			return nil, fmt.Errorf("GUILD_MASTER_KEY_HEX is still the example placeholder; generate a real secret")
		}
		if _, bad := placeholderSecrets[jwtSecret]; bad {
			return nil, fmt.Errorf("GUILD_JWT_SECRET is still the example placeholder; generate a real secret")
		}
	}

	poolMax, err := positiveInt(lookup, "GUILD_POOL_MAX", 10)
	if err != nil {
		return nil, err
	}
	clientToolTimeoutMs, err := positiveInt(lookup, "GUILD_CLIENT_TOOL_TIMEOUT_MS", 300000)
	if err != nil {
		return nil, err
	}
	idpRecheckSeconds, err := nonNegativeInt(lookup, "GUILD_IDP_RECHECK_SECONDS", 900)
	if err != nil {
		return nil, err
	}
	agentMaxDepth, err := positiveInt(lookup, "GUILD_AGENT_MAX_DEPTH", 3)
	if err != nil {
		return nil, err
	}
	agentMaxChildren, err := positiveInt(lookup, "GUILD_AGENT_MAX_CHILDREN", 16)
	if err != nil {
		return nil, err
	}

	apiURL := strings.TrimRight(getOr("GUILD_API_URL", DefaultAPIURL), "/")
	if _, err := parseHTTPOrigin(apiURL, "GUILD_API_URL"); err != nil {
		return nil, err
	}
	selfBaseURL, err := parseHTTPOrigin(getOr("GUILD_SELF_BASE_URL", fmt.Sprintf("http://127.0.0.1:%d", port)), "GUILD_SELF_BASE_URL")
	if err != nil {
		return nil, err
	}

	remoteImagesRaw := getOr("GUILD_REMOTE_IMAGES", DefaultRemoteImages)
	if !IsValidRemoteImagesPolicy(remoteImagesRaw) {
		return nil, fmt.Errorf("GUILD_REMOTE_IMAGES must be auto, click or never")
	}

	faroURL := DefaultFaroURL
	if v, ok := lookup("GUILD_FARO_URL"); ok {
		faroURL = strings.TrimSpace(v)
	}

	rolesClaim := strings.TrimSpace(getOr("GUILD_OIDC_ROLES_CLAIM", DefaultOIDCRolesClaim))
	adminRole := strings.TrimSpace(getOr("GUILD_OIDC_ADMIN_ROLE", DefaultOIDCAdminRole))
	groupsClaim := strings.TrimSpace(getOr("GUILD_OIDC_GROUPS_CLAIM", DefaultOIDCGroupsClaim))
	orgName := strings.TrimSpace(getOr("GUILD_ORG_NAME", DefaultOrgName))

	oidcCfg, err := parseOIDCConfig(lookup, rolesClaim, adminRole, groupsClaim)
	if err != nil {
		return nil, err
	}

	var mcpGatewayURL string
	if raw := strings.TrimSpace(get("GUILD_MCP_GATEWAY_URL")); raw != "" {
		mcpGatewayURL, err = parseHTTPOrigin(raw, "GUILD_MCP_GATEWAY_URL")
		if err != nil {
			return nil, err
		}
	}

	allowedHostsRaw := getOr("GUILD_MCP_ALLOWED_HOSTS", "host.docker.internal")
	var allowedHosts []string
	for _, part := range strings.Split(allowedHostsRaw, ",") {
		if h := strings.TrimSpace(part); h != "" {
			allowedHosts = append(allowedHosts, h)
		}
	}

	kagentCfg, err := parseKagentConfig(lookup)
	if err != nil {
		return nil, err
	}

	otlpEndpoint := strings.TrimSpace(get("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if otlpEndpoint == "" {
		if base := strings.TrimRight(strings.TrimSpace(get("OTEL_EXPORTER_OTLP_ENDPOINT")), "/"); base != "" {
			otlpEndpoint = base + "/v1/traces"
		}
	}

	cwd, _ := os.Getwd()
	webDist := get("GUILD_WEB_DIST")
	if webDist == "" {
		webDist = filepath.Clean(filepath.Join(cwd, "../client/dist"))
	}
	controlDist := get("GUILD_CONTROL_DIST")
	if controlDist == "" {
		controlDist = filepath.Clean(filepath.Join(cwd, "../controlcenter/dist"))
	}

	return &Config{
		BindAddr:            bindAddr,
		BindHost:            host,
		BindPort:            port,
		LogLevel:            getOr("GUILD_LOG_LEVEL", DefaultLogLevel),
		DevMode:             devMode,
		DatabaseURL:         dbURL,
		PoolMax:             int32(poolMax),
		MasterKeyHex:        masterKeyHex,
		JWTSecret:           jwtSecret,
		APIURL:              apiURL,
		SelfBaseURL:         selfBaseURL,
		OrgName:             orgName,
		S3URL:               strings.TrimRight(getOr("GUILD_S3_URL", DefaultS3URL), "/"),
		S3Bucket:            getOr("GUILD_S3_BUCKET", DefaultS3Bucket),
		S3AccessKeyID:       getOr("GUILD_S3_ACCESS_KEY_ID", DefaultS3AccessKeyID),
		S3SecretAccessKey:   getOr("GUILD_S3_SECRET_ACCESS_KEY", DefaultS3SecretAccessKey),
		WebDistDir:          webDist,
		ControlDistDir:      controlDist,
		FaroURL:             faroURL,
		ReleaseRepository:   strings.TrimSpace(get("GUILD_RELEASE_REPOSITORY")),
		RemoteImages:        RemoteImagesPolicy(remoteImagesRaw),
		AllowShellTools:     get("GUILD_ALLOW_SHELL_TOOLS") == "1",
		ClientToolTimeoutMs: clientToolTimeoutMs,
		ExecPolicyRulesPath: strings.TrimSpace(get("GUILD_EXEC_POLICY_RULES")),
		IDPRecheckSeconds:   idpRecheckSeconds,
		AgentMaxDepth:       agentMaxDepth,
		AgentMaxChildren:    agentMaxChildren,
		TracePayloads:       get("GUILD_TRACE_PAYLOADS") != "0",
		OTLPTraceUserEmail:  get("GUILD_OTLP_TRACE_USER_EMAIL") != "0",
		OTLPTraceEndpoint:   otlpEndpoint,
		OIDC:                oidcCfg,
		OIDCRolesClaim:      rolesClaim,
		OIDCAdminRole:       adminRole,
		OIDCGroupsClaim:     groupsClaim,
		MCPGatewayURL:       mcpGatewayURL,
		GatewayURL:          strings.TrimRight(strings.TrimSpace(get("GUILD_GATEWAY_URL")), "/"),
		GatewayInternalKey:  strings.TrimSpace(get("GUILD_GATEWAY_INTERNAL_KEY")),
		MCPAllowedHosts:     allowedHosts,
		MCPAllowPrivate:     get("GUILD_MCP_ALLOW_PRIVATE") == "1",
		Kagent:              kagentCfg,
	}, nil
}

func parseBindAddr(addr string) (string, int, error) {
	idx := strings.LastIndex(addr, ":")
	if idx == -1 {
		return "", 0, fmt.Errorf("GUILD_BIND_ADDR: missing port in %q", addr)
	}
	host := addr[:idx]
	portStr := addr[idx+1:]
	if host == "" {
		return "", 0, fmt.Errorf("GUILD_BIND_ADDR: missing host in %q", addr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("GUILD_BIND_ADDR: invalid port %q", portStr)
	}
	return host, port, nil
}

func parseHTTPOrigin(raw, label string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("%s: not a valid HTTP(S) URL: %q", label, raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

func positiveInt(lookup func(string) (string, bool), name string, fallback int) (int, error) {
	raw, ok := lookup(name)
	if !ok || raw == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 1 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", name, raw)
	}
	return v, nil
}

func nonNegativeInt(lookup func(string) (string, bool), name string, fallback int) (int, error) {
	raw, ok := lookup(name)
	if !ok || raw == "" {
		return fallback, nil
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer, got %q", name, raw)
	}
	return v, nil
}

func parseOIDCConfig(lookup func(string) (string, bool), rolesClaim, adminRole, groupsClaim string) (*OIDCConfig, error) {
	get := func(name string) string {
		v, _ := lookup(name)
		return v
	}
	issuer := strings.TrimSpace(get("GUILD_OIDC_ISSUER"))
	clientID := strings.TrimSpace(get("GUILD_OIDC_CLIENT_ID"))
	clientSecret := get("GUILD_OIDC_CLIENT_SECRET")

	audience := strings.TrimSpace(get("GUILD_CORPORATE_MCP_AUDIENCE"))
	scope := strings.TrimSpace(get("GUILD_CORPORATE_MCP_SCOPE"))
	gatewayKey := get("GUILD_CORPORATE_MCP_GATEWAY_KEY")
	if (audience != "" || scope != "" || gatewayKey != "") &&
		(issuer == "" || audience == "" || (gatewayKey != "" && !reBase64Key.MatchString(gatewayKey))) {
		return nil, fmt.Errorf("MCP delegation requires an OIDC provider and audience; gateway key must be base64url")
	}

	approvalOrigin := strings.TrimSpace(get("GUILD_CORPORATE_APPROVAL_ORIGIN"))
	approvalKey := get("GUILD_CORPORATE_APPROVAL_KEY")
	approvalToolsRaw := get("GUILD_CORPORATE_APPROVAL_TOOLS")
	var mcpApprovals *MCPApprovalsConfig
	if approvalOrigin != "" || approvalKey != "" || approvalToolsRaw != "" {
		if audience == "" || gatewayKey == "" || approvalOrigin == "" || approvalKey == "" || approvalToolsRaw == "" || !reBase64Key.MatchString(approvalKey) {
			return nil, fmt.Errorf("corporate approvals require MCP exchange, an HTTPS origin, a key and tool bindings")
		}
		u, err := url.Parse(approvalOrigin)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, fmt.Errorf("GUILD_CORPORATE_APPROVAL_ORIGIN must be an HTTPS origin")
		}
		var parsed map[string]string
		if err := json.Unmarshal([]byte(approvalToolsRaw), &parsed); err != nil || len(parsed) == 0 {
			return nil, fmt.Errorf("GUILD_CORPORATE_APPROVAL_TOOLS must map kagent Agent and tool names to connector target and tool")
		}
		for k, v := range parsed {
			if !reAppBinding.MatchString(k) || !reAppTarget.MatchString(v) {
				return nil, fmt.Errorf("invalid corporate approval tool binding")
			}
		}
		mcpApprovals = &MCPApprovalsConfig{
			Origin: u.Scheme + "://" + u.Host,
			Key:    approvalKey,
			Tools:  parsed,
		}
	}

	if issuer == "" && clientID == "" && clientSecret == "" {
		return nil, nil
	}
	if issuer == "" || clientID == "" || clientSecret == "" {
		return nil, fmt.Errorf("OIDC requires GUILD_OIDC_ISSUER, GUILD_OIDC_CLIENT_ID and GUILD_OIDC_CLIENT_SECRET")
	}
	u, err := url.Parse(issuer)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("GUILD_OIDC_ISSUER is not a valid URL")
	}
	h := u.Hostname()
	loopback := h == "localhost" || h == "127.0.0.1" || h == "::1"
	if (u.Scheme != "https" && !(u.Scheme == "http" && loopback)) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("GUILD_OIDC_ISSUER must be an HTTPS issuer URL (HTTP is allowed on loopback)")
	}

	cfg := &OIDCConfig{
		Issuer:       strings.TrimRight(issuer, "/"),
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RolesClaim:   rolesClaim,
		AdminRole:    adminRole,
		GroupsClaim:  groupsClaim,
		MCPApprovals: mcpApprovals,
	}
	if audience != "" {
		cfg.MCPExchange = &MCPExchangeConfig{
			Audience:   audience,
			Scope:      scope,
			GatewayKey: gatewayKey,
		}
	}
	return cfg, nil
}

func parseKagentConfig(lookup func(string) (string, bool)) (KagentConfig, error) {
	get := func(name string) string {
		v, _ := lookup(name)
		return v
	}

	rawURL := strings.TrimSpace(get("GUILD_KAGENT_URL"))
	if rawURL == "" {
		rawURL = DefaultKagentURL
	}
	kagentURL, err := parseHTTPOrigin(rawURL, "GUILD_KAGENT_URL")
	if err != nil {
		return KagentConfig{}, err
	}

	target := strings.TrimSpace(get("GUILD_KAGENT_MANAGED_AGENT"))
	harness := strings.TrimSpace(get("GUILD_KAGENT_HARNESS"))
	modelConfig := strings.TrimSpace(get("GUILD_KAGENT_MODEL_CONFIG"))
	orgMCPServer := strings.TrimSpace(get("GUILD_KAGENT_ORGANIZATION_MCP_SERVER"))
	orgMCPRaw := strings.TrimSpace(get("GUILD_KAGENT_ORGANIZATION_MCP_URL"))
	if orgMCPRaw != "" {
		u, err := url.Parse(orgMCPRaw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return KagentConfig{}, fmt.Errorf("GUILD_KAGENT_ORGANIZATION_MCP_URL must be an HTTP(S) MCP endpoint")
		}
	}

	var managed *ManagedAgentConfig
	if target != "" {
		if !reK8sEndpoint.MatchString(target) || !reK8sName.MatchString(harness) || !reK8sName.MatchString(modelConfig) || (orgMCPServer != "" && !reK8sName.MatchString(orgMCPServer)) {
			return KagentConfig{}, fmt.Errorf("managed kagent Agent requires a namespace/name target and local Harness and ModelConfig names")
		}
		managed = &ManagedAgentConfig{
			Target:                target,
			Harness:               harness,
			ModelConfig:           modelConfig,
			OrganizationMCPServer: orgMCPServer,
			OrganizationMCPURL:    orgMCPRaw,
			MachineTools:          strings.TrimSpace(get("GUILD_KAGENT_MANAGED_MACHINE_TOOLS")),
			MachineWriteTools:     strings.TrimSpace(get("GUILD_KAGENT_MANAGED_MACHINE_WRITE_TOOLS")),
			GuildTools:            strings.TrimSpace(get("GUILD_KAGENT_MANAGED_GUILD_TOOLS")),
			PersonalMCP:           strings.TrimSpace(get("GUILD_KAGENT_PERSONAL_MCP")),
			FilesPolicy:           strings.TrimSpace(get("GUILD_KAGENT_MANAGED_FILES_POLICY")),
			FilesOrigin:           strings.TrimSpace(get("GUILD_KAGENT_MANAGED_FILES_ORIGIN")),
		}
	}

	personalAgent := target
	if personalAgent == "" {
		personalAgent = strings.TrimSpace(get("GUILD_KAGENT_PERSONAL_AGENT"))
	}
	if personalAgent == "" {
		personalAgent = DefaultPersonalAgent
	}
	if !reK8sEndpoint.MatchString(personalAgent) {
		return KagentConfig{}, fmt.Errorf("GUILD_KAGENT_PERSONAL_AGENT must be namespace/name")
	}

	agents := make(map[string]string)
	if rawAgents := strings.TrimSpace(get("GUILD_KAGENT_AGENTS")); rawAgents != "" && rawAgents != "{}" {
		if err := json.Unmarshal([]byte(rawAgents), &agents); err != nil {
			return KagentConfig{}, fmt.Errorf("GUILD_KAGENT_AGENTS must map Guild Agent IDs to kagent namespace/name")
		}
		for id, ep := range agents {
			if !reUUID.MatchString(id) || !reK8sEndpoint.MatchString(ep) {
				return KagentConfig{}, fmt.Errorf("GUILD_KAGENT_AGENTS must map canonical Guild Agent IDs to kagent namespace/name")
			}
		}
	}

	var hostedFilesOrigin string
	if raw := strings.TrimSpace(get("GUILD_HOSTED_FILES_ORIGIN")); raw != "" {
		hostedFilesOrigin, err = parseHTTPOrigin(raw, "GUILD_HOSTED_FILES_ORIGIN")
		if err != nil {
			return KagentConfig{}, err
		}
	}

	titleURL := strings.TrimSpace(get("GUILD_TITLE_MODEL_URL"))
	titleModel := strings.TrimSpace(get("GUILD_TITLE_MODEL"))
	if (titleURL != "") != (titleModel != "") {
		return KagentConfig{}, fmt.Errorf("title generation requires GUILD_TITLE_MODEL_URL and GUILD_TITLE_MODEL")
	}
	var titleCfg *TitleModelConfig
	if titleURL != "" {
		u, err := url.Parse(titleURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return KagentConfig{}, fmt.Errorf("GUILD_TITLE_MODEL_URL must be an HTTP(S) chat-completions URL")
		}
		titleCfg = &TitleModelConfig{URL: u.String(), Model: titleModel}
	}

	return KagentConfig{
		URL:               kagentURL,
		PersonalAgent:     personalAgent,
		ManagedAgent:      managed,
		HostedFilesOrigin: hostedFilesOrigin,
		TitleModel:        titleCfg,
		Agents:            agents,
	}, nil
}
