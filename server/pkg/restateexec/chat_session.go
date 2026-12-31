package restateexec

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/threads"
)

const chatService = "ChatSession"
const turnService = "TurnWorkflow"
const compactService = "CompactWorkflow"
const chatStateKey = "chat"

type ChatSession struct {
	deps Deps
	cfg  Config
}

func runWrite(ctx restate.Context, name string, fn func(restate.RunContext) error) error {
	return restate.RunVoid(ctx, fn, restate.WithName(name), restate.WithMaxRetryAttempts(3))
}

func runDurableWrite(ctx restate.Context, name string, fn func(restate.RunContext) error) error {
	return restate.RunVoid(ctx, fn,
		restate.WithName(name),
		restate.WithInitialRetryInterval(200*time.Millisecond),
		restate.WithMaxRetryInterval(10*time.Second),
	)
}

func badRequest(message string, code restate.Code) error {
	return restate.ToTerminalError(fmt.Errorf("%s", message), restate.WithErrorCode(code))
}

func (s *ChatSession) GetState(ctx restate.ObjectSharedContext) (ChatState, error) {
	return restate.Get[ChatState](ctx, chatStateKey)
}

func (s *ChatSession) hydrate(ctx restate.ObjectContext, state *ChatState) error {
	if state.Hydrated {
		return nil
	}
	id := restate.Key(ctx)
	snapshot, err := restate.Run(ctx, func(rc restate.RunContext) (ColdState, error) {
		if store, ok := s.deps.Store.(ColdStore); ok {
			return store.ColdState(rc, id)
		}
		messages, err := s.deps.Store.Hydrate(rc, id)
		return ColdState{Messages: messages}, err
	}, restate.WithName("hydrate-thread-history"), restate.WithMaxRetryAttempts(3))
	if err != nil {
		return err
	}
	state.Hydrated, state.Messages = true, snapshot.Messages
	state.Occupancy, state.Sandbox, state.TurnNumber = snapshot.Occupancy, snapshot.Sandbox, snapshot.TurnNumber
	state.APECActiveChunks, state.APECReadyChunks, state.APECArchivedCount = snapshot.APECActiveChunks, snapshot.APECReadyChunks, snapshot.APECArchivedCount
	state.APECEvictedMsgs = snapshot.APECEvictedMsgs
	if snapshot.APECBaseChunkIndex > 0 {
		state.APECBaseChunkIndex = snapshot.APECBaseChunkIndex
	}
	if snapshot.APECNextChunkIndex > state.APECNextChunkIndex {
		state.APECNextChunkIndex = snapshot.APECNextChunkIndex
	}
	return nil
}

func remember(state *ChatState, id string) {
	state.Seen = append(state.Seen, id)
	if len(state.Seen) > 64 {
		state.Seen = slices.Clone(state.Seen[len(state.Seen)-64:])
	}
}

type directStartResult struct {
	Command threads.TurnCommand `json:"command"`
	Started bool                `json:"started"`
}

func (s *ChatSession) Submit(ctx restate.ObjectContext, input SubmitRequest) (threads.TurnCommand, error) {
	var empty threads.TurnCommand
	if input.MessageID == "" {
		return empty, badRequest("message ID is required", 400)
	}
	input.ChatID = restate.Key(ctx)
	state, err := s.GetState(ctx)
	if err != nil {
		return empty, err
	}
	if input.Kind == "" {
		input.Kind = "user_message"
	}
	// Fast atomic path for an idle chat: hydrate history BEFORE admitting/starting
	// so cold hydration does not double-count the new user_message, then admit +
	// mark running + emit user_message in one PG transaction without flashing a
	// transient "pending" queue notification to the client.
	if state.ActiveTurnID == "" && !slices.Contains(state.Seen, input.MessageID) {
		if starter, ok := s.deps.Store.(DirectStarter); ok {
			if err := s.hydrate(ctx, &state); err != nil {
				return empty, err
			}
			res, runErr := restate.Run(ctx, func(rc restate.RunContext) (directStartResult, error) {
				cmd, started, err := starter.AdmitAndStart(rc, input, "runtime:"+input.MessageID)
				return directStartResult{Command: cmd, Started: started}, err
			}, restate.WithName("admit-and-start-turn"), restate.WithMaxRetryAttempts(3))
			if runErr != nil {
				return empty, runErr
			}
			if !res.Started {
				return res.Command, nil
			}
			remember(&state, input.MessageID)
			s.launchWorkflow(ctx, &state, input, false)
			res.Command.Status, res.Command.InvocationID = "running", &state.ActiveInvocationID
			return res.Command, nil
		}
	}
	cmd, runErr := restate.Run(ctx, func(rc restate.RunContext) (threads.TurnCommand, error) {
		return s.deps.Store.Admit(rc, input)
	}, restate.WithName("admit-turn-command"), restate.WithMaxRetryAttempts(3))
	if runErr != nil {
		return empty, runErr
	}
	if slices.Contains(state.Seen, input.MessageID) ||
		state.ActiveTurnID == input.MessageID ||
		slices.ContainsFunc(state.Queue, func(q SubmitRequest) bool { return q.MessageID == input.MessageID }) ||
		cmd.Status != "pending" {
		return cmd, nil
	}
	if err := s.hydrate(ctx, &state); err != nil {
		return empty, err
	}
	remember(&state, input.MessageID)
	if state.ActiveTurnID == "" {
		if err := s.dispatch(ctx, &state, input, false); err != nil {
			return empty, err
		}
		cmd.Status, cmd.InvocationID = "running", &state.ActiveInvocationID
	} else if input.Mode == "stop_and_send" {
		state.Queue = append([]SubmitRequest{input}, state.Queue...)
		if err := s.stop(ctx, &state, state.ActiveTurnID); err != nil {
			return empty, err
		}
	} else {
		state.Queue = append(state.Queue, input)
	}
	restate.Set(ctx, chatStateKey, state)
	return cmd, nil
}

func (s *ChatSession) dispatch(ctx restate.ObjectContext, state *ChatState, input SubmitRequest, compact bool) error {
	if err := runDurableWrite(ctx, "mark-turn-running", func(rc restate.RunContext) error {
		return pgTerminal(s.deps.Store.SetRunning(rc, input, "runtime:"+input.MessageID))
	}); err != nil {
		return err
	}
	s.launchWorkflow(ctx, state, input, compact)
	return nil
}

func (s *ChatSession) launchWorkflow(ctx restate.ObjectContext, state *ChatState, input SubmitRequest, compact bool) {
	workflow := turnService
	if compact {
		workflow = compactService
	}
	state.ActivitySeq = restate.UUID(ctx).String()
	state.ActiveTurnID, state.Active, state.Compacting = input.MessageID, input, compact
	state.TurnNumber++
	req := TurnInput{Number: state.TurnNumber, SubmitRequest: input, Messages: state.Messages, Occupancy: state.Occupancy, Sandbox: state.Sandbox}
	restate.Set(ctx, chatStateKey, *state)
	invocation := restate.WorkflowSend(ctx, workflow, input.MessageID, "Run").Send(req)
	state.ActiveInvocationID = invocation.GetInvocationId()
	restate.Set(ctx, chatStateKey, *state)
	if !compact && input.TimeoutSeconds > 0 {
		restate.ObjectSend(ctx, chatService, input.ChatID, "TimeoutTurn").Send(input.MessageID,
			restate.WithDelay(time.Duration(input.TimeoutSeconds)*time.Second))
	}
}

func (s *ChatSession) WithdrawQueued(ctx restate.ObjectContext, id string) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	chat := restate.Key(ctx)
	if err := runWrite(ctx, "withdraw-queued-turn", func(rc restate.RunContext) error {
		return pgTerminal(s.deps.Store.Withdraw(rc, chat, id))
	}); err != nil {
		return err
	}
	state.Queue = slices.DeleteFunc(state.Queue, func(q SubmitRequest) bool { return q.MessageID == id })
	restate.Set(ctx, chatStateKey, state)
	return nil
}

func (s *ChatSession) EnqueueSteer(ctx restate.ObjectContext, steer SteerInput) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(state.Seen, steer.ID) {
		return nil
	}
	if steer.ID == "" {
		return badRequest("steer ID is required", 400)
	}
	if state.ActiveTurnID == "" || state.Compacting || state.StoppingTurnID != "" || (steer.TurnID != "" && steer.TurnID != state.ActiveTurnID) {
		return badRequest("turn is unavailable for steering", 409)
	}
	remember(&state, steer.ID)
	state.Steers = append(state.Steers, steer)
	restate.Set(ctx, chatStateKey, state)
	return nil
}

func (s *ChatSession) DrainSteers(ctx restate.ObjectContext, turnID string) (DrainResult, error) {
	state, err := s.GetState(ctx)
	if err != nil {
		return DrainResult{}, err
	}
	if state.ActiveTurnID != turnID || state.StoppingTurnID == turnID {
		return DrainResult{StopRequested: true}, nil
	}
	steers := state.Steers
	state.Steers = nil
	restate.Set(ctx, chatStateKey, state)
	return DrainResult{Steers: steers}, nil
}

func (s *ChatSession) CancelRun(ctx restate.ObjectContext, target string) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if target == "" {
		if len(state.Queue) > 0 {
			chat := restate.Key(ctx)
			for _, queued := range state.Queue {
				msgID := queued.MessageID
				if err := runWrite(ctx, "withdraw-queued-turn", func(rc restate.RunContext) error {
					return pgTerminal(s.deps.Store.Withdraw(rc, chat, msgID))
				}); err != nil {
					return err
				}
			}
			state.Queue = nil
		}
		if state.ActiveTurnID != "" {
			if err := s.stop(ctx, &state, state.ActiveTurnID); err != nil {
				return err
			}
		}
		restate.Set(ctx, chatStateKey, state)
		return nil
	}
	if state.ActiveTurnID == target {
		if err := s.stop(ctx, &state, target); err != nil {
			return err
		}
		restate.Set(ctx, chatStateKey, state)
		return nil
	}
	for _, queued := range state.Queue {
		if queued.MessageID == target {
			return s.WithdrawQueued(ctx, target)
		}
	}
	return nil
}

type stopRequest struct {
	TurnID string `json:"turn_id"`
	Reason string `json:"reason"`
}

// UnmarshalJSON also accepts the Turn ID sent by existing RequestStop callers.
func (request *stopRequest) UnmarshalJSON(raw []byte) error {
	if len(raw) > 0 && raw[0] == '"' {
		return json.Unmarshal(raw, &request.TurnID)
	}
	type fields stopRequest
	return json.Unmarshal(raw, (*fields)(request))
}

func (s *ChatSession) RequestStop(ctx restate.ObjectContext, request stopRequest) error {
	target := request.TurnID
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if target == "" {
		target = state.ActiveTurnID
	}
	if target != "" && target == state.ActiveTurnID && state.StoppingTurnID == "" {
		state.StopReason = request.Reason
	}
	if err := s.stop(ctx, &state, target); err != nil {
		return err
	}
	restate.Set(ctx, chatStateKey, state)
	return nil
}

func (s *ChatSession) StopAndSend(ctx restate.ObjectContext, id string) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	for i, queued := range state.Queue {
		if queued.MessageID == id {
			if store, ok := s.deps.Store.(QueueStore); ok {
				chat := restate.Key(ctx)
				if err := runWrite(ctx, "prioritize-queued-turn", func(rc restate.RunContext) error { return store.Prioritize(rc, chat, id) }); err != nil {
					return err
				}
			}
			state.Queue = append([]SubmitRequest{queued}, slices.Delete(state.Queue, i, i+1)...)
			if err := s.stop(ctx, &state, state.ActiveTurnID); err != nil {
				return err
			}
			restate.Set(ctx, chatStateKey, state)
			return nil
		}
	}
	return nil
}

func (s *ChatSession) stop(ctx restate.ObjectContext, state *ChatState, target string) error {
	if target == "" || target != state.ActiveTurnID || state.StoppingTurnID == target {
		return nil
	}
	state.StoppingTurnID = target
	chat := restate.Key(ctx)
	if err := runWrite(ctx, "request-durable-stop", func(rc restate.RunContext) error {
		return s.deps.Store.SetStopping(rc, chat, target)
	}); err != nil {
		return err
	}
	if !state.Compacting {
		restate.WorkflowSend(ctx, turnService, target, "SignalStop").Send(restate.Void{})
	}
	restate.ObjectSend(ctx, chatService, chat, "ForceCancelTurn").Send(target, restate.WithDelay(s.cfg.StopGrace))
	return s.abortLiveTurn(ctx, target)
}

func (s *ChatSession) abortLiveTurn(ctx restate.ObjectContext, target string) error {
	return restate.RunVoid(ctx, func(rc restate.RunContext) error {
		if s.deps.Stops != nil {
			_ = s.deps.Stops.Stop(rc, target)
		}
		if s.deps.StopPublisher != nil {
			_ = s.deps.StopPublisher.Stop(rc, target)
		}
		return nil
	}, restate.WithName("abort-live-turn"), restate.WithMaxRetryAttempts(1))
}

func (s *ChatSession) ForceCancelTurn(ctx restate.ObjectContext, target string) error {
	state, err := s.GetState(ctx)
	if err != nil || state.ActiveTurnID != target {
		return err
	}
	s.cancelInvocation(ctx, state)
	restate.ObjectSend(ctx, chatService, restate.Key(ctx), "FinalizeCancelledTurn").Send(target, restate.WithDelay(s.cfg.StopGrace))
	return nil
}

func (s *ChatSession) cancelInvocation(ctx restate.ObjectContext, state ChatState) {
	for _, child := range state.Children {
		restate.ObjectSend(ctx, chatService, child.ChatID, "RequestStop").Send(child.MessageID)
	}
	if state.ActiveInvocationID != "" {
		restate.CancelInvocation(ctx, state.ActiveInvocationID)
	}
}

func (s *ChatSession) TimeoutTurn(ctx restate.ObjectContext, target string) error {
	state, err := s.GetState(ctx)
	if err != nil || state.ActiveTurnID != target {
		return err
	}
	if state.StoppingTurnID == target {
		return nil
	}
	_ = s.abortLiveTurn(ctx, target)
	s.cancelInvocation(ctx, state)
	return s.finalizeInterrupted(ctx, &state, target, "timed_out", "subagent execution timed out")
}

func (s *ChatSession) FinalizeCancelledTurn(ctx restate.ObjectContext, target string) error {
	state, err := s.GetState(ctx)
	if err != nil || state.ActiveTurnID != target {
		return err
	}
	return s.finalizeInterrupted(ctx, &state, target, "cancelled", "")
}

func (s *ChatSession) finalizeInterrupted(ctx restate.ObjectContext, state *ChatState, target, status, message string) error {
	if state.Sandbox.Ephemeral && state.Sandbox.ActorName != "" {
		restate.WorkflowSend(ctx, turnService, target, "CleanupSandbox").Send(state.Sandbox)
		state.Sandbox = SandboxRef{}
	}
	state.Hydrated = false
	_, err := s.settle(ctx, state, TurnResult{TurnID: target, Status: status, Error: message, Sandbox: state.Sandbox})
	return err
}

func (s *ChatSession) CommitTurnResult(ctx restate.ObjectContext, result TurnResult) (CommitResult, error) {
	state, err := s.GetState(ctx)
	if err != nil {
		return CommitResult{}, err
	}
	if state.ActiveTurnID != result.TurnID {
		return CommitResult{Settled: true, Status: result.Status}, nil
	}
	if state.StoppingTurnID == result.TurnID {
		result.Status = "cancelled"
	}
	if result.Status == "completed" && len(state.Steers) > 0 {
		steers := state.Steers
		state.Steers = nil
		restate.Set(ctx, chatStateKey, state)
		return CommitResult{Steers: steers}, nil
	}
	return s.settle(ctx, &state, result)
}

func (s *ChatSession) settle(ctx restate.ObjectContext, state *ChatState, result TurnResult) (CommitResult, error) {
	if result.Status == "cancelled" && state.StopReason != "" {
		result.Error = state.StopReason
	}
	chat := restate.Key(ctx)
	var undrained []Event
	for _, steer := range state.Steers {
		if steer.Internal {
			undrained = append(undrained, systemEvent(steer.ID, steer.Text))
		} else {
			undrained = append(undrained, userEvent(steer.ID, steer.Text, steer.AttachmentIDs))
		}
	}
	if len(undrained) > 0 {
		if err := runDurableWrite(ctx, "persist-undrained-steers", func(rc restate.RunContext) error {
			return pgTerminal(s.deps.Store.Events(rc, chat, undrained))
		}); err != nil {
			return CommitResult{}, err
		}
	}
	if _, err := restate.Object[restate.Void](ctx, eventSinkService, chat, "Flush").Request(restate.Void{}); err != nil {
		return CommitResult{}, err
	}
	if err := runDurableWrite(ctx, "finish-turn", func(rc restate.RunContext) error {
		return pgTerminal(s.deps.Store.Finish(rc, state.Active, result))
	}); err != nil {
		return CommitResult{}, err
	}
	in := state.Active
	delivery := result
	delivery.Messages = nil
	if in.ParentChatID != "" && in.SubagentID != "" && in.Kind == "async_subagent" && result.Status != "cancelled" {
		parent := SubmitRequest{ChatID: in.ParentChatID, OrgID: in.OrgID, UserID: in.UserID,
			ProfileID: in.ProfileID, Principal: in.Principal, Depth: in.Depth - 1,
			Ephemeral: in.Depth > 1, Unattended: in.ParentUnattended,
			RootTraceID: in.RootTraceID}
		if in.ParentResume != nil {
			parent = *in.ParentResume
		}
		restate.ObjectSend(ctx, chatService, in.ParentChatID, "DeliverSubagentResult").Send(SubagentDelivery{ID: in.SubagentID, Result: delivery, Parent: parent})
	}
	ephemeral := in.Ephemeral
	if state.HistoryStale {
		state.Hydrated = false
		state.Messages = nil
		state.HistoryStale = false
	} else {
		if result.Messages != nil {
			state.Messages = result.Messages
		}
		if len(state.PendingPassiveEvents) > 0 {
			state.Messages = append(state.Messages, state.PendingPassiveEvents...)
		}
		state.Messages = appendSteers(state.Messages, state.Steers)
	}
	state.PendingPassiveEvents = nil
	if !state.HistoryStale && !state.Deleted && !ephemeral && result.Messages != nil &&
		state.APECEvictedMsgs > 0 && (len(state.APECActiveChunks) > 0 || state.APECArchivedCount > 0) {
		if store, ok := s.deps.Store.(APECCheckpointStore); ok {
			if _, flushErr := restate.Object[restate.Void](ctx, eventSinkService, chat, "Flush").Request(restate.Void{}); flushErr == nil {
				activeIndices := make([]int, 0, len(state.APECActiveChunks))
				for _, c := range state.APECActiveChunks {
					activeIndices = append(activeIndices, c.Index)
				}
				cp := APECCheckpoint{
					ActiveIndices:  activeIndices,
					ArchivedCount:  state.APECArchivedCount,
					EvictedMsgs:    state.APECEvictedMsgs,
					BaseChunkIndex: state.APECBaseChunkIndex,
					RemainingTail:  agentloop.StripAPECPrefix(state.Messages),
				}
				turnID := state.ActiveTurnID
				_ = runWrite(ctx, "apec-refresh-checkpoint", func(rc restate.RunContext) error {
					return store.SaveAPECCheckpoint(rc, chat, turnID, cp)
				})
			}
		}
	}
	if result.Occupancy.ContextLimit > 0 {
		state.Occupancy = result.Occupancy
	}
	if ephemeral || state.Deleted {
		state.Sandbox = SandboxRef{}
	} else {
		state.Sandbox = result.Sandbox
	}
	state.ActiveTurnID, state.ActiveInvocationID, state.StoppingTurnID, state.StopReason = "", "", "", ""
	state.Active, state.Compacting, state.Steers, state.Children = SubmitRequest{}, false, nil, nil
	// Persist cleared active state before dispatching any queued turn so a failure
	// starting turn N+1 can never wedge turn N.
	restate.Set(ctx, chatStateKey, *state)

	if state.Deleted {
		if result.Sandbox.ActorName != "" && s.deps.Sandbox != nil {
			ref := result.Sandbox
			_ = restate.RunVoid(ctx, func(rc restate.RunContext) error { return s.deps.Sandbox.Delete(rc, ref) },
				restate.WithName("delete-settled-deleted-thread-sandbox"), restate.WithMaxRetryAttempts(1))
			if s.deps.Store != nil {
				_ = runWrite(ctx, "clear-settled-deleted-thread-sandbox", func(rc restate.RunContext) error {
					return s.deps.Store.SaveSandbox(rc, chat, SandboxRef{})
				})
			}
		}
		restate.ClearAll(ctx)
		return CommitResult{Settled: true, Status: result.Status}, nil
	}

	for len(state.Queue) > 0 {
		next := state.Queue[0]
		state.Queue = state.Queue[1:]
		restate.Set(ctx, chatStateKey, *state)
		if err := s.hydrate(ctx, state); err != nil {
			return CommitResult{}, err
		}
		if err := s.dispatch(ctx, state, next, false); err != nil {
			if restate.IsTerminalError(err) {
				continue
			}
			return CommitResult{}, err
		}
		break
	}
	if state.ActiveTurnID == "" {
		if ephemeral {
			restate.ClearAll(ctx)
			return CommitResult{Settled: true, Status: result.Status}, nil
		}
		if state.Sandbox.ActorName != "" && !state.Sandbox.Ephemeral {
			restate.ObjectSend(ctx, chatService, chat, "SuspendIdleSandbox").Send(state.Sandbox.ActivitySeq, restate.WithDelay(s.cfg.SandboxIdleTimeout))
		}
		restate.ObjectSend(ctx, chatService, chat, "EvictColdState").Send(state.ActivitySeq, restate.WithDelay(s.cfg.ColdStateTTL))
	}
	restate.Set(ctx, chatStateKey, *state)
	return CommitResult{Settled: true, Status: result.Status}, nil
}

func (s *ChatSession) StartCompaction(ctx restate.ObjectContext, input SubmitRequest) (threads.TurnCommand, error) {
	state, err := s.GetState(ctx)
	if err != nil {
		return threads.TurnCommand{}, err
	}
	if state.ActiveTurnID != "" {
		return threads.TurnCommand{}, badRequest("thread is busy", 409)
	}
	if input.MessageID == "" {
		input.MessageID = restate.UUID(ctx).String()
	}
	input.ChatID, input.Kind = restate.Key(ctx), "compaction"
	if err := s.hydrate(ctx, &state); err != nil {
		return threads.TurnCommand{}, err
	}
	cmd, runErr := restate.Run(ctx, func(rc restate.RunContext) (threads.TurnCommand, error) {
		return s.deps.Store.Admit(rc, input)
	}, restate.WithName("admit-compaction"), restate.WithMaxRetryAttempts(3))
	if runErr != nil {
		return cmd, runErr
	}
	if cmd.Status != "pending" {
		return cmd, nil
	}
	if err := s.dispatch(ctx, &state, input, true); err != nil {
		return cmd, err
	}
	restate.Set(ctx, chatStateKey, state)
	return cmd, nil
}

func (s *ChatSession) ApplyCompaction(ctx restate.ObjectContext, result TurnResult) (CommitResult, error) {
	return s.CommitTurnResult(ctx, result)
}

func (s *ChatSession) DeliverSubagentResult(ctx restate.ObjectContext, delivery SubagentDelivery) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if slices.Contains(state.Seen, delivery.ID) || delivery.Result.Status == "cancelled" {
		return nil
	}
	detail := delivery.Result.Text
	if delivery.Result.Status != "completed" && delivery.Result.Error != "" {
		if detail == "" {
			detail = delivery.Result.Error
		} else {
			detail = detail + "\nError: " + delivery.Result.Error
		}
	}
	text := fmt.Sprintf("Subagent %s %s: %s", delivery.ID, delivery.Result.Status, detail)
	if state.ActiveTurnID != "" && !state.Compacting && state.StoppingTurnID == "" {
		if err := s.EnqueueSteer(ctx, SteerInput{ID: delivery.ID, Text: text, Internal: true}); err != nil {
			return err
		}
	} else {
		input := delivery.Parent
		input.MessageID, input.Kind, input.Text, input.DeliveringSubagentID = delivery.ID, "subagent_result", text, delivery.ID
		if _, err := s.Submit(ctx, input); err != nil {
			return err
		}
	}
	if s.deps.Subagents == nil {
		return nil
	}
	return runWrite(ctx, "mark-subagent-delivered", func(rc restate.RunContext) error {
		return s.deps.Subagents.DeliverChild(rc, delivery.ID)
	})
}

func (s *ChatSession) RecordSandboxActivity(ctx restate.ObjectContext, ref SandboxRef) (SandboxRef, error) {
	state, err := s.GetState(ctx)
	if err != nil {
		return ref, err
	}
	ref.ActivitySeq = state.Sandbox.ActivitySeq + 1
	chat := restate.Key(ctx)
	if err := runWrite(ctx, "save-sandbox-binding", func(rc restate.RunContext) error {
		if ref.Ephemeral {
			return nil
		}
		return s.deps.Store.SaveSandbox(rc, chat, ref)
	}); err != nil {
		return ref, err
	}
	state.Sandbox = ref
	restate.Set(ctx, chatStateKey, state)
	return ref, nil
}

func (s *ChatSession) SuspendIdleSandbox(ctx restate.ObjectContext, seq uint64) error {
	state, err := s.GetState(ctx)
	if err != nil || state.ActiveTurnID != "" || state.Sandbox.ActivitySeq != seq || state.Sandbox.Ephemeral || state.Sandbox.ActorName == "" || s.deps.Sandbox == nil {
		return err
	}
	return restate.RunVoid(ctx, func(rc restate.RunContext) error { return s.deps.Sandbox.Suspend(rc, state.Sandbox) }, restate.WithName("suspend-actor"), restate.WithMaxRetryAttempts(1))
}

func (s *ChatSession) EvictColdState(ctx restate.ObjectContext, expected string) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if state.ActiveTurnID == "" && len(state.Queue) == 0 && state.ActivitySeq == expected {
		restate.ClearAll(ctx)
	}
	return nil
}

func (s *ChatSession) TrackChild(ctx restate.ObjectContext, child SubmitRequest) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if state.StoppingTurnID != "" || state.ActiveTurnID == "" {
		restate.ObjectSend(ctx, chatService, child.ChatID, "RequestStop").Send(child.MessageID)
		return nil
	}
	state.Children = append(state.Children, child)
	restate.Set(ctx, chatStateKey, state)
	return nil
}

func (s *ChatSession) InvalidateHistory(ctx restate.ObjectContext) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if !state.Hydrated && state.ActiveTurnID == "" {
		return nil
	}
	if state.ActiveTurnID != "" {
		state.HistoryStale = true
	} else {
		state.Hydrated = false
		state.Messages = nil
		state.HistoryStale = false
	}
	resetAPECState(&state)
	restate.Set(ctx, chatStateKey, state)
	return nil
}

func resetAPECState(state *ChatState) {
	state.APECHistoryGen++
	nextIdx := state.APECNextChunkIndex
	if minNext := state.APECArchivedCount + len(state.APECActiveChunks) + len(state.APECReadyChunks) + 1; minNext > nextIdx {
		nextIdx = minNext
	}
	for _, c := range state.APECActiveChunks {
		if c.Index >= nextIdx {
			nextIdx = c.Index + 1
		}
	}
	for _, c := range state.APECReadyChunks {
		if c.Index >= nextIdx {
			nextIdx = c.Index + 1
		}
	}
	if nextIdx < 1 {
		nextIdx = 1
	}
	state.APECNextChunkIndex = nextIdx
	state.APECBaseChunkIndex = nextIdx
	state.APECActiveChunks = nil
	state.APECReadyChunks = nil
	state.APECFailedChunks = nil
	state.APECArchivedCount = 0
	state.APECPendingEndIdx = 0
	state.APECEvictedMsgs = 0
}

// InvalidateAPEC advances the APEC history generation and discards any active,
// ready, or in-flight APEC chunks after conventional compaction rewrites the
// thread history.
func (s *ChatSession) InvalidateAPEC(ctx restate.ObjectContext) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	resetAPECState(&state)
	if store, ok := s.deps.Store.(APECCheckpointStore); ok {
		chat := restate.Key(ctx)
		_ = runWrite(ctx, "apec-clear-checkpoint", func(rc restate.RunContext) error {
			return store.ClearAPECCheckpoint(rc, chat)
		})
	}
	restate.Set(ctx, chatStateKey, state)
	return nil
}

func (s *ChatSession) EndSession(ctx restate.ObjectContext, req SessionEndRequest) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	chat := restate.Key(ctx)
	sandbox := state.Sandbox
	if sandbox.ActorName == "" && req.ActorName != "" {
		sandbox = SandboxRef{ActorName: req.ActorName, ActorUID: req.ActorUID}
	}
	changed := false
	if req.Reason == "thread_archived" || req.Reason == "thread_deleted" {
		if len(state.Queue) > 0 {
			state.Queue = nil
			changed = true
		}
	}
	if req.Reason == "thread_deleted" && !state.Deleted {
		state.Deleted = true
		changed = true
	}
	if req.Reason == "thread_deleted" && sandbox.ActorName != "" && s.deps.Sandbox != nil {
		ref := sandbox
		_ = restate.RunVoid(ctx, func(rc restate.RunContext) error { return s.deps.Sandbox.Delete(rc, ref) },
			restate.WithName("delete-deleted-thread-sandbox"), restate.WithMaxRetryAttempts(1))
		state.Sandbox = SandboxRef{}
		changed = true
		if s.deps.Store != nil {
			_ = runWrite(ctx, "clear-deleted-thread-sandbox", func(rc restate.RunContext) error {
				return s.deps.Store.SaveSandbox(rc, chat, SandboxRef{})
			})
		}
	}
	if req.Reason == "thread_deleted" && state.ActiveTurnID == "" && len(state.Queue) == 0 {
		restate.ClearAll(ctx)
		return nil
	}
	if changed {
		if state.ActiveTurnID == "" && len(state.Queue) == 0 {
			state.ActivitySeq = restate.UUID(ctx).String()
			restate.ObjectSend(ctx, chatService, chat, "EvictColdState").Send(state.ActivitySeq, restate.WithDelay(s.cfg.ColdStateTTL))
		}
		restate.Set(ctx, chatStateKey, state)
	}
	return nil
}

// RegisterAPECChunk stores a completed background APEC chunk so it is ready
// for atomic head swap when the thread reaches ~70% context utilization.
func (s *ChatSession) RegisterAPECChunk(ctx restate.ObjectContext, chunk agentloop.APECChunk) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if chunk.Generation != state.APECHistoryGen {
		return nil
	}
	for _, existing := range state.APECActiveChunks {
		if existing.Index == chunk.Index {
			return nil
		}
	}
	for _, existing := range state.APECReadyChunks {
		if existing.Index == chunk.Index {
			return nil
		}
	}
	state.APECReadyChunks = append(state.APECReadyChunks, chunk)
	slices.SortFunc(state.APECReadyChunks, func(a, b agentloop.APECChunk) int {
		return a.Index - b.Index
	})
	if len(state.APECFailedChunks) > 0 {
		state.APECFailedChunks = slices.DeleteFunc(state.APECFailedChunks, func(f APECChunkFailure) bool {
			return f.ChunkIndex == chunk.Index || f.Generation != state.APECHistoryGen
		})
	}
	restate.Set(ctx, chatStateKey, state)
	return nil
}

// FailAPECChunk releases a reserved background APEC chunk index and span after
// a terminal summarization or persistence failure so subsequent turns can retry
// the span without leaving a permanent gap in contiguous chunk indices.
func (s *ChatSession) FailAPECChunk(ctx restate.ObjectContext, fail APECChunkFailure) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if fail.Generation != state.APECHistoryGen {
		return nil
	}
	if state.APECNextChunkIndex == fail.ChunkIndex+1 {
		state.APECNextChunkIndex = fail.ChunkIndex
		readyCovered := 0
		for _, c := range state.APECReadyChunks {
			readyCovered += c.CoveredMsgs
		}
		relStart := fail.StartIdx - state.APECEvictedMsgs
		if relStart < 0 {
			relStart = 0
		}
		if relStart < state.APECPendingEndIdx {
			if relStart > readyCovered {
				state.APECPendingEndIdx = relStart
			} else {
				state.APECPendingEndIdx = readyCovered
			}
		}
	} else {
		// Earlier chunk failed after later chunks were already scheduled: track it
		// so the next ScheduleAPECBackground retries this exact index and span.
		replaced := false
		for i := range state.APECFailedChunks {
			if state.APECFailedChunks[i].ChunkIndex == fail.ChunkIndex {
				state.APECFailedChunks[i] = fail
				replaced = true
				break
			}
		}
		if !replaced {
			state.APECFailedChunks = append(state.APECFailedChunks, fail)
			slices.SortFunc(state.APECFailedChunks, func(a, b APECChunkFailure) int {
				return a.ChunkIndex - b.ChunkIndex
			})
		}
	}
	restate.Set(ctx, chatStateKey, state)
	return nil
}

// ScheduleAPECBackground inspects the current raw tail and launches one
// off-critical-path APECCompactionWorkflow when an uncovered ~12% span sits
// behind the protected ~16% verbatim tail.
func (s *ChatSession) ScheduleAPECBackground(ctx restate.ObjectContext, req APECBackgroundTrigger) error {
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	rawTail := agentloop.StripAPECPrefix(req.Messages)
	// Retry any failed earlier chunk index first so SwapAPECHead never stalls on a gap.
	for len(state.APECFailedChunks) > 0 {
		retry := state.APECFailedChunks[0]
		state.APECFailedChunks = slices.Clone(state.APECFailedChunks[1:])
		relStart := retry.StartIdx - state.APECEvictedMsgs
		relEnd := retry.EndIdx - state.APECEvictedMsgs
		if retry.Generation != state.APECHistoryGen || relStart < 0 || relEnd <= relStart || relEnd > len(rawTail) {
			continue
		}
		alreadyPresent := false
		for _, c := range state.APECActiveChunks {
			if c.Index == retry.ChunkIndex {
				alreadyPresent = true
				break
			}
		}
		for _, c := range state.APECReadyChunks {
			if c.Index == retry.ChunkIndex {
				alreadyPresent = true
				break
			}
		}
		if alreadyPresent {
			continue
		}
		state.APECAttempt++
		restate.Set(ctx, chatStateKey, state)
		segment := slices.Clone(rawTail[relStart:relEnd])
		workflowID := fmt.Sprintf("apec:%s:g%d:%d:%d", restate.Key(ctx), state.APECHistoryGen, retry.ChunkIndex, state.APECAttempt)
		restate.WorkflowSend(ctx, apecService, workflowID, "Run").Send(APECBackgroundRequest{
			Turn:       req.Turn,
			ChunkIndex: retry.ChunkIndex,
			Generation: state.APECHistoryGen,
			StartSeq:   int64(retry.StartIdx + 1),
			EndSeq:     int64(retry.EndIdx),
			Segment:    segment,
			Model:      req.Model,
			Protocol:   req.Protocol,
		})
		return nil
	}
	covered := state.APECPendingEndIdx
	readyCovered := 0
	for _, c := range state.APECReadyChunks {
		readyCovered += c.CoveredMsgs
	}
	if readyCovered > covered {
		covered = readyCovered
	}
	plan, ok := agentloop.PlanAPECChunk(rawTail, covered, req.ContextLimit)
	if !ok {
		return nil
	}
	nextIndex := state.APECNextChunkIndex
	if minNext := state.APECArchivedCount + len(state.APECActiveChunks) + len(state.APECReadyChunks) + 1; minNext > nextIndex {
		nextIndex = minNext
	}
	for _, c := range state.APECActiveChunks {
		if c.Index >= nextIndex {
			nextIndex = c.Index + 1
		}
	}
	for _, c := range state.APECReadyChunks {
		if c.Index >= nextIndex {
			nextIndex = c.Index + 1
		}
	}
	state.APECNextChunkIndex = nextIndex + 1
	state.APECPendingEndIdx = plan.EndIdx
	state.APECAttempt++
	restate.Set(ctx, chatStateKey, state)

	segment := slices.Clone(rawTail[plan.StartIdx:plan.EndIdx])
	absStart := state.APECEvictedMsgs + plan.StartIdx
	absEnd := state.APECEvictedMsgs + plan.EndIdx
	workflowID := fmt.Sprintf("apec:%s:g%d:%d:%d", restate.Key(ctx), state.APECHistoryGen, nextIndex, state.APECAttempt)
	restate.WorkflowSend(ctx, apecService, workflowID, "Run").Send(APECBackgroundRequest{
		Turn:       req.Turn,
		ChunkIndex: nextIndex,
		Generation: state.APECHistoryGen,
		StartSeq:   int64(absStart + 1),
		EndSeq:     int64(absEnd),
		Segment:    segment,
		Model:      req.Model,
		Protocol:   req.Protocol,
	})
	return nil
}

// SwapAPECHead atomically mounts all ready background APEC chunks onto the
// stable prefix, drops the covered raw messages from the active tail, and
// archives oldest chunks when the active chunk prefix exceeds ~28% of window.
func (s *ChatSession) SwapAPECHead(ctx restate.ObjectContext, req APECSwapRequest) (APECSwapResult, error) {
	state, err := s.GetState(ctx)
	if err != nil {
		return APECSwapResult{}, err
	}
	if len(state.APECReadyChunks) == 0 {
		return APECSwapResult{Swapped: false}, nil
	}
	// Only swap a contiguous prefix of ready chunks starting right after the last
	// active/archived chunk for the current history generation so stale or
	// out-of-order completions never drop unsummarized spans.
	expectedIdx := state.APECBaseChunkIndex
	if expectedIdx <= 0 {
		expectedIdx = state.APECArchivedCount + 1
	}
	if n := len(state.APECActiveChunks); n > 0 {
		expectedIdx = state.APECActiveChunks[n-1].Index + 1
	}
	contiguous := 0
	for contiguous < len(state.APECReadyChunks) &&
		state.APECReadyChunks[contiguous].Generation == state.APECHistoryGen &&
		state.APECReadyChunks[contiguous].Index == expectedIdx {
		expectedIdx++
		contiguous++
	}
	if contiguous == 0 {
		return APECSwapResult{Swapped: false}, nil
	}
	readyBatch := state.APECReadyChunks[:contiguous]
	rawTail := agentloop.StripAPECPrefix(req.Messages)
	dropMsgs := 0
	for _, c := range readyBatch {
		dropMsgs += c.CoveredMsgs
	}
	if dropMsgs <= 0 || dropMsgs > len(rawTail) {
		return APECSwapResult{Swapped: false}, nil
	}
	chat := restate.Key(ctx)
	if _, ok := s.deps.Store.(APECCheckpointStore); ok {
		// Flush queued ChatEventSink writes before anchoring the APEC checkpoint so
		// SaveAPECCheckpoint captures a MAX(seq) that already includes every message
		// represented in remainingTail (preventing duplicate replay on cold hydration).
		if _, flushErr := restate.Object[restate.Void](ctx, eventSinkService, chat, "Flush").Request(restate.Void{}); flushErr != nil {
			return APECSwapResult{}, flushErr
		}
	}
	remainingTail := slices.Clone(rawTail[dropMsgs:])
	state.APECActiveChunks = append(state.APECActiveChunks, readyBatch...)
	state.APECReadyChunks = slices.Clone(state.APECReadyChunks[contiguous:])
	state.APECEvictedMsgs += dropMsgs
	if state.APECPendingEndIdx >= dropMsgs {
		state.APECPendingEndIdx -= dropMsgs
	} else {
		state.APECPendingEndIdx = 0
	}

	// Long-horizon chunk archiving (never merging summaries).
	if archiveN := agentloop.SelectChunksToArchive(state.APECActiveChunks, req.ContextLimit); archiveN > 0 {
		var archiveIndices []int
		for i := 0; i < archiveN; i++ {
			archiveIndices = append(archiveIndices, state.APECActiveChunks[i].Index)
		}
		if store, ok := s.deps.Store.(APECStore); ok {
			_ = runWrite(ctx, "apec-archive-chunks", func(rc restate.RunContext) error {
				return store.ArchiveAPECChunks(rc, chat, archiveIndices)
			})
		}
		state.APECActiveChunks = slices.Clone(state.APECActiveChunks[archiveN:])
		state.APECArchivedCount += archiveN
		if len(state.APECActiveChunks) == 0 && len(archiveIndices) > 0 {
			state.APECBaseChunkIndex = archiveIndices[len(archiveIndices)-1] + 1
		}
	}

	if store, ok := s.deps.Store.(APECCheckpointStore); ok {
		activeIndices := make([]int, 0, len(state.APECActiveChunks))
		for _, c := range state.APECActiveChunks {
			activeIndices = append(activeIndices, c.Index)
		}
		cp := APECCheckpoint{
			ActiveIndices:  activeIndices,
			ArchivedCount:  state.APECArchivedCount,
			EvictedMsgs:    state.APECEvictedMsgs,
			BaseChunkIndex: state.APECBaseChunkIndex,
			RemainingTail:  remainingTail,
		}
		turnID := state.ActiveTurnID
		_ = runWrite(ctx, "apec-save-checkpoint", func(rc restate.RunContext) error {
			return store.SaveAPECCheckpoint(rc, chat, turnID, cp)
		})
	}

	assembled := agentloop.AssembleAPECMessages(state.APECActiveChunks, state.APECArchivedCount, remainingTail)
	tokensAfter := agentloop.EstimateHistoryTokens(assembled)
	state.Messages = assembled
	state.Occupancy.Tokens = tokensAfter
	restate.Set(ctx, chatStateKey, state)

	return APECSwapResult{
		Swapped:       true,
		Messages:      assembled,
		TokensAfter:   tokensAfter,
		ArchivedCount: state.APECArchivedCount,
	}, nil
}

// AppendPassiveEvent appends a wake:false FYI event to a persistent thread's
// history without triggering an LLM turn. Used for upward feedback from direct
// human-to-worker interventions and passive channel context.
func (s *ChatSession) AppendPassiveEvent(ctx restate.ObjectContext, ev PassiveEventInput) error {
	content := strings.TrimSpace(ev.Content)
	if content == "" {
		return nil
	}
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if ev.ID == "" {
		ev.ID = restate.UUID(ctx).String()
	}
	if slices.Contains(state.Seen, ev.ID) {
		return nil
	}
	remember(&state, ev.ID)
	chat := restate.Key(ctx)
	if err := runWrite(ctx, "persist-passive-event", func(rc restate.RunContext) error {
		return s.deps.Store.Events(rc, chat, []Event{systemEvent(ev.ID, content)})
	}); err != nil {
		return err
	}
	msg := agentloop.ModelMessage{
		Role: "user",
		Text: content,
	}
	if state.ActiveTurnID != "" {
		state.PendingPassiveEvents = append(state.PendingPassiveEvents, msg)
	}
	if state.Hydrated {
		state.Messages = append(state.Messages, msg)
	}
	restate.Set(ctx, chatStateKey, state)
	return nil
}

// RecordExternalSteer durably persists and publishes a steer that was delivered
// live to an active external-harness session, and appends it to ChatSession's
// model history so any subsequent fallback prompt retains the instruction.
func (s *ChatSession) RecordExternalSteer(ctx restate.ObjectContext, steer SteerInput) error {
	text := strings.TrimSpace(steer.Text)
	if text == "" {
		return nil
	}
	state, err := s.GetState(ctx)
	if err != nil {
		return err
	}
	if steer.TurnID != "" && state.ActiveTurnID != "" && state.ActiveTurnID != steer.TurnID {
		return badRequest("turn is unavailable for steering", 409)
	}
	if steer.ID == "" {
		steer.ID = restate.UUID(ctx).String()
	}
	if slices.Contains(state.Seen, steer.ID) {
		return nil
	}
	remember(&state, steer.ID)
	chat := restate.Key(ctx)
	ev := userEvent(steer.ID, steer.Text, steer.AttachmentIDs)
	if steer.Internal {
		ev = systemEvent(steer.ID, steer.Text)
	}
	if err := runDurableWrite(ctx, "persist-external-steer", func(rc restate.RunContext) error {
		return pgTerminal(s.deps.Store.Events(rc, chat, []Event{ev}))
	}); err != nil {
		return err
	}
	msg := agentloop.ModelMessage{
		Role: "user",
		Text: steer.Text,
	}
	if state.ActiveTurnID != "" {
		state.PendingPassiveEvents = append(state.PendingPassiveEvents, msg)
	}
	if state.Hydrated {
		state.Messages = append(state.Messages, msg)
	}
	restate.Set(ctx, chatStateKey, state)
	return nil
}
