package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
