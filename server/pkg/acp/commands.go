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
			return CommandSpec{Binary: bin, Env: enrichedPathEnv(bin)}, nil
		}
		npx := findBinary("npx")
		if npx == "" {
			return CommandSpec{}, fmt.Errorf("pi-acp adapter not found (install pi-acp or npx)")
		}
		return CommandSpec{Binary: npx, Args: []string{"-y", "pi-acp"}, Env: enrichedPathEnv(npx)}, nil

	default:
		return CommandSpec{}, fmt.Errorf("unsupported ACP harness %q", harness)
	}
}

func extraBinDirs() []string {
	home, _ := os.UserHomeDir()
	dirs := []string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".pi", "agent", "bin"),
		filepath.Join(home, ".npm-global", "bin"),
		filepath.Join(home, ".bun", "bin"),
		filepath.Join(home, ".cargo", "bin"),
	}
	if matches, err := filepath.Glob(filepath.Join(home, ".nvm", "versions", "node", "*", "bin")); err == nil {
		// Prefer newest nvm version first.
		for i := len(matches) - 1; i >= 0; i-- {
			dirs = append(dirs, matches[i])
		}
	}
	dirs = append(dirs, "/usr/local/bin")
	return dirs
}

func enrichedPathEnv(bin string) []string {
	dirs := extraBinDirs()
	if bin != "" {
		dirs = append([]string{filepath.Dir(bin)}, dirs...)
	}
	cur := os.Getenv("PATH")
	if cur != "" {
		dirs = append(dirs, cur)
	}
	return []string{"PATH=" + strings.Join(dirs, ":")}
}

func findBinary(name string) string {
	if p, err := exec.LookPath(name); err == nil && p != "" {
		return p
	}
	for _, dir := range extraBinDirs() {
		c := filepath.Join(dir, name)
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return ""
}
