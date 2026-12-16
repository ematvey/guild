package restateexec

import (
	"slices"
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
	state.Next = time.Time{}
	if state.Routine.Enabled && !state.Routine.Paused {
		next, err := routines.NextFireTime(state.Routine.Schedule, state.Routine.Timezone, after)
		if err != nil {
			return restate.ToTerminalError(err)
		}
		state.Next = next
		restate.ObjectSend(ctx, schedulerService, state.Routine.ID, "Tick").Send(RoutineTick{state.Generation, next}, restate.WithDelay(max(0, next.Sub(now))))
	}
	if s.deps.Routines == nil {
		return badRequest("routine store unavailable", 503)
	}
	if err := runWrite(ctx, "persist-routine-next-run", func(rc restate.RunContext) error {
		return s.deps.Routines.UpdateSchedule(rc, state.Routine.ID, state.Next, state.Routine.Paused)
	}); err != nil {
		return err
	}
	restate.Set(ctx, "routine", state)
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
	restate.WorkflowSend(ctx, routineService, id, "Run").Send(RoutineInput{state.Routine.ID, id, true, tick.ScheduledFor})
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
	now, err := routineNow(ctx)
	if err != nil {
		return "", err
	}
	restate.WorkflowSend(ctx, routineService, id, "Run").Send(RoutineInput{restate.Key(ctx), id, false, now})
	return id, nil
}

func (s *RoutineScheduler) RecordOutcome(ctx restate.ObjectContext, out RoutineOutcome) error {
	if !out.Input.Scheduled {
		return nil
	}
	state, getErr := restate.Get[routineState](ctx, "routine")
	if getErr != nil {
		return getErr
	}
	if state.Generation == "" || slices.Contains(state.Outcomes, out.Input.OccurrenceID) {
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
	if state.Routine.ConsecutiveFailures >= 3 && !state.Routine.Paused {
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
	deliveryChatID, err := restate.Run(ctx, func(rc restate.RunContext) (string, error) {
		return w.deps.Routines.FinishRoutine(rc, in, result)
	}, restate.WithName("settle-routine-occurrence"), restate.WithMaxRetryAttempts(3))
	if err != nil {
		return result, err
	}
	if deliveryChatID == "" {
		deliveryChatID = input.DeliveryChatID
	}
	if deliveryChatID != "" {
		if _, invErr := restate.Object[restate.Void](ctx, chatService, deliveryChatID, "InvalidateHistory").Request(restate.Void{}); invErr != nil {
			restate.ObjectSend(ctx, chatService, deliveryChatID, "InvalidateHistory").Send(restate.Void{})
		}
	}
	restate.ObjectSend(ctx, schedulerService, in.RoutineID, "RecordOutcome").Send(RoutineOutcome{in, result})
	if w.deps.Push != nil {
		_ = restate.RunVoid(ctx, func(rc restate.RunContext) error {
			if deliveryChatID != "" {
				input.ChatID = deliveryChatID
			}
			w.deps.Push.OnTurnEnded(rc, input, result)
			return nil
		}, restate.WithName("push-routine-outcome"), restate.WithMaxRetryAttempts(1))
	}
	return result, nil
}
