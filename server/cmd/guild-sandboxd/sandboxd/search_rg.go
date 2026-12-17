package sandboxd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"guild.dev/server/pkg/sandboxpb"
)

func (s *Server) searchRipgrep(ctx context.Context, rg, path string, isDir bool, req *sandboxpb.SearchFilesRequest) (*sandboxpb.SearchFilesResponse, error) {
	args := []string{
		"--no-config", "--line-number", "--no-heading", "--color=never", "--with-filename", "--null",
		"--glob", "!.git/**", "--glob", "!node_modules/**",
	}
	glob := strings.TrimSpace(req.GetIncludeGlob())
	if glob != "" {
		args = append(args, "--glob", glob)
	}
	var file *os.File
	var err error
	target := "."
	if isDir {
		dir, openErr := s.workspace.OpenRoot(path)
		if openErr != nil {
			return nil, fileError(openErr)
		}
		defer dir.Close()
		file, err = dir.Open(".")
	} else {
		display := filepath.Base(path)
		if glob != "" && !matchesSimpleGlob(glob, display, display) {
			return &sandboxpb.SearchFilesResponse{}, nil
		}
		file, err = openRegular(s.workspace, path, os.O_RDONLY, 0)
		args = append(args, "--label", display)
		target = "-"
	}
	if err != nil {
		return nil, fileError(err)
	}
	defer file.Close()

	cmd := exec.CommandContext(ctx, rg, append(args, "--", req.GetPattern(), target)...)
	if isDir {
		// Search relative to the open directory. Ripgrep skips symlink entries.
		cmd.Dir = fmt.Sprintf("/proc/self/fd/%d", file.Fd())
	} else {
		cmd.Stdin = file
	}
	cmd.WaitDelay = 2 * time.Second
	stdout := &commandOutput{remaining: 2 * maxSandboxOutputBytes}
	stderr := &commandOutput{remaining: 8 << 10}
	cmd.Stdout = stdout.writer(&stdout.stdout)
	cmd.Stderr = stderr.writer(&stderr.stderr)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fileError(ctx.Err())
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return &sandboxpb.SearchFilesResponse{}, nil
		}
		if message := strings.TrimSpace(stderr.stderr.String()); message != "" {
			err = errors.New(strings.ToValidUTF8(message, ""))
		}
		return nil, fileError(err)
	}

	limit := bounded(req.GetLimit(), 100, 500)
	response := &sandboxpb.SearchFilesResponse{Truncated: stdout.truncated}
	totalBytes := 0
	for raw := stdout.stdout.String(); raw != ""; {
		filename, rest, ok := strings.Cut(raw, "\x00")
		if !ok {
			break
		}
		entry, next, ok := strings.Cut(rest, "\n")
		if !ok && stdout.truncated {
			break
		}
		raw = next
		number, line, ok := strings.Cut(entry, ":")
		if !ok {
			continue
		}
		lineNumber, err := strconv.ParseInt(number, 10, 64)
		if err != nil {
			continue
		}
		filename = strings.TrimPrefix(filename, "./")
		line = strings.TrimSuffix(line, "\r")
		short := truncateRunes(line, 500)
		size := len(filename) + len(short)
		if len(response.Matches) >= limit || totalBytes+size > maxSandboxOutputBytes {
			response.Truncated = true
			break
		}
		totalBytes += size + 1
		response.Truncated = response.Truncated || len(short) < len(line)
		response.Matches = append(response.Matches, &sandboxpb.SearchMatch{
			Path: strings.ToValidUTF8(filename, ""), LineNumber: lineNumber, Line: strings.ToValidUTF8(short, ""),
		})
	}
	return response, nil
}
