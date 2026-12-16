package restateexec

import (
	"net/http"
	"time"

	"github.com/restatedev/sdk-go"
	restateserver "github.com/restatedev/sdk-go/server"
	"guild.dev/server/pkg/agentloop"
)

func NewRestateServer(deps Deps, cfg Config) *restateserver.Restate {
	cfg = cfg.defaults()
	if deps.Stops == nil {
		deps.Stops = NewStopRegistry()
	}
	workflows := []restate.ServiceDefinitionOption{
		restate.WithWorkflowRetention(time.Hour), restate.WithJournalRetention(time.Hour), restate.WithInactivityTimeout(10 * time.Minute),
	}
	objects := []restate.ServiceDefinitionOption{restate.WithIdempotencyRetention(time.Hour), restate.WithJournalRetention(time.Hour)}
	return restateserver.NewRestate().
		Bind(restate.Reflect(&ChatSession{deps, cfg}, objects...)).
		Bind(restate.Reflect(&TurnWorkflow{deps, cfg}, workflows...)).
		Bind(restate.Reflect(&CompactWorkflow{deps}, workflows...)).
		Bind(restate.Reflect(&RoutineScheduler{deps}, objects...)).
		Bind(restate.Reflect(&RetentionService{deps}, restate.WithJournalRetention(time.Hour))).
		Bind(restate.Reflect(&RoutineRunWorkflow{deps, cfg}, workflows...))
}

func InternalHandler(stops *StopRegistry, key string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.Handle("/internal/turn-stop", stops.Handler(key))
	return mux
}

const retentionService = "RetentionService"

type RetentionRequest struct {
	PostTurnInput
	Event agentloop.HookEvent
}

type RetentionService struct {
	deps Deps
}

func (s *RetentionService) Deliver(ctx restate.Context, req RetentionRequest) error {
	return restate.RunVoid(ctx, func(rc restate.RunContext) error {
		hooks, err := s.deps.loadHooks(rc, req.Turn)
		if err != nil {
			return err
		}
		hook := hookInput(TurnInput{SubmitRequest: req.Turn})
		hook.Status, hook.FinalText, hook.ErrorMessage = req.Result.Status, req.Result.Text, req.Result.Error
		return s.deps.Hooks.RunRetainHooksSync(rc, &hooks, req.Event, hook)
	}, restate.WithName("deliver-retention-hook"), restate.WithMaxRetryAttempts(5),
		restate.WithInitialRetryInterval(2*time.Second), restate.WithMaxRetryInterval(time.Minute))
}
