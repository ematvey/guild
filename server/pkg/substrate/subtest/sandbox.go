package subtest

import (
	"context"

	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"guild.dev/server/pkg/sandboxpb"
	"guild.dev/server/pkg/substrate"
)

// RegisterSandboxServer registers a SandboxServiceServer for the given atespace and Actor.
func (m *MockManager) RegisterSandboxServer(atespace, actorName string, srv sandboxpb.SandboxServiceServer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sandboxes[atespace+"/"+actorName] = srv
}

func (m *MockManager) DialSandbox(ctx context.Context, atespace, actorName string) (sandboxpb.SandboxServiceClient, error) {
	client, err := m.sandboxRouter.DialSandbox(ctx, atespace, actorName)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordLocked(CallRecord{
		Method: "DialSandbox", Atespace: atespace, Name: actorName, TargetHeader: atespace + "/" + actorName,
	})
	return client, nil
}

type routerSandboxProxy struct {
	sandboxpb.UnimplementedSandboxServiceServer
	mock *MockManager
}

func (p *routerSandboxProxy) resolveTarget(ctx context.Context) (sandboxpb.SandboxServiceServer, error) {
	vals := metadata.ValueFromIncomingContext(ctx, substrate.TargetActorHeader)
	if len(vals) != 1 || vals[0] == "" {
		return nil, status.Errorf(codes.InvalidArgument, "expected one %s header", substrate.TargetActorHeader)
	}
	target := vals[0]
	p.mock.mu.Lock()
	defer p.mock.mu.Unlock()
	p.mock.observedHeaders = append(p.mock.observedHeaders, target)
	srv := p.mock.sandboxes[target]
	if srv == nil {
		return nil, status.Errorf(codes.Unavailable, "no mock sandbox registered for target %q", target)
	}
	if actor := p.mock.actors[target]; actor != nil && actor.proto.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_RUNNING {
		return nil, status.Errorf(codes.Unavailable, "sandbox actor %q is not running", target)
	}
	return srv, nil
}

func (p *routerSandboxProxy) Exec(ctx context.Context, req *sandboxpb.ExecRequest) (*sandboxpb.ExecResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.Exec(ctx, req)
}

func (p *routerSandboxProxy) CancelExec(ctx context.Context, req *sandboxpb.CancelExecRequest) (*sandboxpb.CancelExecResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.CancelExec(ctx, req)
}

func (p *routerSandboxProxy) ReadFile(ctx context.Context, req *sandboxpb.ReadFileRequest) (*sandboxpb.ReadFileResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.ReadFile(ctx, req)
}

func (p *routerSandboxProxy) WriteFile(ctx context.Context, req *sandboxpb.WriteFileRequest) (*sandboxpb.WriteFileResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.WriteFile(ctx, req)
}

func (p *routerSandboxProxy) EditFile(ctx context.Context, req *sandboxpb.EditFileRequest) (*sandboxpb.EditFileResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.EditFile(ctx, req)
}

func (p *routerSandboxProxy) ListFiles(ctx context.Context, req *sandboxpb.ListFilesRequest) (*sandboxpb.ListFilesResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.ListFiles(ctx, req)
}

func (p *routerSandboxProxy) SearchFiles(ctx context.Context, req *sandboxpb.SearchFilesRequest) (*sandboxpb.SearchFilesResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.SearchFiles(ctx, req)
}

func (p *routerSandboxProxy) StageFile(ctx context.Context, req *sandboxpb.StageFileRequest) (*sandboxpb.StageFileResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.StageFile(ctx, req)
}

func (p *routerSandboxProxy) ReadArtifact(ctx context.Context, req *sandboxpb.ReadArtifactRequest) (*sandboxpb.ReadArtifactResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.ReadArtifact(ctx, req)
}
