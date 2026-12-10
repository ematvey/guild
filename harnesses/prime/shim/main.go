// Command prime-harness runs prime-agent inside kagent.
//
// It reads the agent configuration kagent compiles, translates every supported
// field into prime-agent configuration, starts prime-agent as a supervised
// child process, and serves kagent's private A2A contract (gRPC + JSON-RPC on
// one port) in front of it.
package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	a2a "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/kagent-dev/kagent/go/adk/pkg/app"
	"github.com/kagent-dev/kagent/go/adk/pkg/config"
	"github.com/kagent-dev/kagent/go/adk/pkg/controllerclient"
	"github.com/kagent-dev/kagent/go/adk/pkg/mcp"
	"github.com/kagent-dev/kagent/go/adk/pkg/taskstore"
	"github.com/kagent-dev/kagent/go/adk/pkg/telemetry"
	apia2a "github.com/kagent-dev/kagent/go/api/a2a"
	processconfig "github.com/kagent-dev/kagent/go/core/pkg/config"
	"github.com/kagent-dev/kagent/go/pkg/logging"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// primeExecutor forwards each kagent turn to prime-agent and rewrites the
// returned task identity to the one kagent allocated.
type primePendingTurn struct {
	input  string
	answer string
	span   trace.SpanContext
}

type primeActiveTask struct {
	mu         sync.Mutex
	primeID    a2a.TaskID
	canceled   bool
	cancelSent bool
	settled    bool
	ready      chan struct{}
	readyOnce  sync.Once
}

func newPrimeActiveTask() *primeActiveTask {
	return &primeActiveTask{ready: make(chan struct{})}
}

func (a *primeActiveTask) setPrimeID(id a2a.TaskID) (shouldCancel bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.primeID != "" {
		return false
	}
	a.primeID = id
	a.readyOnce.Do(func() { close(a.ready) })
	if a.canceled && !a.cancelSent && !a.settled {
		a.cancelSent = true
		return true
	}
	return false
}

func (a *primeActiveTask) finish(terminal bool) (cancelID a2a.TaskID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.settled = true
	a.readyOnce.Do(func() { close(a.ready) })
	if !terminal && a.primeID != "" && !a.cancelSent {
		a.cancelSent = true
		return a.primeID
	}
	return ""
}

func (a *primeActiveTask) requestCancel(ctx context.Context) a2a.TaskID {
	a.mu.Lock()
	a.canceled = true
	if a.settled || a.cancelSent {
		a.mu.Unlock()
		return ""
	}
	if a.primeID != "" {
		a.cancelSent = true
		id := a.primeID
		a.mu.Unlock()
		return id
	}
	ready := a.ready
	a.mu.Unlock()

	select {
	case <-ready:
	case <-ctx.Done():
		return ""
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.settled || a.cancelSent || a.primeID == "" {
		return ""
	}
	a.cancelSent = true
	return a.primeID
}

type primeExecutor struct {
	url               string
	token             string
	turn              sync.Mutex
	tasks             *taskstore.Store
	lifecycle         *mcp.LifecycleActions
	pendingTurns      sync.Map
	activeTasks       sync.Map
	modelProxy        *modelContextProxy
	logger            *slog.Logger
	captureBytes      int
	compactionCommand string
	occupancy         *primeOccupancyTracker
}

var _ a2asrv.AgentExecutionCleaner = (*primeExecutor)(nil)

func (p *primeExecutor) dial(ctx context.Context) (*a2aclient.Client, error) {
	return a2aclient.NewFromEndpoints(ctx, []*a2a.AgentInterface{{
		URL:             p.url,
		ProtocolBinding: a2a.TransportProtocolJSONRPC,
		ProtocolVersion: a2a.Version,
	}}, a2aclient.WithJSONRPCTransport(http.DefaultClient))
}

func (p *primeExecutor) Execute(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		p.turn.Lock()
		defer p.turn.Unlock()
		var token string
		if values, ok := ec.ServiceParams.Get("authorization"); ok && len(values) == 1 {
			scheme, bearer, found := strings.Cut(values[0], " ")
			if found && strings.EqualFold(scheme, "Bearer") {
				token = bearer
			}
		}
		setTaskToken(token)
		defer setTaskToken("")
		if !yield(a2a.NewSubmittedTask(ec, ec.Message), nil) {
			return
		}
		isCompaction, rejectReason := matchManualCompaction(p.compactionCommand, ec.Message)
		if isCompaction && rejectReason != "" {
			res := compactionResult{Compacted: false, Reason: rejectReason}
			art := a2a.NewArtifactEvent(ec, a2a.NewTextPart("Session context was not compacted: "+rejectReason))
			art.LastChunk = true
			if art.Artifact != nil {
				art.Artifact.SetMeta(ManualCompactionExtensionURI, compactionResultMetadata(res))
			}
			if !yield(art, nil) {
				return
			}
			status := a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCompleted, nil)
			status.Metadata = map[string]any{
				ManualCompactionExtensionURI: compactionResultMetadata(res),
			}
			_ = yield(status, nil)
			return
		}

		ctx, span := otel.Tracer("kagent.prime").Start(ctx, "invoke_agent prime",
			trace.WithAttributes(attribute.String("gen_ai.operation.name", "invoke_agent")))
		defer span.End()
		var input string
		if (p.lifecycle != nil || p.captureBytes > 0) && ec.Message.Role == a2a.MessageRoleUser {
			input = lifecycleText(ec.Message.Parts)
		}
		var pending *primePendingTurn
		if !isCompaction && p.lifecycle != nil && p.lifecycle.SuccessfulTurn != nil && input != "" {
			pending = &primePendingTurn{input: input, span: trace.SpanContextFromContext(ctx)}
			p.pendingTurns.Store(ec.TaskID, pending)
		}
		setTurnTrace(span, "input", "user", input, p.captureBytes)

		var turnInstructions string
		if !isCompaction {
			turnInstructions, _ = extractTurnInstructions(ec.Message.Metadata)
		}
		var priorOccupied int
		if isCompaction && p.occupancy != nil {
			if prev, ok := p.occupancy.get(ec.ContextID); ok {
				priorOccupied = prev.OccupiedTokens
			}
		}
		activeTurn, ok := p.beginLifecycle(ctx, ec, input, turnInstructions, isCompaction, func(phase string) bool {
			status := a2a.NewStatusUpdateEvent(ec, a2a.TaskStateWorking, nil)
			status.Metadata = map[string]any{TurnPhaseMetadataKey: phase}
			return yield(status, nil)
		})
		if !ok {
			return
		}
		if p.modelProxy != nil {
			defer func() {
				if turn := p.modelProxy.turn.Swap(nil); turn != nil {
					turn.closeModel()
				}
			}()
		}
		client, err := p.dial(ctx)
		if err != nil {
			if isCompaction {
				p.emitCompactionFailure(ec, err, yield)
				return
			}
			yield(nil, fmt.Errorf("dial prime-agent: %w", err))
			return
		}
		defer client.Destroy()
		active := newPrimeActiveTask()
		p.activeTasks.Store(ec.TaskID, active)
		var terminal bool
		defer func() {
			p.activeTasks.Delete(ec.TaskID)
			if primeID := active.finish(terminal); primeID != "" {
				if err := p.cancelPrime(context.WithoutCancel(ctx), primeID); err != nil && p.logger != nil {
					p.logger.Warn("cancel prime-agent task after incomplete stream", "task_id", primeID, "error", err)
				}
			}
		}()
		message := *ec.Message
		message.TaskID = ""
		message.ContextID = ec.ContextID
		ctx = a2aclient.AttachServiceParams(ctx, a2aclient.ServiceParams{
			"authorization": {"Bearer " + p.token},
		})
		var answer string
		var upstreamMeta map[string]any
		for event, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{Message: &message}) {
			if err != nil {
				if isCompaction {
					p.emitCompactionFailure(ec, err, yield)
					return
				}
				yield(nil, fmt.Errorf("prime-agent stream: %w", err))
				return
			}
			if primeID := primeTaskID(event); primeID != "" && active.setPrimeID(primeID) {
				go func(id a2a.TaskID) {
					if err := p.cancelPrime(context.WithoutCancel(ctx), id); err != nil && p.logger != nil {
						p.logger.Warn("cancel prime-agent task", "task_id", id, "error", err)
					}
				}(primeID)
			}
			if isTerminalEvent(event) {
				terminal = true
			}
			switch value := event.(type) {
			case *a2a.TaskArtifactUpdateEvent:
				if value.Artifact != nil {
					if value.LastChunk {
						answer = lifecycleText(value.Artifact.Parts)
					}
					if value.Artifact.Metadata != nil {
						if _, ok := value.Artifact.Metadata[ManualCompactionExtensionURI]; ok {
							upstreamMeta = value.Artifact.Metadata
						}
					}
					if !isCompaction {
						if occ, ok := p.recordTurnOccupancy(ec.ContextID, activeTurn); ok {
							value.Artifact.SetMeta(ContextOccupancyExtensionURI, contextOccupancyMetadata(occ))
						}
					}
				}
			case *a2a.TaskStatusUpdateEvent:
				if value.Metadata != nil {
					if _, ok := value.Metadata[ManualCompactionExtensionURI]; ok {
						upstreamMeta = value.Metadata
					}
				}
				if value.Status.State == a2a.TaskStateCompleted {
					if p.lifecycle != nil || p.captureBytes > 0 {
						setTurnTrace(span, "output", "assistant", answer, p.captureBytes)
						if p.modelProxy != nil {
							if turn := p.modelProxy.turn.Load(); turn != nil {
								turn.finishModel(answer, p.captureBytes)
							}
						}
						if pending != nil {
							pending.answer = answer
						}
					}
				}
				if value.Status.State.Terminal() {
					if isCompaction {
						inTok, outTok, _, modelName, _ := activeTurn.latestUsage()
						res := evaluatePrimeCompaction(value.Status.State, answer, upstreamMeta, priorOccupied, inTok, outTok, nil)
						if value.Metadata == nil {
							value.Metadata = map[string]any{}
						}
						value.Metadata[ManualCompactionExtensionURI] = compactionResultMetadata(res)
						if res.Compacted && p.occupancy != nil {
							occ := p.occupancy.reset(ec.ContextID, res.AfterTokens, modelName)
							value.Metadata[ContextOccupancyExtensionURI] = contextOccupancyMetadata(occ)
						}
					} else if occ, ok := p.recordTurnOccupancy(ec.ContextID, activeTurn); ok {
						if value.Metadata == nil {
							value.Metadata = map[string]any{}
						}
						value.Metadata[ContextOccupancyExtensionURI] = contextOccupancyMetadata(occ)
					}
				}
			}
			rewritten := rewrite(event, ec)
			if rewritten == nil {
				continue
			}
			if !yield(rewritten, nil) {
				return
			}
		}
	}
}

func (p *primeExecutor) recordTurnOccupancy(sessionID string, turn *modelTurn) (contextOccupancy, bool) {
	if p.occupancy == nil || turn == nil {
		return contextOccupancy{}, false
	}
	_, _, occupied, modelName, ok := turn.latestUsage()
	if !ok {
		return contextOccupancy{}, false
	}
	return p.occupancy.record(sessionID, occupied, modelName), true
}

func (p *primeExecutor) emitCompactionFailure(ec *a2asrv.ExecutorContext, err error, yield func(a2a.Event, error) bool) {
	res := compactionResult{Compacted: false, Reason: err.Error()}
	status := a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCompleted, nil)
	status.Metadata = map[string]any{
		ManualCompactionExtensionURI: compactionResultMetadata(res),
	}
	_ = yield(status, nil)
}

func (p *primeExecutor) Cancel(ctx context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if ec != nil {
			if raw, ok := p.activeTasks.Load(ec.TaskID); ok {
				active := raw.(*primeActiveTask)
				if primeID := active.requestCancel(ctx); primeID != "" {
					if err := p.cancelPrime(ctx, primeID); err != nil && p.logger != nil {
						p.logger.WarnContext(ctx, "cancel prime-agent task failed", "task_id", primeID, "error", err)
					}
				}
			}
		}
		yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCanceled, nil), nil)
	}
}

func (p *primeExecutor) cancelPrime(ctx context.Context, primeID a2a.TaskID) error {
	cancelCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := p.dial(cancelCtx)
	if err != nil {
		return fmt.Errorf("dial prime-agent: %w", err)
	}
	defer client.Destroy()
	cancelCtx = a2aclient.AttachServiceParams(cancelCtx, a2aclient.ServiceParams{
		"authorization": {"Bearer " + p.token},
	})
	_, err = client.CancelTask(cancelCtx, &a2a.CancelTaskRequest{ID: primeID})
	return err
}

func primeTaskID(event a2a.Event) a2a.TaskID {
	switch e := event.(type) {
	case *a2a.Task:
		return e.ID
	case *a2a.TaskStatusUpdateEvent:
		return e.TaskID
	case *a2a.TaskArtifactUpdateEvent:
		return e.TaskID
	case *a2a.Message:
		return e.TaskID
	default:
		return ""
	}
}

func isTerminalState(state a2a.TaskState) bool {
	switch state {
	case a2a.TaskStateCompleted, a2a.TaskStateFailed, a2a.TaskStateCanceled, a2a.TaskStateRejected:
		return true
	default:
		return false
	}
}

func isTerminalEvent(event a2a.Event) bool {
	switch e := event.(type) {
	case *a2a.Task:
		return isTerminalState(e.Status.State)
	case *a2a.TaskStatusUpdateEvent:
		return isTerminalState(e.Status.State)
	default:
		return false
	}
}

// Cleanup runs after the task store commits the terminal task state and before
// task settlement allows Actor suspension.
func (p *primeExecutor) Cleanup(ctx context.Context, ec *a2asrv.ExecutorContext, result a2a.SendMessageResult, cause error) {
	if ec == nil {
		return
	}
	raw, ok := p.pendingTurns.LoadAndDelete(ec.TaskID)
	if !ok || p.lifecycle == nil || p.lifecycle.SuccessfulTurn == nil || cause != nil {
		return
	}
	turn, _ := raw.(*primePendingTurn)
	task, ok := result.(*a2a.Task)
	if !ok || task == nil || task.Status.State != a2a.TaskStateCompleted || turn == nil || turn.input == "" || turn.answer == "" {
		return
	}
	callCtx := context.WithoutCancel(ctx)
	if turn.span.IsValid() {
		callCtx = trace.ContextWithSpanContext(callCtx, turn.span)
	}
	if _, err := p.lifecycle.SuccessfulTurn.Call(callCtx, map[string]any{
		"turn_id":     string(ec.TaskID),
		"input_text":  turn.input,
		"output_text": turn.answer,
	}); err != nil && p.logger != nil {
		p.logger.WarnContext(callCtx, "successful-turn lifecycle action failed")
	}
}

// rewrite replaces prime-agent's task identity with the one kagent owns.
func rewrite(event a2a.Event, ec *a2asrv.ExecutorContext) a2a.Event {
	switch e := event.(type) {
	case *a2a.TaskStatusUpdateEvent:
		e.TaskID, e.ContextID = ec.TaskID, ec.ContextID
		return e
	case *a2a.TaskArtifactUpdateEvent:
		e.TaskID, e.ContextID = ec.TaskID, ec.ContextID
		return e
	case *a2a.Message:
		e.TaskID, e.ContextID = ec.TaskID, ec.ContextID
		return e
	case *a2a.Task:
		// The submitted task already carried kagent's identity.
		return nil
	default:
		return event
	}
}

func main() {
	primePort := flag.String("prime-port", cmp.Or(os.Getenv("PRIME_PORT"), "7801"), "prime-agent A2A port")
	flag.Parse()
	primeURL := "http://127.0.0.1:" + *primePort

	// kagent passes its bootstrap descriptor through the environment. Outside
	// kagent the descriptor is absent, so skip materialization and use the
	// mounted config as is.
	if os.Getenv("KAGENT_BOOTSTRAP_JSON") != "" {
		if err := config.MaterializeFromBootstrap(context.Background(), "/config"); err != nil {
			fatal("materialize bootstrap", err)
		}
	}
	compiled, err := config.LoadAgentConfig("/config/config.json")
	if err != nil {
		fatal("load agent config", err)
	}
	runtime := config.ProcessConfig(compiled)
	logger, err := logging.New(os.Stderr, cmp.Or(runtime.LogLevel, "info"))
	if err != nil {
		fatal("create logger", err)
	}

	name := cmp.Or(runtime.Name, "prime-agent")
	runtimeTelemetry := processconfig.RuntimeTelemetry(runtime.GetTelemetry()).WithEnvironment(os.Environ())
	runtimeTelemetry.AgentName = name
	runtimeTelemetry.AgentNamespace = cmp.Or(runtime.Namespace, "default")
	providers, err := telemetry.Init(context.Background(), runtimeTelemetry)
	if err != nil {
		logger.Warn("initialize Prime telemetry", "error", err)
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := providers.Shutdown(shutdown); err != nil {
			logger.Warn("shutdown Prime telemetry", "error", err)
		}
	}()

	lifecycle, err := mcp.ParseLifecycleActions(context.Background(), os.Getenv("KAGENT_LIFECYCLE_MCP"))
	if err != nil {
		logger.Warn("invalid lifecycle MCP configuration", "error", err)
	}
	var modelProxy *modelContextProxy
	api, upstream, _ := providerTransport(compiled.GetAgent().GetModel())
	if upstream != "" && supportsModelContext(api) {
		modelProxy, err = startModelContextProxy(upstream, api, runtimeTelemetry.CaptureLimit())
		if err != nil {
			logger.Warn("disable Prime model context proxy", "error", err)
		}
	} else if runtimeTelemetry.CaptureContent || (lifecycle != nil && lifecycle.FirstPrompt != nil) {
		logger.Warn("Prime model context proxy is unavailable for the configured model API")
	}
	agentDir := cmp.Or(os.Getenv("PRIME_AGENT_CODING_AGENT_DIR"), "/data/prime/agent")
	primePlan, err := translate(compiled, agentDir, modelProxy)
	if err != nil {
		fatal("translate agent config", err)
	}
	if err := primePlan.applySettings(agentDir); err != nil {
		fatal("write prime-agent settings", err)
	}
	serveProxy()

	token := os.Getenv("PRIME_A2A_TOKEN")
	if token == "" {
		fatal("read local A2A credential", fmt.Errorf("PRIME_A2A_TOKEN is required"))
	}
	base := []string{
		"--mode", "a2a",
		"--a2a-host", "127.0.0.1",
		"--a2a-port", *primePort,
		"--a2a-clients", filepath.Join(filepath.Dir(agentDir), "a2a-clients.json"),
		"--offline",
	}
	if err := startPrime(primePlan.args(base), primePlan.env); err != nil {
		fatal("start prime-agent", err)
	}
	if err := waitPrime(primeURL); err != nil {
		fatal("prime-agent did not become ready", err)
	}

	controller, err := controllerclient.New(controllerclient.Config{APIURL: runtime.ControlPlaneUrl, AgentName: name})
	if err != nil {
		fatal("create controller client", err)
	}
	defer controller.Close()
	appConfig := app.AppConfig{
		ControllerClient: controller,
		MaxContentLength: runtime.MaxContentLength,
		AgentCard: a2a.AgentCard{
			Name:        cmp.Or(runtime.Name, "prime-agent"),
			Description: "prime-agent harness",
			Version:     "v1",
			Capabilities: a2a.AgentCapabilities{
				Streaming:  true,
				Extensions: primeGuildExtensions(modelProxy != nil),
			},
		},
		Port:      fmt.Sprint(cmp.Or(runtime.GetPort(), 80)),
		AppName:   name,
		Logger:    logger,
		Telemetry: runtimeTelemetry,
		Flush:     providers.ForceFlush,
		HandlerOpts: []a2asrv.RequestHandlerOption{
			a2asrv.WithCallInterceptors(guildExtensionActivationInterceptor()),
		},
	}
	executor := &primeExecutor{
		url:               primeURL,
		token:             token,
		tasks:             taskstore.New(controller, apia2a.RuntimeIdentityPath),
		lifecycle:         lifecycle,
		modelProxy:        modelProxy,
		logger:            logger,
		captureBytes:      runtimeTelemetry.CaptureLimit(),
		compactionCommand: strings.TrimSpace(os.Getenv("GUILD_COMPACTION_COMMAND")),
		occupancy:         newPrimeOccupancyTracker(configuredContextWindow(), primePlan.model),
	}
	application, err := app.New(appConfig, executor)
	if err != nil {
		fatal("create A2A application", err)
	}
	if err := application.Run(); err != nil {
		logger.Error("A2A application stopped", slog.Any("error", err))
		os.Exit(1)
	}
}

// startPrime launches prime-agent and streams its log to stderr.
func startPrime(args []string, extraEnv map[string]string) error {
	cmd := exec.Command("/usr/local/bin/prime-agent", args...)
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if name != "PRIME_A2A_TOKEN" && name != "KAGENT_BOOTSTRAP_JSON" && name != "KAGENT_LIFECYCLE_MCP" {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	for key, value := range extraEnv {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		err := cmd.Wait()
		slog.Error("prime-agent exited", "error", err)
		os.Exit(1)
	}()
	return nil
}

// waitPrime blocks until prime-agent answers its agent card.
func waitPrime(url string) error {
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get(url + "/.well-known/agent-card.json")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("timeout waiting for %s", url)
}

func fatal(what string, err error) {
	slog.Error(what, "error", err)
	os.Exit(1)
}
