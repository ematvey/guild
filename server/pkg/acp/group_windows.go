package acp

import (
	"os/exec"
	"strconv"
	"syscall"
)

func configureGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true} }

func stopGroup(cmd *exec.Cmd, force bool) {
	args := []string{"/PID", strconv.Itoa(cmd.Process.Pid), "/T"}
	if force {
		args = append(args, "/F")
	}
	kill := exec.Command("taskkill.exe", args...)
	configureGroup(kill)
	if err := kill.Run(); err != nil && force {
		_ = cmd.Process.Kill()
	}
}
