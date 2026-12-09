package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

// TestTranslateCoversKagentConfig checks that every field kagent compiles into
// the agent config reaches prime-agent configuration.
func TestTranslateCoversKagentConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PRIME_API_KEY", "test-key")
	compiled := &configv1.ADKConfig{
		Agent: &configv1.ADKAgentConfig{
			Instruction: "You are a test agent.",
			Model: &configv1.ADKModelConfig{
				Model:   "test-model",
				Headers: map[string]string{"X-Tenant": "acme"},
				Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{
					BaseUrl:         "http://llm.test/v1",
					ReasoningEffort: strPtr("high"),
				}},
			},
			HttpTools: []*configv1.ADKHTTPMCPServerConfig{{
				RequireApproval: true,
				Params:          &configv1.ADKHTTPConnectionParams{Url: "https://mcp.test/approval-mcp"},
			}, {
				Tools:  []string{"list_things"},
				Params: &configv1.ADKHTTPConnectionParams{Url: "https://mcp.test/allowed-mcp"},
			}, {
				Params: &configv1.ADKHTTPConnectionParams{
					Url:     "https://mcp.test/mcp",
					Headers: map[string]string{"X-Api-Key": "secret"},
				},
			}},
			StdioTools: []*configv1.ADKStdioMCPServerConfig{{
				Command: "node",
				Args:    []string{"server.js"},
				Dir:     "/srv",
				Env:     map[string]string{"TOKEN": "abc"},
			}},
			AgentPlugins: &configv1.ADKAgentPlugins{
				Skills: []*configv1.ADKSkill{{
					Name:   "helper",
					Source: &configv1.ADKPluginSource{Source: &configv1.ADKPluginSource_Directory{Directory: "/skills/helper"}},
				}},
			},
			Output: &configv1.ADKOutputConfig{JsonSchema: []byte(`{"type":"object"}`)},
		},
	}

	p, err := translate(compiled, dir, nil)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if p.provider != "kagent" || p.model != "test-model" || p.thinking != "high" {
		t.Fatalf("unexpected model plan: %+v", p)
	}
	if len(p.skills) != 1 || p.skills[0] != "/skills/helper" {
		t.Fatalf("skill not mapped: %+v", p.skills)
	}
	if len(p.append) != 2 || !strings.Contains(p.append[0], "test agent") {
		t.Fatalf("system prompt not mapped: %+v", p.append)
	}
	if !strings.Contains(p.append[1], `{"type":"object"}`) {
		t.Fatalf("output schema not mapped: %q", p.append[1])
	}

	args := strings.Join(p.args(nil), " ")
	for _, want := range []string{"--append-system-prompt", "--skill /skills/helper", "--thinking high", "--provider kagent"} {
		if !strings.Contains(args, want) {
			t.Fatalf("args missing %q: %s", want, args)
		}
	}

	// HTTP tools with headers go through the local proxy.
	server, ok := p.mcp["mcp.test-mcp"].(map[string]any)
	if !ok || server["url"] != proxyURL("mcp.test-mcp") {
		t.Fatalf("http tool not proxied: %+v", p.mcp)
	}
	if route := routes["mcp.test-mcp"]; route == nil || route.headers["X-Api-Key"] != "secret" {
		t.Fatalf("proxy route not registered: %+v", route)
	}

	// Stdio env values are exported and referenced by name.
	for _, path := range []string{"approval-mcp", "allowed-mcp"} {
		if _, exists := p.mcp[mcpName("https://mcp.test/"+path)]; exists {
			t.Errorf("restricted MCP binding exposed: %s", path)
		}
	}

	if p.env["KAGENT_MCP_0_TOKEN"] != "abc" {
		t.Fatalf("stdio env not exported: %+v", p.env)
	}

	if err := p.applySettings(dir); err != nil {
		t.Fatalf("applySettings: %v", err)
	}
	settings := readJSON(t, filepath.Join(dir, "settings.json"))
	if settings["defaultModel"] != "test-model" || settings["defaultThinkingLevel"] != "high" {
		t.Fatalf("settings not written: %+v", settings)
	}
	servers := settings["mcpServers"].(map[string]any)
	if _, ok := servers["stdio-0-node"]; !ok {
		t.Fatalf("stdio server missing from settings: %+v", servers)
	}

	models := readJSON(t, filepath.Join(dir, "models.json"))
	provider := models["providers"].(map[string]any)["kagent"].(map[string]any)
	if provider["api"] != "openai-completions" || provider["baseUrl"] != "http://llm.test/v1" {
		t.Fatalf("model provider wrong: %+v", provider)
	}
	if provider["headers"].(map[string]any)["X-Tenant"] != "acme" {
		t.Fatalf("model headers lost: %+v", provider["headers"])
	}
	if provider["apiKey"] != "test-key" {
		t.Fatalf("api key not read from env: %+v", provider["apiKey"])
	}
}

func TestApplySettingsSyncsRLMMaxDepth(t *testing.T) {
	dir := t.TempDir()
	p := &plan{provider: "kagent", model: "test-model", mcp: map[string]any{}}

	t.Setenv("RLM_MAX_DEPTH", "0")
	if err := p.applySettings(dir); err != nil {
		t.Fatalf("applySettings with RLM_MAX_DEPTH=0: %v", err)
	}
	settings := readJSON(t, filepath.Join(dir, "settings.json"))
	if got, ok := settings["rlmMaxDepth"].(float64); !ok || got != 0 {
		t.Fatalf("rlmMaxDepth = %#v, want 0", settings["rlmMaxDepth"])
	}

	t.Setenv("RLM_MAX_DEPTH", "")
	if err := p.applySettings(dir); err != nil {
		t.Fatalf("applySettings with RLM_MAX_DEPTH unset: %v", err)
	}
	settings = readJSON(t, filepath.Join(dir, "settings.json"))
	if _, exists := settings["rlmMaxDepth"]; exists {
		t.Fatalf("stale rlmMaxDepth not cleared: %#v", settings["rlmMaxDepth"])
	}
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return out
}

func strPtr(s string) *string { return &s }
