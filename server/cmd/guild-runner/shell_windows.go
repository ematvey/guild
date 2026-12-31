package main

import (
	"context"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

func shellCommand(ctx context.Context, dir, command string) (*exec.Cmd, func(), error) {
	var cmd *exec.Cmd
	if distro, inner, ok := wslPath(dir); ok {
		args := []string{"--distribution", distro, "--cd", inner, "--exec"}
		// A terminated wsl.exe client need not terminate its Linux process.
		if deadline, ok := ctx.Deadline(); ok {
			args = append(args, "timeout", "--kill-after=1s", strconv.FormatFloat(max(0.001, time.Until(deadline).Seconds()), 'f', 3, 64)+"s")
		}
		cmd = exec.CommandContext(ctx, "wsl.exe", append(args, "bash", "-lc", command)...)
	} else {
		cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", command)
		cmd.Dir = dir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Cancel = func() error {
		kill := exec.Command("taskkill.exe", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F")
		kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err := kill.Run(); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	return cmd, func() {}, nil
}

func runShellCommand(cmd *exec.Cmd) error { return cmd.Run() }
