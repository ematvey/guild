package acp

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// CommandSpec describes how to launch an ACP agent subprocess.
type CommandSpec struct {
	Binary string
	Args   []string
	Env    []string
}

// ResolveAgentCommand maps a Guild external harness name ("claude", "codex",
// "agy", "gemini", "pi") to its ACP stdio command.
func ResolveAgentCommand(harness string) (CommandSpec, error) {
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "claude":
		if bin := findBinary("claude-agent-acp"); bin != "" {
			return CommandSpec{Binary: bin}, nil
		}
		npx := findBinary("npx")
		if npx == "" {
			return CommandSpec{}, fmt.Errorf("claude ACP adapter not found (install @agentclientprotocol/claude-agent-acp or npx)")
		}
		return CommandSpec{Binary: npx, Args: []string{"-y", "@agentclientprotocol/claude-agent-acp"}}, nil

	case "codex":
		if bin := findBinary("codex-acp"); bin != "" {
			return CommandSpec{Binary: bin}, nil
		}
		npx := findBinary("npx")
		if npx == "" {
			return CommandSpec{}, fmt.Errorf("codex ACP adapter not found (install @agentclientprotocol/codex-acp or npx)")
		}
		return CommandSpec{Binary: npx, Args: []string{"-y", "@agentclientprotocol/codex-acp"}}, nil

	case "agy", "antigravity":
		bin := findBinary("agy")
		if bin == "" {
			return CommandSpec{}, fmt.Errorf("agy binary not found on PATH")
		}
		return CommandSpec{Binary: bin, Args: []string{"acp", "--process-per-session"}}, nil

	case "gemini":
		bin := findBinary("gemini")
		if bin == "" {
			return CommandSpec{}, fmt.Errorf("gemini binary not found on PATH")
		}
		return CommandSpec{Binary: bin, Args: []string{"--acp"}}, nil

	case "pi":
		if bin := findBinary("pi-acp"); bin != "" {
			return CommandSpec{Binary: bin}, nil
		}
		npx := findBinary("npx")
		if npx == "" {
			return CommandSpec{}, fmt.Errorf("pi-acp adapter not found (install pi-acp or npx)")
		}
		return CommandSpec{Binary: npx, Args: []string{"-y", "pi-acp"}}, nil

	default:
		return CommandSpec{}, fmt.Errorf("unsupported ACP harness %q", harness)
	}
}

func findBinary(name string) string {
	if p, err := exec.LookPath(name); err == nil && p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, ".local", "bin", name),
		filepath.Join(home, ".npm-global", "bin", name),
		filepath.Join(home, ".bun", "bin", name),
		filepath.Join(home, ".cargo", "bin", name),
		filepath.Join("/usr/local/bin", name),
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}
