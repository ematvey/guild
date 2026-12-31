package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"guild.dev/server/pkg/connectorrelease"
)

type launcherInfo struct {
	Version string `json:"version"`
	Key     string `json:"public_key"`
}

func shouldReplaceLauncher(current, next launcherInfo, pin string) bool {
	// A desktop reinstall cannot silently switch trust roots or override a
	// pinned worker. Only a trusted local install can bootstrap a missing key.
	if current.Key != "" && current.Key != next.Key {
		return false
	}
	installed, candidate := connectorrelease.Sequence(current.Version), connectorrelease.Sequence(next.Version)
	if candidate < installed || (pin != "" && candidate > connectorrelease.Sequence(pin)) {
		return false
	}
	return candidate > installed || (current.Key == "" && next.Key != "")
}

// A trusted desktop bundle or standalone installer can refresh its installed
// launcher. Keep the running process and its worker alive until service restart.
func ensureLauncher(s service) (bool, error) {
	path, err := os.Executable()
	if err != nil {
		return false, err
	}
	_, err = os.Stat(s.exe)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if exists {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		raw, err := exec.CommandContext(ctx, s.exe, "--launcher-info").Output()
		if err != nil {
			return false, fmt.Errorf("inspect installed launcher: %w", err)
		}
		var current launcherInfo
		if err = json.Unmarshal(raw, &current); err != nil {
			return false, err
		}
		pin, err := os.ReadFile(filepath.Join(s.dir, "updates", "pin"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if !shouldReplaceLauncher(current, launcherInfo{connectorVersion, connectorPublicKey}, string(pin)) {
			return false, nil
		}
	}
	src, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer src.Close()
	if runtime.GOOS != "windows" || !exists {
		err = writePrivate(s.exe, src, 0700)
		return err == nil, err
	}
	// Windows allows a running image to be renamed but not overwritten.
	staged := s.exe + ".next"
	if err = writePrivate(staged, src, 0700); err != nil {
		return false, err
	}
	defer os.Remove(staged)
	old := s.exe + ".previous"
	if err = os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if err = os.Rename(s.exe, old); err != nil {
		return false, err
	}
	if err = os.Rename(staged, s.exe); err != nil {
		return false, errors.Join(err, os.Rename(old, s.exe))
	}
	_ = os.Remove(old)
	return true, nil
}
