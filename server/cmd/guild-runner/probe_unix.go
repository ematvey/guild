//go:build !windows

package main

import (
	"errors"
	"guild.dev/server/pkg/machines"
	"strings"
	"syscall"
)

func processAlive(pid int) bool {
	if pid <= 0 {
		return true
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func probeDisks(mounts []string) []machines.DiskTelemetry {
	var disks []machines.DiskTelemetry
	for _, mount := range mounts {
		mount = strings.TrimSpace(mount)
		if mount == "" {
			continue
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(mount, &st); err != nil {
			continue
		}
		disks = append(disks, machines.DiskTelemetry{
			Mount:      mount,
			FreeBytes:  int64(st.Bavail) * int64(st.Bsize),
			TotalBytes: int64(st.Blocks) * int64(st.Bsize),
		})
	}
	return disks
}
