package restateexec

import (
	"slices"
	"strings"
	"time"

	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/routines"
	"guild.dev/server/pkg/threads"
)

const schedulerService = "RoutineScheduler"
const routineService = "RoutineRunWorkflow"

type RoutineInput struct {
	RoutineID    string    `json:"routine_id"`
	OccurrenceID string    `json:"occurrence_id"`
	Scheduled    bool      `json:"scheduled"`
	ScheduledFor time.Time `json:"scheduled_for"`
	Generation   string    `json:"generation,omitempty"`
}

type RoutineTick struct {
	Generation   string    `json:"generation"`
	ScheduledFor time.Time `json:"scheduled_for"`
}
type RoutineOutcome struct {
	Input  RoutineInput `json:"input"`
	Result TurnResult   `json:"result"`
}
type routineState struct {
	Routine    routines.Routine `json:"routine"`
	Generation string           `json:"generation"`
	Next       time.Time        `json:"next"`
	Outcomes   []string         `json:"outcomes"`
}
type RoutineScheduleState struct {
	Generation string    `json:"generation"`
	Next       time.Time `json:"next_run_at"`
	Paused     bool      `json:"paused"`
}
type RoutineScheduler struct{ deps Deps }
type RoutineRunWorkflow struct {
	deps Deps
	cfg  Config
}

func routineNow(ctx restate.Context) (time.Time, error) {
	return restate.Run(ctx, func(restate.RunContext) (time.Time, error) { return time.Now().UTC(), nil },
		restate.WithName("schedule-clock"), restate.WithMaxRetryAttempts(1))
}

func (s *RoutineScheduler) GetSchedule(ctx restate.ObjectSharedContext) (RoutineScheduleState, error) {
	state, err := restate.Get[routineState](ctx, "routine")
	return RoutineScheduleState{Generation: state.Generation, Next: state.Next, Paused: state.Routine.Paused}, err
}

func (s *RoutineScheduler) BootstrapSchedule(ctx restate.ObjectContext, cfg routines.Routine) error {
	cfg.ID = restate.Key(ctx)
	state, getErr := restate.Get[routineState](ctx, "routine")
	if getErr != nil {
		return getErr
	}
	if state.Generation != "" {
		return nil
	}
	state.Routine, state.Generation = cfg, restate.UUID(ctx).String()
	now, err := routineNow(ctx)
	if err != nil {
		return err
	}
	if cfg.Enabled && !cfg.Paused && cfg.NextRunAt != nil {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(*cfg.NextRunAt)); parseErr == nil && !parsed.IsZero() {
			return s.scheduleAt(ctx, state, parsed.UTC(), now)
		}
	}
	return s.schedule(ctx, state, now, now)
}

func (s *RoutineScheduler) SyncSchedule(ctx restate.ObjectContext, cfg routines.Routine) error {
	cfg.ID = restate.Key(ctx)
	state, getErr := restate.Get[routineState](ctx, "routine")
	if getErr != nil {
		return getErr
	}
	state.Routine, state.Generation = cfg, restate.UUID(ctx).String()
	now, err := routineNow(ctx)
	if err != nil {
		return err
	}
	return s.schedule(ctx, state, now, now)
}

func (s *RoutineScheduler) schedule(ctx restate.ObjectContext, state routineState, after, now time.Time) error {
	var next time.Time
	if state.Routine.Enabled && !state.Routine.Paused {
		var err error
		next, err = routines.NextFireTime(state.Routine.Schedule, state.Routine.Timezone, after)
		if err != nil {
			return restate.ToTerminalError(err)
		}
	}
	return s.scheduleAt(ctx, state, next, now)
}

func (s *RoutineScheduler) scheduleAt(ctx restate.ObjectContext, state routineState, next, now time.Time) error {
	if s.deps.Routines == nil {
		return badRequest("routine store unavailable", 503)
	}
	state.Next = next
	if err := runDurableWrite(ctx, "persist-routine-next-run", func(rc restate.RunContext) error {
		return pgTerminal(s.deps.Routines.UpdateSchedule(rc, state.Routine.ID, state.Next, !state.Routine.Enabled || state.Routine.Paused))
	}); err != nil {
		return err
	}
	restate.Set(ctx, "routine", state)
	if state.Routine.Enabled && !state.Routine.Paused && !state.Next.IsZero() {
		restate.ObjectSend(ctx, schedulerService, state.Routine.ID, "Tick").Send(RoutineTick{state.Generation, state.Next}, restate.WithDelay(max(0, state.Next.Sub(now))))
	}
	return nil
}

func (s *RoutineScheduler) Tick(ctx restate.ObjectContext, tick RoutineTick) error {
	state, getErr := restate.Get[routineState](ctx, "routine")
	if getErr != nil {
		return getErr
	}
	if state.Generation != tick.Generation || !state.Routine.Enabled || state.Routine.Paused || !state.Next.Equal(tick.ScheduledFor) {
		return nil
	}
	now, err := routineNow(ctx)
	if err != nil {
		return err
	}
	if err := s.schedule(ctx, state, maxTime(now, tick.ScheduledFor), now); err != nil {
		return err
	}
	id := threads.RuntimeEventID(routines.ScheduledOccurrenceKey(state.Routine.ID, tick.ScheduledFor))
	restate.WorkflowSend(ctx, routineService, id, "Run").Send(RoutineInput{
		RoutineID:    state.Routine.ID,
		OccurrenceID: id,
		Scheduled:    true,
		ScheduledFor: tick.ScheduledFor,
		Generation:   state.Generation,
	})
	return nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (s *RoutineScheduler) RunNow(ctx restate.ObjectContext, id string) (string, error) {
	if id == "" {
		id = restate.UUID(ctx).String()
	}
	state, getErr := restate.Get[routineState](ctx, "routine")
	if getErr != nil {
		return "", getErr
	}
	now, err := routineNow(ctx)
	if err != nil {
		return "", err
	}
	restate.WorkflowSend(ctx, routineService, id, "Run").Send(RoutineInput{
		RoutineID:    restate.Key(ctx),
		OccurrenceID: id,
		Scheduled:    false,
		ScheduledFor: now,
		Generation:   state.Generation,
	})
	return id, nil
}

func (s *RoutineScheduler) RecordOutcome(ctx restate.ObjectContext, out RoutineOutcome) error {
	state, getErr := restate.Get[routineState](ctx, "routine")
	if getErr != nil {
		return getErr
	}
	if state.Generation == "" || slices.Contains(state.Outcomes, out.Input.OccurrenceID) {
		return nil
	}
	if !out.Input.Scheduled && out.Result.Status != "completed" {
		return nil
	}
	if reader, ok := s.deps.Routines.(RoutineStateReader); ok {
		current, err := restate.Run(ctx, func(rc restate.RunContext) (*routines.Routine, error) {
			r, err := reader.GetRoutine(rc, state.Routine.ID)
			return r, pgTerminal(err)
		}, restate.WithName("read-routine-state"), restate.WithMaxRetryAttempts(3))
		if err != nil {
			return err
		}
		if current == nil {
			return nil
		}
		state.Outcomes = append(state.Outcomes, out.Input.OccurrenceID)
		if len(state.Outcomes) > 64 {
			state.Outcomes = slices.Clone(state.Outcomes[len(state.Outcomes)-64:])
		}
		state.Routine.ConsecutiveFailures = current.ConsecutiveFailures
		if current.ConsecutiveFailures >= routines.AutoPauseFailureThreshold && (!state.Routine.Paused || current.Enabled) {
			state.Routine.Paused = true
			state.Routine.Enabled = false
			state.Generation = restate.UUID(ctx).String()
			now, err := routineNow(ctx)
			if err != nil {
				return err
			}
			return s.schedule(ctx, state, now, now)
		}
		restate.Set(ctx, "routine", state)
		return nil
	}
	if out.Input.Generation != state.Generation {
		return nil
	}
	state.Outcomes = append(state.Outcomes, out.Input.OccurrenceID)
	if len(state.Outcomes) > 64 {
		state.Outcomes = slices.Clone(state.Outcomes[len(state.Outcomes)-64:])
	}
	if out.Result.Status == "completed" {
		state.Routine.ConsecutiveFailures = 0
	} else {
		state.Routine.ConsecutiveFailures++
	}
	if state.Routine.ConsecutiveFailures >= routines.AutoPauseFailureThreshold && !state.Routine.Paused {
		state.Routine.Paused = true
		state.Generation = restate.UUID(ctx).String()
		now, err := routineNow(ctx)
		if err != nil {
			return err
		}
		return s.schedule(ctx, state, now, now)
	}
	restate.Set(ctx, "routine", state)
	return nil
}

func (s *RoutineScheduler) Delete(ctx restate.ObjectContext) error { restate.ClearAll(ctx); return nil }

func (w *RoutineRunWorkflow) Run(ctx restate.WorkflowContext, in RoutineInput) (TurnResult, error) {
	if w.deps.Routines == nil {
		return TurnResult{}, badRequest("routine store unavailable", 503)
	}
	in.OccurrenceID = restate.Key(ctx)
	turnID := restate.UUID(ctx).String()
	input, err := restate.Run(ctx, func(rc restate.RunContext) (SubmitRequest, error) {
		req, err := w.deps.Routines.BeginRoutine(rc, in, turnID)
		return req, terminal(err)
	}, restate.WithName("create-routine-run-thread"), restate.WithMaxRetryAttempts(3))
	result := TurnResult{TurnID: turnID, Status: "failed"}
	if err == nil {
		cmd, submitErr := restate.Object[threads.TurnCommand](ctx, chatService, input.ChatID, "Submit").Request(input)
		if submitErr != nil {
			result.Error = submitErr.Error()
		} else if cmd.InvocationID != nil {
			turn := restate.AttachInvocation[TurnResult](ctx, *cmd.InvocationID)
			timeout := restate.After(ctx, w.cfg.RoutineTimeout)
			winner, waitErr := restate.WaitFirst(ctx, turn, timeout)
			switch {
			case waitErr != nil:
				result.Error = waitErr.Error()
			case winner == timeout:
				restate.ObjectSend(ctx, chatService, input.ChatID, "RequestStop").Send(input.MessageID)
				result.Error = "routine execution timed out"
			default:
				value, turnErr := turn.Response()
				if turnErr != nil {
					result.Error = turnErr.Error()
				} else {
					result = value
				}
			}
		} else {
			result.Error = "routine turn invocation is unavailable"
		}
	} else {
		result.Error = err.Error()
	}
	deliveredChat, err := restate.Run(ctx, func(rc restate.RunContext) (string, error) {
		chat, err := w.deps.Routines.FinishRoutine(rc, in, result)
		return chat, pgTerminal(err)
	}, restate.WithName("settle-routine-occurrence"),
		restate.WithInitialRetryInterval(200*time.Millisecond),
		restate.WithMaxRetryInterval(10*time.Second))
	if err != nil {
		return result, err
	}
	if deliveredChat != "" {
		if _, invErr := restate.Object[restate.Void](ctx, chatService, deliveredChat, "InvalidateHistory").Request(restate.Void{}); invErr != nil {
			restate.ObjectSend(ctx, chatService, deliveredChat, "InvalidateHistory").Send(restate.Void{})
		}
	}
	restate.ObjectSend(ctx, schedulerService, in.RoutineID, "RecordOutcome").Send(RoutineOutcome{in, result})
	if w.deps.Push != nil && deliveredChat != "" {
		_ = restate.RunVoid(ctx, func(rc restate.RunContext) error {
			pushIn := input
			pushIn.ChatID = deliveredChat
			w.deps.Push.OnTurnEnded(rc, pushIn, result)
			return nil
		}, restate.WithName("push-routine-outcome"), restate.WithMaxRetryAttempts(1))
	}
	return result, nil
}
