package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"log/slog"

	"net/http"
	"net/url"

	"runtime/debug"
	"sort"

	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/analytics"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"

	"guild.dev/server/pkg/hub"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/mcptools"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/projects"
	"guild.dev/server/pkg/push"
	"guild.dev/server/pkg/releases"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/scim"
	"guild.dev/server/pkg/skills"
	"guild.dev/server/pkg/spaces"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/telemetry"
	"guild.dev/server/pkg/threads"
	"guild.dev/server/pkg/web"
)

const defaultMaxBodyBytes = 2 * 1024 * 1024

// BuildInfo carries build-time version metadata exposed by /api/v1/health.
type BuildInfo struct {
	Version string
	Commit  string
}

// AppOption customizes optional collaborators during NewApp wiring (production or tests).
type AppOption func(*appOptions)

func WithRestateIngress(url string) AppOption {
	return func(o *appOptions) { o.restateIngress = &url }
}

func WithTurnRuntime(adapter *restateexec.TurnRuntimeAdapter) AppOption {
	return func(o *appOptions) { o.turnRuntime = adapter }
}

type appOptions struct {
	bus                  *bus.Bus
	restateIngress       *string
	turnRuntime          *restateexec.TurnRuntimeAdapter
	notifyHub            *db.NotifyHub
	substrateManager     substrate.Manager
	actorJWTVerifier     *substrate.ActorJWTVerifier
	oidcVerifier         *gateway.JWKSVerifier
	actorAuth            threads.ActorAuthenticator
	appInvoker           apps.ToolInvoker
	gwClient             *gateway.Client
	mcpPolicy            *mcp.URLPolicy
	pushSender           push.Sender
	pushGrace            *time.Duration
	execPolicy           *machines.ExecPolicy
	telemetry            *telemetry.Emitter
	wsRevalidateInterval time.Duration
}

// WithBus attaches a Core NATS bus for live streaming, stateless WS ticket replay protection,
// and cross-pod paired-Machine presence, displacement, and RPC.
func WithBus(b *bus.Bus) AppOption {
	return func(o *appOptions) { o.bus = b }
}

// WithNotifyHub injects an existing notification hub.
func WithNotifyHub(nh *db.NotifyHub) AppOption {
	return func(o *appOptions) { o.notifyHub = nh }
}

// WithSubstrateManager injects a Substrate Manager (e.g. subtest.MockManager in tests).
func WithSubstrateManager(m substrate.Manager) AppOption {
	return func(o *appOptions) { o.substrateManager = m }
}

// WithActorJWTVerifier injects a Substrate ES256 ActorJWT verifier (e.g. subtest.FakeIDP.NewVerifier).
func WithActorJWTVerifier(v *substrate.ActorJWTVerifier) AppOption {
	return func(o *appOptions) { o.actorJWTVerifier = v }
}

// WithOIDCJWKSVerifier overrides the OIDC JWKS verifier used for direct OIDC/workload JWTs on headless routes.
func WithOIDCJWKSVerifier(v *gateway.JWKSVerifier) AppOption {
	return func(o *appOptions) { o.oidcVerifier = v }
}

// WithActorAuthenticator overrides Actor JWT verification across internal MCP and hosted-files routes.
func WithActorAuthenticator(a threads.ActorAuthenticator) AppOption {
	return func(o *appOptions) { o.actorAuth = a }
}

// WithAppToolInvoker overrides the Gateway MCP ToolInvoker used by Apps data functions.
func WithAppToolInvoker(inv apps.ToolInvoker) AppOption {
	return func(o *appOptions) { o.appInvoker = inv }
}

// WithGatewayClient overrides the Guild Gateway HTTP client used for Integrations, Connections, and LLM proxying.
func WithGatewayClient(c *gateway.Client) AppOption {
	return func(o *appOptions) { o.gwClient = c }
}

// WithMCPURLPolicy overrides the SSRF URL policy for personal MCP and Gateway calls.
func WithMCPURLPolicy(p mcp.URLPolicy) AppOption {
	return func(o *appOptions) { o.mcpPolicy = &p }
}

// WithPushSender overrides the Web Push HTTP sender (useful for tests).
func WithPushSender(s push.Sender) AppOption {
	return func(o *appOptions) { o.pushSender = s }
}

// WithPushGrace overrides the turn-end read grace period before delivering Web Push notifications.
func WithPushGrace(d time.Duration) AppOption {
	return func(o *appOptions) { o.pushGrace = &d }
}

// WithExecPolicy overrides the loaded static exec policy ruleset.
func WithExecPolicy(p *machines.ExecPolicy) AppOption {
	return func(o *appOptions) { o.execPolicy = p }
}

// WithTelemetryEmitter attaches an OTLP trace emitter drained on App.Close.
func WithTelemetryEmitter(e *telemetry.Emitter) AppOption {
	return func(o *appOptions) { o.telemetry = e }
}

// WithWSRevalidateInterval overrides the WebSocket session revalidation interval.
func WithWSRevalidateInterval(d time.Duration) AppOption {
	return func(o *appOptions) { o.wsRevalidateInterval = d }
}

// App bundles the wired HTTP handler and all Guild domain services.
type App struct {
	Config           *config.Config
	Build            BuildInfo
	Pool             *pgxpool.Pool
	Objects          s3.Store
	Bus              *bus.Bus
	NotifyHub        *db.NotifyHub
	Telemetry        *telemetry.Emitter
	Auth             *auth.Handler
	SCIM             *scim.Handler
	SCIMStore        *scim.Store
	Org              *org.Handler
	OrgStore         *org.Store
	Access           *access.Handler
	AccessStore      *access.Store
	Projects         *projects.Handler
	ProjectsStore    *projects.Store
	Channels         *channels.Handler
	ChannelsStore    *channels.Store
	SwarmMonitor     *channels.SwarmMonitor
	Machines         *machines.Handler
	MachinesStore    *machines.Store
	MachineTools     *machines.ToolHandler
	Dispatcher       *machines.Dispatcher
	Approvals        *machines.ApprovalStore
	Threads          *threads.Handler
	ThreadsStore     *threads.Store
	SubstrateManager substrate.Manager
	ActorJWTVerifier *substrate.ActorJWTVerifier
	ActorAuth        *runtime.ActorAuthenticator
	RuntimeStore     *runtime.Store
	TurnRuntime      *restateexec.TurnRuntimeAdapter
	RuntimeHandler   *runtime.Handler
	LiveHub          *hub.LiveHub
	Tickets          *hub.TicketStore
	Feed             *hub.FeedForwarder
	Hub              *hub.Handler
	Apps             *apps.Handler
	AppsService      *apps.Service
	Spaces           *spaces.Service
	SpacesHandler    *spaces.Handler
	Skills           *skills.Handler
	SkillsService    *skills.Service
	MCP              *mcp.Handler
	MCPAggregator    *mcp.Aggregator
	MCPTools         *mcptools.Handler
	GatewayClient    *gateway.Client
	Routines         *routines.Handler
	RoutinesStore    *routines.Store
	Analytics        *analytics.Handler
	AnalyticsStore   *analytics.Store
	Push             *push.Handler
	PushNotifier     *push.Notifier
	Releases         *releases.Handler
	Mux              *http.ServeMux

	handler       http.Handler
	logger        *slog.Logger
	ownsNotify    bool
	ownsSubstrate bool
	bgMu          sync.Mutex
	bgStarted     bool
	bgCancel      context.CancelFunc
	bgWG          sync.WaitGroup
	dispatchWG    *sync.WaitGroup
}

// NewApp wires all 22 Guild packages into one complete HTTP handler and service graph.
func NewApp(
	cfg *config.Config,
	build BuildInfo,
	pool *pgxpool.Pool,
	objects s3.Store,
	masterKey []byte,
	logger *slog.Logger,
	opts ...AppOption,
) *App {
	if logger == nil {
		logger = slog.Default()
	}
	if build.Version == "" {
		build.Version = "dev"
	}
	if build.Commit == "" {
		build.Commit = "unknown"
	}

	var opt appOptions
	for _, fn := range opts {
		if fn != nil {
			fn(&opt)
		}
	}

	// 1. Auth (Keycloak/OIDC/SAML SSO, RBAC/Group sync, IdpRecheck, sessions, pairing, API keys, read-only admin).
	authStore := auth.NewStore(pool)
	recheck := auth.NewIDPRecheck(authStore, cfg, masterKey, logger)
	authHandler := auth.NewHandler(authStore, recheck, cfg, masterKey, logger)

	// 1b. SCIM 2.0 Provisioning Server (RFC 7643/7644 /scim/v2/* + admin bearer token CRUD).
	scimStore := scim.NewStore(pool)
	scimHandler := scim.NewHandler(scimStore, func() string {
		if cfg == nil {
			return ""
		}
		return strings.TrimRight(cfg.APIURL, "/")
	}, logger)

	// 2. Org (branding name/logo, remote_images, Thread/Routine kagent targets, org events).
	orgStore := org.NewStore(pool, cfg)
	orgHandler := org.NewHandler(
		orgStore,
		objects,
		authHandler.RequireUser,
		authHandler.RequireAdmin,
		func(ctx context.Context) (string, bool) {
			u := auth.UserFromContext(ctx)
			if u == nil {
				return "", false
			}
			return u.OrgID, true
		},
	)

	// 3. Access (resource access lists & Keycloak-synced subjects).
	accessStore := access.NewStore(pool)
	accessHandler := access.NewHandler(
		accessStore,
		authHandler.RequireUser,
		func(ctx context.Context) (access.Caller, bool) {
			u := auth.UserFromContext(ctx)
			if u == nil {
				return access.Caller{}, false
			}
			return access.Caller{
				OrgID:   u.OrgID,
				UserID:  u.ID,
				IsAdmin: u.Role == "admin",
			}, true
		},
	)

	// 4. WebSocket Hub (Tickets, LiveHub) — constructed early so presence & Machine dispatch wire cleanly.
	jwtSecret := ""
	if cfg != nil {
		jwtSecret = cfg.JWTSecret
	}
	tickets := hub.NewTicketStore(jwtSecret, opt.bus)
	connectorAuth := connectorAccess{pool: pool, tickets: tickets, validator: &hubSessionValidatorAdapter{authStore: authStore, recheck: recheck}, user: authHandler.RequireUser}
	liveHub := hub.NewLiveHub()
	if opt.bus != nil {
		liveHub.AttachBus(opt.bus)
	}

	// 5. Projects (Member-owned Projects CRUD + AGENTS.md reader).
	projectsStore := projects.NewStore(pool)
	projectsHandler := projects.NewHandler(
		projectsStore,
		authHandler.RequireUser,
		func(ctx context.Context) (projects.Caller, bool) {
			u := auth.UserFromContext(ctx)
			if u == nil {
				return projects.Caller{}, false
			}
			return projects.Caller{
				OrgID:   u.OrgID,
				UserID:  u.ID,
				IsAdmin: u.Role == "admin",
			}, true
		},
	)

	// 5b. Channels (shared team/org message streams with Access lists).
	channelsStore := channels.NewStore(pool)
	channelsHandler := channels.NewHandler(
		channelsStore,
		authHandler.RequireUser,
		func(ctx context.Context) (channels.Caller, bool) {
			u := auth.UserFromContext(ctx)
			if u == nil {
				return channels.Caller{}, false
			}
			return channels.Caller{
				OrgID:   u.OrgID,
				UserID:  u.ID,
				IsAdmin: u.Role == "admin",
			}, true
		},
	).WithObjects(objects)

	// 6. Machines (registry, exec policy, exact-call ApprovalStore, Dispatcher wired to LiveHub).
	machinesStore := machines.NewStore(pool)
	approvalsStore := machines.NewApprovalStore(pool)
	execPol := opt.execPolicy
	if execPol == nil {
		execPol = loadExecPolicy(cfg, logger)
	}
	machineAdapter := &hubMachineAdapter{liveHub: liveHub, machinesStore: machinesStore}
	toolTimeout := time.Duration(cfg.ClientToolTimeoutMs) * time.Millisecond
	if toolTimeout <= 0 {
		toolTimeout = 10 * time.Minute
	}
	dispatcher := machines.NewDispatcher(machineAdapter, toolTimeout)
	machineAdapter.setDispatcher(dispatcher)
	liveHub.OnToolResult = func(res hub.ToolResultPayload) {
		dispatcher.Resolve(machines.MachineInboundResult{
			RequestID: res.CallID,
			OK:        !res.IsError,
			IsError:   res.IsError,
			Content:   res.Content,
		})
	}
	liveHub.OnMachineDisconnected = func(machineID, connID string) {
		dispatcher.FailConnection(machineID, connID)
	}
	liveHub.OnRemoteToolDispatch = func(ctx context.Context, machineID string, req hub.ToolDispatchRPCRequest) hub.ToolDispatchRPCResponse {
		var args map[string]any
		if req.Arguments != "" && req.Arguments != "{}" {
			_ = json.Unmarshal([]byte(req.Arguments), &args)
		}
		if req.UserID != "" {
			ctx = auth.WithUser(ctx, &auth.User{ID: req.UserID, OrgID: req.OrgID})
		}
		out, err := dispatcher.DispatchLocal(ctx, machines.ToolDispatchRequest{
			MachineID: machineID,
			OrgID:     req.OrgID,
			ChatID:    req.ChatID,
			CallID:    req.CallID,
			Tool:      req.Name,
			Args:      args,
			Workdir:   req.Workdir,
			Timeout:   time.Duration(req.TimeoutMs) * time.Millisecond,
		})
		if err != nil {
			resp := hub.ToolDispatchRPCResponse{OK: false, IsError: true, Error: err.Error()}
			switch {
			case errors.Is(err, machines.ErrMachineOffline), errors.Is(err, hub.ErrMachineOffline):
				resp.ErrorCode = "offline"
			case errors.Is(err, machines.ErrMachineTimeout), errors.Is(err, hub.ErrMachineTimeout), errors.Is(err, context.DeadlineExceeded):
				resp.ErrorCode = "timeout"
			case errors.Is(err, hub.ErrForeignOwner):
				resp.ErrorCode = "foreign_owner"
			}
			return resp
		}
		return hub.ToolDispatchRPCResponse{
			OK:      !out.IsError,
			Content: out.Content,
			IsError: out.IsError,
			Error:   out.Error,
		}
	}
	machinesHandler := machines.NewHandler(
		machinesStore,
		machineAdapter,
		dispatcher,
		&sessionRevokerAdapter{pool: pool},
		connectorAuth.require,
		func(ctx context.Context) (machines.Caller, bool) {
			u := auth.UserFromContext(ctx)
			if u == nil {
				return machines.Caller{}, false
			}
			return machines.Caller{
				OrgID:   u.OrgID,
				UserID:  u.ID,
				IsAdmin: u.Role == "admin",
			}, true
		},
	)

	// 7. Personal MCP & shared MCP HTTP client (SSRF guard, OAuth, member-filtered aggregator).
	mcpPolicy := mcp.URLPolicy{
		AllowedHosts: cfg.MCPAllowedHosts,
		AllowPrivate: cfg.MCPAllowPrivate,
	}
	if opt.mcpPolicy != nil {
		mcpPolicy = *opt.mcpPolicy
	}
	mcpStore := mcp.NewStore(pool, masterKey)
	mcpClient := mcp.NewClient(mcpPolicy)

	// 7b. Semi-independent Guild Gateway client (Integrations, per-user OAuth Connections, Hosted LLM Gateway).
	gwClient := opt.gwClient
	if gwClient == nil && cfg.GatewayURL != "" {
		gwClient = gateway.NewClient(cfg.GatewayURL, cfg.GatewayInternalKey, cfg.APIURL)
	}

	// 8. Apps (CRUD, signed iframe page, safe-tools-only data functions wired to guild-gateway, OpenUI prompt).
	appsStore := apps.NewStore(pool)
	appInvoker := opt.appInvoker
	var gwAppsAdapter *gatewayAppsAdapter
	if gwClient != nil {
		gwAppsAdapter = &gatewayAppsAdapter{client: gwClient, pool: pool}
	}
	if appInvoker == nil {
		if gwAppsAdapter != nil {
			appInvoker = gwAppsAdapter
		} else {
			gatewayURL := cfg.MCPGatewayURL
			if gatewayURL != "" {
				appInvoker = &apps.GatewayToolInvoker{
					EndpointURL: gatewayURL,
					Client:      mcpClient,
					HeaderProvider: func(ctx context.Context, viewer apps.Viewer) (map[string]string, error) {
						if cfg.OIDC == nil || viewer.UserID == "" {
							return nil, nil
						}
						u, err := authStore.GetUser(ctx, viewer.UserID)
						if err != nil || u == nil || u.IdentityType != "oidc" {
							return nil, nil
						}
						adm, err := recheck.AdmissionIDToken(ctx, u)
						if err != nil || adm == nil || adm.Token == "" {
							return nil, nil
						}
						return map[string]string{"Authorization": "Bearer " + adm.Token}, nil
					},
				}
			}
		}
	}
	appsSvc := apps.NewService(appsStore, accessStore, appInvoker, cfg.JWTSecret)
	if gwAppsAdapter != nil {
		appsSvc.WithTeamSimulator(gwAppsAdapter)
	}
	appsHandler := apps.NewHandler(appsSvc)

	// 8b. Spaces (standalone org/shared knowledge Spaces & Project workspaces, folders, versioned files, hybrid search, org settings).
	spacesStore := spaces.NewStore(pool)
	var spacesGWAdapter *gatewayEmbedderAdapter
	var visionCaptioner spaces.VisionCaptioner
	if gwClient != nil {
		spacesGWAdapter = &gatewayEmbedderAdapter{client: gwClient, authStore: authStore, pool: pool}
		visionCaptioner = spacesGWAdapter.CaptionImage
	}
	doclingURL := ""
	if cfg != nil {
		doclingURL = cfg.DoclingURL
	}
	spacesConverter := spaces.NewConverter(doclingURL, visionCaptioner)
	spacesSvc := spaces.NewService(spacesStore, objects, spacesConverter).
		WithJWTSecret(jwtSecret).
		WithLogger(logger)
	if spacesGWAdapter != nil {
		spacesSvc.
			WithEmbedder(spacesGWAdapter).
			WithReranker(spacesGWAdapter).
			WithTextCompleter(spacesGWAdapter)
	}
	spacesHandler := spaces.NewHandler(spacesSvc, authHandler.RequireUser, authHandler.RequireAdmin)

	// 9. Skills (CRUD, S3 bundles, PG skill_read_events read_stats, skills.sync_v1 fan-out to paired Machines).
	skillsStore := skills.NewStore(pool)
	var skillsSvc *skills.Service
	skillsSvc = skills.NewService(
		skillsStore,
		objects,
		skills.WithSelfBaseURL(cfg.SelfBaseURL),
		skills.WithOnInstallChange(func(orgID, userID string) {
			go func() {
				syncCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				payload, err := skillsSvc.SyncPayload(syncCtx, orgID, userID)
				if err != nil {
					logger.Warn("skills sync payload build failed", "org_id", orgID, "user_id", userID, "err", err)
					return
				}
				rows, err := machinesStore.ListForUser(syncCtx, orgID, userID)
				if err != nil {
					return
				}
				for _, m := range rows {
					if !liveHub.MachineOnline(m.MachineID) {
						continue
					}
					if _, err := liveHub.MachineRequestForUser(syncCtx, m.MachineID, orgID, userID, "skills.sync_v1", payload, 8*time.Second); err != nil {
						logger.Debug("skills.sync_v1 push failed", "machine_id", m.MachineID, "err", err)
					}
				}
			}()
		}),
	)
	skillsHandler := skills.NewHandler(skillsSvc)

	// 10. Threads store (atomic queue/transcript state, attachments, hosted-files, context occupancy).
	threadsStore := threads.NewStore(pool, liveHub)

	// 11. Web Push (VAPID, subscriptions, turn-end grace-period notifier driven by worker callbacks).
	pushStore := push.NewStore(pool)
	pushSenderFn := func(ctx context.Context) (push.Sender, error) {
		if opt.pushSender != nil {
			return opt.pushSender, nil
		}
		keys, err := push.LoadOrCreateVAPIDKeys(ctx, pool)
		if err != nil {
			return nil, err
		}
		return &push.HTTPSender{
			Keys:    keys,
			Subject: push.Subject(cfg.APIURL),
		}, nil
	}
	var pushOpts []push.NotifierOption
	pushOpts = append(pushOpts, push.WithLogger(logger))
	if opt.pushGrace != nil {
		pushOpts = append(pushOpts, push.WithGrace(*opt.pushGrace))
	}
	pushNotifier := push.NewNotifier(pushStore, threadsStore, pushSenderFn, pushOpts...)
	pushHandler := push.NewHandler(pool, pushStore, pushNotifier)

	// 12. Direct-Substrate Control Client, ActorJWT Verifier, and Guild v0.9 Runtime.
	subMgr := opt.substrateManager
	ownsSubstrate := false
	if subMgr == nil && strings.TrimSpace(cfg.Substrate.APIAddr) != "" {
		client, err := substrate.NewClient(substrate.ClientConfig{
			APITarget:            cfg.Substrate.APIAddr,
			RouterAddr:           cfg.Substrate.RouterAddr,
			CAFile:               cfg.Substrate.ServerCAFile,
			CredentialBundleFile: cfg.Substrate.ClientCertFile,
		})
		if err != nil {
			logger.Error("failed to initialize substrate client", "api_addr", cfg.Substrate.APIAddr, "err", err)
		} else {
			subMgr = client
			ownsSubstrate = true
		}
	}

	controlAudience := strings.TrimSpace(cfg.Substrate.ActorJWTAudience)
	if controlAudience == "" {
		controlAudience = substrate.AudienceGuildControl
	}
	actorVerifier := opt.actorJWTVerifier
	if actorVerifier == nil {
		issuer := strings.TrimSpace(cfg.Substrate.ActorJWTIssuer)
		if issuer == "" {
			issuer = substrate.DefaultIDPIssuer
		}
		jwksURL := strings.TrimSpace(cfg.Substrate.ActorJWTJWKSURL)
		if jwksURL == "" {
			jwksURL = substrate.DefaultIDPJWKSURL
		}
		v, err := substrate.NewActorJWTVerifier(substrate.ActorJWTVerifierConfig{
			Issuer:           issuer,
			JWKSURL:          jwksURL,
			RequiredAudience: controlAudience,
			CAFile:           cfg.Substrate.ActorJWTCAFile,
		})
		if err != nil {
			logger.Warn("actor JWT verifier not initialized", "err", err)
		} else {
			actorVerifier = v
		}
	}

	rtStore := runtime.NewStore(pool).WithObjects(objects)
	rtActorAuth := runtime.NewActorAuthenticator(actorVerifier, rtStore)
	actorAuth := opt.actorAuth
	if actorAuth == nil {
		actorAuth = rtActorAuth
	}

	routinesStore := routines.NewStore(pool)
	restateURL := cfg.RestateIngressURL
	if opt.restateIngress != nil {
		restateURL = *opt.restateIngress
	}
	adapter := opt.turnRuntime
	if adapter == nil && restateURL != "" {
		adapter = &restateexec.TurnRuntimeAdapter{}
	}
	var turnRuntime threads.TurnRuntime
	var execution runtime.ExecutionController
	if adapter != nil {
		configured := *adapter
		adapter = &configured
		if adapter.Ingress == nil && restateURL != "" {
			adapter.Ingress = restateexec.NewIngressClient(restateURL)
		}
		if adapter.Ingress != nil {
			spacesSvc.WithDispatcher(adapter.Ingress)
		}
		if adapter.Store == nil {
			adapter.Store = restateexec.NewPGStore(pool)
			adapter.Store.Threads, adapter.Store.Runtime, adapter.Store.RoutineStore = threadsStore, rtStore, routinesStore
		}
		if adapter.Store.SwarmLifecycle == nil {
			adapter.Store.SwarmLifecycle = channelsStore
		}
		if adapter.LiveView == nil {
			adapter.LiveView = func(chatID string) threads.LiveBuffers {
				return liveHub.LiveBuffersOrFetch(context.Background(), chatID)
			}
		}
		if adapter.SubscribeLive == nil {
			adapter.SubscribeLive = liveHub.SubscribeLive
		}
		turnRuntime, execution = adapter, adapter
	}
	rtHandler := runtime.NewHandler(execution, rtStore, threadsStore).WithSkipGetRunRoute()
	if spacesGWAdapter != nil {
		dreamer := runtime.NewDreamer(rtStore, spacesGWAdapter, slog.Default())
		rtHandler.WithDreamer(dreamer)
		dreamer.StartBackgroundLoop(context.Background())
	}

	// Wire channel @mention Web Push notifications and asynchronous @Profile agent dispatch.
	mentionNotifyFn := func(ctx context.Context, mentionedUserIDs []string, channelID, channelName string, msg channels.ChannelMessage) {
		parentID := ""
		if msg.ParentMessageID != nil {
			parentID = *msg.ParentMessageID
		}
		for _, uid := range mentionedUserIDs {
			pushNotifier.NotifyMention(ctx, uid, channelID, parentID, channelName, msg.AuthorLabel, msg.Body)
		}
	}
	channelsHandler.WithMentionNotifier(mentionNotifyFn)
	var channelDispatcher *channels.AgentDispatcher
	if execution != nil {
		profileLister := func(ctx context.Context, orgID, callerUserID string, callerIsAdmin bool) ([]channels.ProfileCandidate, error) {
			rows, err := rtStore.ListProfiles(ctx, orgID, true)
			if err != nil {
				return nil, err
			}
			var callerTeams []string
			if !callerIsAdmin {
				if resolved, err := rtStore.ResolvePrincipal(ctx, orgID, callerUserID); err == nil && resolved != nil {
					callerTeams = resolved.Teams
				}
			}
			out := make([]channels.ProfileCandidate, 0, len(rows))
			for _, p := range rows {
				if !channelCallerAllowedForProfile(callerIsAdmin, callerTeams, p.AllowedTeams) {
					continue
				}
				singletonID := ""
				if p.SingletonChatID != nil {
					singletonID = *p.SingletonChatID
				}
				out = append(out, channels.ProfileCandidate{
					ID:              p.ID,
					Slug:            p.Slug,
					Label:           p.Label,
					SessionMode:     p.SessionMode,
					SingletonChatID: singletonID,
				})
			}
			return out, nil
		}
		channelRunner := &channelHeadlessRunner{
			execution: execution,
			authStore: authStore,
			rtStore:   rtStore,
		}
		dispatcher := channels.NewAgentDispatcher(channelsStore, profileLister, channelRunner, logger).
			WithMentionNotifier(mentionNotifyFn)
		if adapter != nil && adapter.Ingress != nil {
			dispatcher.WithPeerDelivery(func(ctx context.Context, chat, text string) error {
				return adapter.Steer(ctx, chat, restateexec.SteerInput{ID: crypto.UUIDv7(), Text: text, Internal: true})
			})
		}
		if passive, ok := turnRuntime.(interface {
			AppendPassiveEvent(context.Context, string, restateexec.PassiveEventInput) error
		}); ok {
			dispatcher.WithPassiveEcho(func(ctx context.Context, parentChatID, content string) {
				_ = passive.AppendPassiveEvent(ctx, parentChatID, restateexec.PassiveEventInput{
					ID:      crypto.UUIDv7(),
					Source:  "channel_subscription",
					Content: content,
				})
			})
		}
		channelDispatcher = dispatcher
		channelsHandler.WithAgentTrigger(dispatcher.Trigger())
		channelsHandler.WithTaskRunner(dispatcher.TaskRunner())
		channelsHandler.WithTaskCommentTrigger(dispatcher.TaskCommentTrigger())
		channelsHandler.WithSwarmDispatcher(dispatcher)
		channelsStore.SetTaskAutoDispatcher(dispatcher.AutoDispatcher())
		if stopper, ok := turnRuntime.(interface {
			Stop(context.Context, string, string, string) error
		}); ok {
			channelsStore.SetRunCanceller(func(ctx context.Context, orgID, chatID string) {
				_ = stopper.Stop(ctx, orgID, "", chatID)
			})
		}
		if turnStopper, ok := turnRuntime.(interface {
			StopTurn(context.Context, string, string, string) error
		}); ok {
			channelsStore.SetTurnCanceller(func(ctx context.Context, orgID, chatID, turnID string) {
				_ = turnStopper.StopTurn(ctx, orgID, chatID, turnID)
			})
		}
	}
	machinesHandler.WithAlertPoster(&channelHarnessAlertPoster{store: channelsStore})

	var swarmMonitor *channels.SwarmMonitor
	if channelsStore != nil && machinesStore != nil {
		prober := channels.NewMachineTelemetryRunProber(
			machinesStore,
			func(machineID string) bool {
				return liveHub != nil && liveHub.MachineOnline(machineID)
			},
		).WithHostedTurnLookup(channelsStore)
		swarmMonitor = channels.NewSwarmMonitor(channelsStore, prober, channelDispatcher, logger)
	}

	// 13. Threads HTTP handler wired to Restate and the Substrate Actor authenticator.
	threadsHandler := threads.NewHandler(threadsStore, objects, cfg, turnRuntime, actorAuth)

	// 14. Paired-Machine tool handler for Restate hosted Turns.
	machineTools := machines.NewToolHandler(machines.ToolHandlerConfig{
		Pool:       pool,
		Dispatcher: dispatcher,
		Approvals:  approvalsStore,
		Policy:     execPol,
	})

	// 15. Personal MCP Aggregator (/api/v1/internal/personal-mcp) wired to Actor resolver.
	personalMCPResolver := mcp.ActorResolverFunc(func(r *http.Request) (*mcp.ActorIdentity, error) {
		scope, err := resolveActorSessionScope(r.Context(), pool, actorAuth, controlAudience, r.Header.Get("Authorization"))
		if err != nil {
			return nil, err
		}
		return &mcp.ActorIdentity{
			OrgID:         scope.OrgID,
			UserID:        scope.UserID,
			ChatID:        scope.ChatID,
			Role:          scope.Role,
			ToolAllowlist: scope.ToolAllowlist,
			ToolDenylist:  scope.ToolDenylist,
		}, nil
	})
	mcpAgg := mcp.NewAggregator(mcpStore, mcpClient, mcpPolicy, personalMCPResolver)
	mcpHandler := mcp.NewHandler(mcpStore, mcpClient, mcpPolicy, cfg.APIURL).WithAggregator(mcpAgg)

	internalKey := cfg.InternalKey
	if internalKey == "" {
		internalKey = cfg.GatewayInternalKey
	}

	// 16. Built-in Guild Actor MCP tools (/api/v1/internal/guild-tools).
	guildToolsResolver := mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
		if claims, ok := verifyExternalHarnessMCPTokenWithLiveness(r.Context(), pool, internalKey, r.Header.Get("Authorization")); ok {
			id := &mcptools.ActorIdentity{
				OrgID:     claims.OrgID,
				UserID:    claims.UserID,
				ChatID:    claims.ChatID,
				ProfileID: claims.ProfileID,
			}
			if pool != nil {
				if !crypto.IsUUID(claims.UserID) {
					return nil, fmt.Errorf("external harness user inactive or missing")
				}
				var role, email, displayName string
				if uerr := pool.QueryRow(r.Context(),
					`SELECT COALESCE(role, ''), COALESCE(email, ''), COALESCE(display_name, '') FROM users WHERE id = $1::uuid AND org_id = $2::uuid AND active = true`,
					claims.UserID, claims.OrgID,
				).Scan(&role, &email, &displayName); uerr != nil {
					return nil, fmt.Errorf("external harness user inactive or missing")
				}
				id.Role = strings.TrimSpace(role)
				id.Email = strings.TrimSpace(email)
				id.Label = firstNonEmptyStr(displayName, email)
			}
			var chatTitle string
			if pool != nil && crypto.IsUUID(claims.ChatID) {
				_ = pool.QueryRow(r.Context(),
					`SELECT COALESCE(title, '') FROM chats WHERE id = $1::uuid AND org_id = $2::uuid`,
					claims.ChatID, claims.OrgID,
				).Scan(&chatTitle)
			}
			var profPolicy runtime.MCPPolicy
			if claims.ProfileID != "" && rtStore != nil {
				prof, perr := rtStore.GetProfileByID(r.Context(), claims.ProfileID)
				if perr != nil || prof == nil || prof.OrgID != claims.OrgID {
					return nil, errors.New("profile not found in org")
				}
				id.ProfileID = prof.ID
				id.ProfileLabel = firstNonEmptyStr(chatTitle, prof.Label, prof.Slug)
				profPolicy = prof.MCPPolicy
				applyProfileMCPPolicyToActor(id, profPolicy)
			} else if strings.TrimSpace(chatTitle) != "" {
				id.ProfileLabel = strings.TrimSpace(chatTitle)
			}
			if pool != nil && crypto.IsUUID(claims.ChatID) {
				var reqRaw []byte
				if crypto.IsUUID(claims.TurnID) {
					_ = pool.QueryRow(r.Context(),
						`SELECT request FROM turn_commands WHERE id = $1::uuid AND chat_id = $2::uuid`,
						claims.TurnID, claims.ChatID,
					).Scan(&reqRaw)
				}
				if len(reqRaw) == 0 {
					_ = pool.QueryRow(r.Context(),
						`SELECT request FROM turn_commands WHERE chat_id = $1::uuid AND status = 'running' ORDER BY position DESC LIMIT 1`,
						claims.ChatID,
					).Scan(&reqRaw)
				}
				if len(reqRaw) > 0 {
					var admitted restateexec.SubmitRequest
					if json.Unmarshal(reqRaw, &admitted) == nil && (admitted.ParentToolPolicy != nil || admitted.ChildToolPolicy != nil) {
						effective := composeWorkerToolPolicy(profPolicy, admitted)
						id.ToolPolicy = &effective
						id.DisableHistoryTools = effective.HistoryToolsDisabled()
						id.DisableAppTools = effective.AppToolsDisabled()
						id.DisableSpaceTools = effective.SpaceToolsDisabled()
					}
				}
			}
			if pool != nil && crypto.IsUUID(claims.ChatID) && projectsStore != nil {
				var pid *string
				if err := pool.QueryRow(r.Context(),
					`SELECT COALESCE(
					   (SELECT NULLIF(tc.payload->>'project_id', '') FROM turn_commands tc
					    WHERE tc.chat_id = c.id AND tc.status = 'running'
					    ORDER BY tc.position DESC LIMIT 1),
					   c.project_id::text
					 ) FROM chats c WHERE c.id = $1 AND c.org_id = $2`,
					claims.ChatID, claims.OrgID,
				).Scan(&pid); err == nil && pid != nil && crypto.IsUUID(*pid) {
					id.ProjectID = *pid
				}
			}
			return id, nil
		}
		scope, err := resolveActorSessionScope(r.Context(), pool, actorAuth, controlAudience, r.Header.Get("Authorization"))
		if err != nil {
			return nil, err
		}
		id := &mcptools.ActorIdentity{
			OrgID:         scope.OrgID,
			UserID:        scope.UserID,
			ChatID:        scope.ChatID,
			Role:          scope.Role,
			Email:         scope.Email,
			Label:         scope.Label,
			ToolAllowlist: scope.ToolAllowlist,
			ToolDenylist:  scope.ToolDenylist,
		}
		if scope.ProfileID != "" {
			if prof, perr := rtStore.GetProfileByID(r.Context(), scope.ProfileID); perr == nil && prof != nil {
				id.ProfileID = prof.ID
				id.ProfileLabel = strings.TrimSpace(prof.Label)
				if id.ProfileLabel == "" {
					id.ProfileLabel = prof.Slug
				}
				if prof.MCPPolicy.IncludeGuildHistoryTools != nil && !*prof.MCPPolicy.IncludeGuildHistoryTools {
					id.DisableHistoryTools = true
				}
				if prof.MCPPolicy.IncludeAppTools != nil && !*prof.MCPPolicy.IncludeAppTools {
					id.DisableAppTools = true
				}
				if prof.MCPPolicy.IncludeSpaceTools != nil && !*prof.MCPPolicy.IncludeSpaceTools {
					id.DisableSpaceTools = true
				}
			}
		}
		if crypto.IsUUID(scope.ChatID) && projectsStore != nil {
			var pid *string
			if err := pool.QueryRow(r.Context(),
				`SELECT COALESCE(
				   (SELECT NULLIF(tc.payload->>'project_id', '') FROM turn_commands tc
				    WHERE tc.chat_id = c.id AND tc.status = 'running'
				    ORDER BY tc.position DESC LIMIT 1),
				   c.project_id::text
				 ) FROM chats c WHERE c.id = $1 AND c.org_id = $2`,
				scope.ChatID, scope.OrgID,
			).Scan(&pid); err == nil && pid != nil && crypto.IsUUID(*pid) {
				id.ProjectID = *pid
			}
		}
		return id, nil
	})
	mcpToolsHandler := mcptools.NewHandler(mcptools.Deps{
		SwarmWorkspace: &channels.SwarmWorkspace{Pool: pool, Objects: objects, Store: channelsStore, Dispatcher: channelDispatcher},
		Resolver:       guildToolsResolver,
		History:        &threadHistoryAdapter{store: threadsStore},
		Apps:           appsSvc,
		Skills:         skillsSvc,
		Spaces:         spacesSvc,
		Projects:       projectsStore,
		AppApprovals:   &appApprovalAdapter{pool: pool},
	})

	// 17. Routines (Member-owned CRUD and durable execution).
	var orchestrator routines.RoutineOrchestrator
	if adapter != nil {
		orchestrator = adapter
	}
	mcpToolsHandler.WithRoutines(&orchestratedRoutineService{store: routinesStore, orchestrator: orchestrator})
	mcpToolsHandler.WithChannelTasks(channelsStore)
	mcpToolsHandler.WithSwarmRuntime(channelsStore, channelDispatcher)
	mcpToolsHandler.WithAgentMemory(rtStore)
	mcpToolsHandler.WithMachines(machinesStore, func(machineID string) bool {
		return liveHub != nil && liveHub.MachineOnline(machineID)
	})
	routinesHandler := routines.NewHandler(
		routinesStore,
		orchestrator,
		authHandler.RequireUser,
		func(ctx context.Context) (routines.Caller, bool) {
			u := auth.UserFromContext(ctx)
			if u == nil {
				return routines.Caller{}, false
			}
			return routines.Caller{
				OrgID:   u.OrgID,
				UserID:  u.ID,
				IsAdmin: u.Role == "admin",
			}, true
		},
	)

	// 18. Analytics (PG-only Usage, PG-only Activity Conversations, Runs, Agent Threads, read-only legacy Agents & Coordinator).
	analyticsStore := analytics.NewStore(pool)
	agentThreadsBridge := &agentThreadsAdapter{threads: threadsStore, runtime: turnRuntime}
	analyticsHandler := analytics.NewHandler(
		analyticsStore,
		authHandler.RequireUser,
		func(ctx context.Context) (analytics.Caller, bool) {
			u := auth.UserFromContext(ctx)
			if u == nil {
				return analytics.Caller{}, false
			}
			return analytics.Caller{
				OrgID:   u.OrgID,
				UserID:  u.ID,
				IsAdmin: u.Role == "admin",
			}, true
		},
	).WithAgentThreads(agentThreadsBridge, agentThreadsBridge).WithSkipGetRunRoute()

	// 19. Desktop Releases (GitHub updater manifest & downloads).
	releasesSvc := releases.NewService(releases.Config{
		Repository:    cfg.ReleaseRepository,
		ServerVersion: build.Version,
		ServerCommit:  build.Commit,
		Logger:        logger,
	})
	releasesHandler := releases.NewHandler(releasesSvc, authHandler.RequireUser)

	// 20. LiveHub FeedForwarder wired to NotifyHub with all real domain snapshot providers.
	liveHub.ChatOwnerLookup = func(ctx context.Context, chatID string) (string, string, bool) {
		sess, err := threadsStore.GetSessionByChatID(ctx, chatID)
		if err != nil || sess == nil {
			return "", "", false
		}
		return sess.OrgID, sess.UserID, true
	}
	liveHub.CanViewChat = func(ctx context.Context, orgID, userID, role, chatID string) bool {
		_, err := threadsStore.GetChat(ctx, orgID, chatID, &auth.User{
			ID:    userID,
			OrgID: orgID,
			Role:  role,
		})
		return err == nil
	}
	providers := buildSnapshotProviders(
		pool,
		cfg,
		build,
		authStore,
		scimStore,
		orgStore,
		projectsStore,
		machinesStore,
		appsSvc,
		spacesSvc,
		skillsStore,
		routinesStore,
		analyticsStore,
		liveHub,
		rtStore,
		gwClient,
	)
	providers.ServerVersion = build.Version
	channelAdminLookup := func(ctx context.Context, userID string) bool {
		if authStore == nil {
			return false
		}
		u, err := authStore.GetUser(ctx, userID)
		return err == nil && u != nil && u.Role == "admin"
	}
	providers.Channels = func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
		rows, err := channelsStore.ListForUser(ctx, orgID, userID, channelAdminLookup(ctx, userID))
		if err != nil {
			return nil, err
		}
		if rows == nil {
			rows = []channels.ChannelSummary{}
		}
		return json.Marshal(rows)
	}
	providers.ChannelState = func(ctx context.Context, orgID, userID, channelID string) (json.RawMessage, json.RawMessage, bool, error) {
		isAdmin := channelAdminLookup(ctx, userID)
		ch, err := channelsStore.GetForUser(ctx, orgID, userID, isAdmin, channelID)
		if err != nil {
			return nil, nil, false, err
		}
		msgs, hasMore, _, err := channelsStore.ListMessages(ctx, orgID, userID, isAdmin, channelID, 0, 50)
		if err != nil {
			return nil, nil, false, err
		}
		if msgs == nil {
			msgs = []channels.ChannelMessage{}
		}
		chJSON, err := json.Marshal(ch)
		if err != nil {
			return nil, nil, false, err
		}
		msgsJSON, err := json.Marshal(msgs)
		if err != nil {
			return nil, nil, false, err
		}
		return chJSON, msgsJSON, hasMore, nil
	}
	providers.ChannelMessages = func(ctx context.Context, orgID, userID, channelID string, afterSeq int64) (json.RawMessage, error) {
		isAdmin := channelAdminLookup(ctx, userID)
		msgs, err := channelsStore.ListMessagesAfter(ctx, orgID, userID, isAdmin, channelID, afterSeq, 50)
		if err != nil {
			return nil, err
		}
		return json.Marshal(msgs)
	}
	providers.ChannelTasks = func(ctx context.Context, orgID, userID, channelID string) (json.RawMessage, error) {
		isAdmin := channelAdminLookup(ctx, userID)
		if channelID == "" {
			tasks, err := channelsStore.ListVisibleTasks(ctx, orgID, userID, isAdmin, channels.ListTasksFilter{})
			if err != nil {
				return nil, err
			}
			return json.Marshal(tasks)
		}
		tasks, err := channelsStore.ListTasks(ctx, orgID, userID, isAdmin, channelID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(tasks)
	}
	providers.ChannelMentions = func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
		mentions, err := channelsStore.ListUnreadMentions(ctx, orgID, userID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(mentions)
	}
	providers.Boards = func(ctx context.Context, orgID string) (json.RawMessage, error) {
		boards, err := channelsStore.ListBoards(ctx, orgID, "")
		if err != nil {
			return nil, err
		}
		return json.Marshal(boards)
	}
	providers.Swarms = func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
		swarms, err := channelsStore.VisibleSwarms(ctx, orgID, userID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(swarms)
	}
	providers.SwarmInstances = func(ctx context.Context, orgID, userID string) (json.RawMessage, error) {
		instances, err := channelsStore.ListVisibleSwarmInstances(ctx, orgID, userID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(instances)
	}
	providers.TeamExecutors = func(ctx context.Context, orgID string) (json.RawMessage, error) {
		rows, err := machinesStore.ListTeamExecutors(ctx, orgID)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			rows[i].Online = liveHub.MachineOnline(rows[i].MachineID)
		}
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].Online != rows[j].Online {
				return rows[i].Online
			}
			return rows[i].LastSeenAt > rows[j].LastSeenAt
		})
		return json.Marshal(rows)
	}
	providers.ProfileMemory = func(ctx context.Context, orgID, userID, userRole, profileID string) (json.RawMessage, bool, error) {
		return rtStore.GetProfileMemorySnapshotForUser(ctx, orgID, userID, userRole, profileID)
	}
	providers.TaskDetail = func(ctx context.Context, orgID, userID string, isAdmin bool, taskID string) (json.RawMessage, bool, error) {
		if _, err := channelsStore.GetTaskByID(ctx, orgID, userID, isAdmin, taskID); err != nil {
			return nil, false, nil
		}
		comments, err := channelsStore.ListTaskCommentsFiltered(ctx, orgID, userID, isAdmin, taskID, false)
		if err != nil {
			return nil, false, err
		}
		swarmState, err := channelsStore.GetTaskSwarmInstance(ctx, orgID, userID, isAdmin, taskID, channels.SwarmPeerQuery{})
		if err != nil {
			return nil, false, err
		}
		raw, err := json.Marshal(map[string]any{
			"task_id":           taskID,
			"comments":          comments,
			"comments_with_dms": comments,
			"swarm":             swarmState,
		})
		if err != nil {
			return nil, false, err
		}
		return raw, true, nil
	}
	providers.BoardStatuses = func(ctx context.Context, orgID, userID string, isAdmin bool, scopeKey string) (json.RawMessage, bool, error) {
		if strings.HasPrefix(scopeKey, "board:") {
			boardID := strings.TrimSpace(strings.TrimPrefix(scopeKey, "board:"))
			if boardID == "" {
				return nil, false, nil
			}
			if _, err := channelsStore.GetBoard(ctx, orgID, boardID); err != nil {
				return nil, false, nil
			}
			rows, err := channelsStore.ListBoardStatusesByBoard(ctx, orgID, boardID)
			if err != nil {
				return nil, false, err
			}
			raw, err := json.Marshal(rows)
			return raw, err == nil, err
		}
		if strings.HasPrefix(scopeKey, "channel:") {
			channelID := strings.TrimSpace(strings.TrimPrefix(scopeKey, "channel:"))
			if channelID == "" {
				return nil, false, nil
			}
			ok, err := channelsStore.CanAccess(ctx, orgID, userID, isAdmin, channelID)
			if err != nil || !ok {
				return nil, false, nil
			}
			rows, err := channelsStore.ListBoardStatuses(ctx, orgID, channelID, "")
			if err != nil {
				return nil, false, err
			}
			raw, err := json.Marshal(rows)
			return raw, err == nil, err
		}
		return nil, false, nil
	}
	providers.CanViewSpace = func(ctx context.Context, orgID, userID, spaceID string) (bool, error) {
		if spacesSvc == nil {
			return false, nil
		}
		isAdmin := false
		if authStore != nil {
			if u, err := authStore.GetUser(ctx, userID); err == nil && u != nil {
				isAdmin = u.Role == "admin"
			}
		}
		return spacesSvc.CanViewSpace(ctx, orgID, userID, isAdmin, spaceID, true)
	}
	providers.SpaceEventSnapshot = func(ctx context.Context, orgID, userID, spaceID, documentID, kind string) (hub.SpaceEventSnapshotPayload, error) {
		if spacesSvc == nil {
			return hub.SpaceEventSnapshotPayload{}, nil
		}
		viewer := spaces.Viewer{
			OrgID:  orgID,
			UserID: userID,
			Role:   "member",
		}
		if authStore != nil {
			if u, err := authStore.GetUser(ctx, userID); err == nil && u != nil {
				viewer.Email = u.Email
				viewer.Role = u.Role
			}
		}
		snap, err := spacesSvc.BuildSpaceEventSnapshot(ctx, viewer, spaceID, documentID, kind)
		if err != nil {
			return hub.SpaceEventSnapshotPayload{}, err
		}
		return hub.SpaceEventSnapshotPayload{
			Space:     snap.Space,
			Document:  snap.Document,
			Version:   snap.Version,
			Folders:   snap.Folders,
			Documents: snap.Documents,
			Settings:  snap.Settings,
			Markdown:  snap.Markdown,
		}, nil
	}
	if adapter != nil {
		providers.LiveBuffers = liveHub.LiveBuffers
		providers.LiveBuffersCtx = liveHub.LiveBuffersOrFetch
		providers.CompactionOpen = adapter.CompactionAvailable
		providers.Compacting = adapter.IsCompacting
	}
	feed := hub.NewFeedForwarder(liveHub, threadsStore, opt.notifyHub, providers, logger)
	hubOpts := []hub.HandlerOption{
		hub.WithMachineRegistry(&hubMachineRegistryAdapter{store: machinesStore, liveHub: liveHub}),
		hub.WithSessionValidator(&hubSessionValidatorAdapter{authStore: authStore, recheck: recheck}),
		hub.WithControlSurfaceCheck(func(r *http.Request) bool {
			return SurfaceFromContext(r.Context()) == SurfaceControl
		}),
	}
	if opt.wsRevalidateInterval > 0 {
		hubOpts = append(hubOpts, hub.WithRevalidateInterval(opt.wsRevalidateInterval))
	}
	hubHandler := hub.NewHandler(liveHub, tickets, feed, threadsStore, logger, hubOpts...)

	// 21. Mount every API route on apiMux.
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		if pool != nil {
			if err := db.HealthCheck(r.Context(), pool); err != nil {
				WriteError(w, http.StatusServiceUnavailable, "db_unavailable", "database health check failed")
				return
			}
		}
		WriteJSON(w, http.StatusOK, map[string]string{
			"status":  "ok",
			"version": build.Version,
			"commit":  build.Commit,
		})
	})

	oidcVerifier := opt.oidcVerifier
	if oidcVerifier == nil && cfg.OIDC != nil && strings.TrimSpace(cfg.OIDC.Issuer) != "" {
		oidcVerifier = gateway.NewJWKSVerifier(cfg.OIDC.Issuer, "")
	}
	requireAutomationOrUser := buildHeadlessAuthMiddleware(authStore, authHandler, oidcVerifier, cfg)

	onAdminIdentityChange := func(ctx context.Context, orgID string) {
		notifyAdminIdentity(ctx, pool, feed, opt.notifyHub, orgID)
	}

	authHandler.RegisterRoutes(apiMux)
	mcpOAuthHandler := newMCPOAuthHandler(pool, authStore, cfg, logger)
	mcpOAuthHandler.RegisterMemberRoutes(apiMux, authHandler.RequireUser)
	if !cfg.NativeDirectory {
		scimHandler.RegisterRoutes(apiMux)
		registerSCIMAdminRoutes(apiMux, scimStore, cfg, authHandler.RequireAdmin, onAdminIdentityChange)
	}
	orgHandler.RegisterRoutes(apiMux)
	rtHandler.RegisterRoutes(apiMux, authHandler.RequireUser, authHandler.RequireAdmin, requireAutomationOrUser)
	accessHandler.RegisterRoutes(apiMux)
	projectsHandler.RegisterRoutes(apiMux)
	channelsHandler.RegisterRoutes(apiMux)
	channelsHandler.RegisterSwarmRoutes(apiMux)
	channelsHandler.RegisterBoardRoutes(apiMux)
	machinesHandler.RegisterRoutes(apiMux)
	registerConnectorUpdates(apiMux, pool, liveHub, authHandler.RequireSession)
	machinesHandler.RegisterAdminRoutes(apiMux, authHandler.RequireAdmin)
	threadsHandler.RegisterRoutes(apiMux, connectorAuth.require)
	apiMux.HandleFunc("POST /api/v1/org/executors/enroll", connectorAuth.enrollTeam)
	apiMux.Handle("POST /api/v1/machines/{id}/credential", authHandler.RequireSession(http.HandlerFunc(connectorAuth.issue)))
	hubHandler.RegisterRoutes(apiMux, connectorAuth.require)
	appsHandler.RegisterRoutes(apiMux, authHandler.RequireUser)
	spacesHandler.RegisterRoutes(apiMux)
	skillsHandler.RegisterRoutes(apiMux, connectorAuth.require, authHandler.RequireAdmin)
	mcpHandler.RegisterRoutes(apiMux, authHandler.RequireUser)
	mcpToolsHandler.RegisterRoutes(apiMux)
	routinesHandler.RegisterRoutes(apiMux)
	analyticsHandler.RegisterRoutes(apiMux)
	// Unified GET /api/v1/runs/{id}: routes Control Center Activity queries to analytics.Handler
	// and Headless Run queries (turn_commands.kind = 'headless_run') to runtime.Handler.
	apiMux.Handle("GET /api/v1/runs/{id}", requireAutomationOrUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if SurfaceFromContext(r.Context()) == SurfaceControl {
			analyticsHandler.ServeGetRun(w, r)
			return
		}
		if u := auth.UserFromContext(r.Context()); u != nil {
			if isHeadless, err := rtStore.IsHeadlessRun(r.Context(), u.OrgID, r.PathValue("id")); err == nil && isHeadless {
				rtHandler.ServeGetRun(w, r)
				return
			}
		}
		analyticsHandler.ServeGetRun(w, r)
	})))
	pushHandler.RegisterRoutes(apiMux, authHandler.RequireUser)
	releasesHandler.RegisterRoutes(apiMux)
	var searchConnections func(ctx context.Context, caller gateway.CallerIdentity) (*gateway.MemberConnectionsSummary, error)
	if gwClient != nil {
		searchConnections = gwClient.MemberConnections
	}
	searchHandler := NewSearchHandler(SearchDeps{
		Pool:        pool,
		Threads:     threadsStore,
		Projects:    projectsStore,
		Spaces:      spacesSvc,
		Apps:        appsSvc,
		Routines:    routinesStore,
		Skills:      skillsStore,
		MCP:         mcpStore,
		Connections: searchConnections,
		Logger:      logger,
	})
	searchHandler.RegisterRoutes(apiMux, authHandler.RequireUser)
	registerGatewayAPIRoutes(apiMux, gwClient, pool, authHandler.RequireUser, authHandler.RequireAdmin)

	// Unmatched /api/* paths return the uniform JSON not-found envelope.
	apiMux.HandleFunc("/api/", func(w http.ResponseWriter, _ *http.Request) {
		WriteError(w, http.StatusNotFound, "not_found", "no such route")
	})
	// Unmatched /scim/v2/* paths return a spec-compliant SCIM 404 error.
	apiMux.HandleFunc("/scim/v2/", func(w http.ResponseWriter, _ *http.Request) {
		writeSCIMNotFound(w)
	})

	// 22. Telemetry Faro proxy + Work/Control SPA static web handler.
	faroHandler := telemetry.FaroHandler(cfg.FaroURL, nil)
	spaHandler := web.NewHandler(cfg.WebDistDir, cfg.ControlDistDir)

	dispatchWG := &sync.WaitGroup{}
	internalMux := http.NewServeMux()
	newMCPInternalHandler(internalKey, mcpToolsHandler, skillsSvc, internalActorResolver(authStore), logger).RegisterRoutes(internalMux)
	if adapter != nil {
		clientToolTimeout := defaultClientToolTimeout
		if cfg != nil && cfg.ClientToolTimeoutMs > 0 {
			clientToolTimeout = time.Duration(cfg.ClientToolTimeoutMs) * time.Millisecond
		}
		registerWorkerCallbacks(internalMux, internalKey, adapter.Ingress, pool, authStore, rtStore, machineTools, mcpToolsHandler, pushNotifier, logger, skillsSvc, projectsStore, mcpAgg, clientToolTimeout, dispatchWG, opt.bus)
		adapter.TrySteerExternal = registerExternalHarnessCallbacks(internalMux, internalKey, cfg.APIURL, pool, liveHub, execPol, opt.bus, logger, channelsStore)
	}
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/internal/") {
			internalMux.ServeHTTP(w, r)
			return
		}
		if mcpOAuthHandler.OwnsPath(r.URL.Path) {
			mcpOAuthHandler.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/faro/collect" {
			faroHandler.ServeHTTP(w, r)
			return
		}
		if isPublicGatewayPath(r.URL.Path) {
			if gwClient == nil {
				WriteError(w, http.StatusServiceUnavailable, "gateway_unavailable", "guild-gateway is not configured")
				return
			}
			caller, handled := resolvePublicAPIKeyCaller(w, r, authStore)
			if handled {
				return
			}
			gwClient.ProxyRequest(w, r, normalizePublicGatewayPath(r.URL.Path), caller)
			return
		}
		if r.URL.Path == "/scim/v2" || strings.HasPrefix(r.URL.Path, "/scim/v2/") {
			apiMux.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/preview_link" && r.URL.Query().Get("kind") == "space_doc" {
				serveSpacePreviewLink(w, r, spacesSvc, authHandler.RequireUser)
				return
			}
			if isAdminAuthProviderMutation(r) {
				serveAdminAuthProviderMutation(w, r, apiMux, authHandler.RequireAdmin, onAdminIdentityChange)
				return
			}
			apiMux.ServeHTTP(w, r)
			return
		}
		spaHandler.ServeHTTP(w, r)
	})

	chain := recoveryMiddleware(logger,
		corsMiddleware(
			bodyLimitMiddleware(
				surfaceMiddleware(root, authHandler.RequireAdmin),
			),
		),
	)

	return &App{
		Config:           cfg,
		Build:            build,
		Pool:             pool,
		Objects:          objects,
		Bus:              opt.bus,
		NotifyHub:        opt.notifyHub,
		Telemetry:        opt.telemetry,
		Auth:             authHandler,
		SCIM:             scimHandler,
		SCIMStore:        scimStore,
		Org:              orgHandler,
		OrgStore:         orgStore,
		Access:           accessHandler,
		AccessStore:      accessStore,
		Projects:         projectsHandler,
		ProjectsStore:    projectsStore,
		Channels:         channelsHandler,
		ChannelsStore:    channelsStore,
		SwarmMonitor:     swarmMonitor,
		Machines:         machinesHandler,
		MachinesStore:    machinesStore,
		MachineTools:     machineTools,
		Dispatcher:       dispatcher,
		Approvals:        approvalsStore,
		Threads:          threadsHandler,
		ThreadsStore:     threadsStore,
		SubstrateManager: subMgr,
		ActorJWTVerifier: actorVerifier,
		ActorAuth:        rtActorAuth,
		RuntimeStore:     rtStore,
		TurnRuntime:      adapter,
		RuntimeHandler:   rtHandler,
		LiveHub:          liveHub,
		Tickets:          tickets,
		Feed:             feed,
		Hub:              hubHandler,
		Apps:             appsHandler,
		AppsService:      appsSvc,
		Spaces:           spacesSvc,
		SpacesHandler:    spacesHandler,
		Skills:           skillsHandler,
		SkillsService:    skillsSvc,
		MCP:              mcpHandler,
		MCPAggregator:    mcpAgg,
		MCPTools:         mcpToolsHandler,
		GatewayClient:    gwClient,
		Routines:         routinesHandler,
		RoutinesStore:    routinesStore,
		Analytics:        analyticsHandler,
		AnalyticsStore:   analyticsStore,
		Push:             pushHandler,
		PushNotifier:     pushNotifier,
		Releases:         releasesHandler,
		Mux:              apiMux,
		handler:          chain,
		logger:           logger,
		ownsSubstrate:    ownsSubstrate,
		dispatchWG:       dispatchWG,
	}
}

// Start activates background live feeds (PG LISTEN/NOTIFY), ensures Substrate Atespace,
// seeds built-in Harnesses and default Profiles, recovers in-flight Runtime commands,
// and starts the durable Routine scheduler loop.
func (a *App) Start(ctx context.Context) error {
	a.bgMu.Lock()
	if a.bgStarted {
		a.bgMu.Unlock()
		return nil
	}
	bgCtx, cancel := context.WithCancel(ctx)
	a.bgCancel = cancel
	a.bgStarted = true
	a.bgMu.Unlock()

	if a.NotifyHub != nil {
		waitCtx, waitCancel := context.WithTimeout(ctx, 5*time.Second)
		if err := a.NotifyHub.WaitReady(waitCtx); err != nil {
			a.logger.Warn("notify hub not ready before startup timeout", "err", err)
		}
		waitCancel()
		if a.Feed != nil {
			a.Feed.Start()
		}
	}

	if a.SubstrateManager != nil && a.Config != nil {
		atespace := strings.TrimSpace(a.Config.Substrate.Atespace)
		if atespace == "" {
			atespace = substrate.DefaultAtespace
		}
		if err := a.SubstrateManager.EnsureAtespace(ctx, atespace); err != nil {
			a.logger.Warn("substrate EnsureAtespace warning", "atespace", atespace, "err", err)
		}
	}

	a.seedRuntimeDefaults(ctx)
	if a.Pool != nil && a.Objects != nil {
		a.bgWG.Add(1)
		go func() {
			defer a.bgWG.Done()
			files := channels.SwarmWorkspace{Pool: a.Pool, Objects: a.Objects, CollectGrace: 5 * time.Minute}
			for {
				if err := files.Collect(bgCtx); err != nil && bgCtx.Err() == nil {
					a.logger.Warn("collect swarm archives", "err", err)
				}
				select {
				case <-bgCtx.Done():
					return
				case <-time.After(time.Minute):
				}
			}
		}()
	}

	if a.TurnRuntime != nil {
		a.reconcileLegacyTurns(bgCtx)
		a.bootstrapRestateRoutines(bgCtx)
	}

	if a.SwarmMonitor != nil {
		a.bgWG.Add(1)
		go func() {
			defer a.bgWG.Done()
			a.SwarmMonitor.Run(bgCtx)
		}()
	}

	return nil
}

func (a *App) reconcileLegacyTurns(ctx context.Context) {
	attempt, stop := context.WithTimeout(ctx, 10*time.Second)
	err := a.TurnRuntime.ReconcileLegacyTurns(attempt)
	stop()
	if err == nil || ctx.Err() != nil {
		return
	}
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		for err != nil && ctx.Err() == nil {
			a.logger.Warn("failed to reconcile legacy turn commands", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			attempt, stop := context.WithTimeout(ctx, 30*time.Second)
			err = a.TurnRuntime.ReconcileLegacyTurns(attempt)
			stop()
		}
	}()
}

func (a *App) bootstrapRestateRoutines(ctx context.Context) {
	attempt, stop := context.WithTimeout(ctx, 5*time.Second)
	err := a.TurnRuntime.BootstrapRoutines(attempt)
	stop()
	if err == nil || ctx.Err() != nil {
		return
	}
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		for err != nil && ctx.Err() == nil {
			a.logger.Warn("failed to bootstrap Restate routines", "err", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			attempt, stop := context.WithTimeout(ctx, 30*time.Second)
			err = a.TurnRuntime.BootstrapRoutines(attempt)
			stop()
		}
	}()
}

func (a *App) seedRuntimeDefaults(ctx context.Context) {
	if a.RuntimeStore == nil || a.Config == nil || a.Pool == nil {
		return
	}
	sub := a.Config.Substrate
	poolName := strings.TrimSpace(sub.WorkerPoolName)
	if poolName == "" {
		poolName = runtime.DefaultWorkerPool
	}
	generalHarness := runtime.HarnessRow{
		Slug:        "general",
		Label:       "Guild General",
		Description: "Built-in Guild sandbox",
		ImageRef:    strings.TrimSpace(a.Config.SandboxImage),
		WorkerPool:  poolName,
		Builtin:     true,
		Enabled:     true,
		Capabilities: runtime.HarnessCapabilities{
			HarnessID:          "general",
			SupportsThinking:   true,
			SupportsCompaction: true,
			CompactionCommand:  "/compact",
			SupportsSteering:   true,
			SupportsApprovals:  true,
			SupportsAskUser:    true,
			SupportsSubagents:  true,
			SupportedProtocols: []string{"openai_chat", "openai_responses", "anthropic_messages"},
		},
	}

	var defaultHarnessID string
	if generalHarness.ImageRef != "" {
		seededHarnesses, err := a.RuntimeStore.EnsureBuiltinHarnesses(ctx, nil, []runtime.HarnessRow{generalHarness})
		if err != nil {
			a.logger.Warn("failed to seed built-in harnesses", "err", err)
			return
		}
		for _, h := range seededHarnesses {
			if h.Slug == "general" {
				defaultHarnessID = h.ID
				break
			}
		}
		if defaultHarnessID == "" && len(seededHarnesses) > 0 {
			defaultHarnessID = seededHarnesses[0].ID
		}
	} else {
		// Restate deployments without a sandbox image still require the built-in
		// general harness row so Control Center Profile creation and default
		// org Profile seeding succeed while preserving any existing image_ref.
		capsBytes, err := json.Marshal(generalHarness.Capabilities)
		if err != nil {
			a.logger.Warn("failed to marshal general harness capabilities", "err", err)
			return
		}
		newID := crypto.UUIDv7()
		if _, err := a.Pool.Exec(ctx, `
			INSERT INTO harnesses (
				id, org_id, slug, label, description, image_ref, capabilities,
				worker_pool, builtin, enabled
			) VALUES ($1::uuid, NULL, $2, $3, $4, '', $5::jsonb, $6, true, true)
			ON CONFLICT (slug) WHERE org_id IS NULL DO NOTHING
		`, newID, generalHarness.Slug, generalHarness.Label, generalHarness.Description, capsBytes, generalHarness.WorkerPool); err != nil {
			a.logger.Warn("failed to seed built-in general harness without sandbox image", "err", err)
			return
		}
		if err := a.Pool.QueryRow(ctx, `
			SELECT id::text FROM harnesses WHERE org_id IS NULL AND slug = 'general' LIMIT 1
		`).Scan(&defaultHarnessID); err != nil {
			a.logger.Warn("failed to resolve built-in general harness", "err", err)
			return
		}
	}
	if defaultHarnessID == "" {
		return
	}

	rows, err := a.Pool.Query(ctx, `SELECT id::text FROM orgs ORDER BY created_at ASC`)
	if err != nil {
		return
	}
	var orgIDs []string
	for rows.Next() {
		var oid string
		if rows.Scan(&oid) == nil && oid != "" {
			orgIDs = append(orgIDs, oid)
		}
	}
	rows.Close()

	for _, oid := range orgIDs {
		_, err := a.RuntimeStore.EnsureDefaultProfile(ctx, oid, runtime.ProfileRow{
			Slug:             "default",
			Label:            "Guild Assistant",
			Description:      "Default workspace execution profile",
			HarnessID:        defaultHarnessID,
			ModelRoute:       strings.TrimSpace(sub.DefaultModelRoute),
			SystemPrompt:     agentloop.DefaultSystemPrompt,
			EgressProfile:    runtime.EgressProfileConfig{Name: "guild-gateway-only"},
			SubagentPolicy:   runtime.SubagentPolicy{Enabled: true}.Normalized(),
			AvailableInWork:  true,
			IsDefaultThread:  true,
			IsDefaultRoutine: true,
		})
		if err != nil {
			a.logger.Warn("failed to ensure default profile for org", "org_id", oid, "err", err)
		}
	}
}

// Close gracefully stops background loops, unsubscribes live feeds, waits for runtime observers,
// closes owned Substrate gRPC connections, and drains telemetry.
func (a *App) Close(ctx context.Context) {
	a.close(ctx)
}

// Shutdown stops background services for a server rollout. Active Turns stay
// running and recoverable by the next server instead of settling cancelled.
func (a *App) Shutdown(ctx context.Context) {
	a.close(ctx)
}

func (a *App) close(ctx context.Context) {
	a.bgMu.Lock()
	cancel := a.bgCancel
	a.bgCancel = nil
	a.bgStarted = false
	a.bgMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if a.Feed != nil {
		a.Feed.Close()
	}
	if a.Tickets != nil {
		a.Tickets.Close()
	}
	if a.LiveHub != nil {
		a.LiveHub.Close()
	}
	a.bgWG.Wait()
	if a.dispatchWG != nil {
		done := make(chan struct{})
		go func() {
			a.dispatchWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	if a.ownsSubstrate && a.SubstrateManager != nil {
		_ = a.SubstrateManager.Close()
	}
	if a.ownsNotify && a.NotifyHub != nil {
		a.NotifyHub.Close()
	}
	if a.Telemetry != nil {
		a.Telemetry.Drain(ctx)
	}
}

// ServeHTTP dispatches HTTP requests through the configured middleware and router.
func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.handler.ServeHTTP(w, r)
}

func bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && isPublicLLMGatewayPath(r.URL.Path) {
			r.Body = http.MaxBytesReader(w, r.Body, 16*1024*1024)
			next.ServeHTTP(w, r)
			return
		}
		// Upload and internal MCP routes enforce their own specific body limits.
		if r.Body != nil &&
			!strings.HasSuffix(r.URL.Path, "/logo") &&
			!strings.Contains(r.URL.Path, "/attachments") &&
			!strings.Contains(r.URL.Path, "/hosted-files") &&
			!strings.Contains(r.URL.Path, "/registry/") &&
			!isSpaceUploadPath(r.URL.Path) &&
			!strings.HasPrefix(r.URL.Path, "/api/v1/internal/") &&
			!strings.HasPrefix(r.URL.Path, "/internal/") &&
			r.URL.Path != "/faro/collect" {
			r.Body = http.MaxBytesReader(w, r.Body, defaultMaxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// buildHeadlessAuthMiddleware authenticates headless /api/v1/runs* callers using:
//  1. Guild personal or org API keys (`gk_...` / `guild_...`),
//  2. Direct OIDC / Keycloak human or client_credentials workload JWTs, or
//  3. Standard Guild browser session tokens/cookies.
func buildHeadlessAuthMiddleware(
	authStore *auth.Store,
	authHandler *auth.Handler,
	oidcVerifier *gateway.JWKSVerifier,
	cfg *config.Config,
) func(http.Handler) http.Handler {
	rolesClaim := config.DefaultOIDCRolesClaim
	adminRole := config.DefaultOIDCAdminRole
	if cfg != nil && cfg.OIDC != nil {
		if strings.TrimSpace(cfg.OIDC.RolesClaim) != "" {
			rolesClaim = cfg.OIDC.RolesClaim
		}
		if strings.TrimSpace(cfg.OIDC.AdminRole) != "" {
			adminRole = cfg.OIDC.AdminRole
		}
	}

	return func(next http.Handler) http.Handler {
		sessionWrapped := authHandler.RequireUser(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
			var bearer string
			if len(authHdr) > 7 && strings.EqualFold(authHdr[:7], "Bearer ") {
				bearer = strings.TrimSpace(authHdr[7:])
			}

			// 1. Guild API key (`gk_...` or `guild_...`): fail closed on invalid/revoked key.
			if strings.HasPrefix(bearer, "gk_") || strings.HasPrefix(bearer, "guild_") {
				keyID, err := authStore.ValidateAPIKey(r.Context(), bearer)
				if err != nil || keyID == nil {
					var apiErr *auth.APIError
					if errors.As(err, &apiErr) {
						WriteError(w, apiErr.HTTPStatus(), apiErr.ErrorCode(), apiErr.Error())
						return
					}
					WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid or revoked api key")
					return
				}
				var u *auth.User
				if keyID.UserID != "" {
					liveUser, gerr := authStore.GetUser(r.Context(), keyID.UserID)
					if gerr != nil || liveUser == nil || liveUser.OrgID != keyID.OrgID {
						WriteError(w, http.StatusUnauthorized, "unauthorized", "api key user is unavailable")
						return
					}
					if !liveUser.Active {
						WriteError(w, http.StatusForbidden, "account_deactivated", "account deactivated")
						return
					}
					u = liveUser
				} else {
					workloadUser, werr := authStore.EnsureWorkloadUser(
						r.Context(),
						keyID.OrgID,
						"guild:org-api-key:"+keyID.OrgID,
						keyID.KeyID,
						"Org API Key",
					)
					if werr != nil || workloadUser == nil || workloadUser.OrgID != keyID.OrgID {
						WriteError(w, http.StatusUnauthorized, "unauthorized", "api key workload identity is unavailable")
						return
					}
					copyUser := *workloadUser
					copyUser.Role = "bot"
					copyUser.IdentityType = "workload"
					copyUser.OIDCRoles = append([]string(nil), keyID.Roles...)
					u = &copyUser
				}
				next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), u)))
				return
			}

			// 2. Direct OIDC / Keycloak human or workload JWT (3 dot-separated segments).
			if bearer != "" && strings.Count(bearer, ".") == 2 && oidcVerifier != nil {
				claims, err := oidcVerifier.Verify(r.Context(), bearer)
				if err != nil {
					WriteError(w, http.StatusUnauthorized, "unauthorized", "invalid oidc bearer token")
					return
				}
				iss, _ := claims["iss"].(string)
				iss = strings.TrimSpace(iss)
				sub, _ := claims["sub"].(string)
				sub = strings.TrimSpace(sub)
				if iss == "" || sub == "" {
					WriteError(w, http.StatusUnauthorized, "unauthorized", "oidc token missing issuer or subject")
					return
				}
				email, _ := claims["email"].(string)
				email = strings.TrimSpace(email)
				clientID, _ := claims["client_id"].(string)
				if clientID == "" {
					clientID, _ = claims["clientId"].(string)
				}
				preferredUsername, _ := claims["preferred_username"].(string)
				roles, hasRoles := auth.ExtractAllRolesWithPresence(rolesClaim, claims)

				if email == "" && (clientID != "" || strings.HasPrefix(preferredUsername, "service-account-")) {
					label := strings.TrimSpace(preferredUsername)
					if label == "" {
						label = strings.TrimSpace(clientID)
					}
					u, werr := authStore.EnsureWorkloadUser(r.Context(), "", iss, sub, label)
					if werr != nil || u == nil {
						WriteError(w, http.StatusUnauthorized, "unauthorized", "workload identity could not be resolved")
						return
					}
					copyUser := *u
					copyUser.Role = "bot"
					copyUser.IdentityType = "workload"
					copyUser.OIDCRoles = roles
					next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), &copyUser)))
					return
				}

				u, uerr := authStore.FindByOIDCSubjectGlobal(r.Context(), iss, sub)
				if uerr != nil || u == nil {
					WriteError(w, http.StatusUnauthorized, "unauthorized", "oidc identity is not bound to a guild user")
					return
				}
				if !u.Active {
					WriteError(w, http.StatusForbidden, "account_deactivated", "account deactivated")
					return
				}
				copyUser := *u
				if hasRoles {
					copyUser.OIDCRoles = roles
					copyUser.Role = auth.ExtractRole(rolesClaim, adminRole, claims)
				}
				next.ServeHTTP(w, r.WithContext(auth.WithUser(r.Context(), &copyUser)))
				return
			}

			// 3. Browser session cookie or session bearer token.
			sessionWrapped.ServeHTTP(w, r)
		})
	}
}

func recoveryMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				safePath := strings.NewReplacer("\r", "", "\n", "").Replace(r.URL.Path)
				logger.Error("http handler panic", "panic", rec, "path", safePath, "stack", string(debug.Stack()))
				WriteError(w, http.StatusInternalServerError, "internal", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func isAdminAuthProviderMutation(r *http.Request) bool {
	if r == nil {
		return false
	}
	p := r.URL.Path
	if p == "/api/v1/admin/auth/providers" && r.Method == http.MethodPost {
		return true
	}
	if strings.HasPrefix(p, "/api/v1/admin/auth/providers/") && !strings.HasSuffix(p, "/test") {
		return r.Method == http.MethodPut || r.Method == http.MethodDelete
	}
	return false
}

func serveAdminAuthProviderMutation(
	w http.ResponseWriter,
	r *http.Request,
	apiMux http.Handler,
	requireAdmin func(http.Handler) http.Handler,
	onChange func(ctx context.Context, orgID string),
) {
	serve := func(rw http.ResponseWriter, req *http.Request) {
		rec := &statusRecorder{ResponseWriter: rw, status: http.StatusOK}
		apiMux.ServeHTTP(rec, req)
		if rec.status >= 200 && rec.status < 300 && onChange != nil {
			if u := auth.UserFromContext(req.Context()); u != nil && u.OrgID != "" {
				onChange(req.Context(), u.OrgID)
			}
		}
	}
	if auth.UserFromContext(r.Context()) != nil || requireAdmin == nil {
		serve(w, r)
		return
	}
	requireAdmin(http.HandlerFunc(serve)).ServeHTTP(w, r)
}

func notifyAdminIdentity(ctx context.Context, pool *pgxpool.Pool, feed *hub.FeedForwarder, notifyHub *db.NotifyHub, orgID string) {
	if orgID == "" {
		return
	}
	if pool != nil && notifyHub != nil {
		payload, _ := json.Marshal(map[string]string{"org_id": orgID})
		if err := db.Notify(ctx, pool, "guild_admin_identity", string(payload)); err == nil {
			return
		}
	}
	if feed != nil {
		feed.PushAdminIdentity(ctx, orgID)
	}
}

func isSpaceUploadPath(p string) bool {
	if strings.HasSuffix(p, "/assets") && strings.Contains(p, "/spaces/") {
		return true
	}
	for _, prefix := range []string{"/api/v1/spaces/", "/api/v1/work/spaces/", "/api/v1/control/spaces/"} {
		if strings.HasPrefix(p, prefix) {
			return strings.HasSuffix(p, "/documents") ||
				strings.HasSuffix(p, "/replace") ||
				strings.HasSuffix(p, "/documents/markdown") ||
				strings.HasSuffix(p, "/content") ||
				strings.HasSuffix(p, "/assets")
		}
	}
	return false
}

func serveSpacePreviewLink(
	w http.ResponseWriter,
	r *http.Request,
	svc *spaces.Service,
	requireUser func(http.Handler) http.Handler,
) {
	serve := func(rw http.ResponseWriter, req *http.Request) {
		u := auth.UserFromContext(req.Context())
		if u == nil {
			WriteError(rw, http.StatusUnauthorized, "unauthorized", "authentication required")
			return
		}
		if svc == nil {
			WriteError(rw, http.StatusServiceUnavailable, "unavailable", "spaces service is not configured")
			return
		}
		id := strings.TrimSpace(req.URL.Query().Get("id"))
		if !crypto.IsUUID(id) {
			WriteError(rw, http.StatusBadRequest, "bad_request", "bad preview link request")
			return
		}
		viewer := spaces.Viewer{
			OrgID:  u.OrgID,
			UserID: u.ID,
			Email:  u.Email,
			Role:   u.Role,
		}
		incDel := strings.EqualFold(strings.TrimSpace(req.URL.Query().Get("include_deleted")), "true") ||
			strings.TrimSpace(req.URL.Query().Get("include_deleted")) == "1"
		if _, err := svc.GetDocumentDetailByID(req.Context(), viewer, id, incDel); err != nil {
			var apiErr *spaces.APIError
			if errors.As(err, &apiErr) {
				WriteError(rw, apiErr.HTTPStatus(), apiErr.ErrorCode(), apiErr.Error())
				return
			}
			WriteError(rw, http.StatusInternalServerError, "internal", "internal server error")
			return
		}
		tok, err := svc.PreviewToken(req.Context(), viewer, "", id, incDel)
		if err != nil {
			var apiErr *spaces.APIError
			if errors.As(err, &apiErr) {
				WriteError(rw, apiErr.HTTPStatus(), apiErr.ErrorCode(), apiErr.Error())
				return
			}
			WriteError(rw, http.StatusInternalServerError, "internal", "internal server error")
			return
		}
		WriteJSON(rw, http.StatusOK, map[string]string{
			"path": "/api/v1/space_documents/" + id + "/original?inline=1&token=" + url.QueryEscape(tok),
		})
	}
	if auth.UserFromContext(r.Context()) != nil || requireUser == nil {
		serve(w, r)
		return
	}
	requireUser(http.HandlerFunc(serve)).ServeHTTP(w, r)
}

func channelCallerAllowedForProfile(isAdmin bool, userTeams, allowedTeams []string) bool {
	if isAdmin || len(allowedTeams) == 0 {
		return true
	}
	for _, req := range allowedTeams {
		reqClean := strings.TrimSpace(req)
		if reqClean == "" {
			continue
		}
		for _, ut := range userTeams {
			if strings.EqualFold(strings.TrimSpace(ut), reqClean) {
				return true
			}
		}
	}
	return false
}

type channelHeadlessRunner struct {
	execution runtime.ExecutionController
	authStore *auth.Store
	rtStore   *runtime.Store
}

func (r *channelHeadlessRunner) RunProfile(ctx context.Context, orgID, callerUserID, profileSlug, prompt string, metadata map[string]string) (channels.HeadlessRunResult, error) {
	u, err := r.authStore.GetUser(ctx, callerUserID)
	if err != nil || u == nil {
		return channels.HeadlessRunResult{}, fmt.Errorf("failed to resolve caller user")
	}
	var teams []string
	if resolved, err := r.rtStore.ResolvePrincipal(ctx, orgID, callerUserID); err == nil && resolved != nil {
		teams = resolved.Teams
	}
	isBot := u.Role == "bot" || u.IdentityType == "workload" || u.IdentityType == "client_credentials"
	principalKind := "human"
	if isBot {
		principalKind = "workload"
	}
	canonicalID := fmt.Sprintf("%s|%s|%s", principalKind, u.OrgID, u.ID)
	if u.OIDCIssuer != nil && *u.OIDCIssuer != "" && u.OIDCSubject != nil && *u.OIDCSubject != "" {
		canonicalID = fmt.Sprintf("%s|%s|%s", principalKind, *u.OIDCIssuer, *u.OIDCSubject)
	}
	principal := &runtime.PrincipalInfo{
		IsBot:         isBot,
		Teams:         teams,
		CanonicalID:   canonicalID,
		OrgID:         u.OrgID,
		UserID:        u.ID,
		PrincipalKind: principalKind,
		Email:         u.Email,
		Role:          u.Role,
		OIDCRoles:     append([]string(nil), u.OIDCRoles...),
	}

	resumeChatID := strings.TrimSpace(metadata["chat_id"])
	cmd, _, err := r.execution.CreateRun(ctx, orgID, callerUserID, resumeChatID, profileSlug, prompt, nil, true, metadata, principal)
	if err != nil {
		return channels.HeadlessRunResult{}, err
	}

	sub := r.execution.StreamRunEvents(ctx, orgID, cmd.ID, "", 0, false)
	if sub.Found && sub.Events != nil {
		defer sub.Close()
		for {
			select {
			case <-ctx.Done():
				return channels.HeadlessRunResult{}, ctx.Err()
			case ev, ok := <-sub.Events:
				if !ok {
					goto pollFallback
				}
				if ev.Event == "completed" {
					status, _ := ev.Data["status"].(string)
					finalText, _ := ev.Data["final_text"].(string)
					errMsg, _ := ev.Data["error_message"].(string)
					if finalText == "" && errMsg == "" {
						if view, _, gerr := r.execution.GetRun(ctx, orgID, cmd.ID); gerr == nil && view != nil {
							status = view.Status
							finalText = view.FinalText
							errMsg = view.ErrorMessage
						}
					}
					return channels.HeadlessRunResult{
						ChatID:       cmd.ChatID,
						Status:       status,
						FinalText:    finalText,
						ErrorMessage: errMsg,
					}, nil
				}
			}
		}
	}

pollFallback:
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		view, _, err := r.execution.GetRun(ctx, orgID, cmd.ID)
		if err != nil {
			return channels.HeadlessRunResult{}, err
		}
		switch view.Status {
		case "completed", "succeeded", "failed", "cancelled":
			return channels.HeadlessRunResult{
				ChatID:       cmd.ChatID,
				Status:       view.Status,
				FinalText:    view.FinalText,
				ErrorMessage: view.ErrorMessage,
			}, nil
		}
		select {
		case <-ctx.Done():
			return channels.HeadlessRunResult{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

var builtinOrchestrationGuildTools = []string{
	"list_machines",
	"list_swarms",
	"swarm_get",
	"swarm_create",
	"swarm_update",
	"swarm_delete",
	"swarm_start",
	"swarm_instance_get",
	"swarm_instance_message",
	"swarm_instance_control",
	"list_boards",
	"channel_read_messages",
	"channel_post_message",
	"task_comment_post",
	"channel_tasks_list",
	"channel_task_create",
	"channel_task_claim",
	"channel_task_update",
	"swarm_post",
	"swarm_read",
	"swarm_roster",
	"swarm_add_peer",
	"swarm_memory",
	"swarm_channel",
}

// applyProfileMCPPolicyToActor projects a Work Profile's MCPPolicy (Mode, Integrations,
// ToolAllowlist, ToolDenylist, and Include* toggles) onto an mcptools.ActorIdentity so
// external-harness guild-tools requests enforce the exact same tool policy as Restate workers.
func applyProfileMCPPolicyToActor(id *mcptools.ActorIdentity, policy runtime.MCPPolicy) {
	if id == nil {
		return
	}
	if policy.IncludeGuildHistoryTools != nil && !*policy.IncludeGuildHistoryTools {
		id.DisableHistoryTools = true
	}
	if policy.IncludeAppTools != nil && !*policy.IncludeAppTools {
		id.DisableAppTools = true
	}
	if policy.IncludeSpaceTools != nil && !*policy.IncludeSpaceTools {
		id.DisableSpaceTools = true
	}

	denylist := make([]string, 0, len(policy.ToolDenylist))
	for _, entry := range policy.ToolDenylist {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			denylist = append(denylist, trimmed)
		}
	}
	approvalRequired := make([]string, 0, len(policy.ApprovalRequiredTools))
	for _, entry := range policy.ApprovalRequiredTools {
		if trimmed := strings.TrimSpace(entry); trimmed != "" {
			approvalRequired = append(approvalRequired, trimmed)
		}
	}
	id.ApprovalRequiredTools = approvalRequired
	allowlist := make([]string, 0, len(policy.ToolAllowlist))
	for _, entry := range policy.ToolAllowlist {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if neg, ok := strings.CutPrefix(trimmed, "!"); ok {
			if neg = strings.TrimSpace(neg); neg != "" {
				denylist = append(denylist, neg)
			}
			continue
		}
		allowlist = append(allowlist, trimmed)
	}

	var integrationsConfigured, guildToolsListed bool
	for _, raw := range policy.Integrations {
		item := strings.TrimSpace(raw)
		if item == "" {
			continue
		}
		integrationsConfigured = true
		if item == "guild-tools" || item == "*" || mcp.ToolMatchesPattern(item, "guild-tools", "*") {
			guildToolsListed = true
		}
	}

	denyAll := func() {
		id.DisableHistoryTools = true
		id.DisableAppTools = true
		id.DisableSpaceTools = true
		id.ToolAllowlist = []string{mcp.DenyAllToolAllowlistSentinel}
		id.ToolDenylist = denylist
	}
	allowOrchestrationOnly := func() {
		restricted := make([]string, 0, len(builtinOrchestrationGuildTools))
		for _, toolName := range builtinOrchestrationGuildTools {
			if mcp.ToolPermitted(allowlist, nil, "guild-tools", toolName) {
				restricted = append(restricted, toolName)
			}
		}
		if len(restricted) == 0 {
			id.ToolAllowlist = []string{mcp.DenyAllToolAllowlistSentinel}
		} else {
			id.ToolAllowlist = restricted
		}
		id.ToolDenylist = denylist
	}

	switch strings.ToLower(strings.TrimSpace(policy.Mode)) {
	case "none":
		denyAll()
	case "denylist":
		if guildToolsListed {
			denyAll()
		} else {
			id.ToolAllowlist = allowlist
			id.ToolDenylist = denylist
		}
	case "allowlist", "selected":
		if guildToolsListed {
			id.ToolAllowlist = allowlist
			id.ToolDenylist = denylist
		} else {
			allowOrchestrationOnly()
		}
	case "", "all", "all_allowed":
		if !integrationsConfigured || guildToolsListed {
			id.ToolAllowlist = allowlist
			id.ToolDenylist = denylist
		} else {
			allowOrchestrationOnly()
		}
	default:
		denyAll()
	}
}
