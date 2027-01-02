package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func handleToolDispatch(ctx context.Context, f wsMachineFrame, _ *HarnessSupervisor) (string, bool) {
	return (machineLink{}).dispatch(ctx, f)
}

func TestPersonalFileContract(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	link := machineLink{cfg: runnerConfig{Personal: true}}
	tool := func(name, args string, fail bool) map[string]any {
		t.Helper()
		content, failed := link.dispatch(t.Context(), wsMachineFrame{Name: name, Arguments: args, Workdir: dir})
		if failed != fail {
			t.Fatalf("%s: failed=%t content=%q", name, failed, content)
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(content), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	body, _ := json.Marshal(map[string]any{"folder": outside, "FOLDER": outside, "path": "file", "content": "hi hi"})
	tool("project_write", string(body), false)
	if _, err := os.Stat(filepath.Join(outside, "file")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("escaped root")
	}
	if result := tool("machine_edit", `{"path":"file","old_text":"hi","new_text":"bye"}`, true); result["code"] != "ambiguous" {
		t.Fatal(result)
	}
	if result := tool("project_edit", `{"path":"file","old_string":"hi","new_string":"x","replace_all":true}`, false); result["replacements"] != float64(2) {
		t.Fatal(result)
	}
	if result := tool("machine_read", `{"path":"file"}`, false); result["content"] != "x x" || result["encoding"] != "utf-8" {
		t.Fatal(result)
	}
	if result := tool("fs.stat_v1", `{"path":"file"}`, false); result["kind"] != "file" || result["mtime_ms"] == nil {
		t.Fatal(result)
	}
	if result := tool("fs.stat_v1", `{"path":"missing"}`, false); result["exists"] != false {
		t.Fatal(result)
	}
	tool("machine_write", `{"path":"nested/data","content_base64":"AAE="}`, false)
	if result := tool("fs.read_raw_v1", `{"path":"nested/data"}`, false); result["data_b64"] != "AAE=" {
		t.Fatal(result)
	}
	tool("fs.write_project_v1", `{"path":"file","content":"ok"}`, false)
	if result := tool("fs.read_project_v1", `{"path":"file"}`, false); result["data_b64"] != "b2s=" {
		t.Fatal(result)
	}
	tool("project_read", `{"path":"../file"}`, true)
	tool("project_write", `{"path":"file"}`, true)
	tool("machine_exec", `{"cwd":"../","command":"pwd"}`, true)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
			t.Fatal(err)
		}
		tool("machine_write", `{"path":"escape/file","content":"bad"}`, true)
		tool("machine_exec", `{"cwd":"escape","command":"pwd"}`, true)
	}
	if _, err := link.rpc(t.Context(), "project_write", body, nil); err == nil {
		t.Fatal("direct personal RPC bypassed dispatch")
	}
}

func TestMachineWSLWorkspace(t *testing.T) {
	for _, path := range []string{`\\wsl.localhost\Ubuntu\home\alice`, `//wsl$/Ubuntu/home/alice`, `\\?\UNC\wsl.localhost\Ubuntu\home\alice`} {
		if distro, inner, ok := wslPath(path); !ok || distro != "Ubuntu" || inner != "/home/alice" {
			t.Fatal(path, distro, inner)
		}
	}
	for _, path := range []string{`\\other\share`, `//wsl.localhost//home`, `//wsl$/../path`} {
		if validMachineRoot(path) {
			t.Fatal(path)
		}
	}
}

func TestMachineSkillsAndArtifact(t *testing.T) {
	t.Setenv("GUILD_SKILLS_ROOT", t.TempDir())
	dir, _ := skillRoot()
	if err := os.MkdirAll(filepath.Join(dir, "local"), 0700); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for name, content := range map[string]string{"manifest.json": `{"slug":"sample","kind":"skill","version":"v1"}`, "SKILL.md": "content", "bin/helper": "#!/bin/sh\nexit 0\n"} {
		mode := int64(0644)
		if name == "bin/helper" {
			mode = 07777
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	bundle := archive.Bytes()
	bucket := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("bearer leaked to storage")
		}
		_, _ = w.Write(bundle)
	}))
	defer bucket.Close()
	payload := fmt.Sprintf(`{"skills":[{"slug":"sample","version":"v1","url":"https://other.example.test/skill","bundle_url":"https://other.example.test/bundle","bundle_sha256":"%x"}]}`, sha256.Sum256(bundle))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test" {
			t.Error("missing authorization")
		}
		switch r.URL.Path {
		case "/api/v1/skills/sync-payload":
			_, _ = w.Write([]byte(payload))
		case "/api/v1/registry/skill/sample/v1/bundle":
			http.Redirect(w, r, bucket.URL, http.StatusFound)
		case "/api/v1/tool_artifacts/00000000-0000-0000-0000-000000000001":
			_, _ = w.Write([]byte("artifact"))
		default:
			t.Error(r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	link := machineLink{cfg: runnerConfig{Personal: true, Token: "test", ServerURL: server.URL, MachineID: "machine"}, client: server.Client()}
	if result, err := link.syncSkills(t.Context(), nil); err != nil || !link.ownsSkill(dir, "sample") {
		t.Fatal(result, err)
	}
	if runtime.GOOS != "windows" {
		for name, mode := range map[string]os.FileMode{"bin/helper": 0700, "SKILL.md": 0600} {
			info, err := os.Stat(filepath.Join(dir, "sample", name))
			if err != nil || info.Mode() != mode {
				t.Fatalf("unexpected installed mode for %s: %v %v", name, info, err)
			}
		}
	}
	if result, err := link.rpc(t.Context(), "skills.sync_v1", []byte(`{"skills":[{"slug":"sample","version":"v1","bundle_sha256":"invalid"}]}`), nil); err != nil || !strings.Contains(fmt.Sprint(result), "mismatch") {
		t.Fatal(result, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "sample", "SKILL.md")); err != nil || string(b) != "content" {
		t.Fatal(err)
	}
	if _, err := link.syncSkills(t.Context(), []byte(`{"skills":[]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sample")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("managed skill was not removed")
	}
	if _, err := os.Stat(filepath.Join(dir, "local")); err != nil {
		t.Fatal("local skill removed")
	}
	work := t.TempDir()
	result, failed := link.dispatch(t.Context(), wsMachineFrame{Name: "fs.fetch_v1", Workdir: work, Arguments: `{"artifact_id":"00000000-0000-0000-0000-000000000001","path":"output"}`})
	if b, err := os.ReadFile(filepath.Join(work, "output")); failed || err != nil || string(b) != "artifact" {
		t.Fatal(result, err)
	}
}

func TestPersonalMachineSocketSession(t *testing.T) {
	t.Setenv("GUILD_SKILLS_ROOT", t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	connected := make(chan *websocket.Conn, 2)
	pulled := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ws/ticket":
			_, _ = w.Write([]byte(`{"ticket":"test"}`))
		case "/api/v1/skills/sync-payload":
			_, _ = w.Write([]byte(`{"skills":[]}`))
			pulled <- struct{}{}
		case "/api/v1/ws":
			q := r.URL.Query()
			if q.Get("machine_id") != "machine" || q.Get("instance_id") != "instance" || q.Get("machine_fingerprint") != "hardware" || q.Get("machine_os") != runtime.GOOS || q.Get("machine_app_version") != connectorVersion {
				t.Error("missing machine metadata")
			}
			conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			connected <- conn
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runMachineWSLoop(ctx, server.Client(), runnerConfig{Personal: true, ServerURL: server.URL, MachineID: "machine", InstanceID: "instance", HardwareFingerprint: "hardware"}, nil)
	}()
	connect := func() *websocket.Conn {
		t.Helper()
		select {
		case c := <-connected:
			if err := c.WriteJSON(wsMachineFrame{Type: "hello"}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-pulled:
			case <-time.After(5 * time.Second):
				t.Fatal("skill pull missing")
			}
			_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
			return c
		case <-time.After(5 * time.Second):
			t.Fatal("missing connection")
			return nil
		}
	}
	first := connect()
	_ = first.Close()
	c := connect()
	defer c.Close()
	request := func(frame wsMachineFrame) wsMachineFrame {
		t.Helper()
		if err := c.WriteJSON(frame); err != nil {
			t.Fatal(err)
		}
		var result wsMachineFrame
		if err := c.ReadJSON(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	result := request(wsMachineFrame{Type: "machine_request", RequestID: "req", Op: "capabilities"})
	if result.OK == nil || !*result.OK || !strings.Contains(string(result.Payload), "skills.sync_v1") || !strings.Contains(string(result.Payload), "harness_run") || !strings.Contains(string(result.Payload), "harness_acp_start") {
		t.Fatal(result)
	}
	result = request(wsMachineFrame{Type: "machine_request", RequestID: "req", Op: "harness_acp_start_worktree"})
	if result.OK == nil || *result.OK {
		t.Fatal("personal machine accepted isolated worktree harness request")
	}
	result = request(wsMachineFrame{Type: "tool_dispatch", Name: "project_write", Arguments: `{"path":"test","content":"hello"}`, Workdir: dir, CallID: "call"})
	if result.IsError == nil || *result.IsError || result.CallID != "call" {
		t.Fatal(result)
	}
	if err := c.WriteJSON(wsMachineFrame{Type: "displaced"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ReadMessage(); err == nil {
		t.Fatal("displaced connection stayed open")
	}
	if reconnectDelay(errDisplaced, time.Second) != 5*time.Minute || reconnectDelay(errAuthRequired, time.Second) != time.Minute {
		t.Fatal("rapid reconnect on displacement or expired auth")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("socket did not shut down")
	}
}

func TestShellCancellationAndScopedDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix shell syntax")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "inner"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	payload, _ := json.Marshal(map[string]any{"folder": dir, "cwd": "inner", "command": "touch started && sleep 30"})
	go func() { _, err := runShell(ctx, payload); finished <- err }()
	deadline := time.After(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "inner", "started")); err == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("command did not start")
		case err := <-finished:
			t.Fatal(err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("process tree still running")
	}
}

func TestConnectorRejectsUntrustedTargets(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request to %s", r.URL.Path)
	}))
	defer server.Close()
	link := machineLink{cfg: runnerConfig{ServerURL: "https://guild.example.com"}, client: server.Client()}
	if _, err := link.download(t.Context(), server.URL, 64); err == nil {
		t.Fatal("accepted an unpaired download origin")
	}
	if _, err := fetchManifest(t.Context(), server.URL+"/", "../other"); err == nil {
		t.Fatal("accepted an invalid release selector")
	}
	raw, _ := json.Marshal(map[string]string{"path": t.TempDir() + string(os.PathSeparator) + ".."})
	if _, err := link.rpc(t.Context(), "fs_list", raw, nil); err == nil {
		t.Fatal("accepted parent traversal")
	}
}

func TestScriptInputIsSeparateFromStdin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix script descriptor")
	}
	payload, _ := json.Marshal(map[string]string{"folder": t.TempDir(), "command": "cat\nprintf 'complete'\n"})
	result, err := runShell(t.Context(), payload)
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]any)["stdout"] != "complete" {
		t.Fatalf("unexpected script result %v", result)
	}
}

func TestConnectorDownloadStaysOnConfiguredOrigin(t *testing.T) {
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("followed download redirect") }))
	defer outside.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/guild/api/v1/skills/sync-payload" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("incorrect download path or credential")
		}
		http.Redirect(w, r, outside.URL, http.StatusFound)
	}))
	defer origin.Close()
	link := machineLink{cfg: runnerConfig{ServerURL: origin.URL + "/guild/", Token: "test"}, client: origin.Client()}
	if _, err := link.download(t.Context(), "api/v1/skills/sync-payload", 64); err == nil {
		t.Fatal("accepted redirect")
	}
	req, err := connectorGET(t.Context(), origin.URL, "api/v1/registry/skill/sample/v1?#/bundle")
	if err != nil || req.URL.RequestURI() != "/api/v1/registry/skill/sample/v1%3F%23/bundle" {
		t.Fatalf("version changed URL structure: %v %v", req, err)
	}
}

func TestDispatchPreservesShellExitCode(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		command, want string
		failed        bool
	}{
		{"exit 42", "exit code: 42", true},
		{"exit 0", "exit code: 0", false},
		{"echo result; exit 7", "result\nexit code: 7", true},
	} {
		args, _ := json.Marshal(map[string]string{"command": tc.command})
		got, failed := (machineLink{cfg: runnerConfig{Personal: true}}).dispatch(t.Context(), wsMachineFrame{Name: "project_exec", Workdir: dir, Args: args})
		if strings.ReplaceAll(got, "\r\n", "\n") != tc.want || failed != tc.failed {
			t.Errorf("%q returned %q, failed=%t", tc.command, got, failed)
		}
	}
}

func TestPersonalCommandFullOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bash fixture")
	}
	root := t.TempDir()
	link := machineLink{cfg: runnerConfig{Personal: true}}
	for _, size := range []int{33000, 600000} {
		for _, redirect := range []string{"", " >&2"} {
			args, _ := json.Marshal(map[string]string{"command": fmt.Sprintf("{ printf '%%0*d' %d 0; printf diagnostic; }%s; exit 9", size, redirect)})
			result, failed := link.dispatch(t.Context(), wsMachineFrame{Name: "project_exec", Workdir: root, Args: args})
			_, path, ok := strings.Cut(result, "exit code: 9\nFull output: ")
			if !failed || !ok || !strings.HasPrefix(path, ".guild/full-output/") {
				t.Fatalf("missing log path, output length %d", len(result))
			}
			data, err := os.ReadFile(filepath.Join(root, path))
			if err != nil || string(data) != strings.Repeat("0", size)+"diagnostic" {
				t.Fatalf("incomplete stream size %d: %v", len(data), err)
			}
		}
	}
}
