// guild-worker serves the Guild durable execution services.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"guild.dev/server/assets"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/telemetry"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runMode := run
	if len(os.Args) == 2 && os.Args[1] == "--healthcheck" {
		runMode = healthcheck
	}
	if err := runMode(ctx); err != nil {
		slog.Error("Guild worker exited", "error", err)
		os.Exit(1)
	}
}

func healthcheck(ctx context.Context) error {
	_, port, err := net.SplitHostPort(env("GUILD_WORKER_INTERNAL_ADDR", ":9081"))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", port)+"/healthz", nil)
	if err != nil {
		return err
	}
	client := http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("worker health check returned %s", resp.Status)
	}
	return nil
}

func run(ctx context.Context) error {
	databaseURL := os.Getenv("GUILD_DATABASE_URL")
	gatewayURL := baseURL("GUILD_GATEWAY_URL")
	gatewayKey := os.Getenv("GUILD_GATEWAY_INTERNAL_KEY")
	serverURL := baseURL("GUILD_SERVER_INTERNAL_URL")
	natsURL := strings.TrimSpace(os.Getenv("GUILD_NATS_URL"))
	internalKey := env("GUILD_INTERNAL_KEY", gatewayKey)
	if databaseURL == "" || gatewayURL == "" || gatewayKey == "" || serverURL == "" || natsURL == "" {
		return errors.New("GUILD_DATABASE_URL, GUILD_GATEWAY_URL, GUILD_GATEWAY_INTERNAL_KEY, GUILD_SERVER_INTERNAL_URL and GUILD_NATS_URL are required")
	}
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return errors.New("invalid database configuration")
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return errors.New("database connection failed")
	}
	natsCtx, cancelNATS := context.WithTimeout(ctx, 10*time.Second)
	natsBus, err := bus.Connect(natsCtx, natsURL, slog.Default())
	cancelNATS()
	if err != nil {
		return fmt.Errorf("connect nats: %w", err)
	}
	defer natsBus.Close()
	unbindBus := db.BindBus(pool, natsBus)
	defer unbindBus()

	store := restateexec.NewPGStore(pool)
	stops := restateexec.NewStopRegistry()
	stopSub, err := restateexec.SubscribeTurnStops(natsBus, stops)
	if err != nil {
		return fmt.Errorf("subscribe turn stops: %w", err)
	}
	defer func() { _ = stopSub.Unsubscribe() }()
	llm := agentloop.NewLLMClient(gatewayURL)
	callbacks := restateexec.WorkerCallbacks{URL: serverURL, InternalKey: internalKey}
	deps := restateexec.Deps{Store: store, Routines: store, Subagents: store, Stops: stops, StopPublisher: restateexec.NewNATSStopPublisher(natsBus), LLM: llm,
		Prompt: callbacks, MCP: callbacks.WithPersonalMCP(agentloop.NewMCPBridge(gatewayURL, nil, 0)), Hooks: agentloop.NewHookRunner(nil, slog.Default()), GatewayKey: gatewayKey, ApprovalJudgeModel: os.Getenv("GUILD_APPROVAL_JUDGE_MODEL"),
		Machine: restateexec.MachineCallbacks{WorkerCallbacks: callbacks}, GuildTools: callbacks, Push: callbacks,
		Live: restateexec.NewNATSLivePublisher(natsBus)}
	otlpEndpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if otlpEndpoint == "" {
		if base := strings.TrimRight(strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")), "/"); base != "" {
			otlpEndpoint = base + "/v1/traces"
		}
	}
	emitter := telemetry.NewEmitter(
		otlpEndpoint,
		os.Getenv("GUILD_TRACE_PAYLOADS") != "0",
		os.Getenv("GUILD_OTLP_TRACE_USER_EMAIL") != "0",
		slog.Default(),
	)
	defer func() {
		drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		emitter.Drain(drainCtx)
	}()
	if emitter.Enabled() {
		deps.Telemetry = &turnTelemetry{emitter: emitter}
	}
	if url, model := strings.TrimSpace(os.Getenv("GUILD_TITLE_MODEL_URL")), strings.TrimSpace(os.Getenv("GUILD_TITLE_MODEL")); url != "" && model != "" {
		deps.TitleModel = &config.TitleModelConfig{URL: url, Model: model}
	}
	if os.Getenv("GUILD_ALLOW_SHELL_TOOLS") == "1" {
		deps.AllowMachineShell = true
		if path := os.Getenv("GUILD_EXEC_POLICY_RULES"); path != "" {
			deps.MachineExecPolicy, err = machines.LoadExecPolicy(path, slog.Default())
		} else {
			var specs []machines.PrefixRuleSpec
			specs, _, err = machines.ParseRulesFile(assets.ExecPolicyBaseRules)
			if err == nil {
				deps.MachineExecPolicy = machines.NewExecPolicyFromSpecs(specs)
			}
		}
		if err != nil {
			return fmt.Errorf("load paired Machine shell policy: %w", err)
		}
	}
	if objectURL := baseURL("GUILD_S3_URL"); objectURL != "" {
		objects := s3.NewClient(objectURL, os.Getenv("GUILD_S3_BUCKET"), os.Getenv("GUILD_S3_ACCESS_KEY_ID"), os.Getenv("GUILD_S3_SECRET_ACCESS_KEY"))
		store.Objects = objects
		deps.HydrateAttachment = store.HydrateAttachment
	}
	if image := baseURL("GUILD_SANDBOX_IMAGE"); image != "" {
		space := os.Getenv("GUILD_SUBSTRATE_ATESPACE")
		if space == "" {
			return errors.New("GUILD_SUBSTRATE_ATESPACE is required for sandbox execution")
		}
		manager, err := substrate.NewClient(substrate.ClientConfig{
			APITarget:     env("GUILD_SUBSTRATE_API_ADDR", os.Getenv("GUILD_SUBSTRATE_API_TARGET")),
			APIServerName: os.Getenv("GUILD_SUBSTRATE_API_SERVER_NAME"),
			RouterAddr:    os.Getenv("GUILD_SUBSTRATE_ROUTER_ADDR"), RouterServerName: os.Getenv("GUILD_SUBSTRATE_ROUTER_SERVER_NAME"),
			CAFile:               env("GUILD_SUBSTRATE_SERVER_CA_FILE", os.Getenv("GUILD_SUBSTRATE_CA_FILE")),
			CredentialBundleFile: env("GUILD_SUBSTRATE_CLIENT_CERT_FILE", os.Getenv("GUILD_SUBSTRATE_CREDENTIAL_BUNDLE")),
		})
		if err != nil {
			return fmt.Errorf("configure Substrate: %w", err)
		}
		defer manager.Close()
		var workerSelector map[string]string
		poolName := strings.TrimSpace(os.Getenv("GUILD_SUBSTRATE_WORKER_POOL"))
		poolNS := strings.TrimSpace(os.Getenv("GUILD_SUBSTRATE_WORKER_POOL_NS"))
		if poolName != "" || poolNS != "" {
			workerSelector = make(map[string]string, 2)
			if poolName != "" {
				workerSelector["guild.dev/worker-pool-name"] = poolName
			}
			if poolNS != "" {
				workerSelector["guild.dev/worker-pool-namespace"] = poolNS
			}
		}
		deps.Sandbox = &restateexec.SubstrateSandboxManager{Manager: manager, Stops: stops, Hydrate: deps.HydrateAttachment, Artifacts: store,
			Template: substrate.TemplateSpec{Atespace: space, HarnessName: "sandbox", ContainerName: "sandbox", Image: image,
				DataMountPath: "/data", CPUMillicores: 500, MemoryBytes: 512 << 20, DisableGoldenSnapshot: true, WakeupProbePort: 8081, WakeupProbePath: "/readyz",
				WorkerSelector: workerSelector}}
	}
	cfg := restateexec.Config{}
	if raw := os.Getenv("GUILD_RESTATE_COLD_STATE_TTL"); raw != "" {
		cfg.ColdStateTTL, err = time.ParseDuration(raw)
		if err != nil || cfg.ColdStateTTL <= 0 {
			return errors.New("GUILD_RESTATE_COLD_STATE_TTL must be a positive duration")
		}
	}
	if raw := os.Getenv("GUILD_SANDBOX_IDLE_TIMEOUT"); raw != "" {
		cfg.SandboxIdleTimeout, err = time.ParseDuration(raw)
		if err != nil || cfg.SandboxIdleTimeout <= 0 {
			return errors.New("GUILD_SANDBOX_IDLE_TIMEOUT must be a positive duration")
		}
	}
	handler, err := restateexec.NewRestateServer(deps, cfg).Handler()
	if err != nil {
		return err
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	sdk := &http.Server{Addr: env("GUILD_WORKER_BIND", ":9080"), Handler: handler, Protocols: &protocols, ReadHeaderTimeout: 5 * time.Second}
	internal := &http.Server{Addr: env("GUILD_WORKER_INTERNAL_ADDR", ":9081"), Handler: restateexec.InternalHandler(), ReadHeaderTimeout: 5 * time.Second}
	return serve(ctx, sdk, internal)
}

func serve(ctx context.Context, servers ...*http.Server) error {
	listeners := make([]net.Listener, 0, len(servers))
	defer func() {
		for _, listener := range listeners {
			_ = listener.Close()
		}
	}()
	for _, server := range servers {
		listener, err := net.Listen("tcp", server.Addr)
		if err != nil {
			return err
		}
		listeners = append(listeners, listener)
	}
	group, ctx := errgroup.WithContext(ctx)
	for i, server := range servers {
		listener := listeners[i]
		group.Go(func() error {
			if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		})
		group.Go(func() error {
			<-ctx.Done()
			shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			err := server.Shutdown(shutdown)
			if err != nil {
				_ = server.Close()
			}
			return err
		})
	}
	return group.Wait()
}

type turnTelemetry struct {
	emitter *telemetry.Emitter
}

func (t *turnTelemetry) TurnEnded(_ context.Context, in restateexec.SubmitRequest, result restateexec.TurnResult) {
	if t == nil || t.emitter == nil || !t.emitter.Enabled() {
		return
	}
	trigger := "message"
	switch {
	case in.ManualTrigger || in.Kind == "headless_run" || in.Kind == "compaction":
		trigger = "manual"
	case in.Kind == "routine":
		trigger = "routine"
	case in.SubagentID != "":
		trigger = "delegation"
	}
	email := ""
	if in.Principal != nil {
		email = in.Principal.Email
	}
	finished := time.Now().UTC()
	started := result.StartedAt
	if started.IsZero() {
		started = finished
	}
	t.emitter.RecordSpan(telemetry.SpanInput{
		TraceID:    in.MessageID,
		SpanID:     in.MessageID,
		Name:       "invoke_agent",
		OrgID:      in.OrgID,
		UserID:     in.UserID,
		UserEmail:  email,
		AgentName:  in.ProfileSlug,
		SessionID:  in.ChatID,
		ThreadID:   in.ChatID,
		RoutineID:  in.RoutineID,
		Trigger:    trigger,
		Status:     result.Status,
		Failed:     result.Status != "completed",
		Input:      in.Text,
		Output:     result.Text,
		StartedAt:  started,
		FinishedAt: finished,
	})
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
func baseURL(key string) string { return strings.TrimRight(env(key, ""), "/") }
