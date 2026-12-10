// Translates the agent configuration kagent compiles into prime-agent
// configuration: model providers, MCP servers, skills, workspace, system
// prompt, and reasoning level.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

// plan is the prime-agent launch configuration derived from kagent's config.
type plan struct {
	provider string
	model    string
	thinking string
	skills   []string
	prompts  []string
	append   []string
	cwd      string
	env      map[string]string
	mcp      map[string]any
}

// translate converts the compiled agent config into prime-agent configuration.
func translate(compiled *configv1.ADKConfig, agentDir string, proxy *modelContextProxy) (*plan, error) {
	agent := compiled.GetAgent()
	if agent == nil {
		return nil, errors.New("config has no agent block")
	}
	p := &plan{env: map[string]string{}, mcp: map[string]any{}}

	provider, model, thinking, err := writeModels(agent.GetModel(), agentDir, proxy)
	if err != nil {
		return nil, err
	}
	p.provider, p.model, p.thinking = provider, model, thinking

	if instruction := strings.TrimSpace(agent.GetInstruction()); instruction != "" {
		if proxy == nil {
			instruction = applyTurnInstructionsText(instruction, "")
		}
		if instruction != "" {
			p.append = append(p.append, instruction)
		}
	}
	if out := agent.GetOutput(); len(out.GetJsonSchema()) > 0 {
		p.append = append(p.append, outputSchemaPrompt(out.GetJsonSchema()))
	}

	for _, skill := range agent.GetAgentPlugins().GetSkills() {
		if dir := skill.GetSource().GetDirectory(); dir != "" {
			p.skills = append(p.skills, dir)
		} else {
			slog.Warn("skill source is not a directory; prime-agent cannot mount it",
				"skill", skill.GetName())
		}
	}

	for _, server := range agent.GetHttpTools() {
		if server.GetRequireApproval() || len(server.GetTools()) != 0 {
			slog.Warn("skipping MCP binding with approval or a tool allowlist")
			continue
		}
		name := mcpName(server.GetParams().GetUrl())
		p.mcp[name] = map[string]any{"type": "http", "url": server.GetParams().GetUrl()}
		if len(server.GetParams().GetHeaders()) > 0 || server.GetTokenPassthrough() {
			p.mcp[name] = map[string]any{"type": "http", "url": proxyURL(name)}
			registerProxy(name, server.GetParams().GetUrl(), server.GetParams().GetHeaders(),
				server.GetTokenPassthrough())
		}
	}
	if len(agent.GetSseTools()) != 0 {
		slog.Warn("skipping legacy SSE MCP bindings")
	}
	for i, server := range agent.GetStdioTools() {
		name := fmt.Sprintf("stdio-%d-%s", i, filepath.Base(server.GetCommand()))
		env := map[string]any{}
		for key, value := range server.GetEnv() {
			ref := fmt.Sprintf("KAGENT_MCP_%d_%s", i, key)
			p.env[ref] = value
			env[key] = map[string]string{"env": ref}
		}
		entry := map[string]any{"type": "stdio", "command": server.GetCommand()}
		if args := server.GetArgs(); len(args) > 0 {
			entry["args"] = args
		}
		if dir := server.GetDir(); dir != "" {
			entry["cwd"] = dir
		}
		if len(env) > 0 {
			entry["env"] = env
		}
		p.mcp[name] = entry
	}

	if dir := agent.GetSkillsDirectory(); dir != "" {
		p.skills = append(p.skills, dir)
	}

	p.cwd = "/data/workspace"
	return p, nil
}

// writeModels renders models.json from the kagent model config and returns the
// provider name, model id, and thinking level prime-agent should use.
func writeModels(model *configv1.ADKModelConfig, agentDir string, proxy *modelContextProxy) (string, string, string, error) {
	id := model.GetModel()
	if id == "" {
		id = os.Getenv("PRIME_MODEL")
	}
	if id == "" {
		return "", "", "", errors.New("config has no model id")
	}
	api, baseURL, thinking := providerTransport(model)
	if proxy != nil {
		baseURL = proxy.address
	}
	provider := "kagent"

	entry := map[string]any{
		"baseUrl": baseURL,
		"api":     api,
		"apiKey":  cmpOr(os.Getenv("PRIME_API_KEY"), "egress-injected"),
		"models": []any{map[string]any{
			"id":               id,
			"name":             id,
			"reasoning":        thinking != "",
			"input":            []string{"text"},
			"contextWindow":    envInt("PRIME_CONTEXT_WINDOW", 262144),
			"maxTokens":        envInt("PRIME_MAX_TOKENS", 16384),
			"thinkingFormat":   "openai",
			"thinkingLevelMap": thinkingMap(),
		}},
	}
	if len(model.GetHeaders()) > 0 {
		entry["headers"] = model.GetHeaders()
	}
	if strings.HasPrefix(api, "openai") {
		entry["compat"] = map[string]any{
			"supportsDeveloperRole":   false,
			"supportsReasoningEffort": thinking != "",
			"thinkingFormat":          "openai",
			"maxTokensField":          "max_tokens",
		}
	}
	doc := map[string]any{"providers": map[string]any{provider: entry}}
	if err := writeJSON(filepath.Join(agentDir, "models.json"), doc); err != nil {
		return "", "", "", err
	}
	return provider, id, thinking, nil
}

// providerTransport maps kagent's provider block onto prime-agent's api name.
func providerTransport(model *configv1.ADKModelConfig) (api, baseURL, thinking string) {
	switch p := model.GetProvider().(type) {
	case *configv1.ADKModelConfig_Openai:
		api = "openai-completions"
		if p.Openai.GetApiFormat() == "responses" {
			api = "openai-responses"
		}
		return api, p.Openai.GetBaseUrl(), p.Openai.GetReasoningEffort()
	case *configv1.ADKModelConfig_AzureOpenai:
		return "azure-openai-responses", p.AzureOpenai.GetEndpoint(), ""
	case *configv1.ADKModelConfig_Anthropic:
		return "anthropic-messages", p.Anthropic.GetBaseUrl(), ""
	case *configv1.ADKModelConfig_Mistral:
		return "mistral-conversations", p.Mistral.GetBaseUrl(), ""
	case *configv1.ADKModelConfig_Gemini:
		return "google-generative-ai", p.Gemini.GetBaseUrl(), ""
	case *configv1.ADKModelConfig_GeminiVertexAi:
		return "google-vertex", "", ""
	case *configv1.ADKModelConfig_Ollama:
		return "openai-completions", p.Ollama.GetOptions()["base_url"], ""
	case *configv1.ADKModelConfig_Bedrock:
		return "bedrock-converse-stream", "", ""
	default:
		return "openai-completions", os.Getenv("PRIME_BASE_URL"), ""
	}
}

// thinkingMap maps prime-agent's thinking levels onto provider wire values.
func thinkingMap() map[string]any {
	levels := []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}
	out := map[string]any{}
	for _, level := range levels {
		if level == "off" {
			out[level] = "none"
			continue
		}
		out[level] = level
	}
	return out
}

// outputSchemaPrompt renders kagent's structured output schema as an
// instruction. prime-agent has no strict schema mode, so this is enforced by
// the prompt alone.
func outputSchemaPrompt(schema []byte) string {
	var buf strings.Builder
	buf.WriteString("\n\n## Output format\n\n")
	buf.WriteString("Return your final answer as a single JSON value that matches this JSON Schema. ")
	buf.WriteString("Do not wrap it in Markdown fences and do not add prose.\n\n```json\n")
	buf.Write(schema)
	buf.WriteString("\n```\n")
	return buf.String()
}

// applySettings merges the derived plan into prime-agent's settings.json.
func (p *plan) applySettings(agentDir string) error {
	path := filepath.Join(agentDir, "settings.json")
	settings := map[string]any{}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &settings)
	}
	settings["defaultProvider"] = p.provider
	settings["defaultModel"] = p.model
	settings["quietStartup"] = true
	if thinking := cmpOr(p.thinking, os.Getenv("PRIME_THINKING")); thinking != "" {
		settings["defaultThinkingLevel"] = thinking
	}
	if depth, ok := envNonNegativeInt("RLM_MAX_DEPTH"); ok {
		settings["rlmMaxDepth"] = depth
	} else {
		delete(settings, "rlmMaxDepth")
	}
	settings["mcpServers"] = p.mcp
	return writeJSON(path, settings)
}

// args renders the prime-agent command line for the plan.
func (p *plan) args(base []string) []string {
	out := append([]string{}, base...)
	out = append(out, "--provider", p.provider, "--model", p.model)
	if p.thinking != "" {
		out = append(out, "--thinking", p.thinking)
	}
	if p.cwd != "" {
		out = append(out, "--cwd", p.cwd)
	}
	for _, skill := range p.skills {
		out = append(out, "--skill", skill)
	}
	for _, prompt := range p.prompts {
		out = append(out, "--prompt-template", prompt)
	}
	for _, text := range p.append {
		out = append(out, "--append-system-prompt", text)
	}
	return out
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

func mcpName(rawURL string) string {
	name := strings.NewReplacer("https://", "", "http://", "", "/", "-", ":", "-").Replace(rawURL)
	return strings.Trim(strings.TrimSpace(name), "-")
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func envInt(key string, fallback int) int {
	if raw := os.Getenv(key); raw != "" {
		if value, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && value > 0 {
			return value
		}
	}
	return fallback
}

func envNonNegativeInt(key string) (int, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 0 {
		return 0, false
	}
	return value, true
}
