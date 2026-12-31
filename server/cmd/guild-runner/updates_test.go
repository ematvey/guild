package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/connectorrelease"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A test worker runs the actual runner entrypoint from the signed test binary.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "--launcher-info" {
		main()
		return
	}
	if os.Getenv("GUILD_RUNNER_TEST_WORKER") == "1" && os.Getenv("GUILD_RUNNER_WORKER_DIR") != "" {
		connectorVersion = "2"
		main()
		return
	}
	os.Exit(m.Run())
}

func TestUpdateDrain(t *testing.T) {
	var gate drainGate
	require.True(t, gate.begin())
	done := make(chan struct{})
	go func() { gate.drain(); close(done) }()
	require.Eventually(t, func() bool {
		if !gate.begin() {
			return true
		}
		gate.end()
		return false
	}, time.Second, time.Millisecond)
	select {
	case <-done:
		t.Fatal("drain returned before last result")
	default:
	}
	gate.end()
	<-done
	require.False(t, gate.begin())
}

func releaseKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	old := connectorPublicKey
	t.Cleanup(func() { connectorPublicKey = old })
	connectorPublicKey = base64.StdEncoding.EncodeToString(pub)
	return key
}

func TestSignedUpdateRejectsTamper(t *testing.T) {
	key := releaseKey(t)
	m, err := connectorrelease.Sign(connectorPlatform, "2", bytes.NewBufferString("runner"), key)
	require.NoError(t, err)
	require.NoError(t, m.Verify(connectorPlatform, connectorPublicKey))
	require.Error(t, m.Verify("other", connectorPublicKey))
	forged := m
	forged.Version = "3"
	require.Error(t, forged.Verify(connectorPlatform, connectorPublicKey))
	for _, s := range []string{"run", "runnEr", "runner!"} {
		require.Error(t, m.Copy(io.Discard, bytes.NewBufferString(s)))
	}
	for _, v := range []string{"-1", "0", "01", "latest", "../1", "18446744073709551616"} {
		require.Zero(t, connectorrelease.Sequence(v))
	}
}

func TestLauncherActivatesAndRollsBack(t *testing.T) {
	key := releaseKey(t)
	t.Setenv("GUILD_RUNNER_TEST_WORKER", "1")
	t.Setenv("GUILD_RUNNER_UPDATES", "off")
	exe, err := os.Executable()
	require.NoError(t, err)
	binary, err := os.ReadFile(exe)
	require.NoError(t, err)
	dir := t.TempDir()
	state := filepath.Join(dir, "updates")
	require.NoError(t, os.Mkdir(state, 0700))
	config := filepath.Join(dir, "config.json")
	upgrades := make(chan string, 4)
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ws/ticket", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"ticket":"fixture"}`) })
	mux.HandleFunc("/api/v1/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if err = conn.WriteJSON(map[string]any{"type": "hello"}); err != nil {
			return
		}
		upgrades <- r.URL.Query().Get("machine_app_version")
		for {
			if _, _, err = conn.ReadMessage(); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/2.bin", func(w http.ResponseWriter, r *http.Request) { w.Write(binary) })
	mux.HandleFunc("/3.bin", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "broken") })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	raw, err := json.Marshal(runnerConfig{ServerURL: srv.URL, MachineID: "WORKSTATION-A", Token: "fixture", PollInterval: time.Minute})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(config, raw, 0600))
	launch := func(version string, data []byte) {
		m, err := connectorrelease.Sign(connectorPlatform, version, bytes.NewReader(data), key)
		require.NoError(t, err)
		require.NoError(t, stageRelease(t.Context(), srv.URL+"/", state, m))
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		done := make(chan error, 1)
		go func() { done <- runLauncher(ctx, exe, config) }()
		select {
		case v := <-upgrades:
			require.Equal(t, "2", v)
		case err := <-done:
			t.Fatalf("launcher exited: %v", err)
		case <-time.After(15 * time.Second):
			t.Fatal("worker did not reconnect")
		}
		require.Eventually(t, func() bool {
			if version == "3" {
				failed, _ := os.ReadFile(filepath.Join(state, "failed"))
				return string(failed) == version
			}
			_, err := os.Stat(filepath.Join(state, "active"))
			return err == nil
		}, 15*time.Second, 10*time.Millisecond)
		stop()
		require.NoError(t, <-done)
		active, err := readRelease(state, "active")
		require.NoError(t, err)
		require.Equal(t, "2", active.Version)
	}
	launch("2", binary)
	launch("3", []byte("broken"))
}

func TestLauncherUpgradePolicy(t *testing.T) {
	keyed := launcherInfo{"42", "key"}
	for _, tc := range []struct {
		current, next launcherInfo
		pin           string
		want          bool
	}{
		{launcherInfo{"42", ""}, keyed, "", true},
		{launcherInfo{"41", ""}, keyed, "", true},
		{launcherInfo{"43", ""}, keyed, "", false},
		{keyed, keyed, "", false},
		{keyed, launcherInfo{"43", ""}, "", false},
		{keyed, launcherInfo{"43", "other"}, "", false},
		{keyed, launcherInfo{"43", "key"}, "42", false},
		{keyed, launcherInfo{"43", "key"}, "", true},
	} {
		require.Equal(t, tc.want, shouldReplaceLauncher(tc.current, tc.next, tc.pin))
	}
}

func TestInstallLauncherIdempotent(t *testing.T) {
	dir := t.TempDir()
	s := service{dir: dir, exe: filepath.Join(dir, "guild-runner.exe")}
	changed, err := ensureLauncher(s)
	require.NoError(t, err)
	require.True(t, changed)
	changed, err = ensureLauncher(s)
	require.NoError(t, err)
	require.False(t, changed)
}
