// Package sandboxd implements the workspace service of a Guild sandbox Actor.
package sandboxd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"guild.dev/server/pkg/sandboxpb"
)

type Server struct {
	sandboxpb.UnimplementedSandboxServiceServer
	workspaceDir string
	workspace    *os.Root
	idem         *os.Root
	mu           sync.Mutex
	running      map[string]*execution
	fileOps      map[string]*fileOpExecution
}

func New(dataDir, workspaceDir string) (*Server, error) {
	if workspaceDir == "" {
		workspaceDir = filepath.Join(dataDir, "workspace")
	}
	workspaceDir, err := filepath.Abs(workspaceDir)
	if err != nil {
		return nil, err
	}
	if err := ensureWritableWorkspaceDir(workspaceDir); err != nil {
		return nil, err
	}
	workspace, err := os.OpenRoot(workspaceDir)
	if err != nil {
		return nil, err
	}
	idemDir := filepath.Join(dataDir, ".idem")
	err = os.MkdirAll(idemDir, 0o700)
	if err == nil {
		var idem *os.Root
		idem, err = os.OpenRoot(idemDir)
		if err == nil {
			return &Server{
				workspaceDir: workspaceDir,
				workspace:    workspace,
				idem:         idem,
				running:      make(map[string]*execution),
				fileOps:      make(map[string]*fileOpExecution),
			}, nil
		}
	}
	_ = workspace.Close()
	return nil, err
}

// Close releases workspace handles after the gRPC server has stopped.
func (s *Server) Close() error {
	return errors.Join(s.workspace.Close(), s.idem.Close())
}

func (s *Server) GRPCServer() *grpc.Server {
	server := grpc.NewServer(
		grpc.MaxRecvMsgSize(sandboxpb.MaxMessageBytes),
		grpc.MaxSendMsgSize(sandboxpb.MaxMessageBytes),
		grpc.WaitForHandlers(true),
	)
	sandboxpb.RegisterSandboxServiceServer(server, s)
	return server
}

func (s *Server) relativePath(raw string, allowWorkspace bool) (string, error) {
	path := strings.TrimSpace(raw)
	if path == "" && !allowWorkspace {
		return "", status.Error(codes.InvalidArgument, "path is required")
	}
	if filepath.IsAbs(path) {
		var err error
		path, err = filepath.Rel(s.workspaceDir, path)
		if err != nil {
			return "", status.Error(codes.InvalidArgument, "path must be inside workspace")
		}
	}
	path = filepath.Clean(path)
	if !filepath.IsLocal(path) || (path == "." && !allowWorkspace) {
		return "", status.Error(codes.InvalidArgument, "path must be inside workspace")
	}
	return path, nil
}

func fileError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, os.ErrNotExist):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, os.ErrPermission):
		return status.Error(codes.PermissionDenied, err.Error())
	default:
		return status.Error(codes.FailedPrecondition, err.Error())
	}
}

func ensureWritableWorkspaceDir(workspaceDir string) error {
	if err := os.MkdirAll(workspaceDir, 0o750); err != nil {
		return err
	}
	if isDirWritable(workspaceDir) {
		return nil
	}
	// Self-heal an empty non-writable directory (e.g. a root-owned 0755 /data/workspace
	// pre-created by an older container WORKDIR inside a 0777 DurableDir /data mount).
	// os.Remove only removes empty directories, so existing user files are never deleted.
	if err := os.Remove(workspaceDir); err != nil {
		return fmt.Errorf("workspace dir %q is not writable and could not be recreated: %w", workspaceDir, err)
	}
	if err := os.MkdirAll(workspaceDir, 0o750); err != nil {
		return fmt.Errorf("recreate workspace dir %q: %w", workspaceDir, err)
	}
	if !isDirWritable(workspaceDir) {
		return fmt.Errorf("workspace dir %q is still not writable after recreation", workspaceDir)
	}
	return nil
}

func isDirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".guild-write-check-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}
