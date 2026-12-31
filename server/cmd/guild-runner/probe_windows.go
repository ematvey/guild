package main

import (
	"golang.org/x/sys/windows"
	"guild.dev/server/pkg/machines"
)

func processAlive(pid int) bool {
	if pid <= 0 {
		return true
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return err == windows.ERROR_ACCESS_DENIED
	}
	defer windows.CloseHandle(h)
	var status uint32
	return windows.GetExitCodeProcess(h, &status) == nil && status == 259
}

func probeDisks(mounts []string) []machines.DiskTelemetry {
	var result []machines.DiskTelemetry
	for _, mount := range mounts {
		p, err := windows.UTF16PtrFromString(mount)
		if err != nil {
			continue
		}
		var avail, total, free uint64
		if windows.GetDiskFreeSpaceEx(p, &avail, &total, &free) == nil {
			result = append(result, machines.DiskTelemetry{Mount: mount, FreeBytes: int64(avail), TotalBytes: int64(total)})
		}
	}
	return result
}
