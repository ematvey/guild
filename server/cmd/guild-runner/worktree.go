package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// A chat retains its checkout across turns. Never reset an existing branch or
// discard local edits when a session reconnects.
func prepareWorkerCheckout(ctx context.Context, repo, chat, base string) (string, error) {
	id, err := uuid.Parse(chat)
	var commit [20]byte
	if err != nil || len(chat) != 36 || len(base) != 2*len(commit) || repo == "" {
		return "", errors.New("worktree requires a repository, chat UUID and full commit ID")
	}
	if _, err := hex.Decode(commit[:], []byte(base)); err != nil {
		return "", errors.New("invalid commit ID")
	}
	sha := hex.EncodeToString(commit[:])
	git := func(dir string, cmd *exec.Cmd) (string, error) {
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return "", fmt.Errorf("git %s: %w: %s", cmd.Args[1], err, strings.TrimSpace(string(exit.Stderr)))
			}
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	}
	root, err := git(repo, exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel"))
	if err != nil {
		return "", err
	}
	branch := "guild/" + id.String()
	path := filepath.Join(filepath.Dir(root), ".guild-"+id.String())
	parent, err := os.OpenRoot(filepath.Dir(root))
	if err != nil {
		return "", err
	}
	defer parent.Close()
	if info, err := parent.Lstat(filepath.Base(path)); err == nil {
		if !info.IsDir() {
			return "", errors.New("invalid worktree directory")
		}
		common, err := git(repo, exec.CommandContext(ctx, "git", "rev-parse", "--path-format=absolute", "--git-common-dir"))
		if err != nil {
			return "", err
		}
		other, err := git(path, exec.CommandContext(ctx, "git", "rev-parse", "--path-format=absolute", "--git-common-dir"))
		if err != nil || other != common {
			return "", errors.New("worktree repository mismatch")
		}
		current, err := git(path, exec.CommandContext(ctx, "git", "branch", "--show-current"))
		if err != nil || current != branch {
			return "", errors.New("worktree branch mismatch")
		}
		if _, err := git(path, exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", sha, "HEAD")); err != nil {
			return "", errors.New("worktree base mismatch")
		}
	} else if os.IsNotExist(err) {
		if _, err := git(repo, exec.CommandContext(ctx, "git", "worktree", "add", "-b", branch, path, sha)); err != nil {
			return "", err
		}
	} else {
		return "", err
	}
	return path, nil
}
