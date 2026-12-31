package acp

import (
	"errors"
	"golang.org/x/sys/windows"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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

// Batch shims require cmd.exe's quoting rules instead of CreateProcess argv quoting.
func agentCommand(spec CommandSpec) (*exec.Cmd, error) {
	cmd := exec.Command(spec.Binary, spec.Args...)
	configureGroup(cmd)
	switch strings.ToLower(filepath.Ext(cmd.Path)) {
	case ".cmd", ".bat":
		if cmd.Err != nil {
			return nil, cmd.Err
		}
		system, err := windows.GetSystemDirectory()
		if err != nil {
			return nil, err
		}
		parts := append([]string{cmd.Path}, spec.Args...)
		for i, part := range parts {
			if strings.ContainsAny(part, "\"%\r\n\x00") {
				return nil, errors.New("unsupported batch shim argument")
			}
			parts[i] = `"` + part + `"`
		}
		cmd = exec.Command(filepath.Join(system, "cmd.exe"))
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CmdLine: `cmd.exe /d /v:off /s /c "` + strings.Join(parts, " ") + `"`}
	}
	return cmd, nil
}
