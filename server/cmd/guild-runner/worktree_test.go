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
	linkedID := crypto.UUIDv7()
	if err := os.Symlink(root, filepath.Join(filepath.Dir(root), ".guild-"+linkedID)); err == nil {
		if _, err := prepareWorkerCheckout(ctx, root, linkedID, base); err == nil {
			t.Fatal("accepted linked checkout")
		}
	}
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

func TestIsolatedRunnerRejectsRequestDirectory(t *testing.T) {
	sup := NewHarnessSupervisor(t.TempDir())
	_, err := sup.RunStream(context.Background(), RunRequest{Harness: "pi", ChatID: crypto.UUIDv7(), Isolated: true, WorkingDir: t.TempDir(), WorktreeBase: strings.Repeat("a", 40)}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "configured runner repository") {
		t.Fatalf("unexpected result: %v", err)
	}
}

func TestWorkerCheckoutRejectsInvalidInputs(t *testing.T) {
	root := t.TempDir()
	id := crypto.UUIDv7()
	sha := strings.Repeat("a", 40)
	for _, tc := range []struct{ id, base string }{{"../" + id, sha}, {id, "-" + sha[1:]}, {id, "HEAD"}, {id, sha + "0"}} {
		if _, err := prepareWorkerCheckout(context.Background(), root, tc.id, tc.base); err == nil || !strings.Contains(err.Error(), "commit ID") {
			t.Fatalf("invalid input reached Git: %v", err)
		}
	}
}
