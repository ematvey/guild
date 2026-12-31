package acp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFindBinaryAndEnrichedPathIncludesNvmAndPi(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())

	piBinDir := filepath.Join(home, ".pi", "agent", "bin")
	nvmV22Dir := filepath.Join(home, ".nvm", "versions", "node", "v22.24.0", "bin")
	if err := os.MkdirAll(piBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nvmV22Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeNpx := filepath.Join(nvmV22Dir, "npx")
	if err := os.WriteFile(fakeNpx, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fakePi := filepath.Join(piBinDir, "pi")
	if err := os.WriteFile(fakePi, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	gotNpx := findBinary("npx")
	if gotNpx != fakeNpx {
		t.Fatalf("expected findBinary(npx) = %q, got %q", fakeNpx, gotNpx)
	}
	gotPi := findBinary("pi")
	if gotPi != fakePi {
		t.Fatalf("expected findBinary(pi) = %q, got %q", fakePi, gotPi)
	}

	spec, err := ResolveAgentCommand("pi")
	if err != nil {
		t.Fatalf("ResolveAgentCommand(pi): %v", err)
	}
	if spec.Binary != fakeNpx {
		t.Fatalf("expected spec.Binary = %q, got %q", fakeNpx, spec.Binary)
	}
	joinedEnv := strings.Join(spec.Env, "\n")
	if !strings.Contains(joinedEnv, piBinDir) || !strings.Contains(joinedEnv, nvmV22Dir) {
		t.Fatalf("expected enriched PATH to contain %q and %q, got %q", piBinDir, nvmV22Dir, joinedEnv)
	}
}

func TestExtractToolOutputHandlesNestedAndRawShapes(t *testing.T) {
	// Nested ACP content block (e.g. pi-acp tool_call_update)
	nested := json.RawMessage(`[{"type":"content","content":{"type":"text","text":"Ran 8 tests in 0.000s\nOK"}}]`)
	if got := extractToolOutput(nested, nil); !strings.Contains(got, "Ran 8 tests") {
		t.Fatalf("expected nested content text, got %q", got)
	}

	// Plain text array
	plain := json.RawMessage(`[{"type":"text","text":"line 1"},{"type":"text","text":"line 2"}]`)
	if got := extractToolOutput(plain, nil); got != "line 1\nline 2" {
		t.Fatalf("expected joined text blocks, got %q", got)
	}

	// Raw JSON object output fallback
	rawObj := json.RawMessage(`{"exitCode":0,"stdout":"ok"}`)
	if got := extractToolOutput(nil, rawObj); !strings.Contains(got, `"stdout":"ok"`) {
		t.Fatalf("expected rawOutput JSON fallback, got %q", got)
	}
}

func TestAgyProfileFlagsFallbackToT3Profile(t *testing.T) {
	home := t.TempDir()

	// No tokens anywhere -> nil
	if got := AgyProfileFlags(home); len(got) != 0 {
		t.Fatalf("expected no flags when no token exists, got %v", got)
	}

	// T3 profile token -> returns --gemini-dir and --app-data-dir
	t3GeminiDir := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "abc123")
	t3AcpDir := filepath.Join(t3GeminiDir, "antigravity-acp")
	if err := os.MkdirAll(t3AcpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(t3AcpDir, "antigravity-oauth-token"), []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := AgyProfileFlags(home)
	if len(got) != 4 || got[0] != "--gemini-dir" || got[1] != t3GeminiDir || got[2] != "--app-data-dir" || got[3] != "antigravity-acp" {
		t.Fatalf("unexpected T3 AgyProfileFlags: %v", got)
	}

	// Default ~/.gemini/antigravity-cli token takes precedence -> nil
	defaultDir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(defaultDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultDir, "antigravity-oauth-token"), []byte("default-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := AgyProfileFlags(home); len(got) != 0 {
		t.Fatalf("expected nil when default token exists, got %v", got)
	}
}

func TestResolveAgentCommandDisablesNativeSubagents(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", binDir)

	writeFakeBin := func(name string) string {
		p := filepath.Join(binDir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}

	writeFakeBin("codex-acp")
	writeFakeBin("claude-agent-acp")
	writeFakeBin("pi-acp")
	writeFakeBin("agy")
	writeFakeBin("gemini")
	writeFakeBin("npx")

	// Codex direct binary: -c features.multi_agent=false -c features.multi_agent_v2=false
	codexSpec, err := ResolveAgentCommand("codex")
	if err != nil {
		t.Fatalf("ResolveAgentCommand(codex): %v", err)
	}
	wantCodexArgs := []string{"-c", "features.multi_agent=false", "-c", "features.multi_agent_v2=false"}
	if !slices.Equal(codexSpec.Args, wantCodexArgs) {
		t.Fatalf("codex args = %v, want %v", codexSpec.Args, wantCodexArgs)
	}

	// Claude: CLAUDE_CODE_DISABLE_SUBAGENTS=1
	claudeSpec, err := ResolveAgentCommand("claude")
	if err != nil {
		t.Fatalf("ResolveAgentCommand(claude): %v", err)
	}
	if !slices.Contains(claudeSpec.Env, "CLAUDE_CODE_DISABLE_SUBAGENTS=1") {
		t.Fatalf("claude env missing CLAUDE_CODE_DISABLE_SUBAGENTS=1: %v", claudeSpec.Env)
	}

	// Pi: PI_DISABLE_SUBAGENTS=1 alongside enriched PATH
	piSpec, err := ResolveAgentCommand("pi")
	if err != nil {
		t.Fatalf("ResolveAgentCommand(pi): %v", err)
	}
	if !slices.Contains(piSpec.Env, "PI_DISABLE_SUBAGENTS=1") {
		t.Fatalf("pi env missing PI_DISABLE_SUBAGENTS=1: %v", piSpec.Env)
	}
	if !strings.Contains(strings.Join(piSpec.Env, "\n"), "PATH=") {
		t.Fatalf("pi env missing enriched PATH: %v", piSpec.Env)
	}

	// Agy / Antigravity: AGY_DISABLE_SUBAGENTS=1
	agySpec, err := ResolveAgentCommand("agy")
	if err != nil {
		t.Fatalf("ResolveAgentCommand(agy): %v", err)
	}
	if !slices.Contains(agySpec.Env, "AGY_DISABLE_SUBAGENTS=1") {
		t.Fatalf("agy env missing AGY_DISABLE_SUBAGENTS=1: %v", agySpec.Env)
	}

	// Gemini: GEMINI_DISABLE_SUBAGENTS=1
	geminiSpec, err := ResolveAgentCommand("gemini")
	if err != nil {
		t.Fatalf("ResolveAgentCommand(gemini): %v", err)
	}
	if !slices.Contains(geminiSpec.Env, "GEMINI_DISABLE_SUBAGENTS=1") {
		t.Fatalf("gemini env missing GEMINI_DISABLE_SUBAGENTS=1: %v", geminiSpec.Env)
	}

	// Codex npx fallback also includes multi_agent disable flags.
	if err := os.Remove(filepath.Join(binDir, "codex-acp")); err != nil {
		t.Fatal(err)
	}
	codexNpxSpec, err := ResolveAgentCommand("codex")
	if err != nil {
		t.Fatalf("ResolveAgentCommand(codex npx): %v", err)
	}
	wantNpxArgs := []string{"-y", "@agentclientprotocol/codex-acp", "-c", "features.multi_agent=false", "-c", "features.multi_agent_v2=false"}
	if !slices.Equal(codexNpxSpec.Args, wantNpxArgs) {
		t.Fatalf("codex npx args = %v, want %v", codexNpxSpec.Args, wantNpxArgs)
	}
}

func TestIsNativeSubagentTool(t *testing.T) {
	blocked := []string{
		"invoke_subagent",
		"define_subagent",
		"spawn_agent",
		"run_workflow",
		"swarm",
		"Agent",
		"Task",
		"Agent: explore codebase",
		"Task(run tests)",
		"default_api:invoke_subagent",
		"  SWARM  ",
	}
	for _, name := range blocked {
		if !IsNativeSubagentTool(name) {
			t.Errorf("IsNativeSubagentTool(%q) = false, want true", name)
		}
	}

	allowed := []string{
		"",
		"read_file",
		"shell_exec",
		"guild-tools:task_swarm_spawn_worker",
		"guild-tools:Agent",
		"guild-tools:Task",
		"channel_task_create",
		"channel_task_update",
		"task_swarm_spawn_worker",
		"task_swarm_roster",
		"task_swarm_post",
		"task_swarm_read",
		"task_swarm_set_status",
	}
	for _, name := range allowed {
		if IsNativeSubagentTool(name) {
			t.Errorf("IsNativeSubagentTool(%q) = true, want false", name)
		}
	}
}

func TestACPPermissionAutomaticallyDeniesNativeSubagentTool(t *testing.T) {
	mgr := NewSessionManager(fakeCommandFactory(t))
	defer mgr.CloseAll()

	handlerCalled := false
	res, err := mgr.Run(t.Context(), RunOptions{
		ChatID:  "chat-subagent-deny",
		Harness: "claude",
		Prompt:  "NEED_SUBAGENT_PERM",
	}, nil, func(_ context.Context, _ PermissionRequest) (PermissionDecision, error) {
		handlerCalled = true
		return PermissionDecision{Approved: true}, nil
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if handlerCalled {
		t.Fatalf("expected native subagent tool to be rejected before calling onPermission handler")
	}
	if res.Text != "permission-denied" {
		t.Fatalf("expected permission-denied for native subagent tool, got %q", res.Text)
	}
}
