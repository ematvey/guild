package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHandleToolDispatch_ProjectReadPreservesStructuredJSON(t *testing.T) {
	dir := t.TempDir()
	wantText := "hello world\nsecond line\n"
	if err := os.WriteFile(filepath.Join(dir, "sample.txt"), []byte(wantText), 0o644); err != nil {
		t.Fatalf("write sample.txt: %v", err)
	}

	rawArgs, _ := json.Marshal(map[string]any{"path": "sample.txt"})
	content, isErr := handleToolDispatch(context.Background(), wsMachineFrame{
		Name:    "project_read",
		Workdir: dir,
		Args:    rawArgs,
	}, nil)
	if isErr {
		t.Fatalf("expected isErr=false, got true (%s)", content)
	}

	var decoded struct {
		Content *string `json:"content"`
		Size    int     `json:"size"`
	}
	if err := json.Unmarshal([]byte(content), &decoded); err != nil {
		t.Fatalf("expected valid JSON payload from project_read, got %q: %v", content, err)
	}
	if decoded.Content == nil || *decoded.Content != wantText {
		t.Fatalf("expected content %q, got %v", wantText, decoded.Content)
	}
	if decoded.Size != len(wantText) {
		t.Fatalf("expected size %d, got %d", len(wantText), decoded.Size)
	}
}

func TestWSConnHub_CancelToolCallCancelsActiveCommand(t *testing.T) {
	hub := newWSConnHub()
	callCtx, callCancel := context.WithCancel(context.Background())
	hub.registerToolCall("call-1", callCancel)
	defer hub.unregisterToolCall("call-1")

	done := make(chan struct{})
	go func() {
		rawArgs, _ := json.Marshal(map[string]any{"command": "sleep 30"})
		_, _ = handleToolDispatch(callCtx, wsMachineFrame{
			Name: "execute",
			Args: rawArgs,
		}, nil)
		close(done)
	}()

	time.Sleep(50 * time.Millisecond)
	hub.cancelToolCall("call-1")

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected cancelled execute tool call to terminate promptly")
	}
	if callCtx.Err() == nil {
		t.Fatalf("expected callCtx to be cancelled")
	}
}

func TestSafeJoinUnder_RejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secretPath := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	if err := os.Symlink(secretPath, filepath.Join(root, "leak.txt")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape_dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	if _, err := safeJoinUnder(root, "leak.txt"); err == nil {
		t.Fatalf("expected symlink file escape to be rejected")
	}
	if _, err := safeJoinUnder(root, "escape_dir/new_file.txt"); err == nil {
		t.Fatalf("expected new file inside symlinked directory to be rejected")
	}
}

func TestHandleToolDispatch_ProjectReadBinaryUsesBase64(t *testing.T) {
	dir := t.TempDir()
	wantBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0xff}
	if err := os.WriteFile(filepath.Join(dir, "img.png"), wantBytes, 0o644); err != nil {
		t.Fatalf("write img.png: %v", err)
	}

	rawArgs, _ := json.Marshal(map[string]any{"path": "img.png"})
	content, isErr := handleToolDispatch(context.Background(), wsMachineFrame{
		Name:    "project_read",
		Workdir: dir,
		Args:    rawArgs,
	}, nil)
	if isErr {
		t.Fatalf("expected isErr=false, got true (%s)", content)
	}
	var decoded struct {
		DataB64 string `json:"data_b64"`
		Size    int    `json:"size"`
	}
	if err := json.Unmarshal([]byte(content), &decoded); err != nil {
		t.Fatalf("unmarshal binary read response: %v", err)
	}
	if decoded.DataB64 == "" || decoded.Size != len(wantBytes) {
		t.Fatalf("expected base64 payload with size=%d, got %+v", len(wantBytes), decoded)
	}
}

func TestHandleToolDispatch_ProjectExecListDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	rawArgs, _ := json.Marshal(map[string]any{"list_dir": "."})
	content, isErr := handleToolDispatch(context.Background(), wsMachineFrame{
		Name:    "project_exec",
		Workdir: dir,
		Args:    rawArgs,
	}, nil)
	if isErr {
		t.Fatalf("expected isErr=false, got true (%s)", content)
	}
	var decoded struct {
		Entries []struct {
			Name  string `json:"name"`
			IsDir bool   `json:"is_dir"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(content), &decoded); err != nil {
		t.Fatalf("unmarshal list_dir response: %v", err)
	}
	if len(decoded.Entries) != 2 || decoded.Entries[0].Name != "sub" || !decoded.Entries[0].IsDir || decoded.Entries[1].Name != "notes.txt" {
		t.Fatalf("unexpected list_dir entries: %+v", decoded.Entries)
	}
}

func TestLimitedBuffer_BoundsOutputWithOmissionIndicator(t *testing.T) {
	b := &limitedBuffer{limit: 16}
	_, _ = b.Write([]byte("0123456789abcdef"))
	_, _ = b.Write([]byte("extra-bytes"))
	got := b.String()
	if got != "0123456789abcdef\n... [output truncated: 11 bytes omitted] ..." {
		t.Fatalf("unexpected limitedBuffer output: %q", got)
	}
}

func TestSafeJoinUnder_RejectsDanglingSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "nonexistent.txt"), filepath.Join(root, "dangling.txt")); err != nil {
		t.Fatalf("symlink dangling: %v", err)
	}
	if _, err := safeJoinUnder(root, "dangling.txt"); err == nil {
		t.Fatalf("expected dangling symlink to be rejected")
	}
}

func TestHandleToolDispatch_ProjectReadRejectsOversizedFile(t *testing.T) {
	dir := t.TempDir()
	big := make([]byte, maxRunnerFileReadBytes+1024)
	if err := os.WriteFile(filepath.Join(dir, "huge.log"), big, 0o644); err != nil {
		t.Fatalf("write huge.log: %v", err)
	}
	rawArgs, _ := json.Marshal(map[string]any{"path": "huge.log"})
	content, isErr := handleToolDispatch(context.Background(), wsMachineFrame{
		Name:    "project_read",
		Workdir: dir,
		Args:    rawArgs,
	}, nil)
	if !isErr {
		t.Fatalf("expected oversized project_read to return isErr=true, got ok (%d bytes)", len(content))
	}
}

func TestTeamWorktreeDispatch(t *testing.T) {
	root := t.TempDir()
	link := machineLink{cfg: runnerConfig{WorktreeRoots: []string{root}}}
	frame := wsMachineFrame{Name: "project_write", ChatID: "chat-a", Workdir: root, Args: json.RawMessage(`{"isolation_mode":"worktree","path":"sample.txt","content":"one","folder":"/ignored"}`)}
	if msg, failed := link.dispatch(t.Context(), frame); failed {
		t.Fatal(msg)
	}
	unapproved := t.TempDir()
	frame.Workdir = unapproved
	if _, failed := link.dispatch(t.Context(), frame); !failed {
		t.Fatal("accepted unconfigured worktree root")
	}
	frame.Workdir = root
	data, err := os.ReadFile(filepath.Join(root, ".guild-worktrees", "chat-a", "sample.txt"))
	if err != nil || string(data) != "one" {
		t.Fatalf("isolated write: %q %v", data, err)
	}
	frame.Name = "project_read"
	frame.Args = json.RawMessage(`{"isolation_mode":"worktree","path":"sample.txt"}`)
	if msg, failed := link.dispatch(t.Context(), frame); failed {
		t.Fatal(msg)
	}
	for _, id := range []string{"chat-b", "", "../chat-a"} {
		frame.ChatID = id
		if _, failed := link.dispatch(t.Context(), frame); !failed {
			t.Fatalf("chat %q read another chat's file", id)
		}
	}
	frame.ChatID = "chat-a"
	if _, failed := (machineLink{cfg: runnerConfig{Personal: true}}).dispatch(t.Context(), frame); !failed {
		t.Fatal("personal connector accepted Team isolation")
	}
}

func TestWorktreeRefusesSymlinkDirectories(t *testing.T) {
	for _, name := range []string{".guild-worktrees", filepath.Join(".guild-worktrees", "chat-a")} {
		root, outside := t.TempDir(), t.TempDir()
		target := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, target); err != nil {
			t.Skip(err)
		}
		if _, err := ensureChatWorktree(t.Context(), root, "chat-a"); err == nil {
			t.Fatalf("accepted symlink %s", name)
		}
		if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
			t.Fatalf("outside directory changed: %v %v", entries, err)
		}
	}
}

func TestTeamExecUsesRelativeCwdInsideChatWorktree(t *testing.T) {
	root := t.TempDir()
	link := machineLink{cfg: runnerConfig{WorktreeRoots: []string{root}}}
	dir, err := ensureChatWorktree(t.Context(), root, "chat-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nested", "marker"), []byte("in-chat\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"command": "cat marker", "cwd": "nested", "isolation_mode": "worktree", "root_folder": t.TempDir(), "folder": t.TempDir()})
	result, failed := link.dispatch(t.Context(), wsMachineFrame{Name: "project_exec", Workdir: root, ChatID: "chat-a", Args: args})
	if failed || strings.ReplaceAll(result, "\r\n", "\n") != "in-chat\nexit code: 0" {
		t.Fatalf("worktree exec: %q", result)
	}
}
