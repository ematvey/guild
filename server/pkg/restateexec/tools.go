package restateexec

import (
	"context"
	"encoding/json"
	"fmt"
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

func (w *TurnWorkflow) runTools(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, catalog agentloop.ToolCatalog, result *TurnResult, step int, calls []agentloop.ToolCall, stop restate.DurablePromise[bool], children *[]childInvocation) error {
	outcomes := make([]agentloop.ToolResult, len(calls))
	pending := make(map[restate.Future]int)
	var futures []restate.Future
	type childDeadline struct {
		future invocationFuture
		child  childInvocation
	}
	deadlines := make(map[restate.Future]childDeadline)
	for i, call := range calls {
		stopped, stopErr := stop.Peek()
		if stopErr != nil || stopped {
			for j := i; j < len(calls); j++ {
				outcomes[j] = toolError("turn cancelled")
			}
			break
		}
		output, future, err := w.executeTool(ctx, in, settings, catalog, result, step, call, stop, children)
		if err != nil {
			output = toolError(err.Error())
		}
		outcomes[i] = output
		if future != nil {
			pending[future] = i
			futures = append(futures, future)
			child := (*children)[len(*children)-1]
			timeout := child.timeout
			if timeout <= 0 {
				timeout = w.cfg.InteractionTimeout
			}
			timer := restate.After(ctx, timeout)
			deadlines[timer] = childDeadline{future, child}
			futures = append(futures, timer)
		}
	}
	if len(pending) > 0 {
		for future, err := range restate.Wait(ctx, append(futures, stop)...) {
			if err != nil || future == stop {
				for _, f := range futures {
					if index, ok := pending[f]; ok {
						outcomes[index] = toolError("subagent wait interrupted")
					}
				}
				for _, child := range *children {
					restate.ObjectSend(ctx, chatService, child.chat, "RequestStop").Send(child.turn)
				}
				break
			}
			if deadline, ok := deadlines[future]; ok {
				if index, waiting := pending[deadline.future]; waiting {
					outcomes[index] = toolError("subagent execution timed out")
					restate.ObjectSend(ctx, chatService, deadline.child.chat, "TimeoutTurn").Send(deadline.child.turn)
					delete(pending, deadline.future)
				}
			} else {
				index := pending[future]
				if _, waiting := pending[future]; !waiting {
					continue
				}
				child, err := future.(invocationFuture).Response()
				outcomes[index] = agentloop.ToolResult{Content: child.Text, IsError: child.Status != "completed"}
				if err != nil {
					outcomes[index] = toolError(err.Error())
				} else if child.Error != "" {
					outcomes[index] = toolError(child.Error)
				}
				delete(pending, future)
			}
			if len(pending) == 0 {
				break
			}
		}
	}
	for i, call := range calls {
		output := outcomes[i]
		output.Content = agentloop.BoundToolResultForHistory(output.Content)
		payload := map[string]any{"type": "tool_result", "call_id": call.ID, "name": call.Name, "content": output.Content,
			"is_error": output.IsError, "turn": in.Number, "step": step}
		msg := agentloop.ModelMessage{Role: "tool", ToolCallID: call.ID, Name: call.Name, Text: output.Content, IsError: output.IsError}
		var attachments []agentloop.AttachmentRef
		for _, ref := range output.Attachments {
			if ref.Modality == "artifact" {
				payload["artifact_id"] = ref.ID
				continue
			}
			attachments = append(attachments, ref)
			msg.Parts = append(msg.Parts, agentloop.ContentPart{Type: "attachment", Attachment: &ref})
		}
		if len(attachments) > 0 {
			payload["attachments"] = attachments
		}
		if err := w.deps.events(ctx, in.ChatID, "persist-tool-result", Event{ID: eventID(in.MessageID, step, call.ID, "result"), Type: "tool_result", Payload: payload}); err != nil {
			return err
		}

		result.Messages = append(result.Messages, msg)
	}
	return nil
}

func toolError(reason string) agentloop.ToolResult {
	return agentloop.ToolResult{Content: reason, IsError: true}
}

func (w *TurnWorkflow) executeTool(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, catalog agentloop.ToolCatalog, result *TurnResult, step int, call agentloop.ToolCall, stop restate.DurablePromise[bool], children *[]childInvocation) (agentloop.ToolResult, invocationFuture, error) {
	var empty agentloop.ToolResult
	prepared, prepareErr := catalog.Prepare(call)
	server, name := localMCPServer(call.Name), call.Name
	if prepareErr == nil {
		server, name = prepared.Route.ServerName, prepared.Route.RawToolName
	}
	if prepared.Immediate != nil && catalog.Deferred {
		return *prepared.Immediate, nil, nil
	}
	builtin := isBuiltinTool(call.Name)
	if (builtin && in.ChildToolPolicy != nil && !in.ChildToolPolicy.Allows("", name)) ||
		(!builtin && !settings.Policy.Allows(server, name)) {
		return toolError("tool denied by profile policy"), nil, nil
	}
	if prepareErr != nil && !builtin && !slices.ContainsFunc(settings.Tools, func(tool agentloop.ToolDef) bool { return tool.Name == call.Name }) {
		return toolError(prepareErr.Error()), nil, nil
	}
	if !json.Valid([]byte(call.Arguments)) {
		return toolError("invalid tool arguments"), nil, nil
	}
	machine := prepareErr != nil && strings.HasPrefix(server, "guild-machine")
	if machine && w.deps.Machine == nil {
		return toolError("paired Machine is unavailable"), nil, nil
	}
	if machine && call.Name == "project_exec" {
		if !w.deps.AllowMachineShell || w.deps.MachineExecPolicy == nil {
			return toolError("paired Machine shell execution is disabled"), nil, nil
		}
		var args struct{ Command string }
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil || args.Command == "" {
			return toolError("project_exec requires a command"), nil, nil
		}
		if decision := w.deps.MachineExecPolicy.EvaluateCommand(args.Command); decision.Kind == machines.DecisionDeny {
			return toolError(decision.Reason), nil, nil
		}
	}
	forceHuman := !builtin && (settings.Policy.RequiresApproval(server, name) || prepared.Route.RequiresApproval)
	required := forceHuman || machine
	if call.Name == "app_call_function" && prepareErr != nil {
		if classifier, ok := w.deps.GuildTools.(interface {
			RequiresToolApproval(context.Context, SubmitRequest, agentloop.ToolCall) (bool, error)
		}); ok {
			needsApproval, err := restate.Run(ctx, func(rc restate.RunContext) (bool, error) {
				return classifier.RequiresToolApproval(rc, in.SubmitRequest, call)
			}, restate.WithName("inspect-app-tool-approval"), restate.WithMaxRetryAttempts(2))
			if err != nil {
				return toolError("App function approval policy could not be resolved"), nil, nil
			}
			required = required || needsApproval
		}
	}
	if required && call.Name != "ask_user" {
		approvalCall := call
		if prepareErr == nil && prepared.Route.GatewayName != "" {
			args, err := json.Marshal(prepared.Arguments)
			if err != nil {
				return empty, nil, err
			}
			approvalCall.Name, approvalCall.Arguments = prepared.Route.GatewayName, string(args)
		}
		approved, err := w.approve(ctx, in, settings, step, approvalCall, stop, forceHuman)
		if err != nil {
			return empty, nil, err
		}
		if !approved {
			return toolError("tool approval denied"), nil, nil
		}
	}
	if call.Name == "ask_user" {
		out, err := w.ask(ctx, in, step, call, stop)
		return out, nil, err
	}
	if call.Name == "spawn_subagent" {
		if w.deps.Subagents == nil || in.Depth >= 3 {
			return toolError("subagent unavailable at this depth"), nil, nil
		}
		id := restate.UUID(ctx).String()
		type reservation struct {
			Child SubmitRequest
			Async bool
		}
		reserved, err := restate.Run(ctx, func(rc restate.RunContext) (reservation, error) {
			child, async, err := w.deps.Subagents.ReserveChild(rc, in, call, id)
			return reservation{child, async}, terminal(err)
		}, restate.WithName("reserve-subagent"), restate.WithMaxRetryAttempts(3))
		if err != nil {
			return empty, nil, err
		}
		child := reserved.Child
		cmd, err := restate.Object[threads.TurnCommand](ctx, chatService, child.ChatID, "Submit").Request(child)
		if err != nil {
			return empty, nil, err
		}
		*children = append(*children, childInvocation{child.ChatID, child.MessageID, time.Duration(child.TimeoutSeconds) * time.Second})
		if _, err := restate.Object[restate.Void](ctx, chatService, in.ChatID, "TrackChild").Request(child); err != nil {
			return empty, nil, err
		}
		if reserved.Async {
			return agentloop.ToolResult{Content: "Started subagent " + child.SubagentID}, nil, nil
		}
		if cmd.InvocationID == nil {
			return toolError("child invocation ID is unavailable"), nil, nil
		}
		return empty, restate.AttachInvocation[TurnResult](ctx, *cmd.InvocationID), nil
	}
	if call.Name == "steer_subagent" || call.Name == "cancel_subagent" {
		out, err := w.controlChild(ctx, in, step, call)
		return out, nil, err
	}
	if machine {
		awake := restate.Awakeable[agentloop.ToolResult](ctx)
		id := awake.Id()
		if err := restate.RunVoid(ctx, func(rc restate.RunContext) error {
			return terminal(w.deps.Machine.Dispatch(rc, MachineDispatch{Turn: in.SubmitRequest, Call: call, AwakeableID: id, ApprovalEventID: eventID(in.MessageID, step, call.ID, "approval")}))
		},
			restate.WithName("dispatch-machine-tool"), restate.WithMaxRetryAttempts(1)); err != nil {
			return empty, nil, err
		}
		out, err := waitInteraction(ctx, awake, awake.Result, stop, w.cfg.InteractionTimeout)
		return out, nil, err
	}
	if isSandboxTool(call.Name) && w.deps.Sandbox != nil {
		current := result.Sandbox
		ref, err := restate.Run(ctx, func(rc restate.RunContext) (SandboxRef, error) { return w.deps.Sandbox.Ensure(rc, in, current) },
			restate.WithName("ensure-sandbox-actor"), restate.WithMaxRetryAttempts(1))
		if err != nil {
			return empty, nil, err
		}
		result.Sandbox = ref
		saved, err := restate.Object[SandboxRef](ctx, chatService, in.ChatID, "RecordSandboxActivity").Request(ref)
		if err != nil {
			return empty, nil, err
		}
		result.Sandbox = saved
		if current.ActorName != "" && current.ActorName != saved.ActorName {
			_ = restate.RunVoid(ctx, func(rc restate.RunContext) error { return w.deps.Sandbox.Delete(rc, current) },
				restate.WithName("delete-replaced-sandbox-actor"), restate.WithMaxRetryAttempts(1))
		}
	}
	ref := result.Sandbox
	out, err := restate.Run(ctx, func(rc restate.RunContext) (agentloop.ToolResult, error) {
		switch {
		case isSandboxTool(call.Name):
			if w.deps.Sandbox == nil {
				return toolError("sandbox is unavailable"), nil
			}
			r, err := w.deps.Sandbox.Execute(rc, in.SubmitRequest, ref, call, fmt.Sprintf("%s:%d:%s", in.MessageID, step, call.ID))
			return w.boundOutput(rc, in, step, call, r, terminal(err))
		case prepareErr == nil && w.deps.MCP != nil:
			auth, err := w.deps.auth(rc, in.SubmitRequest, settings)
			if err != nil {
				return agentloop.ToolResult{}, err
			}
			opts := agentloop.ToolExecutionOptions{Approved: required}
			if store, ok := w.deps.Store.(MCPAttachmentStore); ok {
				opts.StageAttachment = func(ctx context.Context, block mcp.ContentBlock) (agentloop.AttachmentRef, error) {
					return store.StageMCPAttachment(ctx, in.SubmitRequest, block)
				}
			}
			r, err := w.deps.MCP.Execute(rc, prepared, auth, opts)
			return w.boundOutput(rc, in, step, call, r, terminal(err))
		case w.deps.GuildTools != nil:
			r, err := w.deps.GuildTools.Execute(rc, in.SubmitRequest, call)
			return w.boundOutput(rc, in, step, call, r, terminal(err))
		default:
			return toolError("tool is unavailable"), nil
		}
	}, restate.WithName("execute-tool-"+call.Name), restate.WithMaxRetryAttempts(1))
	return out, nil, err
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
	case "project_status", "project_read":
		return "guild-machine"
	case "project_write", "project_edit", "project_exec":
		return "guild-machine-write"
	default:
		return "guild-tools"
	}
}

func isSandboxTool(name string) bool {
	switch name {
	case "bash", "read_file", "write_file", "edit_file", "list_files", "search_files", "upload_file", "stage_attachment":
		return true
	}
	return false
}

func (w *TurnWorkflow) approve(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, step int, call agentloop.ToolCall, stop restate.DurablePromise[bool], forceHuman bool) (bool, error) {
	id := eventID(in.MessageID, step, call.ID, "approval")
	var arguments any
	if err := json.Unmarshal([]byte(call.Arguments), &arguments); err != nil {
		return false, err
	}
	_, argsHash, err := machines.ArgsHash(arguments)
	if err != nil {
		return false, err
	}
	mode := settings.Approval.EffectiveMode(call.Name)
	if in.Unattended {
		switch in.SubagentApprovalMode {
		case "auto_deny":
			mode = "deny"
		case "judge_or_deny":
			mode = "approve_for_me"
		}
	}
	waitForMember := !in.Unattended && mode != "deny" && mode != "never" &&
		(forceHuman || (mode != "full_access" && mode != "allow"))

	var decision ApprovalDecision
	if !forceHuman && (mode == "full_access" || mode == "allow") {
		decision.Approved = true
	}
	if !forceHuman && mode == "approve_for_me" && w.deps.ApprovalJudgeModel != "" {
		verdict, _ := restate.Run(ctx, func(rc restate.RunContext) (*agentloop.JudgeVerdict, error) {
			auth, err := w.deps.auth(rc, in.SubmitRequest, settings)
			if err != nil {
				return nil, err
			}
			req := agentloop.LLMStepRequest{Model: w.deps.ApprovalJudgeModel, Protocol: agentloop.OpenAIChat, ChatID: in.ChatID, TurnID: in.MessageID}
			outcome, err := agentloop.JudgeToolApproval(rc, func(ctx context.Context, step agentloop.LLMStepRequest) (agentloop.LLMStepResult, error) {
				return w.deps.llm(in.SubmitRequest).Step(ctx, step, auth, nil, nil)
			}, req, call.Name, call.Arguments, settings.ApprovalPolicyPrompt)
			return outcome, terminal(err)
		}, restate.WithName("judge-tool-approval"), restate.WithMaxRetryAttempts(3))
		if verdict != nil {
			decision.Approved = verdict.Approve
		}
	}
	chat, callID, subagentID := in.ChatID, id, ""
	payload := map[string]any{"type": "approval_request", "name": call.Name, "arguments": call.Arguments, "args_hash": argsHash, "tool_call_id": call.ID}
	if !decision.Approved && waitForMember && in.SubagentID != "" && in.ApprovalChatID != "" {
		chat, subagentID = in.ApprovalChatID, in.SubagentID
		payload["subagent_run_id"], payload["child_chat_id"] = in.SubagentID, in.ChatID
	}
	payload["call_id"] = callID
	if err := w.deps.events(ctx, chat, "persist-approval-request", Event{ID: id, Type: "approval_request", RunID: in.MessageID,
		ApprovalSubagentID: subagentID, Payload: payload}); err != nil {
		return false, err
	}
	decision.CallID = callID
	if !decision.Approved && waitForMember {
		future := restate.Promise[ApprovalDecision](ctx, "approval:"+callID)
		decision, _ = waitInteraction(ctx, future, future.Result, stop, w.cfg.InteractionTimeout)
	}
	return decision.Approved, w.deps.events(ctx, chat, "persist-approval-decision", Event{ID: threads.KagentEventID("approval-decision:" + chat + ":" + callID), Type: "approval_decision", RequestEventID: id,
		ApprovalSubagentID: subagentID, Payload: map[string]any{"type": "approval_decision", "call_id": callID, "approved": decision.Approved}})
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
	Choices  []string `json:"choices,omitempty"`
	Multiple *bool    `json:"multiple,omitempty"`
}

func normalizeQuestions(raw string) ([]userQuestion, error) {
	var args struct {
		Questions []struct {
			userQuestion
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
		q := item.userQuestion
		if q.Question == "" {
			q.Question = item.Prompt
		}
		q.Question = strings.TrimSpace(q.Question)
		if q.Question == "" {
			return nil, fmt.Errorf("ask_user questions[%d].question must contain non-empty text", i)
		}
		if q.Choices == nil {
			q.Choices = item.Options
		}
		if q.Multiple == nil {
			q.Multiple = item.MultiSelect
		}
		for j, choice := range q.Choices {
			q.Choices[j] = strings.TrimSpace(choice)
			if q.Choices[j] == "" {
				return nil, fmt.Errorf("ask_user questions[%d].choices[%d] must contain non-empty text", i, j)
			}
		}
		questions = append(questions, q)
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
	if err := w.deps.events(ctx, in.ChatID, "persist-question-request", Event{ID: id, Type: "question_request", Payload: payload}); err != nil {
		return agentloop.ToolResult{}, err
	}
	future := restate.Promise[QuestionAnswer](ctx, "question:"+id)
	answer, err := waitInteraction(ctx, future, future.Result, stop, w.cfg.InteractionTimeout)
	if err != nil {
		return toolError(err.Error()), nil
	}
	if err := w.deps.events(ctx, in.ChatID, "persist-question-answer", Event{ID: eventID(id, "answer"), Type: "question_answer",
		Payload: map[string]any{"type": "question_answer", "request_id": id, "answers": answer.Answers}}); err != nil {
		return agentloop.ToolResult{}, err
	}
	raw, err := json.Marshal(answer.Answers)
	return agentloop.ToolResult{Content: string(raw)}, err
}

func (w *TurnWorkflow) boundOutput(ctx context.Context, in TurnInput, step int, call agentloop.ToolCall, out agentloop.ToolResult, err error) (agentloop.ToolResult, error) {
	if err != nil {
		return out, err
	}
	if len(out.Content) > 64<<10 {
		if store, ok := w.deps.Store.(ToolArtifactStore); ok {
			ref, err := store.SpillToolOutput(ctx, in.SubmitRequest, call, eventID(in.MessageID, step, call.ID, "artifact"), out.Content)
			if err != nil {
				return out, err
			}
			if ref.ID != "" {
				// Tool artifacts are referenced in the text. Attachment parts are hydrated
				// separately and refer only to rows in attachments.
				ref.Modality = "artifact"
				out.Attachments = append(out.Attachments, ref)
			}
		}
	}
	out.Content = agentloop.BoundToolResultForHistory(out.Content)
	return out, nil
}
