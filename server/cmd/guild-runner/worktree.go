package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"guild.dev/server/pkg/crypto"
)

var commitID = regexp.MustCompile("^[a-fA-F0-9]{40}$")

// A chat retains its checkout across turns. Never reset an existing branch or
// discard local edits when a session reconnects.
func prepareWorkerCheckout(ctx context.Context, repo, chat, base string) (string, error) {
	if !crypto.IsUUID(chat) || !commitID.MatchString(base) || repo == "" {
		return "", errors.New("worktree requires a repository, chat UUID and full commit ID")
	}
	git := func(dir string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
		}
		return strings.TrimSpace(string(out)), nil
	}
	root, err := git(repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	branch := "guild/" + chat
	path := filepath.Join(filepath.Dir(root), ".guild-"+chat)
	if info, err := os.Lstat(path); err == nil {
		if !info.IsDir() {
			return "", errors.New("invalid worktree directory")
		}
		common, err := git(repo, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return "", err
		}
		other, err := git(path, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil || other != common {
			return "", errors.New("worktree repository mismatch")
		}
		current, err := git(path, "branch", "--show-current")
		if err != nil || current != branch {
			return "", errors.New("worktree branch mismatch")
		}
		if _, err := git(path, "merge-base", "--is-ancestor", base, "HEAD"); err != nil {
			return "", errors.New("worktree base mismatch")
		}
	} else if os.IsNotExist(err) {
		if _, err := git(repo, "worktree", "add", "-b", branch, path, base); err != nil {
			return "", err
		}
	} else {
		return "", err
	}
	return path, nil
}
