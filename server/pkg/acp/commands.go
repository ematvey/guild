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
		env := []string{"CLAUDE_CODE_DISABLE_SUBAGENTS=1"}
		if bin := findBinary("claude-agent-acp"); bin != "" {
			return CommandSpec{Binary: bin, Env: env}, nil
		}
		npx := findBinary("npx")
		if npx == "" {
			return CommandSpec{}, fmt.Errorf("claude ACP adapter not found (install @agentclientprotocol/claude-agent-acp or npx)")
		}
		return CommandSpec{Binary: npx, Args: []string{"-y", "@agentclientprotocol/claude-agent-acp"}, Env: env}, nil

	case "codex":
		codexFlags := []string{"-c", "features.multi_agent=false", "-c", "features.multi_agent_v2=false"}
		if bin := findBinary("codex-acp"); bin != "" {
			return CommandSpec{Binary: bin, Args: codexFlags}, nil
		}
		npx := findBinary("npx")
		if npx == "" {
			return CommandSpec{}, fmt.Errorf("codex ACP adapter not found (install @agentclientprotocol/codex-acp or npx)")
		}
		return CommandSpec{Binary: npx, Args: append([]string{"-y", "@agentclientprotocol/codex-acp"}, codexFlags...)}, nil

	case "agy", "antigravity":
		bin := findBinary("agy")
		if bin == "" {
			return CommandSpec{}, fmt.Errorf("agy binary not found on PATH")
		}
		args := append([]string{"acp"}, AgyProfileFlags("")...)
		return CommandSpec{Binary: bin, Args: args, Env: []string{"AGY_DISABLE_SUBAGENTS=1"}}, nil

	case "gemini":
		bin := findBinary("gemini")
		if bin == "" {
			return CommandSpec{}, fmt.Errorf("gemini binary not found on PATH")
		}
		return CommandSpec{Binary: bin, Args: []string{"--acp"}, Env: []string{"GEMINI_DISABLE_SUBAGENTS=1"}}, nil

	case "pi":
		if bin := findBinary("pi-acp"); bin != "" {
			return CommandSpec{Binary: bin, Env: append(enrichedPathEnv(bin), "PI_DISABLE_SUBAGENTS=1")}, nil
		}
		npx := findBinary("npx")
		if npx == "" {
			return CommandSpec{}, fmt.Errorf("pi-acp adapter not found (install pi-acp or npx)")
		}
		return CommandSpec{Binary: npx, Args: []string{"-y", "pi-acp"}, Env: append(enrichedPathEnv(npx), "PI_DISABLE_SUBAGENTS=1")}, nil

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
	return []string{"PATH=" + strings.Join(dirs, string(os.PathListSeparator))}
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

// AgyProfileFlags returns extra --gemini-dir / --app-data-dir flags for `agy acp`
// when the default ~/.gemini/antigravity-cli profile has no OAuth token file but a
// signed-in T3 Antigravity provider profile exists under
// ~/.t3/userdata/providers/antigravity/<hash>/antigravity-acp/antigravity-oauth-token.
func AgyProfileFlags(home string) []string {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return nil
	}
	defaultToken := filepath.Join(home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
	if info, err := os.Stat(defaultToken); err == nil && !info.IsDir() && info.Size() > 0 {
		return nil
	}
	pattern := filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "*", "antigravity-acp", "antigravity-oauth-token")
	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		return nil
	}
	var bestPath string
	var bestMod int64
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil || info.IsDir() || info.Size() == 0 {
			continue
		}
		mt := info.ModTime().UnixNano()
		if bestPath == "" || mt > bestMod {
			bestPath = m
			bestMod = mt
		}
	}
	if bestPath == "" {
		return nil
	}
	acpDir := filepath.Dir(bestPath)
	geminiDir := filepath.Dir(acpDir)
	return []string{"--gemini-dir", geminiDir, "--app-data-dir", filepath.Base(acpDir)}
}
