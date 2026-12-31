package acp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBatchShim(t *testing.T) {
	shim := filepath.Join(t.TempDir(), "adapter test.cmd")
	if err := os.WriteFile(shim, []byte("@echo %~1 %~2\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd, err := agentCommand(CommandSpec{Binary: shim, Args: []string{"-y", "@example/adapter"}})
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "-y @example/adapter" {
		t.Fatalf("shim: %q %v", out, err)
	}
	if _, err := agentCommand(CommandSpec{Binary: shim, Args: []string{"%PATH%"}}); err == nil {
		t.Fatal("accepted expansion")
	}
}
