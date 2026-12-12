package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"guild.dev/server/pkg/harnesspb"
)

const (
	defaultBashTimeoutSeconds = 60
	minBashTimeoutSeconds     = 1
	maxBashTimeoutSeconds     = 300
	maxSandboxOutputBytes     = 64 * 1024

	defaultReadFileLines     = 400
	defaultListFilesMaxDepth = 3
	minListFilesMaxDepth     = 1
	maxListFilesMaxDepth     = 10
	defaultListFilesLimit    = 200
	minListFilesLimit        = 1
	maxListFilesLimit        = 1000
	defaultSearchFilesLimit  = 100
	minSearchFilesLimit      = 1
	maxSearchFilesLimit      = 500
	maxSearchFileSizeBytes   = 2 * 1024 * 1024
	maxSearchLineBytes       = 1024 * 1024
	maxSearchLineChars       = 500
	defaultSearchTimeout     = 30 * time.Second
)

var errWalkLimitReached = errors.New("walk limit reached")

// sandboxToolDefs returns the OpenAI tool definitions for the 6 local sandbox tools.
func sandboxToolDefs() []OpenAIToolDef {
	return []OpenAIToolDef{
		bashToolDef(),
		readFileToolDef(),
		writeFileToolDef(),
		editFileToolDef(),
		listFilesToolDef(),
		searchFilesToolDef(),
	}
}

func bashToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "bash",
			Description: "Execute a shell command in the local sandbox via bash -lc (with Python 3, git, ripgrep, jq, sqlite3, and Node.js available).",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"command": {"type": "string", "description": "Shell command to execute."},
					"workdir": {"type": "string", "description": "Optional working directory (relative paths resolve against the workspace directory)."},
					"timeout_seconds": {"type": "integer", "description": "Command timeout in seconds (default 60, range 1-300).", "minimum": 1, "maximum": 300}
				},
				"required": ["command"]
			}`),
		},
	}
}

func readFileToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "read_file",
			Description: "Read a file from the local sandbox with 1-indexed line numbers (default up to 400 lines / 64 KiB).",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "File path (relative paths resolve against the workspace directory)."},
					"start_line": {"type": "integer", "description": "1-based inclusive start line (default 1).", "minimum": 1},
					"end_line": {"type": "integer", "description": "1-based inclusive end line (default start_line + 399).", "minimum": 1}
				},
				"required": ["path"]
			}`),
		},
	}
}

func writeFileToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "write_file",
			Description: "Create, overwrite, or append to a file in the local sandbox, creating parent directories automatically.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "File path (relative paths resolve against the workspace directory)."},
					"content": {"type": "string", "description": "Text content to write."},
					"append": {"type": "boolean", "description": "Append to existing file instead of overwriting (default false)."}
				},
				"required": ["path", "content"]
			}`),
		},
	}
}

func editFileToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "edit_file",
			Description: "Perform exact string replacement in a local file. Fails if old_text is not found or matches multiple times unless replace_all is true.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "File path (relative paths resolve against the workspace directory)."},
					"old_text": {"type": "string", "description": "Exact existing text to replace."},
					"new_text": {"type": "string", "description": "Replacement text."},
					"replace_all": {"type": "boolean", "description": "Replace all occurrences instead of requiring a unique match (default false)."}
				},
				"required": ["path", "old_text", "new_text"]
			}`),
		},
	}
}

func listFilesToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "list_files",
			Description: "List files and directories under a local path (skipping .git and node_modules).",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "Directory path (defaults to workspace directory)."},
					"max_depth": {"type": "integer", "description": "Maximum directory depth (default 3, range 1-10).", "minimum": 1, "maximum": 10},
					"limit": {"type": "integer", "description": "Maximum entries to return (default 200, range 1-1000).", "minimum": 1, "maximum": 1000}
				}
			}`),
		},
	}
}

func searchFilesToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "search_files",
			Description: "Search for a regex or text pattern across local files, returning relpath:line:text matches.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"pattern": {"type": "string", "description": "Regex or text pattern to search for."},
					"path": {"type": "string", "description": "Directory or file path to search (defaults to workspace directory)."},
					"glob": {"type": "string", "description": "Optional filename glob filter (e.g. '*.py', '*.go')."},
					"limit": {"type": "integer", "description": "Maximum matches to return (default 100, range 1-500).", "minimum": 1, "maximum": 500}
				},
				"required": ["pattern"]
			}`),
		},
	}
}

func uploadFileToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "upload_file",
			Description: "Upload a file from the local sandbox workspace to Guild so it is attached to the reply as a downloadable file for the user.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"path": {"type": "string", "description": "Path to the file inside the workspace directory to upload."},
					"filename": {"type": "string", "description": "Optional download filename presented to the user (defaults to the file's basename)."},
					"content_type": {"type": "string", "description": "Optional MIME content type (inferred automatically from extension/bytes when omitted)."}
				},
				"required": ["path"]
			}`),
		},
	}
}

func (s *HarnessServer) sandboxPromptHint(uploadEnabled bool) string {
	if s.disableSandboxTools {
		return ""
	}
	if uploadEnabled {
		return fmt.Sprintf(
			"Local sandbox workspace: %s — you have persistent local tools (`bash`, Python 3, `read_file`, `write_file`, `edit_file`, `list_files`, `search_files`, `upload_file`) for running commands, scripts, managing files, and delivering generated files back to the user with `upload_file`.",
			s.workspaceDir,
		)
	}
	return fmt.Sprintf(
		"Local sandbox workspace: %s — you have persistent local tools (`bash`, Python 3, `read_file`, `write_file`, `edit_file`, `list_files`, `search_files`) for running commands, scripts, and managing files.",
		s.workspaceDir,
	)
}

func (s *HarnessServer) resolveSandboxPath(rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return s.workspaceDir
	}
	if filepath.IsAbs(trimmed) {
		return filepath.Clean(trimmed)
	}
	return filepath.Clean(filepath.Join(s.workspaceDir, trimmed))
}

func writeSandboxFile(fullPath string, data []byte, perm os.FileMode, appendMode bool) error {
	dir := filepath.Dir(fullPath)
	base := filepath.Base(fullPath)
	if base == "" || base == "." || base == ".." || base == string(filepath.Separator) {
		return fmt.Errorf("invalid target filename %q", fullPath)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	flags := os.O_CREATE | os.O_WRONLY
	if appendMode {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	f, err := root.OpenFile(base, flags, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func emitSandboxToolError(turn *turnExecution, tc LLMToolCall, startTime time.Time, msg string, extra map[string]any) string {
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       true,
			ResultSummary: truncateSummary(msg),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	body := map[string]any{"error": msg}
	for k, v := range extra {
		body[k] = v
	}
	payload, _ := json.Marshal(body)
	return string(payload)
}

// cappedBuffer is a concurrency-safe io.Writer that retains up to maxBytes and
// continues draining subsequent writes without blocking child processes.
type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	maxBytes  int
	truncated bool
}

func newCappedBuffer(maxBytes int) *cappedBuffer {
	return &cappedBuffer{maxBytes: maxBytes}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.maxBytes {
		rem := b.maxBytes - b.buf.Len()
		if len(p) <= rem {
			_, _ = b.buf.Write(p)
		} else {
			_, _ = b.buf.Write(p[:rem])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *cappedBuffer) Result() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String(), b.truncated
}

func killProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Kill(-pid, syscall.SIGKILL)
}

func (s *HarnessServer) handleBashTool(ctx context.Context, turn *turnExecution, tc LLMToolCall) (string, bool) {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "bash",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	startTime := time.Now()

	var parsed struct {
		Command        string `json:"command"`
		Workdir        string `json:"workdir"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("invalid bash arguments: %v", err), map[string]any{"exit_code": -1}), false
	}
	if strings.TrimSpace(parsed.Command) == "" {
		return emitSandboxToolError(turn, tc, startTime, "command is required", map[string]any{"exit_code": -1}), false
	}

	workdir := s.resolveSandboxPath(parsed.Workdir)
	if workdir == s.workspaceDir {
		_ = os.MkdirAll(workdir, 0o755)
	}
	if info, err := os.Stat(workdir); err != nil || !info.IsDir() {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("invalid workdir %q: directory does not exist", workdir), map[string]any{"exit_code": -1}), false
	}

	timeoutSec := parsed.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = defaultBashTimeoutSeconds
	}
	if timeoutSec < minBashTimeoutSeconds {
		timeoutSec = minBashTimeoutSeconds
	}
	if timeoutSec > maxBashTimeoutSeconds {
		timeoutSec = maxBashTimeoutSeconds
	}

	shellPath, err := exec.LookPath("bash")
	shellArgs := []string{"-c", parsed.Command}
	if err != nil {
		shellPath = "/bin/sh"
		shellArgs = []string{"-c", parsed.Command}
	}

	cmd := exec.Command(shellPath, shellArgs...)
	cmd.Dir = workdir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	outBuf := newCappedBuffer(maxSandboxOutputBytes)
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf

	if err := cmd.Start(); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("failed to start command: %v", err), map[string]any{"exit_code": -1}), false
	}

	pid := cmd.Process.Pid
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	timer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer timer.Stop()

	var (
		waitErr  error
		timedOut bool
	)
	select {
	case waitErr = <-waitDone:
	case <-timer.C:
		timedOut = true
		killProcessGroup(pid)
		select {
		case waitErr = <-waitDone:
		case <-time.After(2 * time.Second):
		}
	case <-ctx.Done():
		killProcessGroup(pid)
		select {
		case <-waitDone:
		case <-time.After(1 * time.Second):
		}
		return "", true
	}

	output, truncated := outBuf.Result()
	if truncated {
		if strings.HasSuffix(output, "\n") || output == "" {
			output += "[truncated]"
		} else {
			output += "\n[truncated]"
		}
	}

	exitCode := 0
	if timedOut {
		exitCode = -1
		timeoutNote := fmt.Sprintf("[command timed out after %ds]", timeoutSec)
		if output == "" {
			output = timeoutNote
		} else if strings.HasSuffix(output, "\n") {
			output += timeoutNote
		} else {
			output += "\n" + timeoutNote
		}
	} else if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
			if output == "" {
				output = waitErr.Error()
			}
		}
	}

	isErr := timedOut || exitCode != 0
	resObj := map[string]any{
		"exit_code": exitCode,
		"output":    output,
	}
	if timedOut {
		resObj["timed_out"] = true
	}
	payload, _ := json.Marshal(resObj)

	summary := output
	if summary == "" {
		summary = fmt.Sprintf("exit_code=%d", exitCode)
	}
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       isErr,
			ResultSummary: truncateSummary(summary),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	return string(payload), false
}

func (s *HarnessServer) handleReadFileTool(turn *turnExecution, tc LLMToolCall) string {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "read_file",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	startTime := time.Now()

	var parsed struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("invalid read_file arguments: %v", err), nil)
	}
	if strings.TrimSpace(parsed.Path) == "" {
		return emitSandboxToolError(turn, tc, startTime, "path is required", nil)
	}

	fullPath := s.resolveSandboxPath(parsed.Path)
	info, err := os.Stat(fullPath)
	if err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("read_file %q: %v", fullPath, err), nil)
	}
	if info.IsDir() {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("path %q is a directory, not a file", fullPath), nil)
	}

	startLine := parsed.StartLine
	if startLine <= 0 {
		startLine = 1
	}
	endLine := parsed.EndLine
	if endLine <= 0 {
		endLine = startLine + defaultReadFileLines - 1
	}
	if endLine < startLine {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("end_line (%d) must be >= start_line (%d)", endLine, startLine), nil)
	}

	var result string
	if info.Size() == 0 {
		result = fmt.Sprintf("File: %s (0 lines, empty)\n", fullPath)
	} else {
		f, err := os.Open(fullPath)
		if err != nil {
			return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("read_file %q: %v", fullPath, err), nil)
		}
		defer f.Close()

		br := bufio.NewReaderSize(f, 32*1024)
		lineNo := 0
		for lineNo < startLine-1 {
			_, _, eof, err := readNextLineBounded(br, 0)
			if err != nil {
				return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("read_file %q: %v", fullPath, err), nil)
			}
			if eof {
				break
			}
			lineNo++
		}

		var body strings.Builder
		truncated := false
		shownEnd := startLine - 1
		reachedEOF := false

		if lineNo < startLine-1 {
			reachedEOF = true
		} else {
			for cur := startLine; cur <= endLine; cur++ {
				remBudget := maxSandboxOutputBytes - body.Len()
				if remBudget <= 0 {
					truncated = true
					break
				}
				line, lineTruncated, eof, err := readNextLineBounded(br, remBudget)
				if err != nil {
					return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("read_file %q: %v", fullPath, err), nil)
				}
				if eof {
					reachedEOF = true
					break
				}
				lineNo = cur
				var formatted string
				if lineTruncated {
					formatted = fmt.Sprintf("%d: %s... [line truncated]\n", cur, line)
					truncated = true
				} else {
					formatted = fmt.Sprintf("%d: %s\n", cur, line)
				}
				if body.Len()+len(formatted) > maxSandboxOutputBytes {
					if body.Len() == 0 {
						rem := maxSandboxOutputBytes
						if rem > len(formatted) {
							rem = len(formatted)
						}
						chunk := formatted[:rem]
						if !strings.HasSuffix(chunk, "\n") {
							chunk += "\n"
						}
						body.WriteString(chunk)
						shownEnd = cur
					}
					truncated = true
					break
				}
				body.WriteString(formatted)
				shownEnd = cur
				if lineTruncated {
					break
				}
			}
		}

		if shownEnd < startLine {
			result = fmt.Sprintf("File: %s (total %d lines; start_line %d is past end of file)\n", fullPath, lineNo, startLine)
		} else {
			if !reachedEOF && !truncated {
				if _, peekErr := br.Peek(1); errors.Is(peekErr, io.EOF) {
					reachedEOF = true
				}
			}
			var out strings.Builder
			if reachedEOF {
				fmt.Fprintf(&out, "File: %s (lines %d-%d of %d)\n", fullPath, startLine, shownEnd, lineNo)
			} else {
				fmt.Fprintf(&out, "File: %s (lines %d-%d, more lines follow)\n", fullPath, startLine, shownEnd)
			}
			out.WriteString(body.String())
			if truncated {
				out.WriteString("[truncated]\n")
			}
			result = out.String()
		}
	}

	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       false,
			ResultSummary: truncateSummary(result),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	return result
}

// readNextLineBounded streams a single line from br using ReadSlice('\n'), retaining at most
// maxLineBytes in memory and discarding any excess bytes on oversized lines without allocating.
// When maxLineBytes <= 0, the line is skipped with zero buffering.
func readNextLineBounded(br *bufio.Reader, maxLineBytes int) (line string, lineTruncated bool, eof bool, err error) {
	var buf strings.Builder
	sawAnyBytes := false

	for {
		frag, rerr := br.ReadSlice('\n')
		if len(frag) > 0 {
			sawAnyBytes = true
			data := frag
			hasLF := false
			if rerr == nil && data[len(data)-1] == '\n' {
				hasLF = true
				data = data[:len(data)-1]
			}
			if maxLineBytes > 0 && len(data) > 0 {
				if !lineTruncated {
					rem := maxLineBytes - buf.Len()
					if rem > 0 {
						if len(data) <= rem {
							buf.Write(data)
						} else {
							buf.Write(data[:rem])
							lineTruncated = true
						}
					} else {
						lineTruncated = true
					}
				}
			}
			_ = hasLF
		}
		if rerr == nil {
			s := buf.String()
			if !lineTruncated {
				s = strings.TrimSuffix(s, "\r")
			}
			return s, lineTruncated, false, nil
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			if !sawAnyBytes {
				return "", false, true, nil
			}
			s := buf.String()
			if !lineTruncated {
				s = strings.TrimSuffix(s, "\r")
			}
			return s, lineTruncated, false, nil
		}
		return "", false, false, rerr
	}
}

func (s *HarnessServer) handleWriteFileTool(turn *turnExecution, tc LLMToolCall) string {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "write_file",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	startTime := time.Now()

	var parsed struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		Append  bool   `json:"append"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("invalid write_file arguments: %v", err), nil)
	}
	if strings.TrimSpace(parsed.Path) == "" {
		return emitSandboxToolError(turn, tc, startTime, "path is required", nil)
	}

	fullPath := s.resolveSandboxPath(parsed.Path)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("create parent directories for %q: %v", fullPath, err), nil)
	}

	data := []byte(parsed.Content)
	if err := writeSandboxFile(fullPath, data, 0o644, parsed.Append); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("write %q: %v", fullPath, err), nil)
	}

	payload, _ := json.Marshal(map[string]any{
		"ok":            true,
		"path":          fullPath,
		"bytes_written": len(data),
		"append":        parsed.Append,
	})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       false,
			ResultSummary: string(payload),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	return string(payload)
}

func (s *HarnessServer) handleEditFileTool(turn *turnExecution, tc LLMToolCall) string {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "edit_file",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	startTime := time.Now()

	var parsed struct {
		Path       string `json:"path"`
		OldText    string `json:"old_text"`
		NewText    string `json:"new_text"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("invalid edit_file arguments: %v", err), nil)
	}
	if strings.TrimSpace(parsed.Path) == "" {
		return emitSandboxToolError(turn, tc, startTime, "path is required", nil)
	}
	if parsed.OldText == "" {
		return emitSandboxToolError(turn, tc, startTime, "old_text must be non-empty", nil)
	}

	fullPath := s.resolveSandboxPath(parsed.Path)
	info, err := os.Stat(fullPath)
	if err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("edit_file %q: %v", fullPath, err), nil)
	}
	if info.IsDir() {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("path %q is a directory, not a file", fullPath), nil)
	}

	raw, err := os.ReadFile(fullPath)
	if err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("read %q: %v", fullPath, err), nil)
	}

	original := string(raw)
	count := strings.Count(original, parsed.OldText)
	if count == 0 {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("old_text not found in %s", fullPath), nil)
	}
	if count > 1 && !parsed.ReplaceAll {
		return emitSandboxToolError(
			turn,
			tc,
			startTime,
			fmt.Sprintf("old_text matched %d occurrences in %s; provide more context or set replace_all=true", count, fullPath),
			nil,
		)
	}

	var updated string
	if parsed.ReplaceAll {
		updated = strings.ReplaceAll(original, parsed.OldText, parsed.NewText)
	} else {
		updated = strings.Replace(original, parsed.OldText, parsed.NewText, 1)
	}

	perm := info.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	if err := writeSandboxFile(fullPath, []byte(updated), perm, false); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("write %q: %v", fullPath, err), nil)
	}

	payload, _ := json.Marshal(map[string]any{
		"ok":            true,
		"path":          fullPath,
		"replacements":  count,
		"bytes_written": len(updated),
	})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       false,
			ResultSummary: string(payload),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	return string(payload)
}

func (s *HarnessServer) handleListFilesTool(turn *turnExecution, tc LLMToolCall) string {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "list_files",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	startTime := time.Now()

	var parsed struct {
		Path     string `json:"path"`
		MaxDepth int    `json:"max_depth"`
		Limit    int    `json:"limit"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("invalid list_files arguments: %v", err), nil)
	}

	root := s.resolveSandboxPath(parsed.Path)
	if root == s.workspaceDir {
		_ = os.MkdirAll(root, 0o755)
	}
	info, err := os.Stat(root)
	if err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("list_files %q: %v", root, err), nil)
	}
	if !info.IsDir() {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("path %q is not a directory", root), nil)
	}

	maxDepth := parsed.MaxDepth
	if maxDepth <= 0 {
		maxDepth = defaultListFilesMaxDepth
	}
	if maxDepth < minListFilesMaxDepth {
		maxDepth = minListFilesMaxDepth
	}
	if maxDepth > maxListFilesMaxDepth {
		maxDepth = maxListFilesMaxDepth
	}

	limit := parsed.Limit
	if limit <= 0 {
		limit = defaultListFilesLimit
	}
	if limit < minListFilesLimit {
		limit = minListFilesLimit
	}
	if limit > maxListFilesLimit {
		limit = maxListFilesLimit
	}

	entries := make([]string, 0)
	truncated := false
	walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil || rel == "." {
			return nil
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		relSlash := filepath.ToSlash(rel)
		depth := strings.Count(relSlash, "/") + 1
		if depth > maxDepth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if len(entries) >= limit {
			truncated = true
			return errWalkLimitReached
		}
		if d.IsDir() {
			entries = append(entries, relSlash+"/")
			if depth == maxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		entries = append(entries, relSlash)
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, errWalkLimitReached) {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("list_files %q: %v", root, walkErr), nil)
	}

	payload, _ := json.Marshal(map[string]any{
		"path":      root,
		"count":     len(entries),
		"truncated": truncated,
		"entries":   entries,
	})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       false,
			ResultSummary: truncateSummary(string(payload)),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	return string(payload)
}

func (s *HarnessServer) handleSearchFilesTool(ctx context.Context, turn *turnExecution, tc LLMToolCall) (string, bool) {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "search_files",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	startTime := time.Now()

	var parsed struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Glob    string `json:"glob"`
		Limit   int    `json:"limit"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("invalid search_files arguments: %v", err), nil), false
	}
	if strings.TrimSpace(parsed.Pattern) == "" {
		return emitSandboxToolError(turn, tc, startTime, "pattern is required", nil), false
	}

	target := s.resolveSandboxPath(parsed.Path)
	if target == s.workspaceDir {
		_ = os.MkdirAll(target, 0o755)
	}
	info, err := os.Stat(target)
	if err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("search_files %q: %v", target, err), nil), false
	}

	limit := parsed.Limit
	if limit <= 0 {
		limit = defaultSearchFilesLimit
	}
	if limit < minSearchFilesLimit {
		limit = minSearchFilesLimit
	}
	if limit > maxSearchFilesLimit {
		limit = maxSearchFilesLimit
	}

	var (
		matches   []string
		truncated bool
		searchErr error
	)
	if rgPath, err := exec.LookPath("rg"); err == nil {
		matches, truncated, searchErr = searchFilesRG(ctx, rgPath, target, info.IsDir(), parsed.Pattern, strings.TrimSpace(parsed.Glob), limit)
	} else {
		matches, truncated, searchErr = searchFilesGo(ctx, target, info.IsDir(), parsed.Pattern, strings.TrimSpace(parsed.Glob), limit)
	}
	if searchErr != nil {
		if errors.Is(searchErr, context.Canceled) && ctx.Err() != nil {
			return "", true
		}
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("search_files failed: %v", searchErr), nil), false
	}

	if matches == nil {
		matches = []string{}
	}
	payload, _ := json.Marshal(map[string]any{
		"path":        target,
		"pattern":     parsed.Pattern,
		"match_count": len(matches),
		"truncated":   truncated,
		"matches":     matches,
	})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       false,
			ResultSummary: truncateSummary(string(payload)),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	return string(payload), false
}

func searchFilesRG(ctx context.Context, rgPath, target string, isDir bool, pattern, globPattern string, limit int) ([]string, bool, error) {
	args := []string{
		"--line-number",
		"--no-heading",
		"--color=never",
		"--with-filename",
		"--glob", "!.git/**",
		"--glob", "!node_modules/**",
	}
	if globPattern != "" {
		args = append(args, "--glob", globPattern)
	}
	dir := target
	searchArg := "."
	if !isDir {
		dir = filepath.Dir(target)
		searchArg = filepath.Base(target)
	}
	args = append(args, "--", pattern, searchArg)

	cmd := exec.Command(rgPath, args...)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdoutBuf := newCappedBuffer(maxSandboxOutputBytes * 2)
	stderrBuf := newCappedBuffer(8 * 1024)
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	pid := cmd.Process.Pid
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	timer := time.NewTimer(defaultSearchTimeout)
	defer timer.Stop()

	var waitErr error
	select {
	case waitErr = <-waitDone:
	case <-timer.C:
		killProcessGroup(pid)
		select {
		case <-waitDone:
		case <-time.After(1 * time.Second):
		}
		return nil, false, fmt.Errorf("search timed out after %s", defaultSearchTimeout)
	case <-ctx.Done():
		killProcessGroup(pid)
		select {
		case <-waitDone:
		case <-time.After(1 * time.Second):
		}
		return nil, false, context.Canceled
	}

	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 1 {
			// rg exit code 1 means zero matches (not an error).
			return []string{}, false, nil
		}
		errMsg, _ := stderrBuf.Result()
		errMsg = strings.TrimSpace(errMsg)
		if errMsg != "" {
			return nil, false, errors.New(errMsg)
		}
		return nil, false, waitErr
	}

	rawOut, bufTruncated := stdoutBuf.Result()
	matches := make([]string, 0)
	truncated := bufTruncated
	totalBytes := 0
	for _, line := range strings.Split(rawOut, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		line = strings.TrimPrefix(line, "./")
		line = truncateRunes(line, maxSearchLineChars)
		if len(matches) >= limit || totalBytes+len(line) > maxSandboxOutputBytes {
			truncated = true
			break
		}
		matches = append(matches, line)
		totalBytes += len(line) + 1
	}
	return matches, truncated, nil
}

func searchFilesGo(ctx context.Context, target string, isDir bool, pattern, globPattern string, limit int) ([]string, bool, error) {
	re, reErr := regexp.Compile(pattern)
	matchLine := func(line string) bool {
		if reErr == nil {
			return re.MatchString(line)
		}
		return strings.Contains(line, pattern)
	}

	matches := make([]string, 0)
	truncated := false
	totalBytes := 0

	scanFile := func(fullPath, relDisplay string) error {
		if ctx.Err() != nil {
			return context.Canceled
		}
		info, err := os.Stat(fullPath)
		if err != nil || info.IsDir() || info.Size() > maxSearchFileSizeBytes {
			return nil
		}
		f, err := os.Open(fullPath)
		if err != nil {
			return nil
		}
		defer f.Close()

		// Quick binary check on first 512 bytes.
		var probe [512]byte
		n, _ := f.Read(probe[:])
		if bytes.IndexByte(probe[:n], 0) >= 0 {
			return nil
		}
		if _, err := f.Seek(0, 0); err != nil {
			return nil
		}

		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 0, 64*1024), maxSearchLineBytes)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			if !matchLine(line) {
				continue
			}
			entry := truncateRunes(fmt.Sprintf("%s:%d:%s", relDisplay, lineNo, line), maxSearchLineChars)
			if len(matches) >= limit || totalBytes+len(entry) > maxSandboxOutputBytes {
				truncated = true
				return errWalkLimitReached
			}
			matches = append(matches, entry)
			totalBytes += len(entry) + 1
		}
		return nil
	}

	if !isDir {
		err := scanFile(target, filepath.Base(target))
		if err != nil && !errors.Is(err, errWalkLimitReached) {
			return nil, false, err
		}
		return matches, truncated, nil
	}

	walkErr := filepath.WalkDir(target, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return context.Canceled
		}
		rel, rerr := filepath.Rel(target, p)
		if rerr != nil || rel == "." {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if globPattern != "" && !matchesSimpleGlob(globPattern, relSlash, d.Name()) {
			return nil
		}
		return scanFile(p, relSlash)
	})
	if walkErr != nil && !errors.Is(walkErr, errWalkLimitReached) {
		return nil, false, walkErr
	}
	return matches, truncated, nil
}

func matchesSimpleGlob(globPattern, relSlash, baseName string) bool {
	cleaned := strings.TrimPrefix(globPattern, "**/")
	if ok, _ := filepath.Match(cleaned, baseName); ok {
		return true
	}
	if ok, _ := filepath.Match(globPattern, relSlash); ok {
		return true
	}
	if ok, _ := filepath.Match(cleaned, relSlash); ok {
		return true
	}
	return false
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

const maxUploadFileBytes = 64 << 20

func (s *HarnessServer) handleUploadFileTool(
	ctx context.Context,
	turn *turnExecution,
	tc LLMToolCall,
	traceHeaders map[string]string,
) string {
	startTime := time.Now()
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "upload_file",
			ServerName:    "sandbox",
			ArgumentsJson: canonicalizeJSON(tc.Function.Arguments),
		},
	}})

	if turn == nil || strings.TrimSpace(turn.uploadURL) == "" {
		return emitSandboxToolError(turn, tc, startTime, "file upload is not configured for this turn", nil)
	}

	var args struct {
		Path        string `json:"path"`
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
	}
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("invalid arguments: %v", err), nil)
	}
	rawPath := strings.TrimSpace(args.Path)
	if rawPath == "" {
		return emitSandboxToolError(turn, tc, startTime, "path is required", nil)
	}

	// Confine uploads strictly to s.workspaceDir via os.OpenRoot so path traversal
	// and symlinks escaping the workspace are rejected by the kernel.
	fullPath := s.resolveSandboxPath(rawPath)
	relPath, err := filepath.Rel(s.workspaceDir, fullPath)
	if err != nil || relPath == "." || relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) || filepath.IsAbs(relPath) {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("path %q must be inside workspace %s", rawPath, s.workspaceDir), nil)
	}
	root, err := os.OpenRoot(s.workspaceDir)
	if err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("open workspace root: %v", err), nil)
	}
	defer root.Close()

	f, err := root.Open(relPath)
	if err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("open file: %v", err), nil)
	}
	info, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("stat file: %v", statErr), nil)
	}
	if info.IsDir() {
		_ = f.Close()
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("path %q is a directory, not a file", rawPath), nil)
	}
	if info.Size() > maxUploadFileBytes {
		_ = f.Close()
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("file exceeds maximum upload size (%d bytes)", maxUploadFileBytes), nil)
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxUploadFileBytes+1))
	_ = f.Close()
	if readErr != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("read file: %v", readErr), nil)
	}
	if len(data) > maxUploadFileBytes {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("file exceeds maximum upload size (%d bytes)", maxUploadFileBytes), nil)
	}

	filename := strings.TrimSpace(args.Filename)
	if filename == "" {
		filename = filepath.Base(relPath)
	}
	filename = filepath.Base(filename)
	if filename == "" || filename == "." || filename == ".." {
		filename = "output"
	}

	contentType := strings.TrimSpace(args.ContentType)
	if contentType == "" {
		if ext := filepath.Ext(filename); ext != "" {
			contentType = mime.TypeByExtension(ext)
		}
		if contentType == "" {
			if len(data) > 0 {
				contentType = http.DetectContentType(data)
			} else {
				contentType = "application/octet-stream"
			}
		}
	}

	parsedURL, err := url.Parse(strings.TrimSpace(turn.uploadURL))
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return emitSandboxToolError(turn, tc, startTime, "invalid turn upload_url", nil)
	}
	q := parsedURL.Query()
	q.Set("filename", filename)
	q.Set("content_type", contentType)
	parsedURL.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, parsedURL.String(), bytes.NewReader(data))
	if err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("build upload request: %v", err), nil)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if s.authHeader != "" {
		req.Header.Set("Authorization", s.authHeader)
	}
	for k, v := range traceHeaders {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("upload file: %v", err), nil)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return emitSandboxToolError(turn, tc, startTime, fmt.Sprintf("upload endpoint returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody))), nil)
	}

	var uploaded struct {
		ID          string `json:"id"`
		Filename    string `json:"filename"`
		ContentType string `json:"content_type"`
		SizeBytes   int64  `json:"size_bytes"`
		DownloadURL string `json:"download_url"`
	}
	_ = json.Unmarshal(respBody, &uploaded)
	if uploaded.Filename == "" {
		uploaded.Filename = filename
	}
	if uploaded.ContentType == "" {
		uploaded.ContentType = contentType
	}
	if uploaded.SizeBytes == 0 {
		uploaded.SizeBytes = int64(len(data))
	}

	artifactRef := &harnesspb.ArtifactRef{
		ArtifactId:   uploaded.ID,
		Filename:     uploaded.Filename,
		ContentType:  uploaded.ContentType,
		SizeBytes:    uploaded.SizeBytes,
		AttachmentId: uploaded.ID,
		DownloadUrl:  uploaded.DownloadURL,
	}
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ArtifactEmitted{
		ArtifactEmitted: &harnesspb.ArtifactEmitted{
			Artifact: artifactRef,
		},
	}})
	summary := fmt.Sprintf("Uploaded %s (%d bytes)", uploaded.Filename, uploaded.SizeBytes)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       false,
			ResultSummary: summary,
			Artifacts:     []*harnesspb.ArtifactRef{artifactRef},
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})

	out, _ := json.Marshal(map[string]any{
		"uploaded":     true,
		"id":           uploaded.ID,
		"filename":     uploaded.Filename,
		"content_type": uploaded.ContentType,
		"size_bytes":   uploaded.SizeBytes,
		"download_url": uploaded.DownloadURL,
	})
	return string(out)
}
