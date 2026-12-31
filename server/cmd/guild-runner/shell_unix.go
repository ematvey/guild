//go:build !windows

package main

import (
	"context"
	"errors"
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
	return cmd, func() { _ = script.Close() }, nil
}

// Wait reaps Bash and stops CommandContext's process-group cancellation.
// Drain first so descendants holding the pipes remain cancellable even after
// Bash exits. Close the readers on cancellation in case a writer left the group.
func runShellCommand(cmd *exec.Cmd) error {
	stdout, stderr := cmd.Stdout, cmd.Stderr
	cmd.Stdout, cmd.Stderr = nil, nil
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer out.Close()
	errs, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	defer errs.Close()
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = out.Close()
		_ = errs.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	var outErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, outErr = io.Copy(stdout, out)
	}()
	_, err = io.Copy(stderr, errs)
	<-done
	if waitErr := cmd.Wait(); waitErr != nil {
		return waitErr
	}
	return errors.Join(outErr, err)
}
