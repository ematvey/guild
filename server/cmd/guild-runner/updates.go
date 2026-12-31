package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"guild.dev/server/pkg/connectorrelease"
)

// Release builds set both values with -ldflags. The trust root is local and
// never comes from a Machine RPC or the release server.
var connectorVersion = "0"
var connectorPublicKey string

const connectorPlatform = runtime.GOOS + "-" + runtime.GOARCH

type drainGate struct {
	mu       sync.Mutex
	draining bool
	jobs     sync.WaitGroup
}

func (g *drainGate) begin() bool {
	if trialVersion != "" {
		select {
		case <-connected:
		default:
			return false
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.draining {
		return false
	}
	g.jobs.Add(1)
	return true
}
func (g *drainGate) end() { g.jobs.Done() }
func (g *drainGate) drain() {
	g.mu.Lock()
	g.draining = true
	g.mu.Unlock()
	g.jobs.Wait()
}

var updateWork drainGate

type updateStatus struct {
	Installed string `json:"installed"`
	Available string `json:"available,omitempty"`
	Pin       string `json:"pin,omitempty"`
	State     string `json:"state"`
	Automatic bool   `json:"automatic"`
}

var updates = struct {
	sync.Mutex
	status   updateStatus
	requests chan string
}{status: updateStatus{State: "disabled"}, requests: make(chan string, 1)}

func updateResponse(frame wsMachineFrame, op string) wsMachineFrame {
	updates.Lock()
	defer updates.Unlock()
	ok := true
	reply := wsMachineFrame{Type: "machine_response", RequestID: frame.RequestID, OK: &ok}
	if op == "connector.update" {
		var body struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(frame.Payload, &body) != nil || (body.Version != "latest" && connectorrelease.Sequence(body.Version) == 0) {
			ok = false
			reply.Error = "invalid connector version"
		} else if state := updates.status.State; state == "disabled" || state == "draining" || state == "checking" || state == "queued" || state == "downloading" {
			ok = false
			reply.Error = "connector updates disabled or busy"
		} else {
			select {
			case updates.requests <- body.Version:
				updates.status.State = "queued"
			default:
				ok = false
				reply.Error = "update already queued"
			}
		}
	}
	updates.status.Installed = connectorVersion
	reply.Payload, _ = json.Marshal(updates.status)
	return reply
}

func setUpdateState(state string) {
	updates.Lock()
	updates.status.State = state
	updates.Unlock()
}

func connectorUpdates(ctx context.Context, stop context.CancelFunc, cfg runnerConfig) {
	if workerDir == "" {
		return
	}
	// An inherited pipe also shuts down the worker when the launcher disappears.
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); stop() }()
	select {
	case <-connected:
	case <-ctx.Done():
		return
	}
	if connectorPublicKey == "" || os.Getenv("GUILD_RUNNER_UPDATES") == "off" {
		return
	}
	mode := os.Getenv("GUILD_RUNNER_UPDATES")
	if mode != "" && mode != "auto" && mode != "manual" {
		slog.Error("invalid connector update mode")
		return
	}
	automatic := mode != "manual"
	pinPath := filepath.Join(workerDir, "pin")
	raw, err := os.ReadFile(pinPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Error("read connector pin", "err", err)
		return
	}
	pin := string(raw)
	if pin != "" && connectorrelease.Sequence(pin) == 0 {
		slog.Error("invalid connector version pin")
		return
	}
	updates.Lock()
	updates.status = updateStatus{Installed: connectorVersion, State: "checking", Automatic: automatic, Pin: pin}
	updates.Unlock()
	base := strings.TrimRight(cfg.ServerURL, "/") + "/api/v1/connector-releases/" + connectorPlatform + "/"
	ticker := time.NewTicker(15 * time.Minute)
	defer ticker.Stop()
	for first := true; ; first = false {
		requested := ""
		if !first {
			select {
			case <-ctx.Done():
				return
			case requested = <-updates.requests:
			case <-ticker.C:
				updates.Lock()
				if updates.status.State == "queued" {
					updates.Unlock()
					continue
				}
				updates.status.State = "checking"
				updates.Unlock()
			}
		}
		target := pin
		if requested != "" {
			target = requested
		}
		if target == "" {
			target = "latest"
		}
		setUpdateState("checking")
		m, err := fetchManifest(ctx, base, target)
		if err != nil {
			slog.Warn("connector release unavailable", "err", err)
			setUpdateState("unavailable")
			continue
		}
		updates.Lock()
		updates.status.Available = m.Version
		updates.Unlock()
		if connectorrelease.Sequence(m.Version) < connectorrelease.Sequence(connectorVersion) {
			setUpdateState("older_release")
			continue
		}
		if requested != "" {
			nextPin := requested
			if nextPin == "latest" {
				nextPin = ""
			}
			if err = atomicWrite(pinPath, []byte(nextPin)); err != nil {
				slog.Warn("write connector pin", "err", err)
				setUpdateState("failed")
				continue
			}
			updates.Lock()
			pin = nextPin
			updates.status.Pin = pin
			updates.Unlock()
		}
		if m.Version == connectorVersion || (!automatic && requested == "") {
			setUpdateState("idle")
			continue
		}
		if failed, _ := os.ReadFile(filepath.Join(workerDir, "failed")); requested == "" && string(failed) == m.Version {
			setUpdateState("rolled_back")
			continue
		}
		setUpdateState("downloading")
		if err = stageRelease(ctx, base, workerDir, m); err != nil {
			slog.Warn("stage connector", "err", err)
			setUpdateState("failed")
			continue
		}
		setUpdateState("draining")
		updateWork.drain()
		stop()
		return
	}
}

func download(ctx context.Context, url string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("release HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}

func fetchManifest(ctx context.Context, base, target string) (connectorrelease.Manifest, error) {
	var m connectorrelease.Manifest
	if target != "latest" {
		n := connectorrelease.Sequence(target)
		if n == 0 {
			return m, errors.New("invalid release number")
		}
		target = strconv.FormatUint(n, 10)
	}
	r, err := download(ctx, base+target+".json")
	if err != nil {
		return m, err
	}
	defer r.Close()
	if err = json.NewDecoder(io.LimitReader(r, 8192)).Decode(&m); err != nil {
		return m, err
	}
	if target != "latest" && target != m.Version {
		return m, errors.New("wrong release number")
	}
	return m, m.Verify(connectorPlatform, connectorPublicKey)
}

func stageRelease(ctx context.Context, base, dir string, m connectorrelease.Manifest) error {
	if err := m.Verify(connectorPlatform, connectorPublicKey); err != nil {
		return err
	}
	if connectorrelease.Sequence(m.Version) <= connectorrelease.Sequence(connectorVersion) {
		return errors.New("release does not advance version")
	}
	r, err := download(ctx, base+strconv.FormatUint(connectorrelease.Sequence(m.Version), 10)+".bin")
	if err != nil {
		return err
	}
	defer r.Close()
	f, err := os.CreateTemp(dir, "download-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = m.Copy(f, r)
	if err == nil {
		err = f.Chmod(0700)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), releaseBinary(dir, m)); err != nil {
		return err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, "pending"), raw)
}

func atomicWrite(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
