package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"guild.dev/server/pkg/harnesspb"
)

const (
	primeProviderName         = "guild"
	defaultPrimeContextWindow = 262144
	defaultPrimeMaxTokens     = 16384
)

// primeConfig holds paths and runtime knobs for managing prime-agent.
type primeConfig struct {
	DataDir      string
	PrimeDir     string
	AgentDir     string
	WorkspaceDir string
	TurnsDir     string
	PrimeBin     string
	PrimePort    string
	A2AToken     string

	// ExternalBackendURL, when non-empty, bypasses spawning the prime-agent
	// subprocess and directs loopback A2A calls to this URL (used in unit tests).
	ExternalBackendURL string
}

func defaultPrimeConfig() primeConfig {
	dataDir := cmp.Or(strings.TrimSpace(os.Getenv("GUILD_HARNESS_DATA_DIR")), "/data")
	primeDir := filepath.Join(dataDir, "prime")
	agentDir := cmp.Or(strings.TrimSpace(os.Getenv("PRIME_AGENT_CODING_AGENT_DIR")), filepath.Join(primeDir, "agent"))
	return primeConfig{
		DataDir:            dataDir,
		PrimeDir:           primeDir,
		AgentDir:           agentDir,
		WorkspaceDir:       filepath.Join(dataDir, "workspace"),
		TurnsDir:           filepath.Join(dataDir, "turns"),
		PrimeBin:           cmp.Or(strings.TrimSpace(os.Getenv("PRIME_AGENT_BIN")), "/usr/local/bin/prime-agent"),
		PrimePort:          cmp.Or(strings.TrimSpace(os.Getenv("PRIME_PORT")), "7801"),
		A2AToken:           strings.TrimSpace(os.Getenv("PRIME_A2A_TOKEN")),
		ExternalBackendURL: strings.TrimSpace(os.Getenv("PRIME_EXTERNAL_A2A_URL")),
	}
}

func (c *primeConfig) normalize() {
	if c.DataDir == "" {
		c.DataDir = "/data"
	}
	if c.PrimeDir == "" {
		c.PrimeDir = filepath.Join(c.DataDir, "prime")
	}
	if c.AgentDir == "" {
		c.AgentDir = filepath.Join(c.PrimeDir, "agent")
	}
	if c.WorkspaceDir == "" {
		c.WorkspaceDir = filepath.Join(c.DataDir, "workspace")
	}
	if c.TurnsDir == "" {
		c.TurnsDir = filepath.Join(c.DataDir, "turns")
	}
	if c.PrimeBin == "" {
		c.PrimeBin = "/usr/local/bin/prime-agent"
	}
	if c.PrimePort == "" {
		c.PrimePort = "7801"
	}
}

type primeProcessManager struct {
	cfg        primeConfig
	logger     *slog.Logger
	modelProxy *modelContextProxy
	mcpProxy   *mcpHeaderProxy

	mu          sync.Mutex
	cmd         *exec.Cmd
	exitCh      chan error
	fingerprint string
	a2aToken    string
	a2aURL      string
}

func newPrimeProcessManager(cfg primeConfig, logger *slog.Logger, modelProxy *modelContextProxy, mcpProxy *mcpHeaderProxy) *primeProcessManager {
	cfg.normalize()
	if logger == nil {
		logger = slog.Default()
	}
	return &primeProcessManager{
		cfg:        cfg,
		logger:     logger,
		modelProxy: modelProxy,
		mcpProxy:   mcpProxy,
		a2aToken:   cfg.A2AToken,
	}
}

// applySessionConfig writes prime-agent's models.json, settings.json, and
// a2a-clients.json, updates loopback model/MCP proxies, and starts or restarts
// the managed prime-agent subprocess if needed.
func (m *primeProcessManager) applySessionConfig(
	ctx context.Context,
	req *harnesspb.ConfigureSessionRequest,
	hasTurnHistory bool,
) (resumed bool, a2aClient *primeA2AClient, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if err := m.ensureDirsLocked(); err != nil {
		return false, nil, err
	}

	resumed = m.detectAndRecordSessionStateLocked(req.GetSessionId(), hasTurnHistory)

	api := mapModelProtocol(req.GetModelProtocol())
	if req.GetGatewayBaseUrl() != "" {
		if err := m.modelProxy.UpdateTarget(req.GetGatewayBaseUrl(), api); err != nil {
			return resumed, nil, err
		}
	}

	contextWindow := int(req.GetMaxContextTokens())
	if contextWindow <= 0 {
		contextWindow = envPositiveInt("GUILD_MODEL_CONTEXT_WINDOW", envPositiveInt("PRIME_CONTEXT_WINDOW", defaultPrimeContextWindow))
	}

	if err := writePrimeModelsJSON(m.cfg.AgentDir, m.modelProxy.Address(), api, req.GetModelRoute(), contextWindow); err != nil {
		return resumed, nil, fmt.Errorf("write models.json: %w", err)
	}

	mcpConfig, proxyRoutes := buildPrimeMCPConfig(req.GetMcpServers(), m.mcpProxy, m.logger)
	m.mcpProxy.SetRoutes(proxyRoutes)

	if err := writePrimeSettingsJSON(m.cfg.AgentDir, req.GetModelRoute(), mcpConfig); err != nil {
		return resumed, nil, fmt.Errorf("write settings.json: %w", err)
	}

	if err := m.ensureA2AClientsLocked(); err != nil {
		return resumed, nil, err
	}

	if m.cfg.ExternalBackendURL != "" {
		m.a2aURL = m.cfg.ExternalBackendURL
		return resumed, newPrimeA2AClient(m.a2aURL, m.a2aToken), nil
	}

	m.a2aURL = "http://127.0.0.1:" + m.cfg.PrimePort
	fp := computePrimeConfigFingerprint(req, api, mcpConfig)
	if m.cmd != nil && m.isRunningLocked() && m.fingerprint == fp {
		return resumed, newPrimeA2AClient(m.a2aURL, m.a2aToken), nil
	}

	if m.cmd != nil {
		m.stopChildLocked()
	}

	args := buildPrimeArgs(m.cfg, req.GetModelRoute(), req.GetBaseSystemPrompt())
	if err := m.startChildLocked(args); err != nil {
		return resumed, nil, fmt.Errorf("start prime-agent: %w", err)
	}
	client := newPrimeA2AClient(m.a2aURL, m.a2aToken)
	if err := client.WaitReady(ctx, 20*time.Second); err != nil {
		m.stopChildLocked()
		return resumed, nil, err
	}
	m.fingerprint = fp
	return resumed, client, nil
}

func (m *primeProcessManager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopChildLocked()
}

func (m *primeProcessManager) ensureDirsLocked() error {
	dirs := []string{
		m.cfg.PrimeDir,
		filepath.Join(m.cfg.PrimeDir, "home"),
		filepath.Join(m.cfg.PrimeDir, "xdg-data"),
		filepath.Join(m.cfg.PrimeDir, "xdg-config"),
		filepath.Join(m.cfg.PrimeDir, "xdg-cache"),
		m.cfg.AgentDir,
		m.cfg.WorkspaceDir,
		m.cfg.TurnsDir,
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
	}
	return nil
}

func (m *primeProcessManager) ensureA2AClientsLocked() error {
	if m.a2aToken == "" {
		buf := make([]byte, 24)
		if _, err := rand.Read(buf); err != nil {
			return fmt.Errorf("generate loopback A2A token: %w", err)
		}
		m.a2aToken = base64.RawURLEncoding.EncodeToString(buf)
	}
	clientsPath := filepath.Join(m.cfg.PrimeDir, "a2a-clients.json")
	doc := map[string]string{"guild": m.a2aToken}
	return writeJSONFile(clientsPath, doc)
}

func (m *primeProcessManager) detectAndRecordSessionStateLocked(sessionID string, hasTurnHistory bool) bool {
	markerPath := filepath.Join(m.cfg.PrimeDir, "session-id")
	priorBytes, err := os.ReadFile(markerPath)
	priorSession := strings.TrimSpace(string(priorBytes))

	resumed := false
	if err == nil && priorSession != "" && priorSession == sessionID {
		resumed = hasTurnHistory || hasPrimeAgentSessions(m.cfg.AgentDir)
	}
	if sessionID != "" {
		_ = os.WriteFile(markerPath, []byte(sessionID+"\n"), 0o600)
	}
	return resumed
}

func hasPrimeAgentSessions(agentDir string) bool {
	for _, sub := range []string{"sessions", "conversations", "history"} {
		entries, err := os.ReadDir(filepath.Join(agentDir, sub))
		if err == nil && len(entries) > 0 {
			return true
		}
	}
	return false
}

func (m *primeProcessManager) isRunningLocked() bool {
	if m.cmd == nil || m.exitCh == nil {
		return false
	}
	select {
	case <-m.exitCh:
		return false
	default:
		return true
	}
}

func (m *primeProcessManager) startChildLocked(args []string) error {
	cmd := exec.Command(m.cfg.PrimeBin, args...)
	cmd.Env = buildPrimeChildEnv(m.cfg)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	exitCh := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if err != nil {
			m.logger.Warn("prime-agent process exited", "error", err)
		}
		exitCh <- err
		close(exitCh)
	}()
	m.cmd = cmd
	m.exitCh = exitCh
	return nil
}

func (m *primeProcessManager) stopChildLocked() {
	if m.cmd == nil {
		return
	}
	cmd := m.cmd
	exitCh := m.exitCh
	m.cmd = nil
	m.exitCh = nil
	m.fingerprint = ""

	if cmd.Process != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	if exitCh != nil {
		select {
		case <-exitCh:
			return
		case <-time.After(3 * time.Second):
		}
	}
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if exitCh != nil {
		select {
		case <-exitCh:
		case <-time.After(2 * time.Second):
		}
	}
}

func mapModelProtocol(p harnesspb.ModelProtocol) string {
	switch p {
	case harnesspb.ModelProtocol_MODEL_PROTOCOL_OPENAI_RESPONSES:
		return "openai-responses"
	case harnesspb.ModelProtocol_MODEL_PROTOCOL_ANTHROPIC_MESSAGES:
		return "anthropic-messages"
	default:
		return "openai-completions"
	}
}

func writePrimeModelsJSON(agentDir, proxyBaseURL, api, modelRoute string, contextWindow int) error {
	entry := map[string]any{
		"baseUrl": proxyBaseURL,
		"api":     api,
		"apiKey":  DefaultEgressAuthHeader,
		"models": []any{map[string]any{
			"id":            modelRoute,
			"name":          modelRoute,
			"reasoning":     false,
			"input":         []string{"text"},
			"contextWindow": contextWindow,
			"maxTokens":     envPositiveInt("PRIME_MAX_TOKENS", defaultPrimeMaxTokens),
		}},
	}
	if strings.HasPrefix(api, "openai") {
		entry["compat"] = map[string]any{
			"supportsDeveloperRole":   false,
			"supportsReasoningEffort": false,
			"thinkingFormat":          "openai",
			"maxTokensField":          "max_tokens",
		}
	}
	doc := map[string]any{
		"providers": map[string]any{
			primeProviderName: entry,
		},
	}
	return writeJSONFile(filepath.Join(agentDir, "models.json"), doc)
}

func buildPrimeMCPConfig(
	servers []*harnesspb.McpServerConfig,
	proxy *mcpHeaderProxy,
	logger *slog.Logger,
) (map[string]any, map[string]*mcpProxyRoute) {
	mcpServers := make(map[string]any)
	routes := make(map[string]*mcpProxyRoute)

	for i, srv := range servers {
		if srv == nil {
			continue
		}
		// Skip approval-gated MCP servers cleanly since prime-agent does not
		// support interactive HITL approval pauses.
		if len(srv.GetApprovalRequiredTools()) > 0 {
			if logger != nil {
				logger.Warn("skipping approval-gated MCP server for prime-v2",
					"server", srv.GetName(),
					"approval_required_tools", len(srv.GetApprovalRequiredTools()),
				)
			}
			continue
		}
		rawURL := strings.TrimSpace(srv.GetUrl())
		target, err := url.Parse(rawURL)
		if err != nil || target.Hostname() == "" || (target.Scheme != "http" && target.Scheme != "https") {
			if logger != nil {
				logger.Warn("skipping MCP server with invalid HTTP(S) URL", "server", srv.GetName(), "url", rawURL)
			}
			continue
		}
		name := sanitizeMCPName(srv.GetName(), rawURL, i)
		headers := make(map[string]string, len(srv.GetHeaders())+1)
		hasAuth := false
		for k, v := range srv.GetHeaders() {
			if strings.EqualFold(k, "Authorization") {
				hasAuth = true
			}
			headers[k] = v
		}
		if !hasAuth {
			headers["Authorization"] = DefaultEgressAuthHeader
		}
		routes[name] = &mcpProxyRoute{
			target:  target,
			headers: headers,
		}
		mcpServers[name] = map[string]any{
			"type": "http",
			"url":  proxy.URL(name),
		}
	}
	return mcpServers, routes
}

func sanitizeMCPName(name, rawURL string, idx int) string {
	candidate := strings.TrimSpace(name)
	if candidate == "" {
		candidate = strings.NewReplacer("https://", "", "http://", "", "/", "-", ":", "-").Replace(rawURL)
	}
	safe := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, candidate)
	safe = strings.Trim(safe, "-")
	if safe == "" {
		return fmt.Sprintf("mcp-%d", idx)
	}
	return safe
}

func writePrimeSettingsJSON(agentDir, modelRoute string, mcpServers map[string]any) error {
	path := filepath.Join(agentDir, "settings.json")
	settings := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &settings)
	}
	settings["defaultProvider"] = primeProviderName
	settings["defaultModel"] = modelRoute
	settings["quietStartup"] = true
	// Guild v0.9 enforces RLM_MAX_DEPTH=0 so subagents are orchestrated
	// externally via dedicated Substrate Actors.
	settings["rlmMaxDepth"] = 0
	settings["mcpServers"] = mcpServers
	return writeJSONFile(path, settings)
}

func buildPrimeArgs(cfg primeConfig, modelRoute, baseSystemPrompt string) []string {
	args := []string{
		"--mode", "a2a",
		"--a2a-host", "127.0.0.1",
		"--a2a-port", cfg.PrimePort,
		"--a2a-clients", filepath.Join(cfg.PrimeDir, "a2a-clients.json"),
		"--offline",
		"--provider", primeProviderName,
		"--model", modelRoute,
		"--cwd", cfg.WorkspaceDir,
	}
	if prompt := strings.TrimSpace(baseSystemPrompt); prompt != "" {
		args = append(args, "--append-system-prompt", prompt)
	}
	return args
}

func buildPrimeChildEnv(cfg primeConfig) []string {
	blocked := map[string]bool{
		"PRIME_A2A_TOKEN":              true,
		"RLM_GLOBAL_HARNESS_STATE_DIR": true,
		"RLM_MAX_DEPTH":                true,
		"HOME":                         true,
		"XDG_DATA_HOME":                true,
		"XDG_CONFIG_HOME":              true,
		"XDG_CACHE_HOME":               true,
		"PRIME_AGENT_CODING_AGENT_DIR": true,
		"PRIME_AGENT_ALLOW_HTTP":       true,
		"PRIME_AGENT_TELEMETRY":        true,
	}
	env := make([]string, 0, len(os.Environ())+10)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if !blocked[name] {
			env = append(env, entry)
		}
	}
	env = append(env,
		"HOME="+filepath.Join(cfg.PrimeDir, "home"),
		"XDG_DATA_HOME="+filepath.Join(cfg.PrimeDir, "xdg-data"),
		"XDG_CONFIG_HOME="+filepath.Join(cfg.PrimeDir, "xdg-config"),
		"XDG_CACHE_HOME="+filepath.Join(cfg.PrimeDir, "xdg-cache"),
		"PRIME_AGENT_CODING_AGENT_DIR="+cfg.AgentDir,
		"PRIME_AGENT_ALLOW_HTTP=1",
		"PRIME_AGENT_TELEMETRY=0",
		"RLM_GLOBAL_HARNESS_STATE_DIR=/dev/null",
		"RLM_MAX_DEPTH=0",
	)
	return env
}

func computePrimeConfigFingerprint(req *harnesspb.ConfigureSessionRequest, api string, mcpConfig map[string]any) string {
	payload, _ := json.Marshal(map[string]any{
		"model_route":        req.GetModelRoute(),
		"api":                api,
		"base_system_prompt": req.GetBaseSystemPrompt(),
		"mcp":                mcpConfig,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func writeJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func envPositiveInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func envPositiveInt32(key string, fallback int32) int32 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || n <= 0 {
		return fallback
	}
	return int32(n)
}
