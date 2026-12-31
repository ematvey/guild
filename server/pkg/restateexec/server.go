package restateexec

import (
	"net/http"
	"time"

	"github.com/restatedev/sdk-go"
	restateserver "github.com/restatedev/sdk-go/server"
)

func NewRestateServer(deps Deps, cfg Config) *restateserver.Restate {
	cfg = cfg.defaults()
	if deps.Stops == nil {
		deps.Stops = NewStopRegistry()
	}
	workflows := []restate.ServiceDefinitionOption{
		restate.WithWorkflowRetention(time.Hour), restate.WithJournalRetention(time.Hour), restate.WithInactivityTimeout(10 * time.Minute),
	}
	spaceWorkflows := []restate.ServiceDefinitionOption{
		restate.WithWorkflowRetention(time.Hour), restate.WithJournalRetention(time.Hour), restate.WithInactivityTimeout(15 * time.Minute),
	}
	objects := []restate.ServiceDefinitionOption{restate.WithIdempotencyRetention(time.Hour), restate.WithJournalRetention(time.Hour)}
	return restateserver.NewRestate().
		Bind(restate.Reflect(&ChatSession{deps, cfg}, objects...)).
		Bind(restate.Reflect(&ChatEventSink{deps}, objects...)).
		Bind(restate.Reflect(&TurnWorkflow{deps, cfg}, workflows...)).
		Bind(restate.Reflect(&CompactWorkflow{deps}, workflows...)).
		Bind(restate.Reflect(&APECCompactionWorkflow{deps}, workflows...)).
		Bind(restate.Reflect(&RoutineScheduler{deps}, objects...)).
		Bind(restate.Reflect(&RoutineRunWorkflow{deps, cfg}, workflows...)).
		Bind(restate.Reflect(&SpaceIngestWorkflow{deps, cfg}, spaceWorkflows...)).
		Bind(restate.Reflect(&SpaceReindexWorkflow{deps, cfg}, spaceWorkflows...))
}

func InternalHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}
