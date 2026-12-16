package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"guild.dev/server/pkg/access"
	"guild.dev/server/pkg/analytics"
	"guild.dev/server/pkg/apps"
	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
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
	restateIngress       *string
	turnRuntime          *restateexec.TurnRuntimeAdapter
	notifyHub            *db.NotifyHub
	substrateManager     substrate.Manager
	actorJWTVerifier     *substrate.ActorJWTVerifier
	oidcVerifier         *gateway.JWKSVerifier
	actorAuth            threads.ActorAuthenticator
	modelRouteLookup     runtime.ModelRouteLookup
	appInvoker           apps.ToolInvoker
	gwClient             *gateway.Client
	mcpPolicy            *mcp.URLPolicy
	pushSender           push.Sender
	pushGrace            *time.Duration
	execPolicy           *machines.ExecPolicy
	telemetry            *telemetry.Emitter
	pollInterval         time.Duration
	routineRunTimeout    time.Duration
	wsRevalidateInterval time.Duration
}

// WithNotifyHub injects an existing PostgreSQL LISTEN/NOTIFY hub.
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

// WithModelRouteLookup overrides the model_routes lookup used to resolve protocol/context limits.
func WithModelRouteLookup(fn runtime.ModelRouteLookup) AppOption {
	return func(o *appOptions) { o.modelRouteLookup = fn }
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

// WithRoutinePollInterval overrides the Routine scheduler poll interval.
func WithRoutinePollInterval(d time.Duration) AppOption {
	return func(o *appOptions) { o.pollInterval = d }
}

// WithRoutineRunTimeout overrides the per-occurrence Routine execution deadline.
func WithRoutineRunTimeout(d time.Duration) AppOption {
	return func(o *appOptions) { o.routineRunTimeout = d }
}

// WithWSRevalidateInterval overrides the WebSocket session revalidation interval.
func WithWSRevalidateInterval(d time.Duration) AppOption {
	return func(o *appOptions) { o.wsRevalidateInterval = d }
}

// App bundles the wired HTTP handler and all Guild domain services.
type App struct {
	Config            *config.Config
	Build             BuildInfo
	Pool              *pgxpool.Pool
	Objects           s3.Store
	NotifyHub         *db.NotifyHub
	Telemetry         *telemetry.Emitter
	Auth              *auth.Handler
	SCIM              *scim.Handler
	SCIMStore         *scim.Store
	Org               *org.Handler
	OrgStore          *org.Store
	Access            *access.Handler
	AccessStore       *access.Store
	Projects          *projects.Handler
	ProjectsStore     *projects.Store
	Machines          *machines.Handler
	MachinesStore     *machines.Store
	MachinesMCP       *machines.MCPHandler
	Dispatcher        *machines.Dispatcher
	Approvals         *machines.ApprovalStore
	Threads           *threads.Handler
	ThreadsStore      *threads.Store
	SubstrateManager  substrate.Manager
	ActorJWTVerifier  *substrate.ActorJWTVerifier
	ActorAuth         *runtime.ActorAuthenticator
	RuntimeStore      *runtime.Store
	Runtime           *runtime.Runtime
	TurnRuntime       *restateexec.TurnRuntimeAdapter
	RuntimeHandler    *runtime.Handler
	LiveHub           *hub.LiveHub
	Tickets           *hub.TicketStore
	Feed              *hub.FeedForwarder
	Hub               *hub.Handler
	Apps              *apps.Handler
	AppsService       *apps.Service
	Skills            *skills.Handler
	SkillsService     *skills.Service
	MCP               *mcp.Handler
	MCPAggregator     *mcp.Aggregator
	MCPTools          *mcptools.Handler
	GatewayClient     *gateway.Client
	Routines          *routines.Handler
	RoutinesStore     *routines.Store
	RoutinesScheduler *routines.Scheduler
	Analytics         *analytics.Handler
	AnalyticsStore    *analytics.Store
	Push              *push.Handler
	PushNotifier      *push.Notifier
	Releases          *releases.Handler
	Mux               *http.ServeMux

	handler       http.Handler
	logger        *slog.Logger
	ownsNotify    bool
	ownsSubstrate bool
	bgMu          sync.Mutex
	bgStarted     bool
	bgCancel      context.CancelFunc
	bgWG          sync.WaitGroup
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
	tickets := hub.NewTicketStore()
	liveHub := hub.NewLiveHub()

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
		toolTimeout = 30 * time.Second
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
	machinesHandler := machines.NewHandler(
		machinesStore,
		machineAdapter,
		dispatcher,
		&sessionRevokerAdapter{pool: pool},
		authHandler.RequireUser,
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

	// 11. Web Push (VAPID, subscriptions, turn-end grace-period notifier hooked to kagent.Runtime).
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

	rtStore := runtime.NewStore(pool)
	hookMCPClient := mcp.NewClient(mcp.URLPolicy{AllowPrivate: true})
	hookRunner := runtime.NewHookRunner(hookMCPClient, logger)
	rtActorAuth := runtime.NewActorAuthenticator(actorVerifier, rtStore)
	actorAuth := opt.actorAuth
	if actorAuth == nil {
		actorAuth = rtActorAuth
	}

	assembler := &turnInstructionAssembler{
		skillsSvc:     skillsSvc,
		projectsStore: projectsStore,
		machineReader: dispatcher,
		logger:        logger,
	}

	gwHost := strings.TrimSpace(cfg.Substrate.GuildGatewayHost)
	if gwHost == "" {
		gwHost = config.DefaultGuildGatewayHost
	}
	gwPort := cfg.Substrate.GuildGatewayPort
	if gwPort <= 0 {
		gwPort = config.DefaultGuildGatewayPort
	}
	srvHost := strings.TrimSpace(cfg.Substrate.GuildInternalHost)
	if srvHost == "" {
		srvHost = config.DefaultGuildInternalHost
	}
	srvPort := cfg.Substrate.GuildInternalPort
	if srvPort <= 0 {
		srvPort = config.DefaultGuildInternalPort
	}

	gwBaseURL := fmt.Sprintf("http://%s:%d/v1", gwHost, gwPort)
	gwMCPURL := fmt.Sprintf("http://%s:%d/mcp", gwHost, gwPort)
	inClusterSubstrate := strings.TrimSpace(cfg.Substrate.APIAddr) != ""
	if !inClusterSubstrate {
		if raw := strings.TrimRight(strings.TrimSpace(cfg.GatewayURL), "/"); raw != "" {
			if u, err := url.Parse(raw); err == nil && isLoopbackHost(u.Hostname()) {
				gwBaseURL = raw + "/v1"
				gwMCPURL = raw + "/mcp"
				gwHost = u.Hostname()
				if p, err := strconv.ParseInt(u.Port(), 10, 32); err == nil && p > 0 && p <= 65535 {
					gwPort = int(p)
				}
			}
		}
	}
	selfBase := strings.TrimRight(strings.TrimSpace(cfg.SelfBaseURL), "/")
	actorSelfBase := fmt.Sprintf("http://%s:%d", srvHost, srvPort)
	if !inClusterSubstrate && selfBase != "" {
		if u, err := url.Parse(selfBase); err == nil && isLoopbackHost(u.Hostname()) {
			actorSelfBase = selfBase
			srvHost = u.Hostname()
			if p, err := strconv.ParseInt(u.Port(), 10, 32); err == nil && p > 0 && p <= 65535 {
				srvPort = int(p)
			}
		}
	}
	hostedFilesBase := ""
	if strings.TrimSpace(cfg.HostedFilesOrigin) != "" {
		hostedFilesBase = strings.TrimRight(strings.TrimSpace(cfg.HostedFilesOrigin), "/") + threads.HostedFilesPath
	} else if actorSelfBase != "" {
		hostedFilesBase = actorSelfBase + threads.HostedFilesPath
	}
	personalMCPURL := ""
	if actorSelfBase != "" {
		personalMCPURL = actorSelfBase + "/api/v1/internal/personal-mcp"
	}
	guildToolsURL := ""
	machineToolsURL := ""
	machineWriteToolsURL := ""
	if actorSelfBase != "" {
		guildToolsURL = actorSelfBase + "/api/v1/internal/guild-tools"
		machineToolsURL = actorSelfBase + "/api/v1/internal/machine-tools"
		machineWriteToolsURL = actorSelfBase + "/api/v1/internal/machine-tools-write"
	}

	modelLookup := opt.modelRouteLookup
	if modelLookup == nil {
		modelLookup = buildModelRouteLookup(pool)
	}

	rtCfg := runtime.RuntimeConfig{
		Atespace:                cfg.Substrate.Atespace,
		DefaultModelRoute:       strings.TrimSpace(cfg.Substrate.DefaultModelRoute),
		GatewayBaseURL:          gwBaseURL,
		GatewayMCPURL:           gwMCPURL,
		GatewayHost:             gwHost,
		GatewayPort:             clampPortInt32(gwPort, config.DefaultGuildGatewayPort),
		ServerHost:              srvHost,
		ServerPort:              clampPortInt32(srvPort, config.DefaultGuildInternalPort),
		SelfBaseURL:             cfg.SelfBaseURL,
		HostedFilesBaseURL:      hostedFilesBase,
		GuildToolsMCPURL:        guildToolsURL,
		MachineToolsMCPURL:      machineToolsURL,
		MachineWriteToolsMCPURL: machineWriteToolsURL,
		PersonalMCPURL:          personalMCPURL,
		GatewayInternalURL:      cfg.GatewayURL,
		GatewayInternalKey:      cfg.GatewayInternalKey,
		TitleModel:              cfg.TitleModel,
		ApprovalJudgeModel:      cfg.TitleModel,
	}
	rt := runtime.NewRuntime(
		rtCfg,
		rtStore,
		threadsStore,
		objects,
		subMgr,
		runtime.WithStreamSink(liveHub),
		runtime.WithHookRunner(hookRunner),
		runtime.WithOrgSettings(orgStore),
		runtime.WithInstructionAssembler(assembler),
		runtime.WithExecPolicy(execPol),
		runtime.WithAppApprovalClassifier(func(ctx context.Context, orgID, userID, appID, fnName string) (runtime.AppFunctionApprovalInfo, error) {
			role := "member"
			email := ""
			if u, err := authStore.GetUser(ctx, userID); err == nil && u != nil {
				role = u.Role
				email = u.Email
			}
			pol, err := appsSvc.InspectActorFunctionApproval(ctx, apps.Viewer{
				OrgID:  orgID,
				UserID: userID,
				Role:   role,
				Email:  email,
			}, appID, fnName)
			if err != nil {
				return runtime.AppFunctionApprovalInfo{}, err
			}
			return runtime.AppFunctionApprovalInfo{
				ReadOnlyAutoAllow: pol.ReadOnlyAutoAllow,
				AlwaysAsk:         pol.AlwaysAsk,
			}, nil
		}),
		runtime.WithModelRouteLookup(modelLookup),
		runtime.WithTelemetryEmitter(opt.telemetry),
		runtime.WithTurnEndedHook(func(ctx context.Context, orgID, userID, chatID, title string, failed bool) {
			pushNotifier.TurnEnded(ctx, push.TurnEndedEvent{
				OrgID:  orgID,
				UserID: userID,
				ChatID: chatID,
				Title:  title,
				Failed: failed,
			})
		}),
		runtime.WithLogger(logger),
	)
	routinesStore := routines.NewStore(pool)
	restateURL := cfg.RestateIngressURL
	if opt.restateIngress != nil {
		restateURL = *opt.restateIngress
	}
	adapter := opt.turnRuntime
	if adapter == nil && restateURL != "" {
		adapter = &restateexec.TurnRuntimeAdapter{}
	}
	var turnRuntime threads.TurnRuntime = rt
	var execution runtime.ExecutionController = rt
	if adapter != nil {
		configured := *adapter
		adapter = &configured
		if adapter.Ingress == nil && restateURL != "" {
			adapter.Ingress = restateexec.NewIngressClient(restateURL)
		}
		if adapter.Store == nil {
			adapter.Store = restateexec.NewPGStore(pool)
			adapter.Store.Threads, adapter.Store.Runtime, adapter.Store.RoutineStore = threadsStore, rtStore, routinesStore
		}
		if adapter.LiveView == nil {
			adapter.LiveView = liveHub.LiveBuffers
		}
		if adapter.SubscribeLive == nil {
			adapter.SubscribeLive = liveHub.SubscribeLive
		}
		if adapter.SyncChatTitle == nil {
			adapter.SyncChatTitle = rt.SyncTitle
		}
		turnRuntime, execution = adapter, adapter
	}
	rtHandler := runtime.NewHandler(execution, rtStore, threadsStore).WithSkipGetRunRoute()

	// 13. Threads HTTP handler wired to runtime.Runtime + Substrate Actor authenticator.
	threadsHandler := threads.NewHandler(threadsStore, objects, cfg, turnRuntime, actorAuth)

	// 14. Paired-Machine Actor MCP endpoints (/api/v1/internal/machine-tools & -write).
	machinesMCP := machines.NewMCPHandler(machines.MCPConfig{
		Pool:            pool,
		Resolver:        &machineActorResolver{auth: actorAuth, controlAudience: controlAudience},
		Dispatcher:      dispatcher,
		Approvals:       approvalsStore,
		Policy:          execPol,
		AllowShellTools: cfg.AllowShellTools,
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

	// 16. Built-in Guild Actor MCP tools (/api/v1/internal/guild-tools).
	guildToolsResolver := mcptools.ActorResolverFunc(func(r *http.Request) (*mcptools.ActorIdentity, error) {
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
				if prof.MCPPolicy.IncludeGuildHistoryTools != nil && !*prof.MCPPolicy.IncludeGuildHistoryTools {
					id.DisableHistoryTools = true
				}
				if prof.MCPPolicy.IncludeAppTools != nil && !*prof.MCPPolicy.IncludeAppTools {
					id.DisableAppTools = true
				}
			}
		}
		return id, nil
	})
	mcpToolsHandler := mcptools.NewHandler(mcptools.Deps{
		Resolver:     guildToolsResolver,
		History:      &threadHistoryAdapter{store: threadsStore},
		Apps:         appsSvc,
		Skills:       skillsSvc,
		AppApprovals: &appApprovalAdapter{pool: pool},
	})

	// 17. Routines (Member-owned CRUD + durable Scheduler wired to runtime.Runtime with Unattended=true).
	mcpToolsHandler.WithRoutines(routinesStore)
	var routinesScheduler *routines.Scheduler
	if adapter == nil {
		routinesScheduler = routines.NewScheduler(routines.SchedulerConfig{
			Pool:               pool,
			Store:              routinesStore,
			Runner:             &routineTaskRunner{pool: pool, threads: threadsStore, runtime: rt, logger: logger},
			DefaultKagentAgent: "default",
			PollInterval:       opt.pollInterval,
			RunTimeout:         opt.routineRunTimeout,
			Logger:             logger,
			OnTurnEnded: func(ctx context.Context, orgID, userID, chatID, title string, failed bool) {
				pushNotifier.TurnEnded(ctx, push.TurnEndedEvent{
					OrgID:  orgID,
					UserID: userID,
					ChatID: chatID,
					Title:  title,
					Failed: failed,
				})
			},
		})
	}
	routinesHandler := routines.NewHandler(
		routinesStore,
		routinesScheduler,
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

	if adapter != nil {
		routinesHandler.WithOrchestrator(adapter)
	}

	// 18. Analytics (PG-only Usage, PG-only Activity Conversations, Runs, Agent Threads, read-only legacy Agents & Coordinator).
	analyticsStore := analytics.NewStore(pool)
	agentThreadsBridge := &agentThreadsAdapter{threads: threadsStore, runtime: turnRuntime}
	analyticsHandler := analytics.NewHandler(
		analyticsStore,
		nil,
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
		sess, err := threadsStore.GetSessionByChatID(ctx, chatID)
		if err != nil || sess == nil || sess.OrgID != orgID {
			return false
		}
		return sess.UserID == userID || role == "admin"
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
		skillsStore,
		routinesStore,
		analyticsStore,
		liveHub,
		rt,
		rtStore,
		gwClient,
	)
	if adapter != nil {
		providers.LiveBuffers = liveHub.LiveBuffers
		providers.CompactionOpen = adapter.CompactionAvailable
		providers.Compacting = adapter.IsCompacting
	}
	feed := hub.NewFeedForwarder(liveHub, threadsStore, opt.notifyHub, providers, logger)
	rt.SetThreadStateNotifier(feed.PushThreadState)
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
	scimHandler.RegisterRoutes(apiMux)
	registerSCIMAdminRoutes(apiMux, scimStore, cfg, authHandler.RequireAdmin, onAdminIdentityChange)
	orgHandler.RegisterRoutes(apiMux)
	rtHandler.RegisterRoutes(apiMux, authHandler.RequireUser, authHandler.RequireAdmin, requireAutomationOrUser)
	accessHandler.RegisterRoutes(apiMux)
	projectsHandler.RegisterRoutes(apiMux)
	machinesHandler.RegisterRoutes(apiMux)
	machinesMCP.RegisterRoutes(apiMux)
	threadsHandler.RegisterRoutes(apiMux, authHandler.RequireUser)
	hubHandler.RegisterRoutes(apiMux, authHandler.RequireUser)
	appsHandler.RegisterRoutes(apiMux, authHandler.RequireUser)
	skillsHandler.RegisterRoutes(apiMux, authHandler.RequireUser, authHandler.RequireAdmin)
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

	internalMux := http.NewServeMux()
	if adapter != nil {
		internalKey := cfg.InternalKey
		if internalKey == "" {
			internalKey = cfg.GatewayInternalKey
		}
		internalMux.Handle("POST /internal/live-frame", liveHub.LiveIngestHandler(internalKey))
		registerWorkerCallbacks(internalMux, internalKey, adapter.Ingress, pool, authStore, rtStore, machinesMCP, mcpToolsHandler, pushNotifier, logger)
	}
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if adapter != nil && strings.HasPrefix(r.URL.Path, "/internal/") {
			internalMux.ServeHTTP(w, r)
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
		Config:            cfg,
		Build:             build,
		Pool:              pool,
		Objects:           objects,
		NotifyHub:         opt.notifyHub,
		Telemetry:         opt.telemetry,
		Auth:              authHandler,
		SCIM:              scimHandler,
		SCIMStore:         scimStore,
		Org:               orgHandler,
		OrgStore:          orgStore,
		Access:            accessHandler,
		AccessStore:       accessStore,
		Projects:          projectsHandler,
		ProjectsStore:     projectsStore,
		Machines:          machinesHandler,
		MachinesStore:     machinesStore,
		MachinesMCP:       machinesMCP,
		Dispatcher:        dispatcher,
		Approvals:         approvalsStore,
		Threads:           threadsHandler,
		ThreadsStore:      threadsStore,
		SubstrateManager:  subMgr,
		ActorJWTVerifier:  actorVerifier,
		ActorAuth:         rtActorAuth,
		RuntimeStore:      rtStore,
		Runtime:           rt,
		TurnRuntime:       adapter,
		RuntimeHandler:    rtHandler,
		LiveHub:           liveHub,
		Tickets:           tickets,
		Feed:              feed,
		Hub:               hubHandler,
		Apps:              appsHandler,
		AppsService:       appsSvc,
		Skills:            skillsHandler,
		SkillsService:     skillsSvc,
		MCP:               mcpHandler,
		MCPAggregator:     mcpAgg,
		MCPTools:          mcpToolsHandler,
		GatewayClient:     gwClient,
		Routines:          routinesHandler,
		RoutinesStore:     routinesStore,
		RoutinesScheduler: routinesScheduler,
		Analytics:         analyticsHandler,
		AnalyticsStore:    analyticsStore,
		Push:              pushHandler,
		PushNotifier:      pushNotifier,
		Releases:          releasesHandler,
		Mux:               apiMux,
		handler:           chain,
		logger:            logger,
		ownsSubstrate:     ownsSubstrate,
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

	if a.TurnRuntime != nil {
		a.bootstrapRestateRoutines(bgCtx)
	} else if a.Runtime != nil {
		if err := a.Runtime.Recover(ctx); err != nil {
			a.logger.Warn("runtime startup recovery returned warning", "err", err)
		}
	}

	if a.RoutinesScheduler != nil {
		a.bgWG.Add(1)
		go func() {
			defer a.bgWG.Done()
			a.RoutinesScheduler.Start(bgCtx)
		}()
	}

	return nil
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
	var builtinDefs []runtime.HarnessRow
	generalImage := sub.DefaultGeneralImage
	generalDescription := "Built-in general-purpose Guild Harness (v0.9 gRPC)"
	if a.TurnRuntime != nil {
		if a.Config.SandboxImage != "" {
			generalImage = a.Config.SandboxImage
		}
		generalDescription = "Built-in Guild sandbox"
	}
	if img := strings.TrimSpace(generalImage); img != "" {
		builtinDefs = append(builtinDefs, runtime.HarnessRow{
			Slug:        "general",
			Label:       "Guild General",
			Description: generalDescription,
			ImageRef:    img,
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
		})
	}
	if img := strings.TrimSpace(sub.DefaultPrimeImage); img != "" {
		builtinDefs = append(builtinDefs, runtime.HarnessRow{
			Slug:        "prime-v2",
			Label:       "Guild Prime v2",
			Description: "Built-in Claude Agent SDK Guild Harness (v0.9 gRPC)",
			ImageRef:    img,
			WorkerPool:  poolName,
			Builtin:     true,
			Enabled:     true,
			Capabilities: runtime.HarnessCapabilities{
				HarnessID:          "prime-v2",
				SupportsThinking:   true,
				SupportsCompaction: true,
				CompactionCommand:  "/compact",
				SupportsSteering:   true,
				SupportsApprovals:  true,
				SupportsAskUser:    true,
				SupportsSubagents:  true,
				SupportedProtocols: []string{"anthropic_messages"},
			},
		})
	}

	var seededHarnesses []runtime.HarnessRow
	if len(builtinDefs) > 0 {
		var err error
		seededHarnesses, err = a.RuntimeStore.EnsureBuiltinHarnesses(ctx, nil, builtinDefs)
		if err != nil {
			a.logger.Warn("failed to seed built-in harnesses", "err", err)
			return
		}
	}

	// Choose the default Harness for seeding default Profiles (prefer "general", else first available).
	var defaultHarnessID string
	for _, h := range seededHarnesses {
		if h.Slug == "general" {
			defaultHarnessID = h.ID
			break
		}
	}
	if defaultHarnessID == "" && len(seededHarnesses) > 0 {
		defaultHarnessID = seededHarnesses[0].ID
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
	a.close(ctx, false)
}

// Shutdown stops background services for a server rollout. Active Turns stay
// running and recoverable by the next server instead of settling cancelled.
func (a *App) Shutdown(ctx context.Context) {
	a.close(ctx, true)
}

func (a *App) close(ctx context.Context, forShutdown bool) {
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
	if a.Runtime != nil {
		if forShutdown {
			_ = a.Runtime.Shutdown()
		} else {
			_ = a.Runtime.Close()
		}
	}
	a.bgWG.Wait()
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
			!strings.HasPrefix(r.URL.Path, "/api/v1/internal/") &&
			!strings.HasPrefix(r.URL.Path, "/internal/") &&
			r.URL.Path != "/faro/collect" {
			r.Body = http.MaxBytesReader(w, r.Body, defaultMaxBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(strings.ToLower(host))
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func clampPortInt32(port int, fallback int32) int32 {
	if port <= 0 || port > 65535 {
		return fallback
	}
	return int32(port)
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
				logger.Error("http handler panic", "panic", rec, "path", r.URL.Path, "stack", string(debug.Stack()))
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
