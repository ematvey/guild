package substrate_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"guild.dev/server/cmd/guild-sandboxd/sandboxd"
	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/sandboxpb"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/substrate/subtest"
)

const testPinnedImage = "registry.example.com/guild/harness-general@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestTemplateSpecContentAddressingAndValidation(t *testing.T) {
	base := substrate.TemplateSpec{
		Atespace:      "guild",
		HarnessName:   "codex",
		Image:         testPinnedImage,
		CPUMillicores: 2000,
		MemoryBytes:   2 * 1024 * 1024 * 1024,
		Env: map[string]string{
			"GUILD_GATEWAY_URL": "http://guild-gateway.guild.svc.cluster.local:8081",
			"GUILD_CONTROL_URL": "http://guild.guild.svc.cluster.local:8080",
		},
	}

	tmpl, err := base.ToProto()
	if err != nil {
		t.Fatalf("ToProto valid spec failed: %v", err)
	}
	name := tmpl.GetMetadata().GetName()
	if !strings.HasPrefix(name, "codex-") || len(name) != len("codex-")+12 {
		t.Fatalf("expected <harness>-<sha12>, got %q", name)
	}
	if tmpl.GetSnapshotConfig().GetPreferredFidelity() != ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES {
		t.Fatalf("expected default VOLUMES fidelity, got %v", tmpl.GetSnapshotConfig().GetPreferredFidelity())
	}
	if got := tmpl.GetContainers()[0].GetWakeupProbe().GetHttpGet(); got.GetPath() != "/readyz" || got.GetPort() != 8081 {
		t.Fatalf("unexpected wakeup probe: %+v", got)
	}
	if base.NeedsPreviewHeader() {
		t.Fatalf("base template should not require ate-preview-allowed header")
	}

	// Verify /data durable_dir and system_info volumes exist and are mounted.
	var hasData, hasSysInfo bool
	for _, v := range tmpl.GetVolumes() {
		if v.GetName() == "data" && v.GetDurableDir() != nil {
			hasData = true
		}
		if v.GetName() == "system-info" && v.GetSystemInfo() != nil && len(v.GetSystemInfo().GetDataSources()) == 1 {
			hasSysInfo = true
		}
	}
	if !hasData || !hasSysInfo {
		t.Fatalf("expected durable_dir 'data' and system_info volume, got %+v", tmpl.GetVolumes())
	}

	// Changing fidelity to MEMORY produces a distinct content-addressed name.
	memSpec := base
	memSpec.PreferredFidelity = substrate.SnapshotFidelityMemory
	memTmpl, err := memSpec.ToProto()
	if err != nil {
		t.Fatalf("ToProto MEMORY fidelity failed: %v", err)
	}
	if memTmpl.GetSnapshotConfig().GetPreferredFidelity() != ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY {
		t.Fatalf("expected MEMORY fidelity, got %v", memTmpl.GetSnapshotConfig().GetPreferredFidelity())
	}
	if memTmpl.GetMetadata().GetName() == name {
		t.Fatalf("expected MEMORY fidelity to yield a new content-addressed template name")
	}

	// Enabling MITM trust bundle adds trust_bundle data source and SSL_CERT_FILE.
	mitmSpec := base
	mitmSpec.IncludeMITMTrustBundle = true
	mitmTmpl, err := mitmSpec.ToProto()
	if err != nil {
		t.Fatalf("ToProto MITM trust bundle failed: %v", err)
	}
	var foundTrustBundle bool
	for _, v := range mitmTmpl.GetVolumes() {
		if v.GetName() == "system-info" {
			for _, ds := range v.GetSystemInfo().GetDataSources() {
				if tb := ds.GetTrustBundle(); tb != nil && len(tb.GetNames()) == 2 {
					foundTrustBundle = true
				}
			}
		}
	}
	if !foundTrustBundle {
		t.Fatalf("expected trust_bundle data source on system-info volume")
	}
	var foundSSLCertFile bool
	for _, ev := range mitmTmpl.GetContainers()[0].GetEnv() {
		if ev.GetName() == "SSL_CERT_FILE" && strings.HasSuffix(ev.GetValue(), "/trust-bundle.pem") {
			foundSSLCertFile = true
		}
	}
	if !foundSSLCertFile {
		t.Fatalf("expected SSL_CERT_FILE env var when IncludeMITMTrustBundle is enabled")
	}

	// Preview header required when storage_location or golden_egress_policy is set.
	previewSpec := base
	previewSpec.SnapshotStorageLocation = "s3://guild-snapshots/v09"
	if !previewSpec.NeedsPreviewHeader() {
		t.Fatalf("expected NeedsPreviewHeader() == true when SnapshotStorageLocation is set")
	}

	// Negative validation cases.
	badCases := []struct {
		name   string
		mutate func(*substrate.TemplateSpec)
	}{
		{
			name:   "mutable tag :latest rejected",
			mutate: func(s *substrate.TemplateSpec) { s.Image = "registry.example.com/guild/harness:latest" },
		},
		{
			name:   "short sha256 rejected",
			mutate: func(s *substrate.TemplateSpec) { s.Image = "registry.example.com/guild/harness@sha256:abcd" },
		},
		{
			name:   "missing cpu rejected",
			mutate: func(s *substrate.TemplateSpec) { s.CPUMillicores = 0 },
		},
		{
			name:   "missing memory rejected",
			mutate: func(s *substrate.TemplateSpec) { s.MemoryBytes = 0 },
		},
		{
			name: "more than 32 env vars rejected",
			mutate: func(s *substrate.TemplateSpec) {
				m := make(map[string]string, 33)
				for i := 0; i < 33; i++ {
					m[fmt.Sprintf("VAR_%02d", i)] = "ok"
				}
				s.Env = m
			},
		},
		{
			name: "env value over 32768 chars rejected",
			mutate: func(s *substrate.TemplateSpec) {
				s.Env = map[string]string{"BIG": strings.Repeat("a", substrate.MaxEnvValueLen+1)}
			},
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			tc.mutate(&s)
			if _, err := s.ToProto(); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestBuildDefaultGuildEgressPolicy(t *testing.T) {
	extra := []*ateapipb.EgressRule{
		substrate.NewHTTPSRule([]string{"registry.npmjs.org"}, 443),
		substrate.NewTLSPassthroughRule([]string{"github.com"}, 443),
	}

	pol, err := substrate.BuildDefaultGuildEgressPolicy(
		"guild",
		"guild-gateway.guild.svc.cluster.local", 8081,
		"guild.guild.svc.cluster.local", 8080,
		extra,
	)
	if err != nil {
		t.Fatalf("BuildDefaultGuildEgressPolicy failed: %v", err)
	}
	if pol.GetMetadata().GetAtespace() != "guild" || pol.GetMetadata().GetName() != "default" {
		t.Fatalf("unexpected policy metadata: %+v", pol.GetMetadata())
	}
	if len(pol.GetRules()) != 4 {
		t.Fatalf("expected 4 rules, got %d", len(pol.GetRules()))
	}

	// Verify Rule 0: guild-gateway ActorJWT injection.
	r0 := pol.GetRules()[0].GetHttp()
	if r0 == nil || len(r0.GetHostnames()) != 1 || r0.GetHostnames()[0] != "guild-gateway.guild.svc.cluster.local" {
		t.Fatalf("unexpected gateway rule: %+v", r0)
	}
	if nums := r0.GetPorts().GetNumbers(); len(nums) != 1 || nums[0] != 8081 {
		t.Fatalf("unexpected gateway ports: %+v", nums)
	}
	hdr0 := r0.GetEffects().GetReplaceHeaders()[0]
	if hdr0.GetHeader() != "Authorization" || hdr0.GetPrefix() != "Bearer " {
		t.Fatalf("unexpected gateway replace header: %+v", hdr0)
	}
	if jwt0 := hdr0.GetActorJwt(); jwt0.GetExpirationSeconds() != 300 || len(jwt0.GetAudiences()) != 1 || jwt0.GetAudiences()[0] != "guild-gateway" {
		t.Fatalf("unexpected gateway actor_jwt: %+v", jwt0)
	}

	// Verify Rule 1: guild-control ActorJWT injection.
	r1 := pol.GetRules()[1].GetHttp()
	if r1 == nil || r1.GetHostnames()[0] != "guild.guild.svc.cluster.local" || r1.GetPorts().GetNumbers()[0] != 8080 {
		t.Fatalf("unexpected control rule: %+v", r1)
	}
	jwt1 := r1.GetEffects().GetReplaceHeaders()[0].GetActorJwt()
	if jwt1.GetExpirationSeconds() != 300 || len(jwt1.GetAudiences()) != 1 || jwt1.GetAudiences()[0] != "guild-control" {
		t.Fatalf("unexpected control actor_jwt: %+v", jwt1)
	}

	// Verify extra rules preserved.
	if pol.GetRules()[2].GetHttps().GetHostnames()[0] != "registry.npmjs.org" {
		t.Fatalf("expected HTTPS rule at index 2")
	}
	if pol.GetRules()[3].GetTlsPassthrough().GetHostnames()[0] != "github.com" {
		t.Fatalf("expected TLS passthrough rule at index 3")
	}

	// Verify host:port collision rejected.
	if _, err := substrate.BuildDefaultGuildEgressPolicy("guild", "guild.local", 8080, "guild.local", 8080, nil); err == nil {
		t.Fatalf("expected collision error when gateway and server share host:port")
	}
}

func TestDynamicMTLSReload(t *testing.T) {
	dir := t.TempDir()

	// Create CA #1 and server cert signed by CA #1.
	ca1Cert, ca1Key, ca1PEM := generateTestCA(t, "test-ca-1")
	srv1Cert := generateLeafCert(t, ca1Cert, ca1Key, "api.ate-system.svc", 100, true, "")

	// Create two client SVIDs (serial 1 and serial 2) signed by CA #1.
	cli1PEM := generateCombinedBundlePEM(t, ca1Cert, ca1Key, "spiffe://cluster.local/ns/guild/sa/guild", 1)
	cli2PEM := generateCombinedBundlePEM(t, ca1Cert, ca1Key, "spiffe://cluster.local/ns/guild/sa/guild", 2)

	caPath := filepath.Join(dir, "ca.crt")
	bundlePath := filepath.Join(dir, "credential-bundle.pem")
	if err := os.WriteFile(caPath, ca1PEM, 0o600); err != nil {
		t.Fatalf("write ca.crt: %v", err)
	}
	if err := os.WriteFile(bundlePath, cli1PEM, 0o600); err != nil {
		t.Fatalf("write credential-bundle.pem: %v", err)
	}

	caLoader, err := substrate.NewCABundleLoader(caPath)
	if err != nil {
		t.Fatalf("NewCABundleLoader: %v", err)
	}
	credLoader, err := substrate.NewCredentialLoader(bundlePath)
	if err != nil {
		t.Fatalf("NewCredentialLoader: %v", err)
	}
	dialTLS, err := substrate.NewDynamicDialTLSContext("api.ate-system.svc", caLoader, credLoader)
	if err != nil {
		t.Fatalf("NewDynamicDialTLSContext: %v", err)
	}

	clientCAPool := x509.NewCertPool()
	clientCAPool.AppendCertsFromPEM(ca1PEM)

	var mu sync.Mutex
	var seenSerials []*big.Int
	var activeSrvCert = srv1Cert

	srvTLSCfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs:  clientCAPool,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			mu.Lock()
			defer mu.Unlock()
			return &activeSrvCert, nil
		},
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLSCfg)
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				tc := c.(*tls.Conn)
				if err := tc.Handshake(); err != nil {
					return
				}
				state := tc.ConnectionState()
				if len(state.PeerCertificates) > 0 {
					mu.Lock()
					seenSerials = append(seenSerials, state.PeerCertificates[0].SerialNumber)
					mu.Unlock()
				}
				_, _ = c.Write([]byte("ok"))
			}(conn)
		}
	}()

	dialOnce := func() error {
		conn, err := dialTLS(context.Background(), "tcp", ln.Addr().String())
		if err != nil {
			return err
		}
		defer conn.Close()
		buf := make([]byte, 2)
		_, err = io.ReadFull(conn, buf)
		return err
	}

	// Handshake 1: presents serial 1.
	if err := dialOnce(); err != nil {
		t.Fatalf("handshake 1 failed: %v", err)
	}

	// Atomically rotate credential-bundle.pem on disk to serial 2 (like kubelet).
	tmpBundle := filepath.Join(dir, "credential-bundle.pem.new")
	if err := os.WriteFile(tmpBundle, cli2PEM, 0o600); err != nil {
		t.Fatalf("write rotated bundle: %v", err)
	}
	if err := os.Rename(tmpBundle, bundlePath); err != nil {
		t.Fatalf("rename rotated bundle: %v", err)
	}

	// Handshake 2: immediately presents serial 2 without recreating tls.Config!
	if err := dialOnce(); err != nil {
		t.Fatalf("handshake 2 after SVID rotation failed: %v", err)
	}

	mu.Lock()
	if len(seenSerials) != 2 || seenSerials[0].Int64() != 1 || seenSerials[1].Int64() != 2 {
		t.Fatalf("expected observed client cert serials [1, 2], got %v", seenSerials)
	}
	mu.Unlock()

	// Rotate server cert to CA #2 and verify dynamic CA bundle refresh picks it up!
	ca2Cert, ca2Key, ca2PEM := generateTestCA(t, "test-ca-2")
	srv2Cert := generateLeafCert(t, ca2Cert, ca2Key, "api.ate-system.svc", 200, true, "")
	mu.Lock()
	activeSrvCert = srv2Cert
	mu.Unlock()

	// Before updating ca.crt, handshake must fail (CA #2 is untrusted).
	if err := dialOnce(); err == nil {
		t.Fatalf("expected handshake to fail before rotating ca.crt to CA #2")
	}

	// Rotate ca.crt atomically to CA #2.
	tmpCA := filepath.Join(dir, "ca.crt.new")
	if err := os.WriteFile(tmpCA, ca2PEM, 0o600); err != nil {
		t.Fatalf("write rotated ca.crt: %v", err)
	}
	if err := os.Rename(tmpCA, caPath); err != nil {
		t.Fatalf("rename rotated ca.crt: %v", err)
	}
	if err := dialOnce(); err != nil {
		t.Fatalf("handshake after CA rotation failed: %v", err)
	}
}

func TestRealClientControlAndRouterMetadataPropagation(t *testing.T) {
	ctx := context.Background()

	// Spin up an in-process fake Substrate Control gRPC server + router Harness server.
	ctrlSrv := newFakeControlServer()
	ctrlLis := bufconn.Listen(1 << 20)
	ctrlGRPC := grpc.NewServer()
	ateapipb.RegisterControlServer(ctrlGRPC, ctrlSrv)
	go func() { _ = ctrlGRPC.Serve(ctrlLis) }()
	defer ctrlGRPC.Stop()
	defer ctrlLis.Close()

	var routerMu sync.Mutex
	var observedTargetActors []string
	var observedTraceparents []string
	routerLis := bufconn.Listen(1 << 20)
	routerGRPC := grpc.NewServer(grpc.UnaryInterceptor(func(
		ctx context.Context,
		req any,
		_ *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			routerMu.Lock()
			observedTargetActors = append(observedTargetActors, md.Get(substrate.TargetActorHeader)...)
			observedTraceparents = append(observedTraceparents, md.Get("traceparent")...)
			routerMu.Unlock()
		}
		return handler(ctx, req)
	}))
	harnesspb.RegisterHarnessServiceServer(routerGRPC, &subtest.StubHarness{HarnessID: "real-client-test"})
	go func() { _ = routerGRPC.Serve(routerLis) }()
	defer routerGRPC.Stop()
	defer routerLis.Close()

	apiConn, err := grpc.NewClient("passthrough:///ctrl",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return ctrlLis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial fake control: %v", err)
	}
	defer apiConn.Close()

	routerConn, err := grpc.NewClient("passthrough:///router",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return routerLis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial fake router: %v", err)
	}
	defer routerConn.Close()

	client, err := substrate.NewClient(substrate.ClientConfig{
		APIConn:    apiConn,
		RouterConn: routerConn,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	if err := client.EnsureAtespace(ctx, "guild"); err != nil {
		t.Fatalf("EnsureAtespace: %v", err)
	}

	// EnsureActorTemplate with SnapshotStorageLocation must attach ate-preview-allowed: true.
	tmplName, err := client.EnsureActorTemplate(ctx, substrate.TemplateSpec{
		Atespace:                "guild",
		HarnessName:             "general",
		Image:                   testPinnedImage,
		CPUMillicores:           2000,
		MemoryBytes:             2 << 30,
		SnapshotStorageLocation: "s3://guild-snapshots/dev",
	})
	if err != nil {
		t.Fatalf("EnsureActorTemplate: %v", err)
	}
	if !ctrlSrv.sawPreviewHeader {
		t.Fatalf("expected ate-preview-allowed: true metadata on preview ActorTemplate RPC")
	}

	policy, err := substrate.BuildDefaultGuildEgressPolicy("guild", "guild-gateway.guild.svc", 8081, "guild.guild.svc", 8080, nil)
	if err != nil {
		t.Fatalf("BuildDefaultGuildEgressPolicy: %v", err)
	}

	// ProvisionActor: inject a crash on first resume to verify RevertActor -> ResumeActor retry.
	ctrlSrv.crashFirstResume = true
	var onCreatedUID string
	var order []string
	ctrlSrv.onEvent = func(ev string) {
		order = append(order, ev)
	}

	handle, err := client.ProvisionActor(ctx, substrate.ActorSpec{
		Atespace:     "guild",
		NamePrefix:   "thread",
		TemplateName: tmplName,
		EgressPolicy: policy,
		OnCreated: func(_ context.Context, h *substrate.ActorHandle) error {
			onCreatedUID = h.UID
			order = append(order, "OnCreated")
			return nil
		},
	})
	if err != nil {
		t.Fatalf("ProvisionActor: %v", err)
	}
	if handle.UID == "" || handle.UID != onCreatedUID {
		t.Fatalf("expected OnCreated to receive actor UID %q, got %q", handle.UID, onCreatedUID)
	}
	if handle.State != ateapipb.ActorState_ACTOR_STATE_RUNNING {
		t.Fatalf("expected RUNNING state after crash-revert recovery, got %v", handle.State)
	}

	wantOrder := []string{"CreateActor", "OnCreated", "CreateActorEgressPolicy", "ResumeActor", "RevertActor", "ResumeActor"}
	if strings.Join(order, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("unexpected provisioning + recovery order:\n got: %v\nwant: %v", order, wantOrder)
	}

	// Test DialHarness metadata propagation (ate-target-actor + preserved traceparent).
	tracedCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"))
	hClient, hCtx, err := client.DialHarness(tracedCtx, "guild", handle.Name)
	if err != nil {
		t.Fatalf("DialHarness: %v", err)
	}
	caps, err := hClient.GetCapabilities(hCtx, &harnesspb.GetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetCapabilities over router: %v", err)
	}
	if caps.GetHarnessId() != "real-client-test" {
		t.Fatalf("unexpected harness id: %q", caps.GetHarnessId())
	}

	routerMu.Lock()
	defer routerMu.Unlock()
	if len(observedTargetActors) != 1 || observedTargetActors[0] != "guild/"+handle.Name {
		t.Fatalf("expected ate-target-actor %q, got %v", "guild/"+handle.Name, observedTargetActors)
	}
	if len(observedTraceparents) != 1 || !strings.HasPrefix(observedTraceparents[0], "00-4bf92f35") {
		t.Fatalf("expected traceparent preserved alongside ate-target-actor, got %v", observedTraceparents)
	}

	// Test SuspendActor sync vs async durability mode.
	if err := client.SuspendActor(ctx, "guild", handle.Name, true); err != nil {
		t.Fatalf("SuspendActor(sync=true): %v", err)
	}
	if ctrlSrv.lastSuspendMode != ateapipb.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS {
		t.Fatalf("expected SYNCHRONOUS durability mode, got %v", ctrlSrv.lastSuspendMode)
	}
	if err := client.SuspendActor(ctx, "guild", handle.Name, false); err != nil {
		t.Fatalf("SuspendActor(sync=false): %v", err)
	}
	if ctrlSrv.lastSuspendMode != ateapipb.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS {
		t.Fatalf("expected ASYNCHRONOUS durability mode, got %v", ctrlSrv.lastSuspendMode)
	}

	// Test ProvisionActor rollback when OnCreated fails.
	order = nil
	_, err = client.ProvisionActor(ctx, substrate.ActorSpec{
		Atespace:     "guild",
		NamePrefix:   "sub",
		TemplateName: tmplName,
		EgressPolicy: policy,
		OnCreated: func(context.Context, *substrate.ActorHandle) error {
			order = append(order, "OnCreated:fail")
			return errors.New("db insert failed")
		},
	})
	if err == nil {
		t.Fatalf("expected ProvisionActor to fail when OnCreated errors")
	}
	if strings.Join(order, ",") != "CreateActor,OnCreated:fail,DeleteActor" {
		t.Fatalf("expected DeleteActor rollback after OnCreated failure, got %v", order)
	}

	// Test DeleteActor idempotency on NotFound.
	if err := client.DeleteActor(ctx, "guild", "thread-nonexistent"); err != nil {
		t.Fatalf("expected DeleteActor NotFound to succeed, got %v", err)
	}
}

func TestSubtestMockLifecycleAndBufconnHarness(t *testing.T) {
	ctx := context.Background()
	mock := subtest.NewMockManager()
	defer mock.Close()

	if err := mock.EnsureAtespace(ctx, "guild"); err != nil {
		t.Fatalf("EnsureAtespace: %v", err)
	}
	tmplName, err := mock.EnsureActorTemplate(ctx, substrate.TemplateSpec{
		Atespace:      "guild",
		HarnessName:   "general",
		Image:         testPinnedImage,
		CPUMillicores: 2000,
		MemoryBytes:   2 << 30,
	})
	if err != nil {
		t.Fatalf("EnsureActorTemplate: %v", err)
	}

	// Enforce CreateActorEgressPolicy before ResumeActor.
	noPolHandle, err := mock.CreateActorWithoutPolicy("guild", "thread-nopolicy-test", tmplName)
	if err != nil {
		t.Fatalf("CreateActorWithoutPolicy: %v", err)
	}
	if _, err := mock.ResumeActor(ctx, "guild", noPolHandle.Name); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition resuming actor without egress policy, got %v", err)
	}
	_ = mock.DeleteActor(ctx, "guild", noPolHandle.Name)

	// Enforce Substrate #2208: reusing a deleted actor name must fail!
	if _, err := mock.CreateActorWithoutPolicy("guild", "thread-nopolicy-test", tmplName); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("expected AlreadyExists when reusing deleted actor name (#2208), got %v", err)
	}

	// Full ProvisionActor flow + in-process bufconn HarnessService streaming.
	policy, err := substrate.BuildDefaultGuildEgressPolicy("guild", "guild-gateway.guild.svc", 8081, "guild.guild.svc", 8080, nil)
	if err != nil {
		t.Fatalf("BuildDefaultGuildEgressPolicy: %v", err)
	}
	handle, err := mock.ProvisionActor(ctx, substrate.ActorSpec{
		Atespace:     "guild",
		NamePrefix:   "thread",
		TemplateName: tmplName,
		EgressPolicy: policy,
	})
	if err != nil {
		t.Fatalf("ProvisionActor: %v", err)
	}
	if !strings.HasPrefix(handle.Name, "thread-") {
		t.Fatalf("expected thread-<uuid> actor name, got %q", handle.Name)
	}

	// Register a StubHarness for this specific actor and run a real bidi RunTurn RPC over bufconn.
	mock.RegisterHarness("guild", handle.Name, &subtest.StubHarness{HarnessID: "guild-general"})

	hClient, hCtx, err := mock.DialHarness(ctx, "guild", handle.Name)
	if err != nil {
		t.Fatalf("DialHarness: %v", err)
	}
	cfgResp, err := hClient.ConfigureSession(hCtx, &harnesspb.ConfigureSessionRequest{
		SessionId:  "sess-1",
		ThreadId:   "thread-1",
		ModelRoute: "claude-sonnet-4",
	})
	if err != nil || !cfgResp.GetOk() {
		t.Fatalf("ConfigureSession failed: resp=%+v err=%v", cfgResp, err)
	}

	stream, err := hClient.RunTurn(hCtx)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:   "turn-1",
				UserText: "hello substrate",
			},
		},
	}); err != nil {
		t.Fatalf("stream.Send: %v", err)
	}
	_ = stream.CloseSend()

	var frames []*harnesspb.ServerFrame
	for {
		f, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stream.Recv: %v", err)
		}
		frames = append(frames, f)
	}
	if len(frames) != 2 || frames[1].GetTurnCompleted().GetFinalText() != "echo: hello substrate" {
		t.Fatalf("unexpected RunTurn frames: %+v", frames)
	}

	// Verify observed ate-target-actor headers on mock router.
	headers := mock.ObservedTargetActorHeaders()
	if len(headers) != 2 || headers[0] != "guild/"+handle.Name || headers[1] != "guild/"+handle.Name {
		t.Fatalf("expected ate-target-actor header on both RPCs, got %v", headers)
	}

	// Simulate crash and confirm ResumeActor auto-reverts and recovers.
	if err := mock.SimulateCrash("guild", handle.Name, "oom killed"); err != nil {
		t.Fatalf("SimulateCrash: %v", err)
	}
	info, err := mock.ResumeActor(ctx, "guild", handle.Name)
	if err != nil {
		t.Fatalf("ResumeActor after crash: %v", err)
	}
	if info.State != ateapipb.ActorState_ACTOR_STATE_RUNNING {
		t.Fatalf("expected RUNNING after crash recovery, got %v", info.State)
	}
}

func TestFakeIDPAndES256ActorJWTVerification(t *testing.T) {
	ctx := context.Background()
	idp := subtest.NewFakeIDP()
	defer idp.Close()

	// Verify OIDC discovery document.
	discResp, err := idp.Client().Get(idp.URL() + "/.well-known/openid-configuration")
	if err != nil {
		t.Fatalf("GET discovery: %v", err)
	}
	defer discResp.Body.Close()
	var disc map[string]any
	if err := json.NewDecoder(discResp.Body).Decode(&disc); err != nil {
		t.Fatalf("decode discovery: %v", err)
	}
	if disc["issuer"] != idp.Issuer() || disc["jwks_uri"] != idp.JWKSURL() {
		t.Fatalf("unexpected discovery doc: %+v", disc)
	}

	gwVerifier, err := idp.NewVerifier(substrate.AudienceGuildGateway)
	if err != nil {
		t.Fatalf("NewVerifier(gateway): %v", err)
	}
	ctrlVerifier, err := idp.NewVerifier(substrate.AudienceGuildControl)
	if err != nil {
		t.Fatalf("NewVerifier(control): %v", err)
	}

	// 1. Valid ActorJWT for guild-gateway passes gwVerifier and fails ctrlVerifier.
	actorUID := "11111111-2222-3333-4444-555555555555"
	gwTok, err := idp.MintActorJWT("guild", "thread-abc", actorUID, []string{"guild-gateway"}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintActorJWT: %v", err)
	}
	claims, err := gwVerifier.Verify(ctx, gwTok)
	if err != nil {
		t.Fatalf("expected valid ActorJWT to verify, got: %v", err)
	}
	if claims.ActorUID != actorUID || claims.Atespace != "guild" || claims.ActorName != "thread-abc" || claims.Subject != "actor/guild/thread-abc" {
		t.Fatalf("unexpected verified claims: %+v", claims)
	}
	if _, err := ctrlVerifier.Verify(ctx, gwTok); err == nil {
		t.Fatalf("expected guild-control verifier to reject guild-gateway token")
	}

	// 2. WorkerJWT (worker-for-actor/) MUST be rejected even with valid signature and audience!
	workerTok, err := idp.MintWorkerJWT("guild", "thread-abc", actorUID, "node-1", []string{"guild-gateway"}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintWorkerJWT: %v", err)
	}
	if _, err := gwVerifier.Verify(ctx, workerTok); err == nil {
		t.Fatalf("SECURITY FAILURE: worker-for-actor JWT was accepted by ActorJWTVerifier")
	}

	// 3. Reject disallowed algorithms (alg=none, alg=RS256).
	noneTok, err := idp.MintCustomJWT(map[string]any{"alg": "none"}, map[string]any{
		"iss": idp.Issuer(),
		"sub": "actor/guild/thread-abc",
		"aud": []string{"guild-gateway"},
		"exp": time.Now().Add(5 * time.Minute).Unix(),
		"actor.ate.dev": map[string]any{
			"atespace":  "guild",
			"actorName": "thread-abc",
			"actorUID":  actorUID,
		},
	})
	if err != nil {
		t.Fatalf("MintCustomJWT(none): %v", err)
	}
	if _, err := gwVerifier.Verify(ctx, noneTok); err == nil {
		t.Fatalf("expected alg=none token to be rejected")
	}

	// 4. Reject expired token.
	expiredTok, err := idp.MintActorJWT("guild", "thread-abc", actorUID, []string{"guild-gateway"}, -1*time.Minute)
	if err != nil {
		t.Fatalf("MintActorJWT(expired): %v", err)
	}
	if _, err := gwVerifier.Verify(ctx, expiredTok); err == nil {
		t.Fatalf("expected expired ActorJWT to be rejected")
	}

	// 5. Reject nbf in the future beyond clock skew.
	futureNBFTok, err := idp.MintCustomJWT(nil, map[string]any{
		"iss": idp.Issuer(),
		"sub": "actor/guild/thread-abc",
		"aud": []string{"guild-gateway"},
		"nbf": time.Now().Add(2 * time.Minute).Unix(),
		"exp": time.Now().Add(10 * time.Minute).Unix(),
		"actor.ate.dev": map[string]any{
			"atespace":  "guild",
			"actorName": "thread-abc",
			"actorUID":  actorUID,
		},
	})
	if err != nil {
		t.Fatalf("MintCustomJWT(future nbf): %v", err)
	}
	if _, err := gwVerifier.Verify(ctx, futureNBFTok); err == nil {
		t.Fatalf("expected future nbf token to be rejected")
	}

	// 6. Reject wrong issuer.
	wrongIssTok, err := idp.MintCustomJWT(nil, map[string]any{
		"iss": "https://evil.example.com",
		"sub": "actor/guild/thread-abc",
		"aud": []string{"guild-gateway"},
		"exp": time.Now().Add(5 * time.Minute).Unix(),
		"actor.ate.dev": map[string]any{
			"atespace":  "guild",
			"actorName": "thread-abc",
			"actorUID":  actorUID,
		},
	})
	if err != nil {
		t.Fatalf("MintCustomJWT(wrong iss): %v", err)
	}
	if _, err := gwVerifier.Verify(ctx, wrongIssTok); err == nil {
		t.Fatalf("expected wrong issuer token to be rejected")
	}

	// 7. Key rotation on FakeIDP refreshes JWKS automatically.
	time.Sleep(15 * time.Millisecond)
	if err := idp.RotateKey(); err != nil {
		t.Fatalf("RotateKey: %v", err)
	}
	rotatedTok, err := idp.MintActorJWT("guild", "thread-rotated", actorUID, []string{"guild-gateway"}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintActorJWT(rotated): %v", err)
	}
	rotatedClaims, err := gwVerifier.Verify(ctx, rotatedTok)
	if err != nil {
		t.Fatalf("expected rotated-key ActorJWT to verify after JWKS refresh, got: %v", err)
	}
	if rotatedClaims.ActorName != "thread-rotated" {
		t.Fatalf("unexpected rotated actorName: %q", rotatedClaims.ActorName)
	}

	// 8. Verify ExtractBearerToken helper.
	if tok, err := substrate.ExtractBearerToken("Bearer " + gwTok); err != nil || tok != gwTok {
		t.Fatalf("ExtractBearerToken failed: err=%v", err)
	}
	if _, err := substrate.ExtractBearerToken("Basic abc"); err == nil {
		t.Fatalf("expected ExtractBearerToken to reject non-Bearer scheme")
	}
}

// ============================================================================
// Test helpers: in-process fake ateapipb.ControlServer & X.509 cert generators
// ============================================================================

type fakeControlServer struct {
	ateapipb.UnimplementedControlServer

	mu               sync.Mutex
	atespaces        map[string]bool
	templates        map[string]*ateapipb.ActorTemplate
	actors           map[string]*ateapipb.Actor
	policies         map[string]*ateapipb.EgressPolicy
	sawPreviewHeader bool
	crashFirstResume bool
	lastSuspendMode  ateapipb.DurabilityMode
	onEvent          func(string)
}

func newFakeControlServer() *fakeControlServer {
	return &fakeControlServer{
		atespaces: make(map[string]bool),
		templates: make(map[string]*ateapipb.ActorTemplate),
		actors:    make(map[string]*ateapipb.Actor),
		policies:  make(map[string]*ateapipb.EgressPolicy),
	}
}

func (s *fakeControlServer) emit(ev string) {
	if s.onEvent != nil {
		s.onEvent(ev)
	}
}

func (s *fakeControlServer) GetAtespace(_ context.Context, req *ateapipb.GetAtespaceRequest) (*ateapipb.Atespace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := req.GetAtespace().GetName()
	if !s.atespaces[name] {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return &ateapipb.Atespace{Metadata: &ateapipb.ResourceMetadata{Name: name}}, nil
}

func (s *fakeControlServer) CreateAtespace(_ context.Context, req *ateapipb.CreateAtespaceRequest) (*ateapipb.Atespace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := req.GetAtespace().GetMetadata().GetName()
	s.atespaces[name] = true
	return req.GetAtespace(), nil
}

func (s *fakeControlServer) GetActorTemplate(ctx context.Context, req *ateapipb.GetActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		for _, v := range md.Get(substrate.PreviewAllowedHeader) {
			if v == "true" {
				s.sawPreviewHeader = true
			}
		}
	}
	key := req.GetActorTemplate().GetAtespace() + "/" + req.GetActorTemplate().GetName()
	t, ok := s.templates[key]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return t, nil
}

func (s *fakeControlServer) CreateActorTemplate(ctx context.Context, req *ateapipb.CreateActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		for _, v := range md.Get(substrate.PreviewAllowedHeader) {
			if v == "true" {
				s.sawPreviewHeader = true
			}
		}
	}
	t := proto.Clone(req.GetActorTemplate()).(*ateapipb.ActorTemplate)
	key := t.GetMetadata().GetAtespace() + "/" + t.GetMetadata().GetName()
	s.templates[key] = t
	return t, nil
}

func (s *fakeControlServer) CreateActor(_ context.Context, req *ateapipb.CreateActorRequest) (*ateapipb.Actor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := proto.Clone(req.GetActor()).(*ateapipb.Actor)
	a.Metadata.Uid = "uid-" + a.Metadata.Name
	a.Status = &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED}
	s.actors[a.Metadata.Atespace+"/"+a.Metadata.Name] = a
	s.emit("CreateActor")
	return proto.Clone(a).(*ateapipb.Actor), nil
}

func (s *fakeControlServer) CreateActorEgressPolicy(_ context.Context, req *ateapipb.CreateActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	s.policies[key] = proto.Clone(req.GetEgressPolicy()).(*ateapipb.EgressPolicy)
	s.emit("CreateActorEgressPolicy")
	return s.policies[key], nil
}

func (s *fakeControlServer) GetActor(_ context.Context, req *ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.actors[req.GetActor().GetAtespace()+"/"+req.GetActor().GetName()]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	return proto.Clone(a).(*ateapipb.Actor), nil
}

func (s *fakeControlServer) ResumeActor(_ context.Context, req *ateapipb.ResumeActorRequest) (*ateapipb.ResumeActorResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	a, ok := s.actors[key]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	s.emit("ResumeActor")
	if s.crashFirstResume {
		s.crashFirstResume = false
		a.Status.State = ateapipb.ActorState_ACTOR_STATE_CRASHED
		a.Status.Crash = &ateapipb.ActorCrash{Message: "crash before revert"}
		return nil, status.Error(codes.FailedPrecondition, "actor crashed")
	}
	a.Status.State = ateapipb.ActorState_ACTOR_STATE_RUNNING
	return &ateapipb.ResumeActorResponse{Actor: proto.Clone(a).(*ateapipb.Actor), Resumed: true}, nil
}

func (s *fakeControlServer) RevertActor(_ context.Context, req *ateapipb.RevertActorRequest) (*ateapipb.RevertActorResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	a, ok := s.actors[key]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	a.Status.State = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	a.Status.Crash = nil
	s.emit("RevertActor")
	return &ateapipb.RevertActorResponse{Actor: proto.Clone(a).(*ateapipb.Actor)}, nil
}

func (s *fakeControlServer) SuspendActor(_ context.Context, req *ateapipb.SuspendActorRequest) (*ateapipb.SuspendActorResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	a, ok := s.actors[key]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	s.lastSuspendMode = req.GetOptions().GetMode()
	a.Status.State = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	return &ateapipb.SuspendActorResponse{Actor: proto.Clone(a).(*ateapipb.Actor)}, nil
}

func (s *fakeControlServer) DeleteActor(_ context.Context, req *ateapipb.DeleteActorRequest) (*ateapipb.Actor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := req.GetActor().GetAtespace() + "/" + req.GetActor().GetName()
	a, ok := s.actors[key]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	delete(s.actors, key)
	s.emit("DeleteActor")
	return a, nil
}

func generateTestCA(t *testing.T, cn string) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	return cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func generateLeafCert(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, dnsName string, serial int64, isServer bool, spiffeID string) tls.Certificate {
	t.Helper()
	certPEM, keyPEM := generateLeafPEM(t, ca, caKey, dnsName, serial, isServer, spiffeID)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	return cert
}

func generateCombinedBundlePEM(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, spiffeID string, serial int64) []byte {
	t.Helper()
	certPEM, keyPEM := generateLeafPEM(t, ca, caKey, "", serial, false, spiffeID)
	return append(certPEM, keyPEM...)
}

func generateLeafPEM(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, dnsName string, serial int64, isServer bool, spiffeID string) ([]byte, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	if isServer {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		if dnsName != "" {
			tmpl.DNSNames = []string{dnsName}
		}
	} else {
		tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		if spiffeID != "" {
			u, err := url.Parse(spiffeID)
			if err != nil {
				t.Fatalf("parse spiffe uri: %v", err)
			}
			tmpl.URIs = []*url.URL{u}
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf cert: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal leaf key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

// Unused import guard for http if needed by tests.
var _ = http.StatusOK

func TestBuildSandboxEgressPolicy(t *testing.T) {
	policy, err := substrate.BuildSandboxEgressPolicy("guild", nil)
	if err != nil || policy.GetMetadata().GetName() != substrate.DefaultEgressPolicyName ||
		policy.GetMetadata().GetAtespace() != "guild" || len(policy.GetRules()) != 0 {
		t.Fatalf("default sandbox egress = %v, %v", policy, err)
	}
	https := substrate.NewHTTPSRule([]string{"packages.example.com"})
	tls := substrate.NewTLSPassthroughRule([]string{"*.example.org"}, 8443)
	policy, err = substrate.BuildSandboxEgressPolicy("guild", []*ateapipb.EgressRule{https, nil, tls})
	if err != nil || len(policy.GetRules()) != 2 || !proto.Equal(policy.Rules[0], https) || !proto.Equal(policy.Rules[1], tls) {
		t.Fatalf("profile sandbox egress = %v, %v", policy, err)
	}
	https.Https.Hostnames[0] = "changed.example.com"
	tls.TlsPassthrough.Ports.Numbers[0] = 443
	if policy.Rules[0].Https.Hostnames[0] != "packages.example.com" || policy.Rules[1].TlsPassthrough.Ports.Numbers[0] != 8443 {
		t.Fatal("policy shares mutable state with input rules")
	}
	for _, rule := range []*ateapipb.EgressRule{
		{Http: &ateapipb.HttpRule{Hostnames: []string{"packages.example.com"}}},
		{Https: &ateapipb.HttpsRule{Hostnames: []string{"packages.example.com"}, Effects: &ateapipb.HttpRuleEffects{}}},
		substrate.NewHTTPSRule([]string{"guild-gateway.guild.svc"}),
		substrate.NewTLSPassthroughRule([]string{"guild-server.example.com"}),
		substrate.NewHTTPSRule([]string{"*"}),
		{Https: &ateapipb.HttpsRule{}},
	} {
		if _, err := substrate.BuildSandboxEgressPolicy("guild", []*ateapipb.EgressRule{rule}); err == nil {
			t.Errorf("accepted invalid sandbox egress rule %v", rule)
		}
	}
	if _, err := substrate.BuildSandboxEgressPolicy("invalid/namespace", nil); err == nil {
		t.Fatal("accepted invalid atespace")
	}
}

func TestSandboxClientRoutesToDaemonAfterResume(t *testing.T) {
	ctx := t.Context()
	server, err := sandboxd.New(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	mock := subtest.NewMockManager()
	defer mock.Close()

	if err := mock.EnsureAtespace(ctx, "guild"); err != nil {
		t.Fatal(err)
	}
	template, err := mock.EnsureActorTemplate(ctx, substrate.TemplateSpec{
		Atespace: "guild", HarnessName: "sandbox", Image: testPinnedImage, CPUMillicores: 1000, MemoryBytes: 1 << 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := substrate.BuildSandboxEgressPolicy("guild", nil)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := mock.ProvisionActor(ctx, substrate.ActorSpec{
		Atespace: "guild", NamePrefix: "thread", TemplateName: template, EgressPolicy: policy,
	})
	if err != nil {
		t.Fatal(err)
	}
	mock.RegisterSandboxServer("guild", handle.Name, server)
	client, err := mock.DialSandbox(ctx, "guild", handle.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mock.DialSandbox(ctx, "guild/other", handle.Name); err == nil {
		t.Fatal("DialSandbox accepted an invalid atespace")
	}

	// Actor routing is bound on every RPC, including when the caller supplies its own metadata.
	callCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(substrate.TargetActorHeader, "guild/wrong"))
	req := &sandboxpb.ExecRequest{IdempotencyKey: "first", Command: "printf persisted > file; printf done"}
	first, err := client.Exec(callCtx, req)
	if err != nil || first.GetStdout() != "done" {
		t.Fatalf("Exec through router = %v, %v", first, err)
	}
	if err := mock.SuspendActor(ctx, "guild", handle.Name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Exec(ctx, req); status.Code(err) != codes.Unavailable {
		t.Fatalf("Exec while suspended = %v", err)
	}
	if _, err := mock.ResumeActor(ctx, "guild", handle.Name); err != nil {
		t.Fatal(err)
	}
	replay, err := client.Exec(ctx, req)
	if err != nil || !proto.Equal(first, replay) {
		t.Fatalf("Exec after resume = %v, %v", replay, err)
	}
	read, err := client.ReadFile(ctx, &sandboxpb.ReadFileRequest{Path: "file"})
	if err != nil || read.GetContent() != "persisted" {
		t.Fatalf("ReadFile after resume = %v, %v", read, err)
	}
	if headers := mock.ObservedTargetActorHeaders(); len(headers) != 4 {
		t.Fatalf("unexpected actor headers %v", headers)
	} else {
		for _, target := range headers {
			if target != "guild/"+handle.Name {
				t.Fatalf("unexpected actor header %q", target)
			}
		}
	}
}
