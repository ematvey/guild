package acp

import (
	"encoding/json"
	"os"
	"path/filepath"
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
