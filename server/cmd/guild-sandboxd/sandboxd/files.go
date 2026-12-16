package sandboxd

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"guild.dev/server/pkg/sandboxpb"
)

var errWalkLimitReached = errors.New("walk limit reached")

func bounded(value, fallback, maximum int32) int {
	if value <= 0 {
		return int(fallback)
	}
	return int(min(value, maximum))
}

func openRegular(root *os.Root, path string, flags int, perm os.FileMode) (*os.File, error) {
	// Non-blocking open allows rejecting pipes even when no peer has opened them.
	f, err := root.OpenFile(path, flags|syscall.O_NONBLOCK, perm)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%q is not a regular file", path)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func (s *Server) ReadFile(ctx context.Context, req *sandboxpb.ReadFileRequest) (*sandboxpb.ReadFileResponse, error) {
	path, err := s.relativePath(req.GetPath(), false)
	if err != nil {
		return nil, err
	}
	start := int64(max(1, req.GetStartLine()))
	end := int64(req.GetEndLine())
	if end <= 0 {
		end = start + 399
	}
	if end < start {
		return nil, status.Error(codes.InvalidArgument, "end_line must be >= start_line")
	}

	f, err := openRegular(s.workspace, path, os.O_RDONLY, 0)
	if err != nil {
		return nil, fileError(err)
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 32<<10)
	response := new(sandboxpb.ReadFileResponse)
	var content strings.Builder
	partialLine := false
	for line := int64(1); ; {
		if err := ctx.Err(); err != nil {
			return nil, fileError(err)
		}
		fragment, err := br.ReadSlice('\n')
		if len(fragment) > 0 && line >= start && line <= end {
			n := min(len(fragment), maxSandboxOutputBytes-content.Len())
			content.Write(fragment[:n])
			response.Truncated = response.Truncated || n < len(fragment)
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			partialLine = true
			continue
		}
		if err == nil || len(fragment) > 0 || partialLine {
			response.TotalLines = line
			line++
			partialLine = false
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fileError(err)
		}
	}
	response.Content = strings.ToValidUTF8(content.String(), "")
	return response, nil
}

func (s *Server) writeFile(path string, data []byte, appendMode bool) error {
	if err := s.workspace.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	flags := os.O_CREATE | os.O_WRONLY
	if appendMode {
		flags |= os.O_APPEND
	}
	f, err := openRegular(s.workspace, path, flags, 0o644)
	if err != nil {
		return err
	}
	if !appendMode {
		if err := f.Truncate(0); err != nil {
			_ = f.Close()
			return err
		}
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Sync(), f.Close())
}

type fileOpExecution struct {
	done     chan struct{}
	response proto.Message
	err      error
}

type cachedFileOutcome struct {
	Payload []byte     `json:"payload,omitempty"`
	Code    codes.Code `json:"code,omitempty"`
	Message string     `json:"message,omitempty"`
}

func isCacheableFileError(err error) bool {
	switch status.Code(err) {
	case codes.InvalidArgument, codes.NotFound, codes.FailedPrecondition, codes.PermissionDenied, codes.ResourceExhausted:
		return true
	default:
		return false
	}
}

func runIdempotentFileOp[T proto.Message](
	s *Server,
	ctx context.Context,
	op string,
	rawKey string,
	newResp func() T,
	fn func() (T, error),
) (T, error) {
	var zero T
	key := strings.TrimSpace(rawKey)
	if key == "" {
		return fn()
	}
	stem := fmt.Sprintf("%x", sha256.Sum256([]byte(op+":"+key)))

	s.mu.Lock()
	if inflight := s.fileOps[stem]; inflight != nil {
		s.mu.Unlock()
		select {
		case <-inflight.done:
			if inflight.err != nil {
				return zero, inflight.err
			}
			return proto.Clone(inflight.response).(T), nil
		case <-ctx.Done():
			return zero, status.FromContextError(ctx.Err()).Err()
		}
	}

	data, err := s.idem.ReadFile(stem + ".done")
	if !errors.Is(err, os.ErrNotExist) {
		s.mu.Unlock()
		if err != nil {
			return zero, status.Errorf(codes.Internal, "read cached %s: %v", op, err)
		}
		var outcome cachedFileOutcome
		if err := json.Unmarshal(data, &outcome); err != nil {
			return zero, status.Errorf(codes.Internal, "decode cached %s: %v", op, err)
		}
		if outcome.Code != codes.OK {
			return zero, status.Error(outcome.Code, outcome.Message)
		}
		resp := newResp()
		if err := proto.Unmarshal(outcome.Payload, resp); err != nil {
			return zero, status.Errorf(codes.Internal, "decode cached %s response: %v", op, err)
		}
		return resp, nil
	}

	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return zero, status.FromContextError(err).Err()
	}

	inflight := &fileOpExecution{done: make(chan struct{})}
	s.fileOps[stem] = inflight
	s.mu.Unlock()

	resp, opErr := fn()
	if opErr == nil {
		payload, marshalErr := proto.Marshal(resp)
		var encoded []byte
		if marshalErr == nil {
			encoded, marshalErr = json.Marshal(cachedFileOutcome{Payload: payload})
		}
		if marshalErr != nil {
			opErr = status.Errorf(codes.Internal, "marshal %s response: %v", op, marshalErr)
			resp = zero
		} else if persistErr := s.persistIdemBytes(stem, encoded); persistErr != nil {
			opErr = status.Errorf(codes.Internal, "persist %s response: %v", op, persistErr)
			resp = zero
		}
	} else if isCacheableFileError(opErr) {
		st := status.Convert(opErr)
		if encoded, marshalErr := json.Marshal(cachedFileOutcome{Code: st.Code(), Message: st.Message()}); marshalErr == nil {
			_ = s.persistIdemBytes(stem, encoded)
		}
	}

	inflight.response = resp
	inflight.err = opErr
	s.mu.Lock()
	delete(s.fileOps, stem)
	close(inflight.done)
	s.mu.Unlock()

	if opErr != nil {
		return zero, opErr
	}
	return proto.Clone(resp).(T), nil
}

func (s *Server) WriteFile(ctx context.Context, req *sandboxpb.WriteFileRequest) (*sandboxpb.WriteFileResponse, error) {
	return runIdempotentFileOp(s, ctx, "write_file", req.GetIdempotencyKey(), func() *sandboxpb.WriteFileResponse {
		return new(sandboxpb.WriteFileResponse)
	}, func() (*sandboxpb.WriteFileResponse, error) {
		path, err := s.relativePath(req.GetPath(), false)
		if err != nil {
			return nil, err
		}
		if err := s.writeFile(path, []byte(req.GetContent()), req.GetAppend()); err != nil {
			return nil, fileError(err)
		}
		return &sandboxpb.WriteFileResponse{
			BytesWritten: int64(len(req.GetContent())),
			ResolvedPath: filepath.Join(s.workspaceDir, path),
		}, nil
	})
}

func (s *Server) EditFile(ctx context.Context, req *sandboxpb.EditFileRequest) (*sandboxpb.EditFileResponse, error) {
	return runIdempotentFileOp(s, ctx, "edit_file", req.GetIdempotencyKey(), func() *sandboxpb.EditFileResponse {
		return new(sandboxpb.EditFileResponse)
	}, func() (*sandboxpb.EditFileResponse, error) {
		path, err := s.relativePath(req.GetPath(), false)
		if err != nil {
			return nil, err
		}
		if req.GetOldText() == "" {
			return nil, status.Error(codes.InvalidArgument, "old_text must be non-empty")
		}
		f, err := openRegular(s.workspace, path, os.O_RDWR, 0)
		if err != nil {
			return nil, fileError(err)
		}
		defer f.Close()
		raw, err := readAtMost(f, sandboxpb.MaxFileBytes)
		if err != nil {
			return nil, err
		}
		old, replacement := []byte(req.GetOldText()), []byte(req.GetNewText())
		count := bytes.Count(raw, old)
		if count == 0 || (count > 1 && !req.GetReplaceAll()) {
			return nil, status.Errorf(codes.FailedPrecondition, "old_text matched %d occurrences", count)
		}
		size := int64(len(raw)) + int64(count)*int64(len(replacement)-len(old))
		if size > sandboxpb.MaxFileBytes {
			return nil, status.Error(codes.ResourceExhausted, "edited file exceeds size limit")
		}
		updated := bytes.Replace(raw, old, replacement, count)
		if _, err := f.WriteAt(updated, 0); err != nil {
			return nil, fileError(err)
		}
		if err := f.Truncate(size); err != nil {
			return nil, fileError(err)
		}
		if err := f.Sync(); err != nil {
			return nil, fileError(err)
		}
		return &sandboxpb.EditFileResponse{
			Replacements: int64(count),
			ResolvedPath: filepath.Join(s.workspaceDir, path),
		}, nil
	})
}

func (s *Server) ListFiles(ctx context.Context, req *sandboxpb.ListFilesRequest) (*sandboxpb.ListFilesResponse, error) {
	path, err := s.relativePath(req.GetPath(), true)
	if err != nil {
		return nil, err
	}
	dir, err := s.workspace.OpenRoot(path)
	if err != nil {
		return nil, fileError(err)
	}
	defer dir.Close()

	depth := bounded(req.GetMaxDepth(), 3, 10)
	limit := bounded(req.GetLimit(), 200, 1000)
	response := new(sandboxpb.ListFilesResponse)
	totalBytes := 0
	err = fs.WalkDir(dir.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if path == "." {
			return err
		}
		if err != nil {
			return nil
		}
		if skipDirectory(entry) {
			return fs.SkipDir
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if len(response.Entries) >= limit || totalBytes+len(path) > maxSandboxOutputBytes {
			response.Truncated = true
			return errWalkLimitReached
		}
		totalBytes += len(path) + 1
		response.Entries = append(response.Entries, &sandboxpb.FileEntry{
			Path: strings.ToValidUTF8(path, ""), IsDir: entry.IsDir(), SizeBytes: info.Size(),
		})
		if entry.IsDir() && strings.Count(path, "/")+1 == depth {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil && !errors.Is(err, errWalkLimitReached) {
		return nil, fileError(err)
	}
	return response, nil
}

func skipDirectory(entry fs.DirEntry) bool {
	return entry.IsDir() && (entry.Name() == ".git" || entry.Name() == "node_modules")
}

func (s *Server) SearchFiles(ctx context.Context, req *sandboxpb.SearchFilesRequest) (*sandboxpb.SearchFilesResponse, error) {
	pattern := req.GetPattern()
	if strings.TrimSpace(pattern) == "" {
		return nil, status.Error(codes.InvalidArgument, "pattern is required")
	}
	path, err := s.relativePath(req.GetPath(), true)
	if err != nil {
		return nil, err
	}
	info, err := s.workspace.Stat(path)
	if err != nil {
		return nil, fileError(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	if rg, err := exec.LookPath("rg"); err == nil {
		return s.searchRipgrep(ctx, rg, path, info.IsDir(), req)
	}

	re, reErr := regexp.Compile(pattern)
	limit := bounded(req.GetLimit(), 100, 500)
	response := new(sandboxpb.SearchFilesResponse)
	totalBytes := 0
	scan := func(root *os.Root, path, display string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if glob := strings.TrimSpace(req.GetIncludeGlob()); glob != "" && !matchesSimpleGlob(glob, display, filepath.Base(display)) {
			return nil
		}
		f, err := openRegular(root, path, os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || info.Size() > 2<<20 {
			return err
		}
		reader := bufio.NewReader(io.LimitReader(f, 2<<20))
		probe, _ := reader.Peek(512)
		if bytes.IndexByte(probe, 0) >= 0 {
			return nil
		}
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for lineNumber := int64(1); scanner.Scan(); lineNumber++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			line := scanner.Text()
			if (reErr == nil && !re.MatchString(line)) || (reErr != nil && !strings.Contains(line, pattern)) {
				continue
			}
			short := truncateRunes(line, 500)
			size := len(display) + len(short)
			if len(response.Matches) >= limit || totalBytes+size > maxSandboxOutputBytes {
				response.Truncated = true
				return errWalkLimitReached
			}
			totalBytes += size + 1
			response.Truncated = response.Truncated || len(short) < len(line)
			response.Matches = append(response.Matches, &sandboxpb.SearchMatch{
				Path: strings.ToValidUTF8(display, ""), LineNumber: lineNumber, Line: strings.ToValidUTF8(short, ""),
			})
		}
		return scanner.Err()
	}

	if info.IsDir() {
		dir, openErr := s.workspace.OpenRoot(path)
		if openErr != nil {
			return nil, fileError(openErr)
		}
		defer dir.Close()
		err = fs.WalkDir(dir.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if path == "." {
				return err
			}
			if err != nil {
				return nil
			}
			if skipDirectory(entry) {
				return fs.SkipDir
			}
			if !entry.Type().IsRegular() {
				return nil
			}
			err = scan(dir, path, path)
			if errors.Is(err, errWalkLimitReached) || ctx.Err() != nil {
				return err
			}
			return nil
		})
	} else {
		err = scan(s.workspace, path, filepath.Base(path))
	}
	if err != nil && !errors.Is(err, errWalkLimitReached) {
		return nil, fileError(err)
	}
	return response, nil
}

func (s *Server) StageFile(_ context.Context, req *sandboxpb.StageFileRequest) (*sandboxpb.StageFileResponse, error) {
	raw := req.GetRelativePath()
	if !filepath.IsLocal(raw) || raw == "." || strings.Contains(raw, "\x00") {
		return nil, status.Error(codes.InvalidArgument, "relative_path must identify a file inside workspace")
	}
	path, err := s.relativePath(raw, false)
	if err != nil {
		return nil, err
	}
	if len(req.GetData()) > sandboxpb.MaxFileBytes {
		return nil, status.Error(codes.ResourceExhausted, "attachment exceeds size limit")
	}
	if err := s.writeFile(path, req.GetData(), false); err != nil {
		return nil, fileError(err)
	}
	return &sandboxpb.StageFileResponse{ResolvedPath: filepath.Join(s.workspaceDir, path), BytesWritten: int64(len(req.GetData()))}, nil
}

func (s *Server) ReadArtifact(_ context.Context, req *sandboxpb.ReadArtifactRequest) (*sandboxpb.ReadArtifactResponse, error) {
	path, err := s.relativePath(req.GetPath(), false)
	if err != nil {
		return nil, err
	}
	maxBytes := req.GetMaxBytes()
	if maxBytes <= 0 || maxBytes > sandboxpb.MaxFileBytes {
		maxBytes = sandboxpb.MaxFileBytes
	}
	f, err := openRegular(s.workspace, path, os.O_RDONLY, 0)
	if err != nil {
		return nil, fileError(err)
	}
	defer f.Close()
	data, err := readAtMost(f, maxBytes)
	if err != nil {
		return nil, err
	}
	filename := filepath.Base(path)
	contentType := mime.TypeByExtension(filepath.Ext(filename))
	if contentType == "" {
		contentType = "application/octet-stream"
		if len(data) != 0 {
			contentType = http.DetectContentType(data)
		}
	}
	return &sandboxpb.ReadArtifactResponse{
		Data: data, Filename: strings.ToValidUTF8(filename, ""), ContentType: contentType, SizeBytes: int64(len(data)),
	}, nil
}

func readAtMost(f *os.File, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fileError(err)
	}
	if int64(len(data)) > maxBytes {
		return nil, status.Error(codes.ResourceExhausted, "file exceeds size limit")
	}
	return data, nil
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
