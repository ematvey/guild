package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"guild.dev/server/pkg/crypto"
)

func TestWorkerCheckout(t *testing.T) {
	root := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatal(string(out), err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init")
	git("-c", "user.name=alice", "-c", "user.email=alice@example.test", "commit", "--allow-empty", "-m", "base")
	base := git("rev-parse", "HEAD")
	ctx := context.Background()
	id := crypto.UUIDv7()
	path, err := prepareWorkerCheckout(ctx, root, id, base)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "draft"), []byte("draft"), 0600); err != nil {
		t.Fatal(err)
	}
	again, err := prepareWorkerCheckout(ctx, root, id, base)
	if err != nil || again != path {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(again, "draft")); err != nil {
		t.Fatal(err)
	}
	if git("status", "--porcelain") != "" {
		t.Fatal("shared checkout modified")
	}
	if _, err := prepareWorkerCheckout(ctx, root, id, "HEAD"); err == nil {
		t.Fatal("accepted mutable base")
	}
}
