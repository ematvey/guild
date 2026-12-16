package subtest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"github.com/google/uuid"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/sandboxpb"
	"guild.dev/server/pkg/substrate"
)

const bufconnSize = 2 * 1024 * 1024

// CallRecord records a single Manager / Control operation for test assertions.
type CallRecord struct {
	Method       string
	Atespace     string
	Name         string
	Sync         bool
	Preview      bool
	TargetHeader string
	Timestamp    time.Time
}

type mockActor struct {
	proto        *ateapipb.Actor
	egressPolicy *ateapipb.EgressPolicy
	failCrash    bool
}

// MockManager is an in-memory Substrate Manager + bufconn atenet-router harness
// router for fast, deterministic unit and integration tests.
type MockManager struct {
	mu              sync.Mutex
	atespaces       map[string]bool
	templates       map[string]*ateapipb.ActorTemplate // key: atespace/name
	actors          map[string]*mockActor              // key: atespace/name
	everUsedActors  map[string]bool                    // enforces Substrate #2208: never reuse actor names
	calls           []CallRecord
	observedHeaders []string
	sandboxes       map[string]sandboxpb.SandboxServiceServer
	sandboxRouter   *substrate.Client

	// Failure injection knobs for testing error & rollback paths.
	FailNextEgressPolicy error
	FailNextResume       error
	CrashOnFirstResume   bool

	// In-process bufconn gRPC router simulating atenet-router.
	lis            *bufconn.Listener
	grpcServer     *grpc.Server
	routerConn     *grpc.ClientConn
	harnessMu      sync.RWMutex
	harnesses      map[string]harnesspb.HarnessServiceServer // key: atespace/actorName
	defaultHarness harnesspb.HarnessServiceServer
}

var _ substrate.Manager = (*MockManager)(nil)

// NewMockManager creates an initialized in-memory Substrate Manager with an
// embedded bufconn gRPC router ready for DialHarness.
func NewMockManager() *MockManager {
	m := &MockManager{
		atespaces:      make(map[string]bool),
		templates:      make(map[string]*ateapipb.ActorTemplate),
		actors:         make(map[string]*mockActor),
		everUsedActors: make(map[string]bool),
		sandboxes:      make(map[string]sandboxpb.SandboxServiceServer),
		harnesses:      make(map[string]harnesspb.HarnessServiceServer),
		lis:            bufconn.Listen(bufconnSize),
	}

	m.grpcServer = grpc.NewServer(grpc.MaxRecvMsgSize(sandboxpb.MaxMessageBytes), grpc.MaxSendMsgSize(sandboxpb.MaxMessageBytes))
	sandboxpb.RegisterSandboxServiceServer(m.grpcServer, &routerSandboxProxy{mock: m})
	harnesspb.RegisterHarnessServiceServer(m.grpcServer, &routerHarnessProxy{mock: m})
	go func() {
		_ = m.grpcServer.Serve(m.lis)
	}()

	conn, err := grpc.NewClient(
		"passthrough:///bufconn-atenet-router",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return m.lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		panic(fmt.Sprintf("subtest: dial bufconn router: %v", err))
	}
	m.routerConn = conn
	m.sandboxRouter, err = substrate.NewClient(substrate.ClientConfig{APIConn: conn, RouterConn: conn})
	if err != nil {
		panic(fmt.Sprintf("subtest: configure sandbox router: %v", err))
	}
	return m
}

// RegisterHarness registers an in-process HarnessServiceServer for a specific
// atespace/actorName so DialHarness routes real gRPC calls to it over bufconn.
func (m *MockManager) RegisterHarness(atespace, actorName string, srv harnesspb.HarnessServiceServer) {
	m.harnessMu.Lock()
	m.harnesses[atespace+"/"+actorName] = srv
	m.harnessMu.Unlock()
}

// SetDefaultHarness registers a fallback HarnessServiceServer used when no
// per-actor server is registered for the target actor.
func (m *MockManager) SetDefaultHarness(srv harnesspb.HarnessServiceServer) {
	m.harnessMu.Lock()
	m.defaultHarness = srv
	m.harnessMu.Unlock()
}

// Calls returns a snapshot of all recorded operations in chronological order.
func (m *MockManager) Calls() []CallRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]CallRecord, len(m.calls))
	copy(out, m.calls)
	return out
}

// ObservedTargetActorHeaders returns all `ate-target-actor` header values
// received by the in-process atenet-router proxy.
func (m *MockManager) ObservedTargetActorHeaders() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.observedHeaders))
	copy(out, m.observedHeaders)
	return out
}

// Template returns a clone of a stored ActorTemplate by atespace and name.
func (m *MockManager) Template(atespace, name string) *ateapipb.ActorTemplate {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.templates[atespace+"/"+name]
	if t == nil {
		return nil
	}
	return proto.Clone(t).(*ateapipb.ActorTemplate)
}

// EgressPolicy returns a clone of the stored "default" EgressPolicy for an Actor.
func (m *MockManager) EgressPolicy(atespace, actorName string) *ateapipb.EgressPolicy {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.actors[atespace+"/"+actorName]
	if a == nil || a.egressPolicy == nil {
		return nil
	}
	return proto.Clone(a.egressPolicy).(*ateapipb.EgressPolicy)
}

// SimulateCrash forces an existing Actor into ACTOR_STATE_CRASHED for testing
// crash-revert recovery.
func (m *MockManager) SimulateCrash(atespace, actorName, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.actors[atespace+"/"+actorName]
	if a == nil {
		return status.Errorf(codes.NotFound, "actor %s/%s not found", atespace, actorName)
	}
	a.proto.Status.State = ateapipb.ActorState_ACTOR_STATE_CRASHED
	a.proto.Status.Crash = &ateapipb.ActorCrash{Message: reason}
	return nil
}

// CreateActorWithoutPolicy exposes direct CreateActor creation for negative tests
// verifying that ResumeActor rejects Actors lacking a "default" EgressPolicy.
func (m *MockManager) CreateActorWithoutPolicy(atespace, actorName, templateName string) (*substrate.ActorHandle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createActorLocked(atespace, actorName, templateName, nil)
}

func (m *MockManager) recordLocked(rec CallRecord) {
	rec.Timestamp = time.Now()
	m.calls = append(m.calls, rec)
}

func (m *MockManager) EnsureAtespace(_ context.Context, name string) error {
	if err := substrate.ValidateDNSLabel(name); err != nil {
		return fmt.Errorf("atespace: %w", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.atespaces[name] = true
	m.recordLocked(CallRecord{Method: "EnsureAtespace", Name: name})
	return nil
}

func (m *MockManager) EnsureActorTemplate(_ context.Context, spec substrate.TemplateSpec) (string, error) {
	tmpl, err := spec.ToProto()
	if err != nil {
		return "", err
	}
	atespace := tmpl.GetMetadata().GetAtespace()
	name := tmpl.GetMetadata().GetName()
	key := atespace + "/" + name

	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.atespaces[atespace] {
		m.atespaces[atespace] = true
	}
	if _, exists := m.templates[key]; !exists {
		m.templates[key] = proto.Clone(tmpl).(*ateapipb.ActorTemplate)
	}
	m.recordLocked(CallRecord{
		Method:   "EnsureActorTemplate",
		Atespace: atespace,
		Name:     name,
		Preview:  spec.NeedsPreviewHeader(),
	})
	return name, nil
}

func (m *MockManager) createActorLocked(atespace, actorName, templateName string, selector map[string]string) (*substrate.ActorHandle, error) {
	if err := substrate.ValidateDNSLabel(atespace); err != nil {
		return nil, fmt.Errorf("atespace: %w", err)
	}
	if err := substrate.ValidateDNSLabel(actorName); err != nil {
		return nil, fmt.Errorf("actor_name: %w", err)
	}
	if err := substrate.ValidateDNSLabel(templateName); err != nil {
		return nil, fmt.Errorf("template_name: %w", err)
	}
	key := atespace + "/" + actorName
	if m.everUsedActors[key] {
		return nil, status.Errorf(codes.AlreadyExists, "actor name %q cannot be reused (Substrate #2208)", key)
	}
	if _, ok := m.templates[atespace+"/"+templateName]; !ok {
		return nil, status.Errorf(codes.NotFound, "actor template %s/%s not found", atespace, templateName)
	}

	uid := uuid.NewString()
	var sel *ateapipb.Selector
	if len(selector) > 0 {
		copied := make(map[string]string, len(selector))
		for k, v := range selector {
			copied[k] = v
		}
		sel = &ateapipb.Selector{MatchLabels: copied}
	}
	actorProto := &ateapipb.Actor{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace: atespace,
			Name:     actorName,
			Uid:      uid,
			Version:  1,
		},
		ActorTemplate: &ateapipb.ObjectRef{
			Atespace: atespace,
			Name:     templateName,
		},
		WorkerSelector: sel,
		Status: &ateapipb.ActorStatus{
			State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED,
		},
	}

	m.everUsedActors[key] = true
	m.actors[key] = &mockActor{
		proto:     actorProto,
		failCrash: m.CrashOnFirstResume,
	}
	m.recordLocked(CallRecord{
		Method:   "CreateActor",
		Atespace: atespace,
		Name:     actorName,
	})

	return &substrate.ActorHandle{
		Atespace:     atespace,
		Name:         actorName,
		UID:          uid,
		TemplateName: templateName,
		State:        ateapipb.ActorState_ACTOR_STATE_SUSPENDED,
	}, nil
}

func (m *MockManager) ProvisionActor(ctx context.Context, spec substrate.ActorSpec) (*substrate.ActorHandle, error) {
	if spec.EgressPolicy == nil {
		return nil, errors.New("egress_policy is required before resuming an actor")
	}

	actorName := substrate.GenerateActorName(spec.NamePrefix)

	m.mu.Lock()
	handle, err := m.createActorLocked(spec.Atespace, actorName, spec.TemplateName, spec.WorkerSelector)
	m.mu.Unlock()
	if err != nil {
		return nil, err
	}

	rollback := func() {
		_ = m.DeleteActor(context.Background(), spec.Atespace, actorName)
	}

	// Step 2: OnCreated callback before egress policy and ResumeActor.
	if spec.OnCreated != nil {
		if err := spec.OnCreated(ctx, handle); err != nil {
			rollback()
			return nil, fmt.Errorf("actor onCreated callback %s/%s: %w", spec.Atespace, actorName, err)
		}
	}

	// Step 3: CreateActorEgressPolicy("default", ...) BEFORE ResumeActor.
	if err := m.createActorEgressPolicy(spec.Atespace, actorName, spec.EgressPolicy); err != nil {
		rollback()
		return nil, err
	}

	// Step 4: ResumeActor (with automatic CRASHED -> RevertActor -> ResumeActor retry).
	info, err := m.ResumeActor(ctx, spec.Atespace, actorName)
	if err != nil {
		rollback()
		return nil, err
	}
	handle.State = info.State
	return handle, nil
}

func (m *MockManager) createActorEgressPolicy(atespace, actorName string, policy *ateapipb.EgressPolicy) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.FailNextEgressPolicy != nil {
		err := m.FailNextEgressPolicy
		m.FailNextEgressPolicy = nil
		return err
	}
	key := atespace + "/" + actorName
	a := m.actors[key]
	if a == nil {
		return status.Errorf(codes.NotFound, "actor %s not found", key)
	}
	cloned := proto.Clone(policy).(*ateapipb.EgressPolicy)
	if cloned.Metadata == nil {
		cloned.Metadata = &ateapipb.ResourceMetadata{}
	}
	cloned.Metadata.Atespace = atespace
	cloned.Metadata.Name = substrate.DefaultEgressPolicyName
	a.egressPolicy = cloned
	m.recordLocked(CallRecord{
		Method:   "CreateActorEgressPolicy",
		Atespace: atespace,
		Name:     actorName,
	})
	return nil
}

func (m *MockManager) GetActor(_ context.Context, atespace, name string) (*substrate.ActorInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordLocked(CallRecord{Method: "GetActor", Atespace: atespace, Name: name})
	a := m.actors[atespace+"/"+name]
	if a == nil {
		return nil, status.Errorf(codes.NotFound, "actor %s/%s not found", atespace, name)
	}
	return actorInfoCopy(a.proto), nil
}

func (m *MockManager) ResumeActor(ctx context.Context, atespace, name string) (*substrate.ActorInfo, error) {
	info, crashed, err := m.resumeOnce(atespace, name)
	if err == nil && !crashed {
		return info, nil
	}
	if crashed {
		if revertErr := m.RevertActor(ctx, atespace, name); revertErr != nil {
			return nil, revertErr
		}
		retryInfo, retryCrashed, retryErr := m.resumeOnce(atespace, name)
		if retryErr != nil {
			return nil, retryErr
		}
		if retryCrashed {
			return nil, status.Errorf(codes.FailedPrecondition, "actor %s/%s remained crashed after revert", atespace, name)
		}
		return retryInfo, nil
	}
	return nil, err
}

func (m *MockManager) resumeOnce(atespace, name string) (*substrate.ActorInfo, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.FailNextResume != nil {
		err := m.FailNextResume
		m.FailNextResume = nil
		return nil, false, err
	}

	key := atespace + "/" + name
	a := m.actors[key]
	if a == nil {
		return nil, false, status.Errorf(codes.NotFound, "actor %s not found", key)
	}
	if a.egressPolicy == nil {
		return nil, false, status.Errorf(codes.FailedPrecondition, "actor %s has no default egress policy (CreateActorEgressPolicy must precede ResumeActor)", key)
	}

	m.recordLocked(CallRecord{Method: "ResumeActor", Atespace: atespace, Name: name})

	if a.proto.Status.State == ateapipb.ActorState_ACTOR_STATE_CRASHED {
		return nil, true, status.Errorf(codes.FailedPrecondition, "actor %s is CRASHED and must be reverted first", key)
	}
	if a.failCrash {
		a.failCrash = false
		a.proto.Status.State = ateapipb.ActorState_ACTOR_STATE_CRASHED
		a.proto.Status.Crash = &ateapipb.ActorCrash{Message: "injected wakeup crash"}
		return actorInfoCopy(a.proto), true, nil
	}

	a.proto.Status.State = ateapipb.ActorState_ACTOR_STATE_RUNNING
	a.proto.Status.AssignedNode = "mock-worker-node-1"
	a.proto.Status.Crash = nil
	return actorInfoCopy(a.proto), false, nil
}

func (m *MockManager) SuspendActor(_ context.Context, atespace, name string, sync bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := atespace + "/" + name
	a := m.actors[key]
	if a == nil {
		return status.Errorf(codes.NotFound, "actor %s not found", key)
	}
	if a.proto.Status.State == ateapipb.ActorState_ACTOR_STATE_CRASHED {
		return status.Errorf(codes.FailedPrecondition, "cannot suspend crashed actor %s", key)
	}
	a.proto.Status.State = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	a.proto.Status.AssignedNode = ""
	m.recordLocked(CallRecord{Method: "SuspendActor", Atespace: atespace, Name: name, Sync: sync})
	return nil
}

func (m *MockManager) RevertActor(_ context.Context, atespace, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := atespace + "/" + name
	a := m.actors[key]
	if a == nil {
		return status.Errorf(codes.NotFound, "actor %s not found", key)
	}
	a.proto.Status.State = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	a.proto.Status.Crash = nil
	a.proto.Status.AssignedNode = ""
	m.recordLocked(CallRecord{Method: "RevertActor", Atespace: atespace, Name: name})
	return nil
}

func (m *MockManager) DeleteActor(_ context.Context, atespace, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.actors, atespace+"/"+name)
	delete(m.sandboxes, atespace+"/"+name)
	m.recordLocked(CallRecord{Method: "DeleteActor", Atespace: atespace, Name: name})
	return nil
}

func (m *MockManager) DialHarness(ctx context.Context, atespace, actorName string) (harnesspb.HarnessServiceClient, context.Context, error) {
	if atespace == "" || actorName == "" {
		return nil, nil, errors.New("atespace and actorName are required")
	}
	m.mu.Lock()
	m.recordLocked(CallRecord{
		Method:       "DialHarness",
		Atespace:     atespace,
		Name:         actorName,
		TargetHeader: atespace + "/" + actorName,
	})
	m.mu.Unlock()
	return harnesspb.NewHarnessServiceClient(m.routerConn), substrate.WithTargetActor(ctx, atespace, actorName), nil
}

func (m *MockManager) Close() error {
	var errs []error
	if m.routerConn != nil {
		if err := m.routerConn.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if m.grpcServer != nil {
		m.grpcServer.Stop()
	}
	if m.lis != nil {
		_ = m.lis.Close()
	}
	return errors.Join(errs...)
}

func actorInfoCopy(a *ateapipb.Actor) *substrate.ActorInfo {
	cloned := proto.Clone(a).(*ateapipb.Actor)
	return &substrate.ActorInfo{
		Atespace:     cloned.GetMetadata().GetAtespace(),
		Name:         cloned.GetMetadata().GetName(),
		UID:          cloned.GetMetadata().GetUid(),
		TemplateName: cloned.GetActorTemplate().GetName(),
		State:        cloned.GetStatus().GetState(),
		AssignedNode: cloned.GetStatus().GetAssignedNode(),
		CrashMessage: cloned.GetStatus().GetCrash().GetMessage(),
		Raw:          cloned,
	}
}

// routerHarnessProxy simulates Substrate's atenet-router by inspecting the
// incoming `ate-target-actor` metadata header and dispatching to the target
// actor's registered HarnessServiceServer.
type routerHarnessProxy struct {
	harnesspb.UnimplementedHarnessServiceServer
	mock *MockManager
}

func (p *routerHarnessProxy) resolveTarget(ctx context.Context) (harnesspb.HarnessServiceServer, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil, status.Error(codes.InvalidArgument, "missing incoming gRPC metadata")
	}
	vals := md.Get(substrate.TargetActorHeader)
	if len(vals) == 0 || vals[0] == "" {
		return nil, status.Errorf(codes.InvalidArgument, "missing %s metadata header", substrate.TargetActorHeader)
	}
	target := vals[0]

	p.mock.mu.Lock()
	p.mock.observedHeaders = append(p.mock.observedHeaders, target)
	p.mock.mu.Unlock()

	p.mock.harnessMu.RLock()
	srv := p.mock.harnesses[target]
	if srv == nil {
		srv = p.mock.defaultHarness
	}
	p.mock.harnessMu.RUnlock()

	if srv == nil {
		return nil, status.Errorf(codes.Unavailable, "no mock harness registered for target %q", target)
	}
	return srv, nil
}

func (p *routerHarnessProxy) GetCapabilities(ctx context.Context, req *harnesspb.GetCapabilitiesRequest) (*harnesspb.CapabilitiesResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.GetCapabilities(ctx, req)
}

func (p *routerHarnessProxy) ConfigureSession(ctx context.Context, req *harnesspb.ConfigureSessionRequest) (*harnesspb.ConfigureSessionResponse, error) {
	srv, err := p.resolveTarget(ctx)
	if err != nil {
		return nil, err
	}
	return srv.ConfigureSession(ctx, req)
}

func (p *routerHarnessProxy) RunTurn(stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) error {
	srv, err := p.resolveTarget(stream.Context())
	if err != nil {
		return err
	}
	return srv.RunTurn(stream)
}

func (p *routerHarnessProxy) ResumeStream(req *harnesspb.ResumeStreamRequest, stream grpc.ServerStreamingServer[harnesspb.ServerFrame]) error {
	srv, err := p.resolveTarget(stream.Context())
	if err != nil {
		return err
	}
	return srv.ResumeStream(req, stream)
}

// ============================================================================
// Fake ate-idp-server (ES256 OIDC Discovery + JWKS + ActorJWT / WorkerJWT minter)
// ============================================================================

type signingKey struct {
	kid string
	key *ecdsa.PrivateKey
}

// FakeIDP embeds a real HTTP server serving /.well-known/openid-configuration
// and /openid/v1/jwks with an ephemeral ECDSA P-256 signing key.
type FakeIDP struct {
	server *httptest.Server

	mu        sync.RWMutex
	active    signingKey
	keys      []signingKey
	jwksHits  int
	customIss string
}

// NewFakeIDP starts an embedded HTTP fake ate-idp-server.
func NewFakeIDP() *FakeIDP {
	return newFakeIDP(false)
}

// NewFakeIDPTLS starts an embedded HTTPS fake ate-idp-server.
func NewFakeIDPTLS() *FakeIDP {
	return newFakeIDP(true)
}

func newFakeIDP(useTLS bool) *FakeIDP {
	idp := &FakeIDP{}
	if err := idp.RotateKey(); err != nil {
		panic(fmt.Sprintf("subtest: generate ES256 key: %v", err))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", idp.handleDiscovery)
	mux.HandleFunc("/openid/v1/jwks", idp.handleJWKS)

	if useTLS {
		idp.server = httptest.NewTLSServer(mux)
	} else {
		idp.server = httptest.NewServer(mux)
	}
	return idp
}

// URL returns the base HTTP(S) URL of the fake IDP server.
func (f *FakeIDP) URL() string {
	return f.server.URL
}

// Issuer returns the issuer URL advertised in OIDC discovery and signed tokens.
func (f *FakeIDP) Issuer() string {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if f.customIss != "" {
		return f.customIss
	}
	return f.server.URL
}

// JWKSURL returns the JWKS endpoint URL.
func (f *FakeIDP) JWKSURL() string {
	return f.server.URL + "/openid/v1/jwks"
}

// Client returns an *http.Client configured to trust the fake IDP's TLS cert (if TLS).
func (f *FakeIDP) Client() *http.Client {
	return f.server.Client()
}

// JWKSHits returns how many times /openid/v1/jwks has been fetched.
func (f *FakeIDP) JWKSHits() int {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.jwksHits
}

// RotateKey generates a new ECDSA P-256 signing key and promotes it as active
// while retaining previous public keys in JWKS.
func (f *FakeIDP) RotateKey() error {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	sk := signingKey{
		kid: "ate-key-" + uuid.NewString()[:8],
		key: priv,
	}
	f.mu.Lock()
	f.active = sk
	f.keys = append(f.keys, sk)
	f.mu.Unlock()
	return nil
}

// Close shuts down the embedded fake IDP server.
func (f *FakeIDP) Close() {
	if f.server != nil {
		f.server.Close()
	}
}

// NewVerifier constructs a substrate.ActorJWTVerifier wired to this FakeIDP.
func (f *FakeIDP) NewVerifier(requiredAudience string) (*substrate.ActorJWTVerifier, error) {
	return substrate.NewActorJWTVerifier(substrate.ActorJWTVerifierConfig{
		Issuer:             f.Issuer(),
		JWKSURL:            f.JWKSURL(),
		RequiredAudience:   requiredAudience,
		HTTPClient:         f.Client(),
		MinRefreshInterval: 10 * time.Millisecond,
	})
}

// MintActorJWT signs a spec-compliant Substrate ES256 ActorJWT matching
// ateapi.v1.MintActorJwtResponse.
func (f *FakeIDP) MintActorJWT(atespace, actorName, actorUID string, audiences []string, ttl time.Duration) (string, error) {
	now := time.Now()
	claims := map[string]any{
		"iss": f.Issuer(),
		"sub": fmt.Sprintf("actor/%s/%s", atespace, actorName),
		"aud": audiences,
		"iat": now.Unix(),
		"nbf": now.Add(-5 * time.Minute).Unix(),
		"exp": now.Add(ttl).Unix(),
		"jti": uuid.NewString(),
		"actor.ate.dev": map[string]any{
			"atespace":  atespace,
			"actorName": actorName,
			"actorUID":  actorUID,
		},
	}
	return f.MintCustomJWT(nil, claims)
}

// MintWorkerJWT signs an ES256 worker-for-actor JWT matching
// ateapi.v1.MintWorkerActorJwtResponse. Used in negative security tests to
// ensure relying parties strictly reject "worker-for-actor/" subjects.
func (f *FakeIDP) MintWorkerJWT(atespace, actorName, actorUID, node string, audiences []string, ttl time.Duration) (string, error) {
	now := time.Now()
	if node == "" {
		node = "worker-node-1"
	}
	claims := map[string]any{
		"iss": f.Issuer(),
		"sub": fmt.Sprintf("worker-for-actor/%s/%s", atespace, actorName),
		"aud": audiences,
		"iat": now.Unix(),
		"nbf": now.Add(-5 * time.Minute).Unix(),
		"exp": now.Add(ttl).Unix(),
		"jti": uuid.NewString(),
		"worker-for-actor.ate.dev": map[string]any{
			"atespace":  atespace,
			"actorName": actorName,
			"actorUID":  actorUID,
			"node":      node,
		},
	}
	return f.MintCustomJWT(nil, claims)
}

// MintCustomJWT signs arbitrary JWT header and claims with the active ES256 key.
// If header is nil, defaults to {"alg":"ES256","typ":"JWT","kid":active.kid}.
func (f *FakeIDP) MintCustomJWT(header map[string]any, claims map[string]any) (string, error) {
	f.mu.RLock()
	active := f.active
	f.mu.RUnlock()

	hdr := map[string]any{
		"alg": "ES256",
		"typ": "JWT",
		"kid": active.kid,
	}
	for k, v := range header {
		hdr[k] = v
	}

	hdrJSON, err := json.Marshal(hdr)
	if err != nil {
		return "", err
	}
	claimsJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." +
		base64.RawURLEncoding.EncodeToString(claimsJSON)

	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, active.key, digest[:])
	if err != nil {
		return "", err
	}
	var sig [64]byte
	rBytes := r.Bytes()
	sBytes := s.Bytes()
	copy(sig[32-len(rBytes):32], rBytes)
	copy(sig[64-len(sBytes):64], sBytes)

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig[:]), nil
}

func (f *FakeIDP) handleDiscovery(w http.ResponseWriter, _ *http.Request) {
	doc := map[string]any{
		"issuer":                                f.Issuer(),
		"jwks_uri":                              f.JWKSURL(),
		"id_token_signing_alg_values_supported": []string{"ES256"},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(doc)
}

func (f *FakeIDP) handleJWKS(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	f.jwksHits++
	keys := make([]signingKey, len(f.keys))
	copy(keys, f.keys)
	f.mu.Unlock()

	type jwk struct {
		Kty string `json:"kty"`
		Kid string `json:"kid"`
		Alg string `json:"alg"`
		Use string `json:"use"`
		Crv string `json:"crv"`
		X   string `json:"x"`
		Y   string `json:"y"`
	}
	out := make([]jwk, 0, len(keys))
	for _, sk := range keys {
		pub := sk.key.PublicKey
		var xb, yb [32]byte
		rx := pub.X.Bytes()
		ry := pub.Y.Bytes()
		copy(xb[32-len(rx):], rx)
		copy(yb[32-len(ry):], ry)
		out = append(out, jwk{
			Kty: "EC",
			Kid: sk.kid,
			Alg: "ES256",
			Use: "sig",
			Crv: "P-256",
			X:   base64.RawURLEncoding.EncodeToString(xb[:]),
			Y:   base64.RawURLEncoding.EncodeToString(yb[:]),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": out})
}

// ============================================================================
// Reusable StubHarness for tests
// ============================================================================

// StubHarness is a minimal in-process HarnessServiceServer for smoke-testing
// DialHarness and RunTurn bidirectional streaming.
type StubHarness struct {
	harnesspb.UnimplementedHarnessServiceServer

	HarnessID string
	OnTurn    func(start *harnesspb.StartTurn, stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) error
}

func (h *StubHarness) GetCapabilities(_ context.Context, _ *harnesspb.GetCapabilitiesRequest) (*harnesspb.CapabilitiesResponse, error) {
	id := h.HarnessID
	if id == "" {
		id = "stub-harness"
	}
	return &harnesspb.CapabilitiesResponse{
		HarnessId:          id,
		HarnessVersion:     "0.9.0-test",
		SupportsThinking:   true,
		SupportsCompaction: true,
		CompactionCommand:  "/compact",
		SupportsSteering:   true,
		SupportsApprovals:  true,
		SupportsAskUser:    true,
		SupportsSubagents:  true,
		SupportedProtocols: []string{"openai_chat", "openai_responses", "anthropic_messages"},
	}, nil
}

func (h *StubHarness) ConfigureSession(ctx context.Context, _ *harnesspb.ConfigureSessionRequest) (*harnesspb.ConfigureSessionResponse, error) {
	caps, err := h.GetCapabilities(ctx, &harnesspb.GetCapabilitiesRequest{})
	if err != nil {
		return nil, err
	}
	return &harnesspb.ConfigureSessionResponse{
		Ok:           true,
		Capabilities: caps,
	}, nil
}

func (h *StubHarness) RunTurn(stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) error {
	first, err := stream.Recv()
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err != nil {
		return err
	}
	start := first.GetStartTurn()
	if start == nil {
		return status.Error(codes.InvalidArgument, "expected StartTurn as first ClientFrame")
	}
	if h.OnTurn != nil {
		return h.OnTurn(start, stream)
	}
	if err := stream.Send(&harnesspb.ServerFrame{
		Seq:    1,
		TurnId: start.GetTurnId(),
		Event: &harnesspb.ServerFrame_TextDelta{
			TextDelta: &harnesspb.TextDelta{PartId: "p1", Delta: "echo: " + start.GetUserText()},
		},
	}); err != nil {
		return err
	}
	return stream.Send(&harnesspb.ServerFrame{
		Seq:    2,
		TurnId: start.GetTurnId(),
		Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
				FinalText: "echo: " + start.GetUserText(),
			},
		},
	})
}
