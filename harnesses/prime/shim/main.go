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
	"github.com/kagent-dev/kagent/go/pkg/logging"
)

// primeExecutor forwards each kagent turn to prime-agent and rewrites the
// returned task identity to the one kagent allocated.
type primeExecutor struct {
	url   string
	token string
	turn  sync.Mutex
}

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
		client, err := p.dial(ctx)
		if err != nil {
			yield(nil, fmt.Errorf("dial prime-agent: %w", err))
			return
		}
		defer client.Destroy()
		message := *ec.Message
		message.TaskID = ""
		message.ContextID = ec.ContextID
		ctx = a2aclient.AttachServiceParams(ctx, a2aclient.ServiceParams{
			"authorization": {"Bearer " + p.token},
		})
		for event, err := range client.SendStreamingMessage(ctx, &a2a.SendMessageRequest{Message: &message}) {
			if err != nil {
				yield(nil, fmt.Errorf("prime-agent stream: %w", err))
				return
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

func (p *primeExecutor) Cancel(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(func(a2a.Event, error) bool) {}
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

	agentDir := cmp.Or(os.Getenv("PRIME_AGENT_CODING_AGENT_DIR"), "/data/prime/agent")
	primePlan, err := translate(compiled, agentDir)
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

	appConfig := app.AppConfig{
		ControlPlaneURL:  runtime.ControlPlaneUrl,
		MaxContentLength: runtime.MaxContentLength,
		AgentCard: a2a.AgentCard{
			Name:         cmp.Or(runtime.Name, "prime-agent"),
			Description:  "prime-agent harness",
			Version:      "v1",
			Capabilities: a2a.AgentCapabilities{Streaming: true},
		},
		Port:    fmt.Sprint(cmp.Or(runtime.GetPort(), 80)),
		AppName: cmp.Or(runtime.Name, "prime-agent"),
		Logger:  logger,
	}
	executor := &primeExecutor{url: primeURL, token: token}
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
		if name != "PRIME_A2A_TOKEN" && name != "KAGENT_BOOTSTRAP_JSON" {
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
