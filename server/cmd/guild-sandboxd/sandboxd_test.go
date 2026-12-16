package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"guild.dev/server/cmd/guild-sandboxd/sandboxd"
	pb "guild.dev/server/pkg/sandboxpb"
)

func sandboxClient(t *testing.T, data string) (pb.SandboxServiceClient, string) {
	t.Helper()
	s, err := sandboxd.New(data, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	listen := func() net.Listener {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	grpcListener, healthListener := listen(), listen()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serveListeners(ctx, grpcListener, healthListener, s) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	conn, err := grpc.NewClient(grpcListener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return pb.NewSandboxServiceClient(conn), "http://" + healthListener.Addr().String()
}

func TestWorkspaceRPCs(t *testing.T) {
	data := t.TempDir()
	client, health := sandboxClient(t, data)
	ctx := t.Context()

	httpClient := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, health+"/readyz", nil)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = ready.Body.Close()
	if ready.StatusCode != http.StatusOK {
		t.Fatalf("readyz = %s", ready.Status)
	}

	const path = "reports/a.txt"
	resolved := filepath.Join(data, "workspace", path)
	write, err := client.WriteFile(ctx, &pb.WriteFileRequest{Path: path, Content: "alpha\nbeta\n"})
	if err != nil || write.GetBytesWritten() != 11 || write.GetResolvedPath() != resolved {
		t.Fatalf("WriteFile = %v, %v", write, err)
	}
	if _, err := client.WriteFile(ctx, &pb.WriteFileRequest{Path: resolved, Append: true, Content: "beta"}); err != nil {
		t.Fatal(err)
	}
	read, err := client.ReadFile(ctx, &pb.ReadFileRequest{Path: path, StartLine: 2, EndLine: 2})
	if err != nil || read.GetContent() != "beta\n" || read.GetTotalLines() != 3 || read.GetTruncated() {
		t.Fatalf("ReadFile = %v, %v", read, err)
	}
	if _, err := client.EditFile(ctx, &pb.EditFileRequest{Path: path, OldText: "beta", NewText: "gamma"}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("ambiguous edit = %v", err)
	}
	edit, err := client.EditFile(ctx, &pb.EditFileRequest{Path: path, OldText: "beta", NewText: "gamma", ReplaceAll: true})
	if err != nil || edit.GetReplacements() != 2 || edit.GetResolvedPath() != resolved {
		t.Fatalf("EditFile = %v, %v", edit, err)
	}
	list, err := client.ListFiles(ctx, &pb.ListFilesRequest{Path: "reports"})
	if err != nil || len(list.GetEntries()) != 1 || list.Entries[0].GetPath() != "a.txt" ||
		list.Entries[0].GetSizeBytes() != 17 || list.Entries[0].GetIsDir() {
		t.Fatalf("ListFiles = %v, %v", list, err)
	}
	matches, err := client.SearchFiles(ctx, &pb.SearchFilesRequest{Pattern: "^gam", IncludeGlob: "*.txt", Limit: 1})
	if err != nil || len(matches.GetMatches()) != 1 || !matches.GetTruncated() ||
		matches.Matches[0].GetPath() != path || matches.Matches[0].GetLineNumber() != 2 || matches.Matches[0].GetLine() != "gamma" {
		t.Fatalf("SearchFiles = %v, %v", matches, err)
	}
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 1}
	const attachment = "attachments/image"
	stage, err := client.StageFile(ctx, &pb.StageFileRequest{RelativePath: attachment, Data: png, ContentType: "image/png"})
	if err != nil || stage.GetBytesWritten() != int64(len(png)) || stage.GetResolvedPath() != filepath.Join(data, "workspace", attachment) {
		t.Fatalf("StageFile = %v, %v", stage, err)
	}
	artifact, err := client.ReadArtifact(ctx, &pb.ReadArtifactRequest{Path: attachment})
	if err != nil || !bytes.Equal(artifact.GetData(), png) || artifact.GetContentType() != "image/png" ||
		artifact.GetFilename() != "image" || artifact.GetSizeBytes() != int64(len(png)) {
		t.Fatalf("ReadArtifact = %v, %v", artifact, err)
	}
	if _, err := client.ReadArtifact(ctx, &pb.ReadArtifactRequest{Path: attachment, MaxBytes: 3}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("oversize artifact = %v", err)
	}
}

func TestExecReplayAndRestartMarker(t *testing.T) {
	data := t.TempDir()
	client, _ := sandboxClient(t, data)
	ctx := t.Context()
	key := "../../turn:step:call"
	req := &pb.ExecRequest{IdempotencyKey: key, Command: "echo x >> effects; printf '%s' \"$VALUE\"; echo err >&2; exit 7", Env: map[string]string{"VALUE": "hello"}}
	first, err := client.Exec(ctx, req)
	if err != nil || first.GetExitCode() != 7 || first.GetStdout() != "hello" || first.GetStderr() != "err\n" {
		t.Fatalf("Exec = %v, %v", first, err)
	}
	restarted, _ := sandboxClient(t, data)
	for _, c := range []pb.SandboxServiceClient{client, restarted} {
		replay, err := c.Exec(ctx, &pb.ExecRequest{IdempotencyKey: key, Command: "echo y >> effects"})
		if err != nil || !proto.Equal(first, replay) {
			t.Fatalf("replay = %v, %v", replay, err)
		}
	}

	key = "crashed"
	marker := fmt.Sprintf("%x.started", sha256.Sum256([]byte(key)))
	if err := os.WriteFile(filepath.Join(data, ".idem", marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	crashed, err := restarted.Exec(ctx, &pb.ExecRequest{IdempotencyKey: key, Command: "echo y >> effects"})
	if err != nil || !crashed.GetInterrupted() || crashed.GetErrorMessage() != "command_interrupted_by_sandbox_restart" {
		t.Fatalf("crash replay = %v, %v", crashed, err)
	}
	effects, err := os.ReadFile(filepath.Join(data, "workspace", "effects"))
	if err != nil || string(effects) != "x\n" {
		t.Fatalf("effects = %q, %v", effects, err)
	}
}

func TestExecCancellation(t *testing.T) {
	for _, viaRPC := range []bool{true, false} {
		t.Run(fmt.Sprintf("CancelExec=%t", viaRPC), func(t *testing.T) {
			data := t.TempDir()
			client, _ := sandboxClient(t, data)
			ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
			defer stop()
			execCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			req := &pb.ExecRequest{IdempotencyKey: "sleep", Command: "sleep 60 & child=$!; echo \"$child\" > child.pid; wait"}
			type execResult struct {
				response *pb.ExecResponse
				err      error
			}
			done := make(chan execResult, 1)
			go func() {
				response, err := client.Exec(execCtx, req)
				done <- execResult{response, err}
			}()
			pid := waitForPID(t, ctx, filepath.Join(data, "workspace", "child.pid"))
			if viaRPC {
				stopped, err := client.CancelExec(ctx, &pb.CancelExecRequest{IdempotencyKey: "sleep"})
				if err != nil || !stopped.GetCancelled() {
					t.Fatalf("CancelExec = %v, %v", stopped, err)
				}
			} else {
				cancel()
			}
			result := <-done
			if viaRPC {
				if result.err != nil || !result.response.GetInterrupted() || result.response.GetTimedOut() {
					t.Fatalf("interrupted Exec = %v, %v", result.response, result.err)
				}
			} else if status.Code(result.err) != codes.Canceled {
				t.Fatalf("cancelled Exec = %v", result.err)
			}
			replay, err := client.Exec(ctx, req)
			if err != nil || !replay.GetInterrupted() {
				t.Fatalf("interrupted replay = %v, %v", replay, err)
			}
			// A killed child may still be a zombie until its adopter reaps it.
			for {
				stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
				_, state, _ := strings.Cut(string(stat), ") ")
				if errors.Is(err, os.ErrNotExist) || strings.HasPrefix(state, "Z ") {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatalf("subprocess %d survived cancellation: %s (%v)", pid, stat, err)
				case <-time.After(10 * time.Millisecond):
				}
			}
		})
	}
}

func waitForPID(t *testing.T, ctx context.Context, path string) int {
	t.Helper()
	for {
		data, _ := os.ReadFile(path)
		if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
			return pid
		}
		select {
		case <-ctx.Done():
			t.Fatal("command did not start its subprocess")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestExecOutputAndTimeout(t *testing.T) {
	client, _ := sandboxClient(t, t.TempDir())
	ctx := t.Context()
	output, err := client.Exec(ctx, &pb.ExecRequest{IdempotencyKey: "output", Command: "head -c 65536 /dev/zero; head -c 65536 /dev/zero >&2"})
	if err != nil || output.GetExitCode() != 0 || !output.GetTruncated() || len(output.GetStdout())+len(output.GetStderr()) != 64<<10 {
		t.Fatalf("output clamp = exit %d, bytes %d/%d, truncated %t, %v", output.GetExitCode(), len(output.GetStdout()), len(output.GetStderr()), output.GetTruncated(), err)
	}
	timed, err := client.Exec(ctx, &pb.ExecRequest{IdempotencyKey: "timeout", Command: "sleep 60", TimeoutSeconds: 1})
	if err != nil || !timed.GetTimedOut() || timed.GetInterrupted() {
		t.Fatalf("timeout = %v, %v", timed, err)
	}
}

func TestWorkspaceTraversal(t *testing.T) {
	data := t.TempDir()
	client, _ := sandboxClient(t, data)
	ctx := t.Context()
	outside := t.TempDir()
	const name = "outside.txt"
	if err := os.WriteFile(filepath.Join(outside, name), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(data, "workspace", "link")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../" + name, filepath.Join(outside, name), "link/" + name} {
		if _, err := client.StageFile(ctx, &pb.StageFileRequest{RelativePath: path, Data: []byte("changed")}); err == nil {
			t.Errorf("StageFile accepted %q", path)
		}
		if _, err := client.ReadArtifact(ctx, &pb.ReadArtifactRequest{Path: path}); err == nil {
			t.Errorf("ReadArtifact accepted %q", path)
		}
		if _, err := client.WriteFile(ctx, &pb.WriteFileRequest{Path: path, Content: "changed"}); err == nil {
			t.Errorf("WriteFile accepted %q", path)
		}
		if _, err := client.EditFile(ctx, &pb.EditFileRequest{Path: path, OldText: "private", NewText: "changed"}); err == nil {
			t.Errorf("EditFile accepted %q", path)
		}
		if _, err := client.ReadFile(ctx, &pb.ReadFileRequest{Path: path}); err == nil {
			t.Errorf("ReadFile accepted %q", path)
		}
		if _, err := client.SearchFiles(ctx, &pb.SearchFilesRequest{Path: path, Pattern: "private"}); err == nil {
			t.Errorf("SearchFiles accepted %q", path)
		}
	}
	if _, err := client.Exec(ctx, &pb.ExecRequest{IdempotencyKey: "escape", Workdir: "link", Command: "pwd"}); err == nil {
		t.Error("Exec accepted an escaping workdir")
	}
	if _, err := client.ListFiles(ctx, &pb.ListFilesRequest{Path: "link"}); err == nil {
		t.Error("ListFiles accepted an escaping path")
	}
	contents, err := os.ReadFile(filepath.Join(outside, name))
	if err != nil || string(contents) != "private" {
		t.Fatalf("outside contents = %q, %v", contents, err)
	}
}

func TestConcurrentExecReplay(t *testing.T) {
	data := t.TempDir()
	client, _ := sandboxClient(t, data)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	req := &pb.ExecRequest{
		IdempotencyKey: "concurrent",
		Command:        "echo \"$$\" >> pids; while [[ ! -f release ]]; do sleep 0.01; done; printf done",
	}
	type execResult struct {
		response *pb.ExecResponse
		err      error
	}
	call := func() <-chan execResult {
		done := make(chan execResult, 1)
		go func() {
			response, err := client.Exec(ctx, req)
			done <- execResult{response, err}
		}()
		return done
	}
	first := call()
	pids := filepath.Join(data, "workspace", "pids")
	waitForPID(t, ctx, pids)
	second := call()
	if _, err := client.WriteFile(ctx, &pb.WriteFileRequest{Path: "release"}); err != nil {
		t.Fatal(err)
	}
	a, b := <-first, <-second
	if a.err != nil || b.err != nil || a.response.GetStdout() != "done" || !proto.Equal(a.response, b.response) {
		t.Fatalf("concurrent responses = %v, %v", a, b)
	}
	starts, err := os.ReadFile(pids)
	if err != nil || bytes.Count(starts, []byte{'\n'}) != 1 {
		t.Fatalf("expected one command start, got %q, %v", starts, err)
	}
}

func TestWriteFileAndEditFileReplay(t *testing.T) {
	data := t.TempDir()
	client, _ := sandboxClient(t, data)
	ctx := t.Context()

	const path = "notes/log.txt"
	fullPath := filepath.Join(data, "workspace", path)

	// 1. Write initial content with an idempotency key.
	initResp, err := client.WriteFile(ctx, &pb.WriteFileRequest{
		Path:           path,
		Content:        "header\n",
		IdempotencyKey: "../../turn-1:1:init",
	})
	if err != nil || initResp.GetBytesWritten() != 7 || initResp.GetResolvedPath() != fullPath {
		t.Fatalf("initial WriteFile = %v, %v", initResp, err)
	}

	// 2. Append with an idempotency key; replay on same client and restarted daemon must write only once.
	appendReq := &pb.WriteFileRequest{
		Path:           path,
		Content:        "entry-1\n",
		Append:         true,
		IdempotencyKey: "turn-1:2:append-1",
	}
	firstAppend, err := client.WriteFile(ctx, appendReq)
	if err != nil || firstAppend.GetBytesWritten() != 8 || firstAppend.GetResolvedPath() != fullPath {
		t.Fatalf("first append WriteFile = %v, %v", firstAppend, err)
	}

	restarted, _ := sandboxClient(t, data)
	for _, c := range []pb.SandboxServiceClient{client, restarted} {
		replay, err := c.WriteFile(ctx, appendReq)
		if err != nil || !proto.Equal(firstAppend, replay) {
			t.Fatalf("append replay = %v, %v (want %v)", replay, err, firstAppend)
		}
	}
	gotBytes, err := os.ReadFile(fullPath)
	if err != nil || string(gotBytes) != "header\nentry-1\n" {
		t.Fatalf("contents after append replay = %q, %v", gotBytes, err)
	}

	// 3. Different idempotency key executes normally and appends a second line.
	secondAppend, err := client.WriteFile(ctx, &pb.WriteFileRequest{
		Path:           path,
		Content:        "entry-2\n",
		Append:         true,
		IdempotencyKey: "turn-1:3:append-2",
	})
	if err != nil || secondAppend.GetBytesWritten() != 8 {
		t.Fatalf("second append WriteFile = %v, %v", secondAppend, err)
	}
	gotBytes, err = os.ReadFile(fullPath)
	if err != nil || string(gotBytes) != "header\nentry-1\nentry-2\n" {
		t.Fatalf("contents after distinct append = %q, %v", gotBytes, err)
	}

	// 4. EditFile replacing unique target; replay must return cached success rather than FailedPrecondition.
	editReq := &pb.EditFileRequest{
		Path:           path,
		OldText:        "entry-1",
		NewText:        "ENTRY-ONE",
		IdempotencyKey: "turn-1:4:edit-1",
	}
	firstEdit, err := client.EditFile(ctx, editReq)
	if err != nil || firstEdit.GetReplacements() != 1 || firstEdit.GetResolvedPath() != fullPath {
		t.Fatalf("first EditFile = %v, %v", firstEdit, err)
	}
	for _, c := range []pb.SandboxServiceClient{client, restarted} {
		replay, err := c.EditFile(ctx, editReq)
		if err != nil || !proto.Equal(firstEdit, replay) {
			t.Fatalf("edit replay = %v, %v (want %v)", replay, err, firstEdit)
		}
	}
	gotBytes, err = os.ReadFile(fullPath)
	if err != nil || string(gotBytes) != "header\nENTRY-ONE\nentry-2\n" {
		t.Fatalf("contents after edit replay = %q, %v", gotBytes, err)
	}

	// 5. EditFile where NewText contains OldText must not double-apply on replay.
	selfMatchEdit := &pb.EditFileRequest{
		Path:           path,
		OldText:        "entry-2",
		NewText:        "entry-2-updated",
		IdempotencyKey: "turn-1:5:edit-2",
	}
	firstSelfEdit, err := client.EditFile(ctx, selfMatchEdit)
	if err != nil || firstSelfEdit.GetReplacements() != 1 {
		t.Fatalf("self-matching EditFile = %v, %v", firstSelfEdit, err)
	}
	replaySelfEdit, err := restarted.EditFile(ctx, selfMatchEdit)
	if err != nil || !proto.Equal(firstSelfEdit, replaySelfEdit) {
		t.Fatalf("self-matching edit replay = %v, %v", replaySelfEdit, err)
	}
	gotBytes, err = os.ReadFile(fullPath)
	if err != nil || string(gotBytes) != "header\nENTRY-ONE\nentry-2-updated\n" {
		t.Fatalf("contents after self-matching edit replay = %q, %v", gotBytes, err)
	}

	// 6. Different EditFile idempotency key executes normally.
	thirdEdit, err := client.EditFile(ctx, &pb.EditFileRequest{
		Path:           path,
		OldText:        "entry-2-updated",
		NewText:        "ENTRY-TWO",
		IdempotencyKey: "turn-1:6:edit-3",
	})
	if err != nil || thirdEdit.GetReplacements() != 1 {
		t.Fatalf("distinct EditFile = %v, %v", thirdEdit, err)
	}
	gotBytes, err = os.ReadFile(fullPath)
	if err != nil || string(gotBytes) != "header\nENTRY-ONE\nENTRY-TWO\n" {
		t.Fatalf("contents after distinct edit = %q, %v", gotBytes, err)
	}

	// 7. Same idempotency key across WriteFile and EditFile does not collide.
	const sharedKey = "turn-1:7:shared"
	if _, err := client.WriteFile(ctx, &pb.WriteFileRequest{
		Path:           path,
		Content:        "tail\n",
		Append:         true,
		IdempotencyKey: sharedKey,
	}); err != nil {
		t.Fatalf("WriteFile with shared key: %v", err)
	}
	if editRes, err := client.EditFile(ctx, &pb.EditFileRequest{
		Path:           path,
		OldText:        "tail",
		NewText:        "TAIL",
		IdempotencyKey: sharedKey,
	}); err != nil || editRes.GetReplacements() != 1 {
		t.Fatalf("EditFile with shared key = %v, %v", editRes, err)
	}
	gotBytes, err = os.ReadFile(fullPath)
	if err != nil || string(gotBytes) != "header\nENTRY-ONE\nENTRY-TWO\nTAIL\n" {
		t.Fatalf("contents after shared-key write+edit = %q, %v", gotBytes, err)
	}

	// 8. Deterministic domain errors are cached per idempotency key.
	missReq := &pb.EditFileRequest{
		Path:           path,
		OldText:        "not-present-yet",
		NewText:        "replaced",
		IdempotencyKey: "turn-1:8:edit-miss",
	}
	_, firstErr := client.EditFile(ctx, missReq)
	if status.Code(firstErr) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition, got %v", firstErr)
	}
	if _, err := client.WriteFile(ctx, &pb.WriteFileRequest{
		Path:           path,
		Content:        "not-present-yet\n",
		Append:         true,
		IdempotencyKey: "turn-1:9:add-target",
	}); err != nil {
		t.Fatal(err)
	}
	_, replayErr := restarted.EditFile(ctx, missReq)
	if status.Code(replayErr) != codes.FailedPrecondition || status.Convert(replayErr).Message() != status.Convert(firstErr).Message() {
		t.Fatalf("expected cached FailedPrecondition %v, got %v", firstErr, replayErr)
	}
}
