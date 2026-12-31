package restateexec

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/restatedev/sdk-go"

	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/mcp"
	"guild.dev/server/pkg/threads"
)

var subagentTools = []agentloop.ToolDef{
	toolDefinition("spawn_subagent", "Delegate a task to a child agent.", `{"type":"object","properties":{"role":{"type":"string"},"prompt":{"type":"string"},"mode":{"type":"string","enum":["sync","async"]},"profile_override":{"type":"string"},"model_override":{"type":"string"},"tool_allowlist":{"type":"array","items":{"type":"string"}},"timeout_seconds":{"type":"integer"}},"required":["prompt"]}`),
	toolDefinition("steer_subagent", "Send instructions to a running child agent.", `{"type":"object","properties":{"subagent_run_id":{"type":"string"},"text":{"type":"string"}},"required":["subagent_run_id","text"]}`),
	toolDefinition("cancel_subagent", "Stop a child agent.", `{"type":"object","properties":{"subagent_run_id":{"type":"string"},"reason":{"type":"string"}},"required":["subagent_run_id"]}`),
}

type childInvocation struct {
	chat, turn string
	timeout    time.Duration
}
type invocationFuture interface {
	restate.Future
	Response() (TurnResult, restate.TerminalError)
}

func (w *TurnWorkflow) publishToolLiveBatch(ctx restate.WorkflowContext, name string, chunks []agentloop.LiveChunk) {
	if w.deps.Live == nil || len(chunks) == 0 {
		return
	}
	_ = restate.RunVoid(ctx, func(rc restate.RunContext) error {
		for _, chunk := range chunks {
			_ = w.deps.Live.Publish(rc, chunk)
		}
		return nil
	}, restate.WithName(name), restate.WithMaxRetryAttempts(1))
}

func toolExecutorLabel(call agentloop.ToolCall) string {
	switch {
	case strings.HasPrefix(localMCPServer(call.Name), "guild-machine"):
		return "machine"
	case isSandboxTool(call.Name):
		return "sandbox"
	default:
		return "server"
	}
}

func isCancellationError(err error) bool {
	if err == nil {
		return false
	}
	if e := restate.AsTerminalError(err); e != nil && e.Code() == 499 {
		return true
	}
	return false
}

func toolExecutorForCall(call agentloop.ToolCall, catalog agentloop.ToolCatalog, hasMCP bool) string {
	switch {
	case call.Name == "spawn_subagent" || call.Name == "steer_subagent" || call.Name == "cancel_subagent":
		return "subagent"
	case call.Name == "ask_user":
		return "interactive"
	case isSandboxTool(call.Name):
		return "sandbox"
	case strings.HasPrefix(localMCPServer(call.Name), "guild-machine"):
		return "machine"
	default:
		if hasMCP {
			if prepared, err := catalog.Prepare(call); err == nil && prepared.Immediate == nil {
				return "mcp"
			}
		}
		return "server"
	}
}

type toolTraceItem struct {
	call       agentloop.ToolCall
	executor   string
	output     agentloop.ToolResult
	startedAt  time.Time
	finishedAt time.Time
}

func (w *TurnWorkflow) emitToolTraceBatch(ctx restate.WorkflowContext, in TurnInput, step int, items []toolTraceItem) {
	obs := w.deps.traceObserver()
	if obs == nil || len(items) == 0 {
		return
	}
	_ = restate.RunVoid(ctx, func(rc restate.RunContext) error {
		now := time.Now().UTC()
		for _, item := range items {
			finished := item.finishedAt
			if finished.IsZero() {
				finished = now
			}
			start := item.startedAt
			if start.IsZero() {
				start = finished
			}
			obs.ToolCallEnded(rc, ToolCallTrace{
				Turn:         in.SubmitRequest,
				SpanID:       eventID(in.MessageID, step, item.call.ID, "tool"),
				ParentSpanID: in.MessageID,
				Call:         item.call,
				Executor:     item.executor,
				Output:       item.output,
				StartedAt:    start,
				FinishedAt:   finished,
			})
		}
		return nil
	}, restate.WithName(fmt.Sprintf("trace-tools-step-%d", step)), restate.WithMaxRetryAttempts(1))
}

type startedTool struct {
	immediate     *agentloop.ToolResult
	childFuture   invocationFuture
	machineFuture restate.AwakeableFuture[agentloop.ToolResult]
	execFuture    restate.RunAsyncFuture[toolExecution]
	approvalNote  string
	deferredChat  string
	deferred      []Event
}

func (w *TurnWorkflow) runTools(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, catalog agentloop.ToolCatalog, result *TurnResult, step int, calls []agentloop.ToolCall, stop restate.DurablePromise[bool], children *[]childInvocation) error {
	outcomes := make([]agentloop.ToolResult, len(calls))
	approvalNotes := make([]string, len(calls))
	startedTimes := make([]time.Time, len(calls))
	finishedTimes := make([]time.Time, len(calls))
	executors := make([]string, len(calls))

	type pendingKind int
	const (
		pendingChild pendingKind = iota + 1
		pendingMachine
		pendingExec
	)
	type pendingEntry struct {
		index int
		kind  pendingKind
	}
	type deadlineEntry struct {
		future restate.Future
		index  int
		kind   pendingKind
		child  childInvocation
	}

	pending := make(map[restate.Future]pendingEntry)
	deadlines := make(map[restate.Future]deadlineEntry)
	var futures []restate.Future
	deferredByChat := make(map[string][]Event)
	var deferredChatOrder []string
	addDeferred := func(chat string, evs []Event) {
		if len(evs) == 0 {
			return
		}
		if _, exists := deferredByChat[chat]; !exists {
			deferredChatOrder = append(deferredChatOrder, chat)
		}
		deferredByChat[chat] = append(deferredByChat[chat], evs...)
	}

	// If any call in this step uses the cloud sandbox, ensure the sandbox actor
	// once upfront so all sandbox calls in the step can execute in parallel.
	// If provisioning fails, deliver it as is_error tool results for sandbox calls
	// while allowing non-sandbox calls in the batch and the model loop to continue.
	var sandboxEnsureErr error
	if w.deps.Sandbox != nil && slices.ContainsFunc(calls, func(c agentloop.ToolCall) bool { return isSandboxTool(c.Name) }) {
		current := result.Sandbox
		ref, err := restate.Run(ctx, func(rc restate.RunContext) (SandboxRef, error) { return w.deps.Sandbox.Ensure(rc, in, current) },
			restate.WithName("ensure-sandbox-actor"), restate.WithMaxRetryAttempts(1))
		if err != nil {
			sandboxEnsureErr = err
		} else {
			result.Sandbox = ref
			saved, err := restate.Object[SandboxRef](ctx, chatService, in.ChatID, "RecordSandboxActivity").Request(ref)
			if err != nil {
				return err
			}
			result.Sandbox = saved
			if current.ActorName != "" && current.ActorName != saved.ActorName {
				_ = restate.RunVoid(ctx, func(rc restate.RunContext) error { return w.deps.Sandbox.Delete(rc, current) },
					restate.WithName("delete-replaced-sandbox-actor"), restate.WithMaxRetryAttempts(1))
			}
		}
	}

	var stepStartedAt time.Time
	if w.deps.traceObserver() != nil {
		stepStartedAt, _ = restate.Run(ctx, func(restate.RunContext) (time.Time, error) { return time.Now().UTC(), nil },
			restate.WithName(fmt.Sprintf("tools-started-at-step-%d", step)), restate.WithMaxRetryAttempts(1))
	}

	// Publish LiveToolStarted for the batch in a single journaled step.
	startChunks := make([]agentloop.LiveChunk, 0, len(calls))
	for i, call := range calls {
		executors[i] = toolExecutorForCall(call, catalog, w.deps.MCP != nil)
		startedTimes[i] = stepStartedAt
		startChunks = append(startChunks, agentloop.LiveChunk{
			ChatID:     in.ChatID,
			TurnID:     in.MessageID,
			Step:       step,
			Kind:       agentloop.LiveToolStarted,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			ToolArgs:   call.Arguments,
			Executor:   toolExecutorLabel(call),
		})
	}
	w.publishToolLiveBatch(ctx, fmt.Sprintf("live-tools-started-step-%d", step), startChunks)

	var cancelErr error
	var replacedSandbox SandboxRef
	var hasPendingMachine, hasPendingMutatingMachine bool
	var hasPendingSandbox, hasPendingMutatingSandbox bool
	isMutatingMachineTool := func(name string) bool {
		return name == "machine_edit" || name == "machine_write" || name == "machine_exec"
	}
	isMutatingSandboxTool := func(name string) bool {
		return name == "exec" || name == "write" || name == "edit" || name == "upload_file" || name == "stage_attachment" || name == "bash"
	}
	drainPending := func() {
		if len(pending) == 0 {
			return
		}
		if cancelErr != nil {
			for _, f := range futures {
				if entry, ok := pending[f]; ok {
					if entry.kind == pendingChild {
						outcomes[entry.index] = toolError("subagent wait interrupted")
					} else {
						outcomes[entry.index] = toolError("turn cancelled")
					}
				}
			}
			for _, child := range *children {
				restate.ObjectSend(ctx, chatService, child.chat, "RequestStop").Send(child.turn)
			}
			clear(pending)
			clear(deadlines)
			futures = nil
			hasPendingMachine = false
			hasPendingMutatingMachine = false
			hasPendingSandbox = false
			hasPendingMutatingSandbox = false
			return
		}
		for future, err := range restate.Wait(ctx, append(futures, stop)...) {
			if err != nil || future == stop {
				hasNonChild := false
				for _, f := range futures {
					if entry, ok := pending[f]; ok {
						if entry.kind == pendingChild {
							outcomes[entry.index] = toolError("subagent wait interrupted")
						} else {
							outcomes[entry.index] = toolError("turn cancelled")
							hasNonChild = true
						}
					}
				}
				for _, child := range *children {
					restate.ObjectSend(ctx, chatService, child.chat, "RequestStop").Send(child.turn)
				}
				if future == stop && hasNonChild {
					cancelErr = badRequest("turn cancelled", 499)
				}
				break
			}
			if deadline, ok := deadlines[future]; ok {
				if entry, waiting := pending[deadline.future]; waiting {
					if entry.kind == pendingChild {
						outcomes[entry.index] = toolError("subagent execution timed out")
						restate.ObjectSend(ctx, chatService, deadline.child.chat, "TimeoutTurn").Send(deadline.child.turn)
					} else {
						outcomes[entry.index] = toolError("interaction timed out")
					}
					delete(pending, deadline.future)
				}
			} else {
				entry, waiting := pending[future]
				if !waiting {
					continue
				}
				switch entry.kind {
				case pendingChild:
					child, rErr := future.(invocationFuture).Response()
					outcomes[entry.index] = agentloop.ToolResult{Content: child.Text, IsError: child.Status != "completed"}
					if rErr != nil {
						outcomes[entry.index] = toolError(rErr.Error())
					} else if child.Error != "" {
						outcomes[entry.index] = toolError(child.Error)
					}
				case pendingMachine:
					out, rErr := future.(restate.AwakeableFuture[agentloop.ToolResult]).Result()
					if rErr != nil {
						outcomes[entry.index] = toolError(rErr.Error())
					} else {
						outcomes[entry.index] = out
					}
				case pendingExec:
					exec, rErr := future.(restate.RunAsyncFuture[toolExecution]).Result()
					if rErr != nil {
						outcomes[entry.index] = toolError(rErr.Error())
					} else {
						if exec.NeedsSpill {
							spillRef := result.Sandbox
							if spillRef.ActorName == "" && replacedSandbox.ActorName != "" {
								spillRef = replacedSandbox
							}
							spilled, sErr := restate.Run(ctx, func(rc restate.RunContext) (toolExecution, error) {
								return w.boundOutput(rc, in, step, calls[entry.index], spillRef, exec.Result, nil)
							}, restate.WithName("spill-tool-output-"+calls[entry.index].Name), restate.WithMaxRetryAttempts(1))
							if sErr != nil {
								exec.Result.Content = agentloop.BoundToolResultWithFile(exec.Result.Content, "")
							} else {
								exec.Result = spilled.Result
								exec.Sandbox = spilled.Sandbox
							}
						}
						outcomes[entry.index] = exec.Result
						if !exec.StartedAt.IsZero() {
							startedTimes[entry.index] = exec.StartedAt
						}
						if !exec.FinishedAt.IsZero() {
							finishedTimes[entry.index] = exec.FinishedAt
						}
						if exec.Sandbox.ActorName != "" && exec.Sandbox.ActorName != result.Sandbox.ActorName {
							result.Sandbox = exec.Sandbox
							replacedSandbox = exec.Sandbox
						}
					}
				}
				delete(pending, future)
			}
			if len(pending) == 0 {
				break
			}
		}
		clear(pending)
		clear(deadlines)
		futures = nil
		hasPendingMachine = false
		hasPendingMutatingMachine = false
		hasPendingSandbox = false
		hasPendingMutatingSandbox = false
	}
	for i, call := range calls {
		stopped, stopErr := stop.Peek()
		if stopErr != nil || stopped {
			for j := i; j < len(calls); j++ {
				outcomes[j] = toolError("turn cancelled")
			}
			cancelErr = badRequest("turn cancelled", 499)
			break
		}
		// Drain any already-launched parallel tool calls before blocking on an
		// interactive ask_user prompt, or before dispatching a mutating Machine
		// or cloud-sandbox tool that could race with an in-flight read/edit on
		// the same files.
		needsDrain := (call.Name == "ask_user" && len(pending) > 0) ||
			(isMutatingMachineTool(call.Name) && hasPendingMachine) ||
			(strings.HasPrefix(call.Name, "machine_") && hasPendingMutatingMachine) ||
			(isMutatingSandboxTool(call.Name) && hasPendingSandbox) ||
			(isSandboxTool(call.Name) && hasPendingMutatingSandbox)
		if needsDrain {
			drainPending()
			if cancelErr != nil {
				for j := i; j < len(calls); j++ {
					outcomes[j] = toolError("turn cancelled")
				}
				break
			}
		}
		if sandboxEnsureErr != nil && isSandboxTool(call.Name) {
			outcomes[i] = toolError(fmt.Sprintf("sandbox unavailable: %v", sandboxEnsureErr))
			continue
		}
		st, err := w.startTool(ctx, in, settings, catalog, result, step, call, stop, children)
		approvalNotes[i] = st.approvalNote
		addDeferred(st.deferredChat, st.deferred)
		if err != nil {
			outcomes[i] = toolError(err.Error())
			if isCancellationError(err) {
				for j := i + 1; j < len(calls); j++ {
					outcomes[j] = toolError("turn cancelled")
				}
				cancelErr = err
				break
			}
			continue
		}
		switch {
		case st.childFuture != nil:
			pending[st.childFuture] = pendingEntry{index: i, kind: pendingChild}
			futures = append(futures, st.childFuture)
			child := (*children)[len(*children)-1]
			timeout := child.timeout
			if timeout <= 0 {
				timeout = w.cfg.InteractionTimeout
			}
			timer := restate.After(ctx, timeout)
			deadlines[timer] = deadlineEntry{future: st.childFuture, index: i, kind: pendingChild, child: child}
			futures = append(futures, timer)
		case st.machineFuture != nil:
			pending[st.machineFuture] = pendingEntry{index: i, kind: pendingMachine}
			futures = append(futures, st.machineFuture)
			hasPendingMachine = true
			if isMutatingMachineTool(call.Name) {
				hasPendingMutatingMachine = true
			}
			waitTimeout := w.cfg.InteractionTimeout
			if call.Name == "machine_exec" {
				var execArgs struct {
					TimeoutMS int `json:"timeout_ms"`
				}
				if json.Unmarshal([]byte(call.Arguments), &execArgs) == nil && execArgs.TimeoutMS > 0 {
					ms := min(execArgs.TimeoutMS, 1800000)
					if padded := time.Duration(ms)*time.Millisecond + 2*time.Minute; padded > waitTimeout {
						waitTimeout = padded
					}
				}
			}
			timer := restate.After(ctx, waitTimeout)
			deadlines[timer] = deadlineEntry{future: st.machineFuture, index: i, kind: pendingMachine}
			futures = append(futures, timer)
		case st.execFuture != nil:
			pending[st.execFuture] = pendingEntry{index: i, kind: pendingExec}
			futures = append(futures, st.execFuture)
			if isSandboxTool(call.Name) {
				hasPendingSandbox = true
				if isMutatingSandboxTool(call.Name) {
					hasPendingMutatingSandbox = true
				}
			}
		case st.immediate != nil:
			outcomes[i] = *st.immediate
		}
	}

	drainPending()

	if replacedSandbox.ActorName != "" && replacedSandbox.ActorName != result.Sandbox.ActorName {
		previous := result.Sandbox
		saved, err := restate.Object[SandboxRef](ctx, chatService, in.ChatID, "RecordSandboxActivity").Request(replacedSandbox)
		if err != nil {
			return err
		}
		result.Sandbox = saved
		if previous.ActorName != "" {
			_ = restate.RunVoid(ctx, func(rc restate.RunContext) error { return w.deps.Sandbox.Delete(rc, previous) },
				restate.WithName("delete-replaced-sandbox-actor"), restate.WithMaxRetryAttempts(1))
		}
	}

	completedChunks := make([]agentloop.LiveChunk, 0, len(calls))
	traceItems := make([]toolTraceItem, 0, len(calls))
	stepEvents := make([]Event, 0, len(calls))
	for i, call := range calls {
		output := outcomes[i]
		completedChunks = append(completedChunks, agentloop.LiveChunk{
			ChatID:     in.ChatID,
			TurnID:     in.MessageID,
			Step:       step,
			Kind:       agentloop.LiveToolCompleted,
			ToolCallID: call.ID,
			ToolName:   call.Name,
			Content:    output.Content,
			IsError:    output.IsError,
		})
		traceItems = append(traceItems, toolTraceItem{
			call:       call,
			executor:   executors[i],
			output:     output,
			startedAt:  startedTimes[i],
			finishedAt: finishedTimes[i],
		})
		output.Content = agentloop.BoundToolResultForHistory(output.Content)
		payload := map[string]any{"type": "tool_result", "call_id": call.ID, "name": call.Name, "content": output.Content,
			"is_error": output.IsError, "turn": in.Number, "step": step}
		modelText := output.Content
		if approvalNotes[i] != "" {
			if modelText != "" {
				modelText = approvalNotes[i] + "\n" + modelText
			} else {
				modelText = approvalNotes[i]
			}
		}
		msg := agentloop.ModelMessage{Role: "tool", ToolCallID: call.ID, Name: call.Name, Text: modelText, IsError: output.IsError}
		for _, ref := range output.Attachments {
			if ref.Modality == "artifact" {
				payload["artifact_id"] = ref.ID
				payload["meta"] = map[string]any{
					"card":         "artifact",
					"id":           ref.ID,
					"filename":     ref.Filename,
					"content_type": ref.ContentType,
					"size_bytes":   ref.SizeBytes,
				}
				continue
			}
			msg.Parts = append(msg.Parts, agentloop.ContentPart{Type: "attachment", Attachment: &ref})
		}
		stepEvents = append(stepEvents, Event{ID: eventID(in.MessageID, step, call.ID, "result"), Type: "tool_result", RunID: in.MessageID, Payload: payload})
		result.Messages = append(result.Messages, msg)
	}

	w.publishToolLiveBatch(ctx, fmt.Sprintf("live-tools-completed-step-%d", step), completedChunks)
	w.emitToolTraceBatch(ctx, in, step, traceItems)

	// Coalesce settled approvals and all tool_result events into one async
	// durable ChatEventSink batch per chat (0ms blocking on TurnWorkflow).
	for _, chat := range deferredChatOrder {
		if chat == in.ChatID {
			continue
		}
		w.deps.sinkEvents(ctx, chat, deferredByChat[chat]...)
	}
	if ownDeferred := deferredByChat[in.ChatID]; len(ownDeferred) > 0 {
		combined := make([]Event, 0, len(ownDeferred)+len(stepEvents))
		combined = append(combined, ownDeferred...)
		combined = append(combined, stepEvents...)
		w.deps.sinkEvents(ctx, in.ChatID, combined...)
	} else {
		w.deps.sinkEvents(ctx, in.ChatID, stepEvents...)
	}
	return cancelErr
}

func toolError(reason string) agentloop.ToolResult {
	if !strings.HasPrefix(reason, "Error:") {
		reason = "Error: " + reason
	}
	return agentloop.ToolResult{Content: reason, IsError: true}
}

func (w *TurnWorkflow) startTool(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, catalog agentloop.ToolCatalog, result *TurnResult, step int, call agentloop.ToolCall, stop restate.DurablePromise[bool], children *[]childInvocation) (startedTool, error) {
	imm := func(r agentloop.ToolResult, note, dChat string, deferred []Event) startedTool {
		return startedTool{immediate: &r, approvalNote: note, deferredChat: dChat, deferred: deferred}
	}
	toolSpanID := eventID(in.MessageID, step, call.ID, "tool")
	prepared, prepareErr := catalog.Prepare(call)
	server, name := localMCPServer(call.Name), call.Name
	if prepareErr == nil {
		server, name = prepared.Route.ServerName, prepared.Route.RawToolName
	}
	if prepared.Immediate != nil {
		return startedTool{immediate: prepared.Immediate}, nil
	}
	builtin := isBuiltinTool(call.Name)
	if (builtin && in.ChildToolPolicy != nil && !in.ChildToolPolicy.Allows("", name)) ||
		(!builtin && !settings.Policy.Allows(server, name)) {
		return imm(toolError("tool denied by profile policy. Choose another available tool or ask the user."), "", "", nil), nil
	}
	if prepareErr != nil && !builtin && !slices.ContainsFunc(settings.Tools, func(tool agentloop.ToolDef) bool { return tool.Name == call.Name }) {
		return imm(toolError(prepareErr.Error()), "", "", nil), nil
	}
	if strings.TrimSpace(call.Arguments) == "" {
		call.Arguments = "{}"
	}
	if !json.Valid([]byte(call.Arguments)) {
		return imm(toolError("invalid tool arguments. Supply a JSON object that matches the tool schema."), "", "", nil), nil
	}
	machine := prepareErr != nil && strings.HasPrefix(server, "guild-machine")
	machineWrite := prepareErr != nil && server == "guild-machine-write"
	if machine && w.deps.Machine == nil {
		return imm(toolError("paired Machine is unavailable"), "", "", nil), nil
	}
	execPolicyAllowed := false
	if machine && (call.Name == "project_exec" || call.Name == "machine_exec") {
		if w.deps.MachineExecPolicy == nil {
			return imm(toolError("paired Machine shell execution is disabled"), "", "", nil), nil
		}
		var args struct{ Command string }
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil || args.Command == "" {
			return imm(toolError(call.Name+" requires a command"), "", "", nil), nil
		}
		decision := w.deps.MachineExecPolicy.EvaluateCommand(args.Command)
		switch decision.Kind {
		case machines.DecisionDeny:
			return imm(toolError(decision.Reason), "", "", nil), nil
		case machines.DecisionAllow:
			execPolicyAllowed = true
		}
	}
	forceHuman := (builtin && settings.Policy.RequiresApproval("", name)) ||
		(!builtin && (settings.Policy.RequiresApproval(server, name) || prepared.Route.RequiresApproval))
	required := forceHuman || (machineWrite && !execPolicyAllowed)
	approvalToolName := call.Name
	if prepareErr == nil && prepared.Route.GatewayName != "" {
		approvalToolName = prepared.Route.GatewayName
	}
	if !builtin {
		lookupName := approvalToolName
		if strings.TrimSpace(settings.Approval.UserOverrides[lookupName]) == "" && strings.TrimSpace(settings.Approval.UserOverrides[call.Name]) != "" {
			lookupName = call.Name
		}
		hasToolOverride := strings.TrimSpace(settings.Approval.UserOverrides[lookupName]) != ""
		switch settings.Approval.EffectiveMode(lookupName) {
		case "deny", "never":
			if hasToolOverride || strings.TrimSpace(settings.Approval.ChatMode) != "" {
				required = true
			}
		case "ask":
			if hasToolOverride {
				required = true
			}
		}
	}
	var serverApprovalSummary string
	if (call.Name == "app_call_function" || call.Name == "space_create" || call.Name == "project_link_space" || call.Name == "project_link_local_folder") && prepareErr != nil {
		if classifier, ok := w.deps.GuildTools.(interface {
			RequiresToolApproval(context.Context, SubmitRequest, agentloop.ToolCall) (ToolApprovalRequirement, error)
		}); ok {
			req, err := restate.Run(ctx, func(rc restate.RunContext) (ToolApprovalRequirement, error) {
				return classifier.RequiresToolApproval(rc, in.SubmitRequest, call)
			}, restate.WithName("inspect-guild-tool-approval"), restate.WithMaxRetryAttempts(2))
			if err != nil {
				return imm(toolError("Tool approval policy could not be resolved"), "", "", nil), nil
			}
			forceHuman = forceHuman || req.AlwaysAsk
			required = required || req.Required || req.AlwaysAsk
			serverApprovalSummary = strings.TrimSpace(req.Summary)
		}
	}
	var approvalNote string
	var preApproved bool
	var deferredChat string
	var deferredEvents []Event
	if required && call.Name != "ask_user" {
		approvalCall := call
		if prepareErr == nil && prepared.Route.GatewayName != "" {
			args, err := json.Marshal(prepared.Arguments)
			if err != nil {
				return startedTool{}, err
			}
			approvalCall.Name, approvalCall.Arguments = prepared.Route.GatewayName, string(args)
		}
		approved, pre, note, dChat, dEvents, err := w.approve(ctx, in, settings, result, step, approvalCall, call.Name, stop, forceHuman, serverApprovalSummary)
		deferredChat, deferredEvents = dChat, dEvents
		if err != nil {
			return startedTool{deferredChat: deferredChat, deferred: deferredEvents}, err
		}
		if !approved {
			msg := "tool approval denied. Do not repeat the same call; change the request or ask the user."
			if strings.TrimSpace(note) != "" {
				msg = fmt.Sprintf("tool approval denied (%s). Do not repeat the same call; adjust your approach or ask the user.", strings.TrimSpace(note))
			}
			return imm(toolError(msg), "", deferredChat, deferredEvents), nil
		}
		preApproved = pre
		approvalNote = note
	}
	if call.Name == "ask_user" {
		out, err := w.ask(ctx, in, step, call, stop)
		return imm(out, "", deferredChat, deferredEvents), err
	}
	if call.Name == "spawn_subagent" {
		if w.deps.Subagents == nil || in.Depth >= 3 {
			return imm(toolError("subagent unavailable at this depth"), "", deferredChat, deferredEvents), nil
		}
		id := restate.UUID(ctx).String()
		type reservation struct {
			Child SubmitRequest
			Async bool
		}
		reserveIn := in
		reserveIn.Step = step
		reserved, err := restate.Run(ctx, func(rc restate.RunContext) (reservation, error) {
			child, async, err := w.deps.Subagents.ReserveChild(rc, reserveIn, call, id)
			return reservation{child, async}, terminal(err)
		}, restate.WithName("reserve-subagent"), restate.WithMaxRetryAttempts(3))
		if err != nil {
			return startedTool{deferredChat: deferredChat, deferred: deferredEvents}, err
		}
		child := reserved.Child
		child.RootTraceID = RootTraceID(in.SubmitRequest)
		child.ParentSpanID = toolSpanID
		if child.ParentResume != nil {
			child.ParentResume.RootTraceID = RootTraceID(in.SubmitRequest)
			child.ParentResume.ParentSpanID = in.ParentSpanID
		}
		cmd, err := restate.Object[threads.TurnCommand](ctx, chatService, child.ChatID, "Submit").Request(child)
		if err != nil {
			if failer, ok := w.deps.Subagents.(SubagentFailureStore); ok {
				_ = runDurableWrite(ctx, "fail-reserved-subagent", func(rc restate.RunContext) error {
					return failer.FailChild(rc, child.SubagentID, err.Error())
				})
			}
			return startedTool{deferredChat: deferredChat, deferred: deferredEvents}, err
		}
		*children = append(*children, childInvocation{child.ChatID, child.MessageID, time.Duration(child.TimeoutSeconds) * time.Second})
		if _, err := restate.Object[restate.Void](ctx, chatService, in.ChatID, "TrackChild").Request(child); err != nil {
			return startedTool{deferredChat: deferredChat, deferred: deferredEvents}, err
		}
		if reserved.Async {
			return imm(agentloop.ToolResult{Content: "Started subagent " + child.SubagentID}, approvalNote, deferredChat, deferredEvents), nil
		}
		if cmd.InvocationID == nil {
			return imm(toolError("child invocation ID is unavailable"), "", deferredChat, deferredEvents), nil
		}
		return startedTool{
			childFuture:  restate.AttachInvocation[TurnResult](ctx, *cmd.InvocationID),
			approvalNote: approvalNote,
			deferredChat: deferredChat,
			deferred:     deferredEvents,
		}, nil
	}
	if call.Name == "steer_subagent" || call.Name == "cancel_subagent" {
		out, err := w.controlChild(ctx, in, step, call)
		return imm(out, approvalNote, deferredChat, deferredEvents), err
	}
	if machine {
		awake := restate.Awakeable[agentloop.ToolResult](ctx)
		id := awake.Id()
		approvalEventID := ""
		if required && !preApproved {
			approvalEventID = eventID(in.MessageID, step, call.ID, "approval")
		}
		if err := restate.RunVoid(ctx, func(rc restate.RunContext) error {
			return terminal(w.deps.Machine.Dispatch(rc, MachineDispatch{
				Turn:            in.SubmitRequest,
				Call:            call,
				AwakeableID:     id,
				ApprovalEventID: approvalEventID,
				PreApproved:     preApproved,
			}))
		}, restate.WithName("dispatch-machine-tool-"+call.Name), restate.WithMaxRetryAttempts(1)); err != nil {
			return startedTool{deferredChat: deferredChat, deferred: deferredEvents}, err
		}
		return startedTool{
			machineFuture: awake,
			approvalNote:  approvalNote,
			deferredChat:  deferredChat,
			deferred:      deferredEvents,
		}, nil
	}
	ref := result.Sandbox
	execFuture := restate.RunAsync(ctx, func(rc restate.RunContext) (toolExecution, error) {
		started := time.Now().UTC()
		finish := func(r agentloop.ToolResult, err error) (toolExecution, error) {
			if err == nil && ref.ActorName == "" && len(r.Content) > maxToolOutputHistoryBytes && w.deps.Sandbox != nil {
				// Defer sandbox provisioning and output spilling to drainPending so
				// parallel large outputs share a single provisioned sandbox Actor.
				return toolExecution{
					Result:     r,
					Sandbox:    ref,
					StartedAt:  started,
					FinishedAt: time.Now().UTC(),
					NeedsSpill: true,
				}, nil
			}
			exec, bErr := w.boundOutput(rc, in, step, call, ref, r, terminal(err))
			exec.StartedAt = started
			exec.FinishedAt = time.Now().UTC()
			return exec, bErr
		}
		switch {
		case isSandboxTool(call.Name):
			if w.deps.Sandbox == nil {
				return finish(toolError("sandbox is unavailable"), nil)
			}
			r, err := w.deps.Sandbox.Execute(rc, in.SubmitRequest, ref, call, fmt.Sprintf("%s:%d:%s", in.MessageID, step, call.ID))
			return finish(r, err)
		case prepareErr == nil && w.deps.MCP != nil:
			auth, err := w.deps.auth(rc, in.SubmitRequest, settings)
			if err != nil {
				return toolExecution{}, err
			}
			opts := agentloop.ToolExecutionOptions{
				Approved:    required,
				Traceparent: w.deps.traceparent(RootTraceID(in.SubmitRequest), toolSpanID),
			}
			if store, ok := w.deps.Store.(MCPAttachmentStore); ok {
				opts.StageAttachment = func(ctx context.Context, block mcp.ContentBlock) (agentloop.AttachmentRef, error) {
					return store.StageMCPAttachment(ctx, in.SubmitRequest, block)
				}
			}
			r, err := w.deps.MCP.Execute(rc, prepared, auth, opts)
			return finish(r, err)
		case w.deps.GuildTools != nil:
			r, err := w.deps.GuildTools.Execute(rc, in.SubmitRequest, call)
			return finish(r, err)
		default:
			return finish(toolError("tool is unavailable"), nil)
		}
	}, restate.WithName("execute-tool-"+call.Name), restate.WithMaxRetryAttempts(1))
	return startedTool{
		execFuture:   execFuture,
		approvalNote: approvalNote,
		deferredChat: deferredChat,
		deferred:     deferredEvents,
	}, nil
}

func (w *TurnWorkflow) controlChild(ctx restate.WorkflowContext, in TurnInput, step int, call agentloop.ToolCall) (agentloop.ToolResult, error) {
	var args struct {
		ID     string `json:"subagent_run_id"`
		Text   string
		Reason string
	}
	steer := call.Name == "steer_subagent"
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil || args.ID == "" || (steer && strings.TrimSpace(args.Text) == "") {
		return toolError("subagent_run_id and steering text (for steer_subagent) are required"), nil
	}
	if w.deps.Subagents == nil {
		return toolError("subagents are unavailable"), nil
	}
	target, err := restate.Run(ctx, func(rc restate.RunContext) (subagentTarget, error) {
		return w.deps.Subagents.ChildTarget(rc, in.SubmitRequest, args.ID)
	}, restate.WithName("resolve-child-target"), restate.WithMaxRetryAttempts(3))
	if err != nil {
		return agentloop.ToolResult{}, err
	}
	if steer {
		_, err = restate.Object[restate.Void](ctx, chatService, target.ChatID, "EnqueueSteer").Request(SteerInput{
			ID: eventID(in.MessageID, step, call.ID, "child-steer"), TurnID: target.TurnID, Text: args.Text,
		})
		return agentloop.ToolResult{Content: "Steered subagent " + args.ID}, err
	}
	_, err = restate.Object[restate.Void](ctx, chatService, target.ChatID, "RequestStop").Request(stopRequest{
		TurnID: target.TurnID, Reason: strings.TrimSpace(args.Reason),
	})
	return agentloop.ToolResult{Content: "Requested stop for subagent " + args.ID}, err
}

func isBuiltinTool(name string) bool {
	switch name {
	case "ask_user", "spawn_subagent", "steer_subagent", "cancel_subagent":
		return true
	default:
		return isSandboxTool(name)
	}
}

func localMCPServer(name string) string {
	switch name {
	case "project_status", "project_read", "machine_list", "machine_read":
		return "guild-machine"
	case "project_write", "project_edit", "project_exec", "machine_write", "machine_edit", "machine_exec":
		return "guild-machine-write"
	default:
		return "guild-tools"
	}
}

func isSandboxTool(name string) bool {
	switch name {
	case "exec", "read", "write", "edit", "upload_file", "stage_attachment":
		return true
	}
	return false
}

// summarizeBuiltinApproval returns a deterministic plain-English sentence for
// well-known Guild tools so human approval cards stay clear without extra LLM
// round-trips. Returns "" for tools that benefit from an LLM explanation (such
// as external MCP integrations or complex shell commands).
func summarizeBuiltinApproval(toolName, argsJSON string) string {
	var args map[string]any
	_ = json.Unmarshal([]byte(argsJSON), &args)
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	switch toolName {
	case "machine_write", "project_write":
		if path := str("path"); path != "" {
			return fmt.Sprintf("Write file %q on your paired device.", path)
		}
		return "Write a file on your paired device."
	case "machine_edit", "project_edit":
		if path := str("path"); path != "" {
			return fmt.Sprintf("Edit file %q on your paired device.", path)
		}
		return "Edit a file on your paired device."
	case "app_call_function":
		app := str("app", "app_slug", "slug")
		fn := str("fn", "function", "name")
		switch {
		case app != "" && fn != "":
			return fmt.Sprintf("Run %q in app %q.", fn, app)
		case fn != "":
			return fmt.Sprintf("Run app action %q.", fn)
		case app != "":
			return fmt.Sprintf("Run an action in app %q.", app)
		default:
			return "Run an app function."
		}
	case "project_read", "machine_read":
		if path := str("path"); path != "" {
			return fmt.Sprintf("Read file %q from your paired device.", path)
		}
		return "Read a file from your paired device."
	case "project_status", "machine_list":
		return "Inspect files on your paired device."
	}
	return ""
}

// fallbackBuiltinApproval supplies a readable non-empty fallback when both
// deterministic formatting and ExplainToolApproval return empty.
func fallbackBuiltinApproval(toolName, argsJSON string) string {
	var args map[string]any
	_ = json.Unmarshal([]byte(argsJSON), &args)
	switch toolName {
	case "machine_exec", "project_exec", "exec", "execute", "bash", "shell":
		if cwd, ok := args["cwd"].(string); ok && strings.TrimSpace(cwd) != "" {
			return fmt.Sprintf("Run a shell command in %q.", strings.TrimSpace(cwd))
		}
		return "Run a shell command on your paired device."
	}
	return ""
}

func (w *TurnWorkflow) approve(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, result *TurnResult, step int, call agentloop.ToolCall, origName string, stop restate.DurablePromise[bool], forceHuman bool, presetSummary string) (bool, bool, string, string, []Event, error) {
	id := eventID(in.MessageID, step, call.ID, "approval")
	var arguments any
	if err := json.Unmarshal([]byte(call.Arguments), &arguments); err != nil {
		return false, false, "", "", nil, err
	}
	lookupName := call.Name
	if strings.TrimSpace(settings.Approval.UserOverrides[lookupName]) == "" && origName != "" && strings.TrimSpace(settings.Approval.UserOverrides[origName]) != "" {
		lookupName = origName
	}
	mode := settings.Approval.EffectiveMode(lookupName)
	if in.Unattended {
		if in.SubagentApprovalMode == "auto_deny" {
			mode = "deny"
		} else if mode != "deny" && mode != "never" {
			// Background/unattended agents do not run the LLM approval judge;
			// static exec policy and explicit deny/never rules govern safety.
			mode = "allow"
		}
	}
	waitForMember := !in.Unattended && mode != "deny" && mode != "never" &&
		(forceHuman || (mode != "full_access" && mode != "allow"))

	var decision ApprovalDecision
	if !forceHuman && (mode == "full_access" || mode == "allow") {
		decision.Approved = true
	}
	judgeProtocol := settings.Protocol
	if judgeProtocol == "" {
		judgeProtocol = agentloop.OpenAIChat
	}
	var verdict *agentloop.JudgeVerdict
	if !in.Unattended && !forceHuman && mode == "approve_for_me" && strings.TrimSpace(settings.Model) != "" && w.deps.LLM != nil {
		toolSpanID := eventID(in.MessageID, step, call.ID, "tool")
		judgeSpanID := eventID(in.MessageID, step, call.ID, "judge")
		verdict, _ = restate.Run(ctx, func(rc restate.RunContext) (*agentloop.JudgeVerdict, error) {
			auth, err := w.deps.auth(rc, in.SubmitRequest, settings)
			if err != nil {
				return nil, err
			}
			req := agentloop.LLMStepRequest{
				Model:       settings.Model,
				Protocol:    judgeProtocol,
				ChatID:      in.ChatID,
				TurnID:      in.MessageID,
				Traceparent: w.deps.traceparent(RootTraceID(in.SubmitRequest), judgeSpanID),
			}
			outcome, err := agentloop.JudgeToolApproval(rc, func(ctx context.Context, stepReq agentloop.LLMStepRequest) (agentloop.LLMStepResult, error) {
				started := time.Now().UTC()
				res, stepErr := w.deps.llm(in.SubmitRequest).Step(ctx, stepReq, auth, nil, nil)
				finished := time.Now().UTC()
				if obs := w.deps.traceObserver(); obs != nil {
					errMsg := ""
					failed := stepErr != nil || res.Interrupted || res.Truncated || res.Overflow
					if stepErr != nil {
						errMsg = stepErr.Error()
					}
					respModel := res.Model
					if respModel == "" {
						respModel = res.Usage.Model
					}
					var sysPrompt string
					for _, m := range stepReq.Messages {
						if m.Role == "system" {
							sysPrompt = m.Text
							break
						}
					}
					obs.ModelStepEnded(ctx, ModelStepTrace{
						Turn:            in.SubmitRequest,
						SpanID:          judgeSpanID,
						ParentSpanID:    toolSpanID,
						Operation:       "chat",
						Model:           stepReq.Model,
						ResponseModel:   respModel,
						RequestMessages: stepReq.Messages,
						SystemPrompt:    sysPrompt,
						ResponseText:    res.Text,
						Thinking:        res.Thinking,
						ToolCalls:       res.ToolCalls,
						Usage:           res.Usage,
						Failed:          failed,
						Error:           errMsg,
						StartedAt:       started,
						FinishedAt:      finished,
					})
				}
				return res, stepErr
			}, req, call.Name, call.Arguments, settings.ApprovalPolicyPrompt)
			return outcome, terminal(err)
		}, restate.WithName("judge-tool-approval"), restate.WithMaxRetryAttempts(3))
		if verdict != nil {
			decision.Approved = verdict.Approve
		}
	}
	actionSummary := strings.TrimSpace(presetSummary)
	if actionSummary == "" && verdict != nil && strings.TrimSpace(verdict.Summary) != "" {
		actionSummary = strings.TrimSpace(verdict.Summary)
	}
	if actionSummary == "" && !decision.Approved && waitForMember {
		actionSummary = summarizeBuiltinApproval(call.Name, call.Arguments)
		if actionSummary == "" && strings.TrimSpace(settings.Model) != "" && w.deps.LLM != nil {
			explainSpanID := eventID(in.MessageID, step, call.ID, "explain")
			explained, _ := restate.Run(ctx, func(rc restate.RunContext) (string, error) {
				auth, err := w.deps.auth(rc, in.SubmitRequest, settings)
				if err != nil {
					return "", nil
				}
				req := agentloop.LLMStepRequest{
					Model:       settings.Model,
					Protocol:    judgeProtocol,
					ChatID:      in.ChatID,
					TurnID:      in.MessageID,
					Traceparent: w.deps.traceparent(RootTraceID(in.SubmitRequest), explainSpanID),
				}
				return agentloop.ExplainToolApproval(rc, func(ctx context.Context, stepReq agentloop.LLMStepRequest) (agentloop.LLMStepResult, error) {
					return w.deps.llm(in.SubmitRequest).Step(ctx, stepReq, auth, nil, nil)
				}, req, call.Name, call.Arguments), nil
			}, restate.WithName("explain-tool-approval"), restate.WithMaxRetryAttempts(1))
			actionSummary = strings.TrimSpace(explained)
		}
		if actionSummary == "" {
			actionSummary = fallbackBuiltinApproval(call.Name, call.Arguments)
		}
	}
	chat, callID, subagentID := in.ChatID, id, ""
	payload := map[string]any{"type": "approval_request", "name": call.Name, "arguments": call.Arguments}
	if actionSummary != "" {
		payload["summary"] = actionSummary
	}
	if verdict != nil {
		judgePayload := map[string]any{"approve": verdict.Approve}
		if verdict.Reason != "" {
			judgePayload["reason"] = verdict.Reason
		}
		if verdict.MS > 0 {
			judgePayload["ms"] = verdict.MS
		}
		payload["judge"] = judgePayload
	}
	if !decision.Approved && waitForMember && in.SubagentID != "" && in.ApprovalChatID != "" {
		chat, subagentID = in.ApprovalChatID, in.SubagentID
		payload["subagent_run_id"], payload["child_chat_id"] = in.SubagentID, in.ChatID
	}
	payload["call_id"] = callID
	decision.CallID = callID
	// A Member decides only when the mode waits for one and no judge or mode
	// already settled the call. Every other call records its request and
	// decision together in one transaction, so no pending card or blocked
	// state is ever visible for a settled approval.
	askedMember := !decision.Approved && waitForMember
	requestEvent := Event{ID: id, Type: "approval_request", RunID: in.MessageID,
		ApprovalSubagentID: subagentID, Payload: payload}
	var waitErr error
	expired := false
	if askedMember {
		if err := w.deps.flushEventSink(ctx, chat); err != nil {
			return false, false, "", "", nil, err
		}
		if err := w.deps.events(ctx, chat, "persist-approval-request", requestEvent); err != nil {
			return false, false, "", "", nil, err
		}
		future := restate.Promise[ApprovalDecision](ctx, "approval:"+callID)
		decision, waitErr = waitInteraction(ctx, future, future.Result, stop, w.cfg.InteractionTimeout)
		if waitErr != nil {
			decision.Approved = false
			expired = true
		}
	}
	decisionPayload := map[string]any{"type": "approval_decision", "call_id": callID, "approved": decision.Approved}
	if expired {
		decisionPayload["expired"] = true
	}
	decisionEvent := Event{ID: threads.KagentEventID("approval-decision:" + chat + ":" + callID), Type: "approval_decision", RequestEventID: id,
		ApprovalSubagentID: subagentID, Payload: decisionPayload}
	var deferredEvents []Event
	if askedMember {
		if err := w.deps.events(ctx, chat, "persist-approval-decision", decisionEvent); err != nil {
			return false, false, "", "", nil, err
		}
	} else {
		// Settled in-workflow (full_access / allow / unattended / deny / judge):
		// defer persistence to the step's async ChatEventSink batch (0ms blocking)
		// and mark machine dispatch as pre-approved to skip Postgres receipt claiming.
		deferredEvents = []Event{requestEvent, decisionEvent}
	}
	if result != nil {
		if decision.Approved {
			result.ApprovalsOK++
		} else {
			result.ApprovalsDenied++
		}
	}
	if waitErr != nil {
		return false, false, "", chat, deferredEvents, waitErr
	}
	var note string
	if decision.Approved {
		switch {
		case askedMember:
			note = "[Approved by member via approval card]"
		case verdict != nil && verdict.Approve:
			note = "[Auto-approved by approval judge]"
		}
	} else if verdict != nil && strings.TrimSpace(verdict.Reason) != "" {
		note = strings.TrimSpace(verdict.Reason)
	}
	preApproved := !askedMember && decision.Approved
	return decision.Approved, preApproved, note, chat, deferredEvents, nil
}

var askUserTool = toolDefinition("ask_user", "Ask the member for input.", `{
 "type":"object",
 "properties":{"questions":{"type":"array","minItems":1,"items":{
  "type":"object",
  "properties":{"question":{"type":"string","minLength":1},"choices":{"type":"array","items":{"type":"string"}},"multiple":{"type":"boolean"}},
  "required":["question"]
 }}},
 "required":["questions"]
}`)

type userQuestion struct {
	Question string   `json:"question"`
	Choices  []string `json:"choices"`
	Multiple bool     `json:"multiple"`
}

func normalizeQuestions(raw string) ([]userQuestion, error) {
	var args struct {
		Questions []struct {
			Question    string   `json:"question"`
			Choices     []string `json:"choices"`
			Multiple    *bool    `json:"multiple"`
			Prompt      string   `json:"prompt"`
			Options     []string `json:"options"`
			MultiSelect *bool    `json:"multi_select"`
		} `json:"questions"`
	}
	if err := json.Unmarshal([]byte(raw), &args); err != nil || len(args.Questions) == 0 {
		return nil, fmt.Errorf("ask_user requires a non-empty questions array with question text and optional choices and multiple")
	}
	questions := make([]userQuestion, 0, len(args.Questions))
	for i, item := range args.Questions {
		qText := item.Question
		if qText == "" {
			qText = item.Prompt
		}
		qText = strings.TrimSpace(qText)
		if qText == "" {
			return nil, fmt.Errorf("ask_user questions[%d].question must contain non-empty text", i)
		}
		choices := item.Choices
		if choices == nil {
			choices = item.Options
		}
		if choices == nil {
			choices = []string{}
		}
		for j, choice := range choices {
			choices[j] = strings.TrimSpace(choice)
			if choices[j] == "" {
				return nil, fmt.Errorf("ask_user questions[%d].choices[%d] must contain non-empty text", i, j)
			}
		}
		multiple := false
		if item.Multiple != nil {
			multiple = *item.Multiple
		} else if item.MultiSelect != nil {
			multiple = *item.MultiSelect
		}
		questions = append(questions, userQuestion{
			Question: qText,
			Choices:  choices,
			Multiple: multiple,
		})
	}
	return questions, nil
}

func (w *TurnWorkflow) ask(ctx restate.WorkflowContext, in TurnInput, step int, call agentloop.ToolCall, stop restate.DurablePromise[bool]) (agentloop.ToolResult, error) {
	if in.Unattended {
		return toolError("interactive questions are unavailable in unattended turns"), nil
	}
	questions, err := normalizeQuestions(call.Arguments)
	if err != nil {
		return toolError(err.Error()), nil
	}
	id := eventID(in.MessageID, step, call.ID, "question")
	payload := map[string]any{"type": "question_request", "request_id": id, "questions": questions}
	if err := w.deps.flushEventSink(ctx, in.ChatID); err != nil {
		return agentloop.ToolResult{}, err
	}
	if err := w.deps.events(ctx, in.ChatID, "persist-question-request", Event{ID: id, Type: "question_request", Payload: payload}); err != nil {
		return agentloop.ToolResult{}, err
	}
	future := restate.Promise[QuestionAnswer](ctx, "question:"+id)
	answer, err := waitInteraction(ctx, future, future.Result, stop, w.cfg.InteractionTimeout)
	if err != nil {
		if !isCancellationError(err) {
			// Settle the persisted question_request so the client hides the pending card
			// and rejects late submissions once InteractionTimeout expires.
			_ = w.deps.events(ctx, in.ChatID, "persist-question-timeout", Event{
				ID:   eventID(id, "answer"),
				Type: "question_answer",
				Payload: map[string]any{
					"type":       "question_answer",
					"request_id": id,
					"answers":    [][]string{},
					"timed_out":  true,
				},
			})
		}
		return agentloop.ToolResult{}, err
	}
	if err := w.deps.events(ctx, in.ChatID, "persist-question-answer", Event{ID: eventID(id, "answer"), Type: "question_answer",
		Payload: map[string]any{"type": "question_answer", "request_id": id, "answers": answer.Answers}}); err != nil {
		return agentloop.ToolResult{}, err
	}
	raw, err := json.Marshal(answer.Answers)
	return agentloop.ToolResult{Content: string(raw)}, err
}

type toolExecution struct {
	Result     agentloop.ToolResult
	Sandbox    SandboxRef
	StartedAt  time.Time
	FinishedAt time.Time
	NeedsSpill bool
}

const (
	maxToolOutputHistoryBytes = 64 << 10
	toolOutputWorkspaceDir    = ".guild/tool-outputs"
)

func toolOutputWorkspacePath(in TurnInput, step int, call agentloop.ToolCall) (path, id string) {
	id = eventID(in.MessageID, step, call.ID, "output")
	return toolOutputWorkspaceDir + "/" + id + ".txt", id
}

func (w *TurnWorkflow) boundOutput(ctx context.Context, in TurnInput, step int, call agentloop.ToolCall, sandbox SandboxRef, out agentloop.ToolResult, err error) (toolExecution, error) {
	if err != nil {
		return toolExecution{Result: out, Sandbox: sandbox}, err
	}
	var workspacePath string
	// Spilling large tool outputs to the sandbox workspace is best-effort: never
	// discard a succeeded tool result if sandbox Ensure or workspace write fails.
	if len(out.Content) > maxToolOutputHistoryBytes && w.deps.Sandbox != nil {
		if writer, ok := w.deps.Sandbox.(SandboxWorkspaceWriter); ok {
			if ensured, ensureErr := w.deps.Sandbox.Ensure(ctx, in, sandbox); ensureErr != nil {
				slog.Warn("tool output spill skipped: sandbox ensure failed", "chat_id", in.ChatID, "tool", call.Name, "err", ensureErr)
			} else {
				sandbox = ensured
				path, id := toolOutputWorkspacePath(in, step, call)
				if writeErr := writer.WriteWorkspaceFile(ctx, sandbox, path, out.Content, id); writeErr != nil {
					slog.Warn("tool output spill skipped: workspace write failed", "chat_id", in.ChatID, "tool", call.Name, "err", writeErr)
				} else {
					workspacePath = path
				}
			}
		}
	}
	out.Content = agentloop.BoundToolResultWithFile(out.Content, workspacePath)
	return toolExecution{Result: out, Sandbox: sandbox}, nil
}
