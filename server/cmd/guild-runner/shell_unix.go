//go:build !windows

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"syscall"
)

func shellCommand(ctx context.Context, dir, command string) (*exec.Cmd, func(), error) {
	// Keep the approved script out of process listings. A dedicated script
	// descriptor leaves stdin at EOF even for commands that read from stdin.
	script, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.CommandContext(ctx, "/bin/bash", "-l", "/dev/fd/3")
	cmd.ExtraFiles = []*os.File{script}
	go func() { defer writer.Close(); _, _ = io.WriteString(writer, command) }()
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return cmd, func() { _ = script.Close() }, nil
}
