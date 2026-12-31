package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"guild.dev/server/pkg/connectorrelease"
)

var workerDir, workerConfig string
var trialVersion string
var firstConnection sync.Once
var connected = make(chan struct{})

// The service entrypoint stays in place, including on Windows. It runs one
// worker at a time and verifies every selected release again before execution.
func handleUpdateCommand() bool {
	if len(os.Args) == 2 && os.Args[1] == "--launcher-info" {
		_ = json.NewEncoder(os.Stdout).Encode(launcherInfo{connectorVersion, connectorPublicKey})
		return true
	}
	if len(os.Args) != 4 || os.Args[1] != "run" || os.Args[2] != "--config" {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		slog.Error("locate connector", "err", err)
		os.Exit(1)
	}
	dir := filepath.Dir(exe)
	worker := os.Getenv("GUILD_RUNNER_WORKER_DIR") != ""
	if worker && filepath.Base(dir) == "updates" {
		dir = filepath.Dir(dir)
	}
	workerConfig = filepath.Join(dir, "config.json")
	if filepath.Clean(os.Args[3]) != workerConfig {
		slog.Error("configuration must belong to the installed connector")
		os.Exit(1)
	}
	if worker {
		workerDir = filepath.Join(dir, "updates")
	}
	trialVersion = os.Getenv("GUILD_RUNNER_TRIAL")
	os.Unsetenv("GUILD_RUNNER_WORKER_DIR")
	os.Unsetenv("GUILD_RUNNER_TRIAL")
	if key := os.Getenv("GUILD_RUNNER_PUBLIC_KEY"); connectorPublicKey == "" {
		connectorPublicKey = key
	}
	if workerDir != "" {
		if trialVersion != "" && trialVersion != connectorVersion {
			slog.Error("release version mismatch")
			os.Exit(1)
		}
		return false
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	err = runLauncher(ctx, exe, workerConfig)
	if err != nil {
		slog.Error("connector launcher", "err", err)
		os.Exit(1)
	}
	return true
}

// Commit only after successful authenticated socket admission. The deadline
// and the worker compete to rename the same pending file, so a rolled-back
// worker cannot accept work.
func connectorHealthy() {
	firstConnection.Do(func() {
		if trialVersion != "" {
			if err := os.Rename(filepath.Join(workerDir, "pending"), filepath.Join(workerDir, "active")); err != nil {
				slog.Error("activate connector", "err", err)
				os.Exit(1)
			}
			_ = os.Remove(filepath.Join(workerDir, "failed"))
		}
		close(connected)
	})
}

func releaseBinary(dir string, m connectorrelease.Manifest) string {
	name := "runner-" + m.Version
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name)
}

func readRelease(dir, slot string) (connectorrelease.Manifest, error) {
	var m connectorrelease.Manifest
	raw, err := os.ReadFile(filepath.Join(dir, slot))
	if err != nil {
		return m, err
	}
	if err = json.Unmarshal(raw, &m); err != nil {
		return m, err
	}
	if err = m.Verify(connectorPlatform, connectorPublicKey); err != nil {
		return m, err
	}
	f, err := os.Open(releaseBinary(dir, m))
	if err != nil {
		return m, fmt.Errorf("open release: %v", err)
	}
	defer f.Close()
	return m, m.Copy(io.Discard, f)
}

func rollback(dir, version string) bool {
	if os.Rename(filepath.Join(dir, "pending"), filepath.Join(dir, "rejected")) != nil {
		return false
	}
	_ = atomicWrite(filepath.Join(dir, "failed"), []byte(version))
	slog.Warn("rolled back unhealthy connector", "version", version)
	return true
}

func runLauncher(ctx context.Context, exe, config string) error {
	dir := filepath.Join(filepath.Dir(config), "updates")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	for ctx.Err() == nil {
		if _, err := os.Stat(config); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		binary, current := exe, connectorVersion
		if active, err := readRelease(dir, "active"); err == nil {
			if connectorrelease.Sequence(active.Version) > connectorrelease.Sequence(current) {
				binary, current = releaseBinary(dir, active), active.Version
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("active connector: %w", err)
		}
		trial := ""
		if pending, err := readRelease(dir, "pending"); err == nil && connectorrelease.Sequence(pending.Version) > connectorrelease.Sequence(current) {
			binary, trial = releaseBinary(dir, pending), pending.Version
		} else if !errors.Is(err, os.ErrNotExist) {
			if !rollback(dir, pending.Version) {
				return errors.New("reject pending release failed")
			}
		}
		cmd := exec.Command(binary, "run", "--config", config)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Env = append(os.Environ(), "GUILD_RUNNER_WORKER_DIR="+dir, "GUILD_RUNNER_TRIAL="+trial, "GUILD_RUNNER_PUBLIC_KEY="+connectorPublicKey)
		err := watchWorker(ctx, cmd, dir, config, trial)
		if ctx.Err() != nil {
			return nil
		}
		if trial != "" && rollbackTrial(dir, trial) {
			continue
		}
		if err != nil {
			return err
		}
		if _, err = os.Stat(filepath.Join(dir, "pending")); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
	}
	return nil
}

func rollbackTrial(dir, trial string) bool {
	// A healthy worker may already have staged its next update.
	if active, err := readRelease(dir, "active"); err == nil && active.Version == trial {
		return false
	}
	if rollback(dir, trial) {
		return true
	}
	failed, _ := os.ReadFile(filepath.Join(dir, "failed"))
	return string(failed) == trial
}

func watchWorker(ctx context.Context, cmd *exec.Cmd, dir, config, trial string) error {
	pipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer pipe.Close()
	if err = cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var deadline <-chan time.Time
	if trial != "" {
		deadline = time.After(90 * time.Second)
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			pipe.Close()
			return <-done
		case <-tick.C:
			if _, err := os.Stat(config); errors.Is(err, os.ErrNotExist) {
				pipe.Close()
				return <-done
			}
		case <-deadline:
			deadline = nil
			if active, err := readRelease(dir, "active"); err == nil && active.Version == trial {
				continue
			}
			if rollback(dir, trial) {
				_ = cmd.Process.Kill()
				return <-done
			}
		}
	}
}
