package substrate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/sandboxpb"
)

const roundRobinServiceConfig = `{"loadBalancingConfig":[{"round_robin":{}}]}`

var defaultKeepaliveParams = keepalive.ClientParameters{
	Time:                5 * time.Minute,
	Timeout:             20 * time.Second,
	PermitWithoutStream: false,
}

// ClientConfig configures the production gRPC Substrate Manager talking to
// ate-api-server (Control API) and atenet-router (HarnessService ingress).
type ClientConfig struct {
	// APITarget is the gRPC dial target for ate-api-server.
	// Defaults to "dns:///api.ate-system.svc:443".
	APITarget string
	// APIServerName is the TLS ServerName for ate-api-server.
	// Defaults to "api.ate-system.svc".
	APIServerName string

	// RouterAddr is the gRPC dial target for atenet-router.
	// Defaults to "atenet-router.ate-system.svc:443".
	RouterAddr string
	// RouterServerName is the TLS ServerName for atenet-router.
	// Defaults to "atenet-router.ate-system.svc".
	RouterServerName string

	// CAFile is the ClusterTrustBundle CA path.
	// Defaults to "/var/run/secrets/ate/ca/ca.crt".
	CAFile string
	// CredentialBundleFile is the Kubernetes podCertificate SPIFFE SVID path.
	// Defaults to "/var/run/secrets/ate/identity/credential-bundle.pem".
	CredentialBundleFile string

	// Optional overrides primarily used in integration tests.
	APIConn           *grpc.ClientConn
	RouterConn        *grpc.ClientConn
	Insecure          bool
	APIDialOptions    []grpc.DialOption
	RouterDialOptions []grpc.DialOption
	Keepalive         *keepalive.ClientParameters
}

// Client implements Manager over real Substrate v1.0.0 gRPC connections.
type Client struct {
	control        ateapipb.ControlClient
	apiConn        *grpc.ClientConn
	routerConn     *grpc.ClientConn
	ownsAPIConn    bool
	ownsRouterConn bool
}

var _ Manager = (*Client)(nil)

// NewClient initializes shared gRPC connections to ate-api-server (with
// round_robin headless DNS balancing) and atenet-router (with HTTP/2 keepalive).
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.APITarget == "" {
		cfg.APITarget = DefaultAPITarget
	}
	if cfg.APIServerName == "" {
		cfg.APIServerName = DefaultAPIServerName
	}
	if cfg.RouterAddr == "" {
		cfg.RouterAddr = DefaultRouterAddr
	}
	if cfg.RouterServerName == "" {
		cfg.RouterServerName = DefaultRouterServerName
	}
	if cfg.CAFile == "" {
		cfg.CAFile = DefaultCAFile
	}
	if cfg.CredentialBundleFile == "" {
		cfg.CredentialBundleFile = DefaultCredentialBundleFile
	}

	ka := defaultKeepaliveParams
	if cfg.Keepalive != nil {
		ka = *cfg.Keepalive
	}

	var caLoader *CABundleLoader
	var credLoader *CredentialLoader
	needsTLS := !cfg.Insecure && (cfg.APIConn == nil || cfg.RouterConn == nil)
	if needsTLS {
		var err error
		caLoader, err = NewCABundleLoader(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("init substrate CA loader: %w", err)
		}
		credLoader, err = NewCredentialLoader(cfg.CredentialBundleFile)
		if err != nil {
			return nil, fmt.Errorf("init substrate credential loader: %w", err)
		}
	}

	c := &Client{}

	if cfg.APIConn != nil {
		c.apiConn = cfg.APIConn
	} else {
		var apiOpts []grpc.DialOption
		if cfg.Insecure {
			apiOpts = append(apiOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
		} else {
			creds, err := NewDynamicMTLSCredentials(cfg.APIServerName, caLoader, credLoader)
			if err != nil {
				return nil, fmt.Errorf("init ate-api-server mTLS: %w", err)
			}
			apiOpts = append(apiOpts, grpc.WithTransportCredentials(creds))
		}
		apiOpts = append(apiOpts,
			grpc.WithDefaultServiceConfig(roundRobinServiceConfig),
			grpc.WithKeepaliveParams(ka),
		)
		apiOpts = append(apiOpts, cfg.APIDialOptions...)

		conn, err := grpc.NewClient(cfg.APITarget, apiOpts...)
		if err != nil {
			return nil, fmt.Errorf("dial ate-api-server %q: %w", cfg.APITarget, err)
		}
		c.apiConn = conn
		c.ownsAPIConn = true
	}

	if cfg.RouterConn != nil {
		c.routerConn = cfg.RouterConn
	} else {
		var routerOpts []grpc.DialOption
		if cfg.Insecure {
			routerOpts = append(routerOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
		} else {
			creds, err := NewDynamicMTLSCredentials(cfg.RouterServerName, caLoader, credLoader)
			if err != nil {
				if c.ownsAPIConn {
					_ = c.apiConn.Close()
				}
				return nil, fmt.Errorf("init atenet-router mTLS: %w", err)
			}
			routerOpts = append(routerOpts, grpc.WithTransportCredentials(creds))
		}
		routerOpts = append(routerOpts, grpc.WithKeepaliveParams(ka))
		routerOpts = append(routerOpts, cfg.RouterDialOptions...)

		conn, err := grpc.NewClient(cfg.RouterAddr, routerOpts...)
		if err != nil {
			if c.ownsAPIConn {
				_ = c.apiConn.Close()
			}
			return nil, fmt.Errorf("dial atenet-router %q: %w", cfg.RouterAddr, err)
		}
		c.routerConn = conn
		c.ownsRouterConn = true
	}

	c.control = ateapipb.NewControlClient(c.apiConn)
	return c, nil
}

// EnsureAtespace ensures the named Substrate Atespace exists, creating it if NotFound.
// Retries transient Unavailable errors (e.g. kube-router NetworkPolicy ipset sync right after pod boot).
func (c *Client) EnsureAtespace(ctx context.Context, name string) error {
	if err := ValidateDNSLabel(name); err != nil {
		return fmt.Errorf("atespace: %w", err)
	}
	const maxAttempts = 5
	backoff := 250 * time.Millisecond
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		_, err = c.control.GetAtespace(ctx, &ateapipb.GetAtespaceRequest{
			Atespace: &ateapipb.ObjectRef{Name: name},
		})
		if err == nil {
			return nil
		}
		if status.Code(err) == codes.NotFound {
			break
		}
		if status.Code(err) != codes.Unavailable || attempt == maxAttempts {
			return fmt.Errorf("get atespace %q: %w", name, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("get atespace %q: %w", name, ctx.Err())
		case <-time.After(backoff):
			backoff *= 2
		}
	}

	_, err = c.control.CreateAtespace(ctx, &ateapipb.CreateAtespaceRequest{
		Atespace: &ateapipb.Atespace{
			Metadata: &ateapipb.ResourceMetadata{Name: name},
		},
	})
	if err != nil && status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("create atespace %q: %w", name, err)
	}
	return nil
}

// EnsureActorTemplate validates spec, computes its content-addressed name
// (<harness>-<sha12>), and creates the immutable ActorTemplate if absent.
func (c *Client) EnsureActorTemplate(ctx context.Context, spec TemplateSpec) (string, error) {
	tmpl, err := spec.ToProto()
	if err != nil {
		return "", err
	}
	name := tmpl.GetMetadata().GetName()
	atespace := tmpl.GetMetadata().GetAtespace()

	rpcCtx := ctx
	if spec.NeedsPreviewHeader() {
		rpcCtx = WithPreviewAllowed(ctx)
	}

	_, err = c.control.GetActorTemplate(rpcCtx, &ateapipb.GetActorTemplateRequest{
		ActorTemplate: &ateapipb.ObjectRef{
			Atespace: atespace,
			Name:     name,
		},
	})
	if err == nil {
		return name, nil
	}
	if status.Code(err) != codes.NotFound {
		return "", fmt.Errorf("get actor template %s/%s: %w", atespace, name, err)
	}

	_, err = c.control.CreateActorTemplate(rpcCtx, &ateapipb.CreateActorTemplateRequest{
		ActorTemplate: tmpl,
	})
	if err != nil && status.Code(err) != codes.AlreadyExists {
		return "", fmt.Errorf("create actor template %s/%s: %w", atespace, name, err)
	}
	return name, nil
}

// ProvisionActor executes the mandatory 4-step Substrate provisioning order:
//  1. CreateActor with a fresh UUIDv4 actor name (<prefix>-<uuid>, never reused).
//  2. Invoke spec.OnCreated(ctx, handle) so caller persists actor_bindings.
//  3. CreateActorEgressPolicy("default", ...) BEFORE ResumeActor.
//  4. ResumeActor (handling ACTOR_STATE_CRASHED via RevertActor retry).
//
// If step 2, 3, or 4 fails, the partially created Actor is rolled back via DeleteActor.
func (c *Client) ProvisionActor(ctx context.Context, spec ActorSpec) (*ActorHandle, error) {
	if err := ValidateDNSLabel(spec.Atespace); err != nil {
		return nil, fmt.Errorf("atespace: %w", err)
	}
	if err := ValidateDNSLabel(spec.TemplateName); err != nil {
		return nil, fmt.Errorf("template_name: %w", err)
	}
	if spec.EgressPolicy == nil {
		return nil, errors.New("egress_policy is required before resuming an actor")
	}

	actorName := GenerateActorName(spec.NamePrefix)

	var workerSelector *ateapipb.Selector
	if len(spec.WorkerSelector) > 0 {
		labels := make(map[string]string, len(spec.WorkerSelector))
		for k, v := range spec.WorkerSelector {
			labels[k] = v
		}
		workerSelector = &ateapipb.Selector{MatchLabels: labels}
	}

	// Step 1: CreateActor (starts in ACTOR_STATE_SUSPENDED, allocates immutable UID).
	created, err := c.control.CreateActor(ctx, &ateapipb.CreateActorRequest{
		Actor: &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{
				Atespace: spec.Atespace,
				Name:     actorName,
			},
			ActorTemplate: &ateapipb.ObjectRef{
				Atespace: spec.Atespace,
				Name:     spec.TemplateName,
			},
			WorkerSelector: workerSelector,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create actor %s/%s: %w", spec.Atespace, actorName, err)
	}

	handle := &ActorHandle{
		Atespace:     spec.Atespace,
		Name:         actorName,
		UID:          created.GetMetadata().GetUid(),
		TemplateName: spec.TemplateName,
		State:        created.GetStatus().GetState(),
	}

	rollback := func() {
		rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		_ = c.DeleteActor(rbCtx, spec.Atespace, actorName)
	}

	// Step 2: Persist actor_bindings BEFORE egress policy and ResumeActor.
	if spec.OnCreated != nil {
		if err := spec.OnCreated(ctx, handle); err != nil {
			rollback()
			return nil, fmt.Errorf("actor onCreated callback %s/%s: %w", spec.Atespace, actorName, err)
		}
	}

	// Step 3: Attach singleton "default" egress policy BEFORE ResumeActor.
	policy := proto.Clone(spec.EgressPolicy).(*ateapipb.EgressPolicy)
	if policy.Metadata == nil {
		policy.Metadata = &ateapipb.ResourceMetadata{}
	}
	policy.Metadata.Atespace = spec.Atespace
	policy.Metadata.Name = DefaultEgressPolicyName

	_, err = c.control.CreateActorEgressPolicy(ctx, &ateapipb.CreateActorEgressPolicyRequest{
		Actor: &ateapipb.ObjectRef{
			Atespace: spec.Atespace,
			Name:     actorName,
		},
		EgressPolicy: policy,
	})
	if err != nil {
		rollback()
		return nil, fmt.Errorf("create actor egress policy %s/%s: %w", spec.Atespace, actorName, err)
	}

	// Step 4: ResumeActor (handling ACTOR_STATE_CRASHED via RevertActor retry).
	info, err := c.ResumeActor(ctx, spec.Atespace, actorName)
	if err != nil {
		rollback()
		return nil, fmt.Errorf("resume actor %s/%s: %w", spec.Atespace, actorName, err)
	}
	handle.State = info.State
	if info.UID != "" {
		handle.UID = info.UID
	}
	return handle, nil
}

// GetActor retrieves the current state of a Substrate Actor.
func (c *Client) GetActor(ctx context.Context, atespace, name string) (*ActorInfo, error) {
	actor, err := c.control.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{
			Atespace: atespace,
			Name:     name,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("get actor %s/%s: %w", atespace, name, err)
	}
	return actorInfoFromProto(actor), nil
}

// ResumeActor resumes an Actor, automatically recovering ACTOR_STATE_CRASHED
// via RevertActor and a single retry.
func (c *Client) ResumeActor(ctx context.Context, atespace, name string) (*ActorInfo, error) {
	ref := &ateapipb.ObjectRef{
		Atespace: atespace,
		Name:     name,
	}
	resp, err := c.control.ResumeActor(ctx, &ateapipb.ResumeActorRequest{Actor: ref})
	if err == nil {
		info := actorInfoFromProto(resp.GetActor())
		if info != nil && info.State != ateapipb.ActorState_ACTOR_STATE_CRASHED {
			return info, nil
		}
		// Actor reported CRASHED; revert and retry once.
		if revertErr := c.RevertActor(ctx, atespace, name); revertErr != nil {
			return nil, fmt.Errorf("revert crashed actor %s/%s: %w", atespace, name, revertErr)
		}
		retryResp, retryErr := c.control.ResumeActor(ctx, &ateapipb.ResumeActorRequest{Actor: ref})
		if retryErr != nil {
			return nil, fmt.Errorf("resume actor %s/%s after revert: %w", atespace, name, retryErr)
		}
		return actorInfoFromProto(retryResp.GetActor()), nil
	}

	// If ResumeActor rejected because the actor is currently CRASHED, revert and retry once.
	if status.Code(err) == codes.FailedPrecondition {
		cur, getErr := c.GetActor(ctx, atespace, name)
		if getErr == nil && cur != nil && cur.State == ateapipb.ActorState_ACTOR_STATE_CRASHED {
			if revertErr := c.RevertActor(ctx, atespace, name); revertErr != nil {
				return nil, fmt.Errorf("revert crashed actor %s/%s: %w", atespace, name, revertErr)
			}
			retryResp, retryErr := c.control.ResumeActor(ctx, &ateapipb.ResumeActorRequest{Actor: ref})
			if retryErr != nil {
				return nil, fmt.Errorf("resume actor %s/%s after revert: %w", atespace, name, retryErr)
			}
			return actorInfoFromProto(retryResp.GetActor()), nil
		}
	}

	return nil, fmt.Errorf("resume actor %s/%s: %w", atespace, name, err)
}

// SuspendActor suspends an Actor using DURABILITY_MODE_SYNCHRONOUS when sync is
// true, or DURABILITY_MODE_ASYNCHRONOUS when sync is false.
func (c *Client) SuspendActor(ctx context.Context, atespace, name string, sync bool) error {
	mode := ateapipb.DurabilityMode_DURABILITY_MODE_ASYNCHRONOUS
	if sync {
		mode = ateapipb.DurabilityMode_DURABILITY_MODE_SYNCHRONOUS
	}
	_, err := c.control.SuspendActor(ctx, &ateapipb.SuspendActorRequest{
		Actor: &ateapipb.ObjectRef{
			Atespace: atespace,
			Name:     name,
		},
		Options: &ateapipb.SuspendOptions{Mode: mode},
	})
	if err != nil {
		return fmt.Errorf("suspend actor %s/%s: %w", atespace, name, err)
	}
	return nil
}

// RevertActor reverts a crashed or running Actor back to its durable snapshot (SUSPENDED).
func (c *Client) RevertActor(ctx context.Context, atespace, name string) error {
	_, err := c.control.RevertActor(ctx, &ateapipb.RevertActorRequest{
		Actor: &ateapipb.ObjectRef{
			Atespace: atespace,
			Name:     name,
		},
	})
	if err != nil {
		return fmt.Errorf("revert actor %s/%s: %w", atespace, name, err)
	}
	return nil
}

// DeleteActor deletes an Actor, treating NotFound as idempotent success.
func (c *Client) DeleteActor(ctx context.Context, atespace, name string) error {
	_, err := c.control.DeleteActor(ctx, &ateapipb.DeleteActorRequest{
		Actor: &ateapipb.ObjectRef{
			Atespace: atespace,
			Name:     name,
		},
	})
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("delete actor %s/%s: %w", atespace, name, err)
	}
	return nil
}

// DialHarness returns a HarnessServiceClient bound to the shared atenet-router
// gRPC connection and an outgoing context carrying `ate-target-actor: <atespace>/<actorName>`.
func (c *Client) DialHarness(ctx context.Context, atespace, actorName string) (harnesspb.HarnessServiceClient, context.Context, error) {
	if atespace == "" || actorName == "" {
		return nil, nil, errors.New("atespace and actorName are required to dial harness")
	}
	if c.routerConn == nil {
		return nil, nil, errors.New("atenet-router connection is not initialized")
	}
	return harnesspb.NewHarnessServiceClient(c.routerConn), WithTargetActor(ctx, atespace, actorName), nil
}

// DialSandbox binds SandboxService calls to an Actor on the shared atenet-router connection.
func (c *Client) DialSandbox(ctx context.Context, atespace, actorName string) (sandboxpb.SandboxServiceClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidateDNSLabel(atespace); err != nil {
		return nil, fmt.Errorf("atespace: %w", err)
	}
	if err := ValidateDNSLabel(actorName); err != nil {
		return nil, fmt.Errorf("actor name: %w", err)
	}
	if c.routerConn == nil {
		return nil, errors.New("atenet-router connection is not initialized")
	}
	return sandboxpb.NewSandboxServiceClient(sandboxRouterConn{c.routerConn, atespace, actorName}), nil
}

type sandboxRouterConn struct {
	*grpc.ClientConn
	atespace  string
	actorName string
}

func (c sandboxRouterConn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	limits := []grpc.CallOption{
		grpc.MaxCallRecvMsgSize(sandboxpb.MaxMessageBytes),
		grpc.MaxCallSendMsgSize(sandboxpb.MaxMessageBytes),
	}
	return c.ClientConn.Invoke(WithTargetActor(ctx, c.atespace, c.actorName), method, args, reply, append(limits, opts...)...)
}

// Close closes any gRPC ClientConns owned by this Client.
func (c *Client) Close() error {
	var errs []error
	if c.ownsAPIConn && c.apiConn != nil {
		if err := c.apiConn.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if c.ownsRouterConn && c.routerConn != nil {
		if err := c.routerConn.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// GenerateActorName produces a unique RFC 1123 DNS-label Actor name
// `<prefix>-<uuidv4>` so Actor names are never reused across creates.
func GenerateActorName(prefix string) string {
	p := sanitizeDNSLabelPrefix(prefix)
	if p == "" {
		p = DefaultActorNamePrefix
	}
	// UUIDv4 is 36 chars; keep "<prefix>-<uuid>" <= 63 chars (max prefix = 26).
	const maxPrefix = MaxDNSLabelLen - 37
	if len(p) > maxPrefix {
		p = p[:maxPrefix]
		for len(p) > 0 && p[len(p)-1] == '-' {
			p = p[:len(p)-1]
		}
		if p == "" {
			p = DefaultActorNamePrefix
		}
	}
	return p + "-" + uuid.NewString()
}
