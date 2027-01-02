// guild-worker serves the Guild durable execution services.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"guild.dev/server/assets"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/bus"
	"guild.dev/server/pkg/channels"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/restateexec"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/spaces"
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
	store.SwarmLifecycle = channels.NewStore(pool)
	stops := restateexec.NewStopRegistry()
	stopSub, err := restateexec.SubscribeTurnStops(natsBus, stops)
	if err != nil {
		return fmt.Errorf("subscribe turn stops: %w", err)
	}
	defer func() { _ = stopSub.Unsubscribe() }()
	llm := agentloop.NewLLMClient(gatewayURL)
	callbacks := restateexec.WorkerCallbacks{URL: serverURL, InternalKey: internalKey}
	deps := restateexec.Deps{Store: store, Routines: store, Subagents: store, Stops: stops, StopPublisher: restateexec.NewNATSStopPublisher(natsBus), LLM: llm,
		Prompt: callbacks, MCP: callbacks.WithPersonalMCP(agentloop.NewMCPBridge(gatewayURL, nil, 0)), GatewayKey: gatewayKey,
		Machine: restateexec.MachineCallbacks{WorkerCallbacks: callbacks}, GuildTools: callbacks, Push: callbacks,
		ExternalHarness: callbacks, Live: restateexec.NewNATSLivePublisher(natsBus)}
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
	var objects s3.Store
	if objectURL := baseURL("GUILD_S3_URL"); objectURL != "" {
		objects = s3.NewClient(objectURL, os.Getenv("GUILD_S3_BUCKET"), os.Getenv("GUILD_S3_ACCESS_KEY_ID"), os.Getenv("GUILD_S3_SECRET_ACCESS_KEY"))
		store.Objects = objects
		store.Runtime.WithObjects(objects)
		deps.HydrateAttachment = store.HydrateAttachment
	}
	spacesStore := spaces.NewStore(pool)
	gwClient := gateway.NewClient(gatewayURL, gatewayKey, "")
	var visionCaptioner spaces.VisionCaptioner
	if gwClient != nil {
		visionCaptioner = newGatewayVisionCaptioner(gatewayURL, gatewayKey)
	}
	spacesConv := spaces.NewConverter(os.Getenv("GUILD_DOCLING_URL"), visionCaptioner)
	spacesSvc := spaces.NewService(spacesStore, objects, spacesConv).WithLogger(slog.Default())
	if gwClient != nil {
		gwAdapter := gatewayEmbedder{client: gwClient}
		spacesSvc = spacesSvc.
			WithEmbedder(gwAdapter).
			WithReranker(gwAdapter).
			WithTextCompleter(gwAdapter)
	}
	deps.Spaces = spacesSvc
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

const maxTracePayloadBytes = 64 << 10

type turnTelemetry struct {
	emitter *telemetry.Emitter
}

var (
	_ restateexec.Telemetry                    = (*turnTelemetry)(nil)
	_ restateexec.TraceObserver                = (*turnTelemetry)(nil)
	_ restateexec.ExternalHarnessTraceObserver = (*turnTelemetry)(nil)
)

func (t *turnTelemetry) Traceparent(rootID, spanID string) string {
	if t == nil || t.emitter == nil {
		return ""
	}
	return t.emitter.RunTraceparent(rootID, spanID)
}

func turnTraceMeta(in restateexec.SubmitRequest) (rootTraceID, trigger, role, email, agentID string) {
	rootTraceID = restateexec.RootTraceID(in)
	trigger = "message"
	switch {
	case in.ManualTrigger || in.Kind == "headless_run" || in.Kind == "compaction":
		trigger = "manual"
	case in.Kind == "routine":
		trigger = "routine"
	case in.SubagentID != "":
		trigger = "delegation"
	}
	role = "root"
	switch {
	case in.SubagentID != "":
		role = "subagent"
	case in.Kind == "routine" || in.RoutineID != "":
		role = "routine"
	}
	if in.Principal != nil {
		email = in.Principal.Email
	}
	if in.ProfileID != nil {
		agentID = *in.ProfileID
	}
	return rootTraceID, trigger, role, email, agentID
}

func (t *turnTelemetry) TurnEnded(_ context.Context, in restateexec.SubmitRequest, result restateexec.TurnResult) {
	if t == nil || t.emitter == nil || !t.emitter.Enabled() {
		return
	}
	rootTraceID, trigger, role, email, agentID := turnTraceMeta(in)
	finished := time.Now().UTC()
	started := result.StartedAt
	if started.IsZero() {
		started = finished
	}
	var inputJSON, outputJSON string
	if t.emitter.TracePayloads() {
		inputJSON = formatTurnTraceMessage("user", in.Text)
		outputJSON = formatTurnTraceMessage("assistant", result.Text)
	}
	t.emitter.RecordSpan(telemetry.SpanInput{
		TraceID:           rootTraceID,
		SpanID:            in.MessageID,
		ParentSpanID:      in.ParentSpanID,
		RunID:             in.MessageID,
		OperationName:     "invoke_agent",
		Name:              "invoke_agent",
		OrgID:             in.OrgID,
		UserID:            in.UserID,
		UserEmail:         email,
		AgentID:           agentID,
		AgentName:         in.ProfileSlug,
		SessionID:         in.ChatID,
		ThreadID:          in.ChatID,
		RoutineID:         in.RoutineID,
		Trigger:           trigger,
		RootExecutionRole: role,
		RootTrigger:       trigger,
		Status:            result.Status,
		Failed:            result.Status != "completed",
		ErrorMessage:      result.Error,
		Input:             inputJSON,
		Output:            outputJSON,
		ApprovalsOK:       result.ApprovalsOK,
		ApprovalsDenied:   result.ApprovalsDenied,
		StartedAt:         started,
		FinishedAt:        finished,
	})
}

func (t *turnTelemetry) ModelStepEnded(_ context.Context, trace restateexec.ModelStepTrace) {
	if t == nil || t.emitter == nil || !t.emitter.Enabled() {
		return
	}
	rootTraceID, trigger, _, email, agentID := turnTraceMeta(trace.Turn)
	op := trace.Operation
	if op == "" {
		op = "chat"
	}
	name := op
	if trace.Model != "" {
		name = op + " " + trace.Model
	}
	respModel := trace.ResponseModel
	if respModel == "" {
		respModel = trace.Usage.Model
	}
	if respModel == "" {
		respModel = trace.Model
	}
	finished := trace.FinishedAt
	if finished.IsZero() {
		finished = time.Now().UTC()
	}
	started := trace.StartedAt
	if started.IsZero() {
		started = finished
	}
	var inputJSON, langfuseInputJSON, systemJSON, toolsJSON, outputJSON string
	if t.emitter.TracePayloads() {
		inputJSON, langfuseInputJSON, systemJSON, toolsJSON = formatChatInput(trace.RequestMessages, trace.SystemPrompt, trace.Tools)
		outputJSON = formatChatOutput(trace.ResponseText, trace.Thinking, trace.ToolCalls)
	}
	status := "completed"
	if trace.Failed {
		status = "failed"
	}
	t.emitter.RecordSpan(telemetry.SpanInput{
		TraceID:            rootTraceID,
		SpanID:             trace.SpanID,
		ParentSpanID:       trace.ParentSpanID,
		RunID:              trace.Turn.MessageID,
		OperationName:      op,
		Name:               name,
		OrgID:              trace.Turn.OrgID,
		UserID:             trace.Turn.UserID,
		UserEmail:          email,
		AgentID:            agentID,
		AgentName:          trace.Turn.ProfileSlug,
		SessionID:          trace.Turn.ChatID,
		ThreadID:           trace.Turn.ChatID,
		RoutineID:          trace.Turn.RoutineID,
		Trigger:            trigger,
		Status:             status,
		Failed:             trace.Failed,
		ErrorMessage:       trace.Error,
		RequestModel:       trace.Model,
		ResponseModel:      respModel,
		InputTokens:        trace.Usage.InputTokens,
		OutputTokens:       trace.Usage.OutputTokens,
		CacheReadTokens:    trace.Usage.CachedTokens,
		CacheWriteTokens:   trace.Usage.CacheWriteTokens,
		CostUSD:            trace.CostUSD,
		Input:              inputJSON,
		Output:             outputJSON,
		SystemInstructions: systemJSON,
		ToolDefinitions:    toolsJSON,
		LangfuseInput:      langfuseInputJSON,
		LangfuseOutput:     outputJSON,
		StartedAt:          started,
		FinishedAt:         finished,
	})
}

func (t *turnTelemetry) ToolCallEnded(_ context.Context, trace restateexec.ToolCallTrace) {
	if t == nil || t.emitter == nil || !t.emitter.Enabled() {
		return
	}
	rootTraceID, trigger, _, email, agentID := turnTraceMeta(trace.Turn)
	name := "execute_tool"
	if trace.Call.Name != "" {
		name = "execute_tool " + trace.Call.Name
	}
	finished := trace.FinishedAt
	if finished.IsZero() {
		finished = time.Now().UTC()
	}
	started := trace.StartedAt
	if started.IsZero() {
		started = finished
	}
	status := "completed"
	errMsg := ""
	if trace.Output.IsError {
		status = "failed"
		errMsg = trace.Output.Content
	}
	t.emitter.RecordSpan(telemetry.SpanInput{
		TraceID:       rootTraceID,
		SpanID:        trace.SpanID,
		ParentSpanID:  trace.ParentSpanID,
		RunID:         trace.Turn.MessageID,
		OperationName: "execute_tool",
		Name:          name,
		OrgID:         trace.Turn.OrgID,
		UserID:        trace.Turn.UserID,
		UserEmail:     email,
		AgentID:       agentID,
		AgentName:     trace.Turn.ProfileSlug,
		SessionID:     trace.Turn.ChatID,
		ThreadID:      trace.Turn.ChatID,
		RoutineID:     trace.Turn.RoutineID,
		Trigger:       trigger,
		Status:        status,
		Failed:        trace.Output.IsError,
		ErrorMessage:  errMsg,
		ToolName:      trace.Call.Name,
		ToolCallID:    trace.Call.ID,
		ToolExecutor:  trace.Executor,
		ToolArguments: trace.Call.Arguments,
		ToolResult:    trace.Output.Content,
		StartedAt:     started,
		FinishedAt:    finished,
	})
}

func (t *turnTelemetry) ExternalHarnessStepEnded(ctx context.Context, trace restateexec.ExternalHarnessTrace) {
	if t == nil || t.emitter == nil || !t.emitter.Enabled() {
		return
	}
	rootTraceID, trigger, _, email, agentID := turnTraceMeta(trace.Turn)
	model := trace.Model
	respModel := trace.ResponseModel
	if respModel == "" {
		respModel = trace.Usage.Model
	}
	if respModel == "" {
		respModel = model
	}
	name := "chat"
	switch {
	case trace.Provider != "" && model != "":
		name = "chat " + trace.Provider + " " + model
	case trace.Provider != "":
		name = "chat " + trace.Provider
	case model != "":
		name = "chat " + model
	}
	finished := trace.FinishedAt
	if finished.IsZero() {
		finished = time.Now().UTC()
	}
	started := trace.StartedAt
	if started.IsZero() {
		started = finished
	}
	var inputJSON, langfuseInputJSON, systemJSON, outputJSON string
	if t.emitter.TracePayloads() {
		var reqMsgs []agentloop.ModelMessage
		if trace.Prompt != "" {
			reqMsgs = []agentloop.ModelMessage{{Role: "user", Text: trace.Prompt}}
		}
		inputJSON, langfuseInputJSON, systemJSON, _ = formatChatInput(reqMsgs, trace.SystemPrompt, nil)
		outputJSON = formatExternalHarnessOutput(trace.ResponseText, trace.Thinking, trace.ToolCalls)
	}
	status := "completed"
	if trace.Failed {
		status = "failed"
	}
	t.emitter.RecordSpan(telemetry.SpanInput{
		TraceID:            rootTraceID,
		SpanID:             trace.SpanID,
		ParentSpanID:       trace.ParentSpanID,
		RunID:              trace.Turn.MessageID,
		OperationName:      "chat",
		Name:               name,
		OrgID:              trace.Turn.OrgID,
		UserID:             trace.Turn.UserID,
		UserEmail:          email,
		AgentID:            agentID,
		AgentName:          trace.Turn.ProfileSlug,
		SessionID:          trace.Turn.ChatID,
		ThreadID:           trace.Turn.ChatID,
		RoutineID:          trace.Turn.RoutineID,
		Trigger:            trigger,
		Status:             status,
		Failed:             trace.Failed,
		ErrorMessage:       trace.Error,
		RequestModel:       model,
		ResponseModel:      respModel,
		InputTokens:        trace.Usage.InputTokens,
		OutputTokens:       trace.Usage.OutputTokens,
		CacheReadTokens:    trace.Usage.CachedTokens,
		CacheWriteTokens:   trace.Usage.CacheWriteTokens,
		CostUSD:            trace.CostUSD,
		Input:              inputJSON,
		Output:             outputJSON,
		SystemInstructions: systemJSON,
		LangfuseInput:      langfuseInputJSON,
		LangfuseOutput:     outputJSON,
		ToolExecutor:       trace.Provider,
		StartedAt:          started,
		FinishedAt:         finished,
	})
	for i, tc := range trace.ToolCalls {
		callID := strings.TrimSpace(tc.CallID)
		if callID == "" {
			callID = fmt.Sprintf("%s-tc-%d", trace.SpanID, i)
		}
		toolName := strings.TrimSpace(tc.Name)
		if toolName == "" {
			toolName = strings.TrimSpace(tc.Kind)
		}
		if toolName == "" {
			toolName = "acp_tool"
		}
		t.ToolCallEnded(ctx, restateexec.ToolCallTrace{
			Turn:         trace.Turn,
			SpanID:       trace.SpanID + ":tool:" + callID,
			ParentSpanID: trace.ParentSpanID,
			Call: agentloop.ToolCall{
				ID:        callID,
				Name:      toolName,
				Arguments: tc.Arguments,
			},
			Executor:   trace.Provider,
			Output:     agentloop.ToolResult{Content: tc.Content, IsError: tc.IsError},
			StartedAt:  started,
			FinishedAt: finished,
		})
	}
}

type traceMessage struct {
	Role  string           `json:"role"`
	Parts []map[string]any `json:"parts"`
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func formatTurnTraceMessage(role, text string) string {
	if text == "" {
		return ""
	}
	cur := text
	for {
		raw, err := json.Marshal([]traceMessage{{
			Role:  role,
			Parts: []map[string]any{{"type": "text", "content": cur}},
		}})
		if err != nil {
			return ""
		}
		if len(raw) <= maxTracePayloadBytes {
			return string(raw)
		}
		excess := max(len(raw)-maxTracePayloadBytes, 64)
		if len(cur) <= excess {
			return ""
		}
		cur = truncateUTF8(cur, len(cur)-excess)
	}
}

func shrinkTraceParts(parts []map[string]any, limit int) []map[string]any {
	if len(parts) == 0 || limit <= 0 {
		return nil
	}
	cloned := make([]map[string]any, len(parts))
	for i, part := range parts {
		cp := make(map[string]any, len(part))
		for k, v := range part {
			cp[k] = v
		}
		cloned[i] = cp
	}
	perPart := max(limit/len(cloned), 256)
	for _, part := range cloned {
		for _, field := range []string{"content", "response", "arguments"} {
			if s, ok := part[field].(string); ok && len(s) > perPart {
				part[field] = truncateUTF8(s, perPart)
			}
		}
	}
	return cloned
}

func formatChatInput(messages []agentloop.ModelMessage, systemPrompt string, tools []agentloop.ToolDef) (inputJSON, langfuseInputJSON, systemJSON, toolsJSON string) {
	traceMsgs := make([]traceMessage, 0, len(messages))
	var systemParts []map[string]any
	for _, msg := range messages {
		parts := make([]map[string]any, 0, 2+len(msg.Parts)+len(msg.ToolCalls))
		if msg.Thinking != "" {
			parts = append(parts, map[string]any{"type": "reasoning", "content": msg.Thinking})
		}
		if msg.Text != "" {
			if msg.Role == "tool" {
				parts = append(parts, map[string]any{"type": "tool_call_response", "id": msg.ToolCallID, "response": msg.Text})
			} else {
				parts = append(parts, map[string]any{"type": "text", "content": msg.Text})
			}
		}
		for _, p := range msg.Parts {
			if p.Type == "text" && p.Text != "" {
				parts = append(parts, map[string]any{"type": "text", "content": p.Text})
			} else if p.Attachment != nil {
				parts = append(parts, map[string]any{
					"type":    "text",
					"content": fmt.Sprintf("[attachment %s (%s)]", p.Attachment.Filename, p.Attachment.ContentType),
				})
			}
		}
		for _, tc := range msg.ToolCalls {
			parts = append(parts, map[string]any{
				"type":      "tool_call",
				"id":        tc.ID,
				"name":      tc.Name,
				"arguments": tc.Arguments,
			})
		}
		if msg.Role == "system" || msg.Role == "developer" {
			systemParts = append(systemParts, parts...)
		}
		if len(parts) > 0 {
			traceMsgs = append(traceMsgs, traceMessage{Role: msg.Role, Parts: parts})
		}
	}
	if len(systemParts) == 0 && systemPrompt != "" {
		systemParts = []map[string]any{{"type": "text", "content": systemPrompt}}
	}
	var toolDefs []map[string]any
	if len(tools) > 0 {
		toolDefs = make([]map[string]any, 0, len(tools))
		for _, td := range tools {
			def := map[string]any{"type": "function", "name": td.Name}
			if td.Description != "" {
				def["description"] = td.Description
			}
			if len(td.InputSchema) > 0 && json.Valid(td.InputSchema) {
				def["parameters"] = td.InputSchema
			}
			toolDefs = append(toolDefs, def)
		}
	}

	if len(traceMsgs) > 0 {
		visible := map[string]any{"messages": traceMsgs}
		if len(toolDefs) > 0 {
			visible["tools"] = toolDefs
		}
		for len(traceMsgs) > 0 {
			raw, err := json.Marshal(visible)
			if err == nil && len(raw) <= maxTracePayloadBytes {
				langfuseInputJSON = string(raw)
				break
			}
			if _, hasTools := visible["tools"]; hasTools {
				delete(visible, "tools")
				continue
			}
			if len(traceMsgs) == 1 {
				budget := maxTracePayloadBytes / 2
				for budget >= 256 {
					traceMsgs[0].Parts = shrinkTraceParts(traceMsgs[0].Parts, budget)
					visible["messages"] = traceMsgs
					if raw, err := json.Marshal(visible); err == nil && len(raw) <= maxTracePayloadBytes {
						langfuseInputJSON = string(raw)
						break
					}
					budget /= 2
				}
				break
			}
			traceMsgs = traceMsgs[1:]
			visible["messages"] = traceMsgs
		}
		if raw, err := json.Marshal(traceMsgs); err == nil && len(raw) <= maxTracePayloadBytes {
			inputJSON = string(raw)
		}
	}
	if len(systemParts) > 0 {
		if raw, err := json.Marshal(systemParts); err == nil && len(raw) <= maxTracePayloadBytes {
			systemJSON = string(raw)
		} else {
			budget := maxTracePayloadBytes / 2
			for budget >= 256 {
				shrunk := shrinkTraceParts(systemParts, budget)
				if raw, err := json.Marshal(shrunk); err == nil && len(raw) <= maxTracePayloadBytes {
					systemJSON = string(raw)
					break
				}
				budget /= 2
			}
		}
	}
	if len(toolDefs) > 0 {
		for n := len(toolDefs); n > 0; n-- {
			if raw, err := json.Marshal(toolDefs[:n]); err == nil && len(raw) <= maxTracePayloadBytes {
				toolsJSON = string(raw)
				break
			}
		}
	}
	return inputJSON, langfuseInputJSON, systemJSON, toolsJSON
}

func formatChatOutput(text, thinking string, calls []agentloop.ToolCall) string {
	parts := make([]map[string]any, 0, 2+len(calls))
	if thinking != "" {
		parts = append(parts, map[string]any{"type": "reasoning", "content": thinking})
	}
	if text != "" {
		parts = append(parts, map[string]any{"type": "text", "content": text})
	}
	for _, tc := range calls {
		parts = append(parts, map[string]any{
			"type":      "tool_call",
			"id":        tc.ID,
			"name":      tc.Name,
			"arguments": tc.Arguments,
		})
	}
	if len(parts) == 0 {
		return ""
	}
	msgs := []traceMessage{{Role: "assistant", Parts: parts}}
	if raw, err := json.Marshal(msgs); err == nil && len(raw) <= maxTracePayloadBytes {
		return string(raw)
	}
	budget := maxTracePayloadBytes / 2
	for budget >= 256 {
		msgs[0].Parts = shrinkTraceParts(parts, budget)
		if raw, err := json.Marshal(msgs); err == nil && len(raw) <= maxTracePayloadBytes {
			return string(raw)
		}
		budget /= 2
	}
	return ""
}

func formatExternalHarnessOutput(text, thinking string, calls []restateexec.ExternalHarnessToolRecord) string {
	assistantParts := make([]map[string]any, 0, 2+len(calls))
	if thinking != "" {
		assistantParts = append(assistantParts, map[string]any{"type": "reasoning", "content": thinking})
	}
	if text != "" {
		assistantParts = append(assistantParts, map[string]any{"type": "text", "content": text})
	}
	for _, tc := range calls {
		assistantParts = append(assistantParts, map[string]any{
			"type":      "tool_call",
			"id":        tc.CallID,
			"name":      tc.Name,
			"arguments": tc.Arguments,
		})
	}
	msgs := make([]traceMessage, 0, 1+len(calls))
	if len(assistantParts) > 0 {
		msgs = append(msgs, traceMessage{Role: "assistant", Parts: assistantParts})
	}
	for _, tc := range calls {
		if tc.Content == "" && !tc.IsError {
			continue
		}
		part := map[string]any{
			"type":     "tool_call_response",
			"id":       tc.CallID,
			"name":     tc.Name,
			"response": tc.Content,
		}
		if tc.IsError {
			part["is_error"] = true
		}
		msgs = append(msgs, traceMessage{Role: "tool", Parts: []map[string]any{part}})
	}
	if len(msgs) == 0 {
		return ""
	}
	if raw, err := json.Marshal(msgs); err == nil && len(raw) <= maxTracePayloadBytes {
		return string(raw)
	}
	budget := maxTracePayloadBytes / 2
	for budget >= 256 {
		perMsg := max(budget/len(msgs), 256)
		shrunk := make([]traceMessage, len(msgs))
		for i, m := range msgs {
			shrunk[i] = traceMessage{
				Role:  m.Role,
				Parts: shrinkTraceParts(m.Parts, perMsg),
			}
		}
		if raw, err := json.Marshal(shrunk); err == nil && len(raw) <= maxTracePayloadBytes {
			return string(raw)
		}
		budget /= 2
	}
	return ""
}

func env(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
func baseURL(key string) string { return strings.TrimRight(env(key, ""), "/") }

type gatewayEmbedder struct {
	client *gateway.Client
}

var (
	_ spaces.Embedder      = gatewayEmbedder{}
	_ spaces.Reranker      = gatewayEmbedder{}
	_ spaces.TextCompleter = gatewayEmbedder{}
)

func (e gatewayEmbedder) Embed(ctx context.Context, orgID, userID, model string, inputs []string, dimensions int) ([][]float32, error) {
	if e.client == nil {
		return nil, errors.New("gateway client is not configured")
	}
	resp, err := e.client.Embed(ctx, gateway.CallerIdentity{
		OrgID:  orgID,
		UserID: userID,
		Role:   "member",
	}, gateway.EmbedRequest{
		Model:      model,
		Input:      inputs,
		Dimensions: dimensions,
	})
	if err != nil {
		return nil, err
	}
	return resp.Embeddings, nil
}

func (e gatewayEmbedder) Rerank(ctx context.Context, orgID, userID, model, query string, documents []string, topN int) ([]spaces.RerankResult, error) {
	if e.client == nil {
		return nil, errors.New("gateway client is not configured")
	}
	results, err := e.client.Rerank(ctx, gateway.CallerIdentity{
		OrgID:  orgID,
		UserID: userID,
		Role:   "member",
	}, gateway.RerankRequest{
		Model:     model,
		Query:     query,
		Documents: documents,
		TopN:      topN,
	})
	if err != nil {
		return nil, err
	}
	out := make([]spaces.RerankResult, len(results))
	for i, r := range results {
		out[i] = spaces.RerankResult{
			Index:          r.Index,
			RelevanceScore: r.RelevanceScore,
		}
	}
	return out, nil
}

func (e gatewayEmbedder) CompleteText(ctx context.Context, orgID, userID, model, systemPrompt, userPrompt string, maxTokens int) (string, error) {
	if e.client == nil {
		return "", errors.New("gateway client is not configured")
	}
	return e.client.CompleteText(ctx, gateway.CallerIdentity{
		OrgID:  orgID,
		UserID: userID,
		Role:   "member",
	}, model, systemPrompt, userPrompt, maxTokens)
}

func newGatewayVisionCaptioner(gatewayURL, gatewayKey string) spaces.VisionCaptioner {
	endpoint := strings.TrimRight(strings.TrimSpace(gatewayURL), "/") + "/v1/chat/completions"
	client := &http.Client{Timeout: 2 * time.Minute}
	return func(ctx context.Context, orgID, userID, route, contentType string, data []byte) (string, error) {
		if strings.TrimSpace(route) == "" {
			return "", errors.New("vision model route is empty")
		}
		if contentType == "" {
			contentType = "image/png"
		}
		dataURI := fmt.Sprintf("data:%s;base64,%s", contentType, base64.StdEncoding.EncodeToString(data))
		payload := map[string]any{
			"model": strings.TrimSpace(route),
			"messages": []map[string]any{
				{
					"role": "user",
					"content": []map[string]any{
						{
							"type": "text",
							"text": "Describe this image in clear, detailed Markdown for search indexing. Include visible text, labels, tables, diagrams, and key visual details.",
						},
						{
							"type":      "image_url",
							"image_url": map[string]string{"url": dataURI},
						},
					},
				},
			},
			"max_tokens": 1200,
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		gateway.StampCallerHeaders(req.Header, gatewayKey, gateway.CallerIdentity{
			OrgID:  orgID,
			UserID: userID,
			Role:   "member",
		})
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		if err != nil {
			return "", err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("vision gateway HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var parsed struct {
			Choices []struct {
				Message struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return "", fmt.Errorf("decode vision response: %w", err)
		}
		if len(parsed.Choices) == 0 {
			return "", errors.New("vision model returned no choices")
		}
		var text string
		if err := json.Unmarshal(parsed.Choices[0].Message.Content, &text); err == nil {
			return strings.TrimSpace(text), nil
		}
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(parsed.Choices[0].Message.Content, &parts); err == nil {
			var out []string
			for _, p := range parts {
				if strings.TrimSpace(p.Text) != "" {
					out = append(out, strings.TrimSpace(p.Text))
				}
			}
			return strings.Join(out, "\n\n"), nil
		}
		return "", errors.New("vision model returned unsupported content format")
	}
}
