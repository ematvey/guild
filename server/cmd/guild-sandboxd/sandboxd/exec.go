package sandboxd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"guild.dev/server/pkg/sandboxpb"
)

const maxSandboxOutputBytes = 64 << 10

type execution struct {
	cancel   context.CancelFunc
	done     chan struct{}
	response *sandboxpb.ExecResponse
	err      error
}

func (s *Server) Exec(ctx context.Context, req *sandboxpb.ExecRequest) (*sandboxpb.ExecResponse, error) {
	key := req.GetIdempotencyKey()
	if strings.TrimSpace(key) == "" {
		return nil, status.Error(codes.InvalidArgument, "idempotency_key is required")
	}
	stem := fmt.Sprintf("%x", sha256.Sum256([]byte(key)))

	s.mu.Lock()
	if run := s.running[key]; run != nil {
		s.mu.Unlock()
		select {
		case <-run.done:
			return run.response, run.err
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		}
	}

	data, err := s.idem.ReadFile(stem + ".done")
	if !errors.Is(err, os.ErrNotExist) {
		s.mu.Unlock()
		response := new(sandboxpb.ExecResponse)
		if err == nil {
			err = proto.Unmarshal(data, response)
		}
		if err != nil {
			return nil, status.Errorf(codes.Internal, "read cached execution: %v", err)
		}
		return response, nil
	}
	_, err = s.idem.Stat(stem + ".started")
	if !errors.Is(err, os.ErrNotExist) {
		s.mu.Unlock()
		if err != nil {
			return nil, status.Errorf(codes.Internal, "check execution marker: %v", err)
		}
		return restartResponse(), nil
	}

	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return nil, status.FromContextError(err).Err()
	}
	if strings.TrimSpace(req.GetCommand()) == "" {
		s.mu.Unlock()
		return nil, status.Error(codes.InvalidArgument, "command is required")
	}
	path, err := s.relativePath(req.GetWorkdir(), true)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	dir, err := s.workspace.OpenRoot(path)
	if err != nil {
		s.mu.Unlock()
		return nil, fileError(err)
	}
	defer dir.Close()
	// Keep the validated directory open across chdir, including workspace renames.
	workdir, err := dir.Open(".")
	if err != nil {
		s.mu.Unlock()
		return nil, fileError(err)
	}
	defer workdir.Close()

	marker, err := s.idem.OpenFile(stem+".started", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		s.mu.Unlock()
		if errors.Is(err, os.ErrExist) {
			return restartResponse(), nil
		}
		return nil, status.Errorf(codes.Internal, "create execution marker: %v", err)
	}
	if err := errors.Join(marker.Sync(), marker.Close(), s.syncCache()); err != nil {
		s.mu.Unlock()
		return nil, status.Errorf(codes.Internal, "persist execution marker: %v", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &execution{cancel: cancel, done: make(chan struct{})}
	s.running[key] = run
	s.mu.Unlock()

	response := execute(runCtx, req, workdir)
	if err := s.persistResponse(stem, response); err != nil {
		run.err = status.Errorf(codes.Internal, "persist execution response: %v", err)
	} else {
		run.response = response
	}
	s.mu.Lock()
	delete(s.running, key)
	close(run.done)
	s.mu.Unlock()
	return run.response, run.err
}

func restartResponse() *sandboxpb.ExecResponse {
	return &sandboxpb.ExecResponse{
		ExitCode: -1, Interrupted: true, ErrorMessage: "command_interrupted_by_sandbox_restart",
	}
}

func (s *Server) syncCache() error {
	dir, err := s.idem.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (s *Server) persistIdemBytes(stem string, data []byte) error {
	tmp := stem + ".tmp"
	file, err := s.idem.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer s.idem.Remove(tmp)
	_, err = file.Write(data)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := s.idem.Rename(tmp, stem+".done"); err != nil {
		return err
	}
	return s.syncCache()
}

func (s *Server) persistResponse(stem string, response *sandboxpb.ExecResponse) error {
	data, err := proto.Marshal(response)
	if err != nil {
		return err
	}
	// Keep the start marker as a fallback if the completion record is lost.
	return s.persistIdemBytes(stem, data)
}

func (s *Server) CancelExec(ctx context.Context, req *sandboxpb.CancelExecRequest) (*sandboxpb.CancelExecResponse, error) {
	key := req.GetIdempotencyKey()
	if strings.TrimSpace(key) == "" {
		return nil, status.Error(codes.InvalidArgument, "idempotency_key is required")
	}
	s.mu.Lock()
	run := s.running[key]
	s.mu.Unlock()
	if run == nil {
		return &sandboxpb.CancelExecResponse{}, nil
	}

	run.cancel()
	select {
	case <-run.done:
		if run.err != nil {
			return nil, run.err
		}
		return &sandboxpb.CancelExecResponse{Cancelled: run.response.GetInterrupted()}, nil
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

func execute(ctx context.Context, req *sandboxpb.ExecRequest, workdir *os.File) *sandboxpb.ExecResponse {
	start := time.Now()
	timeout := bounded(req.GetTimeoutSeconds(), 60, 300)
	commandCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	shell, err := exec.LookPath("bash")
	if err != nil {
		shell = "/bin/sh"
	}
	cmd := exec.Command(shell, "-c", req.GetCommand())
	// The Linux child changes directory before remapping or closing inherited descriptors.
	cmd.Dir = fmt.Sprintf("/proc/self/fd/%d", workdir.Fd())
	cmd.Env = os.Environ()
	for key, value := range req.GetEnv() {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	// Leave PWD to bash, which resolves the inherited working directory.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	output := &commandOutput{remaining: maxSandboxOutputBytes}
	cmd.Stdout = output.writer(&output.stdout)
	cmd.Stderr = output.writer(&output.stderr)
	err = commandCtx.Err()
	if err == nil {
		err = cmd.Start()
	}
	if err == nil {
		wait := make(chan error, 1)
		go func() { wait <- cmd.Wait() }()
		select {
		case err = <-wait:
		case <-commandCtx.Done():
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			err = commandCtx.Err()
			// A detached descendant may still hold the output pipes open.
			select {
			case <-wait:
			case <-time.After(2 * time.Second):
			}
		}
	}
	runtime.KeepAlive(workdir)

	output.mu.Lock()
	defer output.mu.Unlock()
	response := &sandboxpb.ExecResponse{
		Stdout:     strings.ToValidUTF8(output.stdout.String(), ""),
		Stderr:     strings.ToValidUTF8(output.stderr.String(), ""),
		Truncated:  output.truncated,
		DurationMs: time.Since(start).Milliseconds(),
	}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case ctx.Err() != nil:
		response.ExitCode, response.Interrupted = -1, true
	case errors.Is(commandCtx.Err(), context.DeadlineExceeded):
		response.ExitCode, response.TimedOut = -1, true
	case errors.As(err, &exitErr):
		response.ExitCode = int32(exitErr.ExitCode())
	default:
		response.ExitCode, response.ErrorMessage = -1, err.Error()
	}
	return response
}

type commandOutput struct {
	mu             sync.Mutex
	stdout, stderr bytes.Buffer
	remaining      int
	truncated      bool
}

type outputWriter func([]byte) (int, error)

func (f outputWriter) Write(p []byte) (int, error) { return f(p) }

func (output *commandOutput) writer(buf *bytes.Buffer) outputWriter {
	return func(p []byte) (int, error) {
		output.mu.Lock()
		defer output.mu.Unlock()
		n := min(len(p), output.remaining)
		_, _ = buf.Write(p[:n])
		output.remaining -= n
		output.truncated = output.truncated || n < len(p)
		return len(p), nil
	}
}
