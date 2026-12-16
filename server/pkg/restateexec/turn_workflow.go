package restateexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/runtime"
	"guild.dev/server/pkg/threads"
)

type modelStep struct {
	agentloop.LLMStepResult
	CompletedAt time.Time
}

type TurnWorkflow struct {
	deps Deps
	cfg  Config
}

func terminal(err error) error {
	var permanent *agentloop.PermanentError
	if errors.As(err, &permanent) {
		return restate.ToTerminalError(err)
	}
	return err
}

func (d Deps) auth(ctx context.Context, in SubmitRequest, settings TurnSettings) (agentloop.CallerAuth, error) {
	identity := gateway.CallerIdentity{OrgID: in.OrgID, UserID: in.UserID, ChatID: in.ChatID, SubagentRunID: in.SubagentID}
	if store, ok := d.Store.(GatewayCallerStore); ok {
		var err error
		identity, err = store.GatewayCaller(ctx, in)
		if err != nil {
			return agentloop.CallerAuth{}, err
		}
	}
	if p := in.Principal; p != nil && (p.IsBot || p.Role == "bot" || p.PrincipalKind == "bot" || p.PrincipalKind == "workload") {
		identity.IsBot = true
	}
	identity.ToolAllowlist = settings.Policy.ToolAllowlist
	identity.ToolDenylist = settings.Policy.ToolDenylist
	if in.ProfileID != nil {
		identity.ProfileID = *in.ProfileID
	}
	return agentloop.CallerAuth{CallerIdentity: identity, InternalKey: d.GatewayKey, RunID: in.MessageID, Unattended: in.Unattended}, nil
}

func (w *TurnWorkflow) ResolveApproval(ctx restate.WorkflowSharedContext, in ApprovalDecision) error {
	promise := restate.Promise[ApprovalDecision](ctx, "approval:"+in.CallID)
	existing, err := promise.Peek()
	if err != nil || existing.CallID != "" {
		return err
	}
	return promise.Resolve(in)
}
func (w *TurnWorkflow) AnswerQuestion(ctx restate.WorkflowSharedContext, in QuestionAnswer) error {
	return restate.Promise[QuestionAnswer](ctx, "question:"+in.QuestionID).Resolve(in)
}
func (w *TurnWorkflow) SignalStop(ctx restate.WorkflowSharedContext) error {
	stop := restate.Promise[bool](ctx, "stop")
	value, err := stop.Peek()
	if err != nil || value {
		return err
	}
	return stop.Resolve(true)
}
func (w *TurnWorkflow) GetStatus(ctx restate.WorkflowSharedContext) (TurnStatus, error) {
	return restate.Get[TurnStatus](ctx, "status")
}

func userEvent(id, text string, ids []string) Event {
	refs := make([]agentloop.AttachmentRef, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, agentloop.AttachmentRef{ID: id})
	}
	return Event{ID: id, Type: "user_message", Payload: map[string]any{"type": "user_message", "content": text, "attachments": refs}}
}
func userMessage(text string, ids []string) agentloop.ModelMessage {
	msg := agentloop.ModelMessage{Role: "user", Text: text}
	for _, id := range ids {
		msg.Parts = append(msg.Parts, agentloop.ContentPart{Type: "attachment", Attachment: &agentloop.AttachmentRef{ID: id}})
	}
	return msg
}
func userMessageWithRefs(text string, refs []agentloop.AttachmentRef) agentloop.ModelMessage {
	msg := agentloop.ModelMessage{Role: "user", Text: text}
	for i := range refs {
		ref := refs[i]
		msg.Parts = append(msg.Parts, agentloop.ContentPart{Type: "attachment", Attachment: &ref})
	}
	return msg
}
func (w *TurnWorkflow) resolveUserMessage(ctx restate.WorkflowContext, chat, text string, ids []string) (agentloop.ModelMessage, error) {
	if len(ids) == 0 {
		return userMessage(text, nil), nil
	}
	store, ok := w.deps.Store.(AttachmentMetadataStore)
	if !ok {
		return userMessage(text, ids), nil
	}
	refs, err := restate.Run(ctx, func(rc restate.RunContext) ([]agentloop.AttachmentRef, error) {
		return store.ResolveAttachments(rc, chat, ids)
	}, restate.WithName("resolve-attachments"), restate.WithMaxRetryAttempts(3))
	if err != nil {
		return agentloop.ModelMessage{}, err
	}
	if len(refs) == 0 {
		return userMessage(text, ids), nil
	}
	return userMessageWithRefs(text, refs), nil
}
func (w *TurnWorkflow) appendResolvedSteers(ctx restate.WorkflowContext, chat string, messages []agentloop.ModelMessage, steers []SteerInput) ([]agentloop.ModelMessage, error) {
	for _, steer := range steers {
		msg, err := w.resolveUserMessage(ctx, chat, steer.Text, steer.AttachmentIDs)
		if err != nil {
			return nil, err
		}
		messages = append(messages, msg)
	}
	return messages, nil
}
func appendSteers(messages []agentloop.ModelMessage, steers []SteerInput) []agentloop.ModelMessage {
	for _, steer := range steers {
		messages = append(messages, userMessage(steer.Text, steer.AttachmentIDs))
	}
	return messages
}
func eventID(turn string, parts ...any) string {
	raw, _ := json.Marshal(parts)
	return threads.RuntimeEventID(turn + ":" + string(raw))
}
func (d Deps) events(ctx restate.WorkflowContext, chat, name string, events ...Event) error {
	for i := range events {
		events[i].Payload["run_id"] = restate.Key(ctx)
	}
	return runWrite(ctx, name, func(rc restate.RunContext) error { return d.Store.Events(rc, chat, events) })
}
func (w *TurnWorkflow) phase(ctx restate.WorkflowContext, in TurnInput, phase string) {
	restate.Set(ctx, "status", TurnStatus{ChatID: in.ChatID, Phase: phase})
	if w.deps.Live == nil {
		return
	}
	_ = restate.RunVoid(ctx, func(rc restate.RunContext) error {
		chunk := agentloop.LiveChunk{ChatID: in.ChatID, TurnID: in.MessageID, Kind: agentloop.LivePhase, Phase: phase}
		switch phase {
		case "completed", "failed", "cancelled":
			chunk.Kind = agentloop.LiveDone
		}
		_ = w.deps.Live.Publish(rc, chunk)
		return nil
	}, restate.WithName("live-phase-"+phase), restate.WithMaxRetryAttempts(1))
}

func (w *TurnWorkflow) Run(ctx restate.WorkflowContext, in TurnInput) (TurnResult, error) {
	in.MessageID = restate.Key(ctx)
	result := TurnResult{TurnID: in.MessageID, Status: "completed", Messages: in.Messages, Occupancy: in.Occupancy, Sandbox: in.Sandbox}
	var settings TurnSettings
	var err error
	if in.Text != "" || len(in.AttachmentIDs) > 0 {
		err = w.deps.events(ctx, in.ChatID, "persist-user-message", userEvent(in.MessageID, in.Text, in.AttachmentIDs))
		if err == nil {
			var msg agentloop.ModelMessage
			msg, err = w.resolveUserMessage(ctx, in.ChatID, in.Text, in.AttachmentIDs)
			if err == nil {
				result.Messages = append(result.Messages, msg)
			}
		}
	}
	w.phase(ctx, in, "starting")
	if err == nil {
		settings, err = w.settings(ctx, in)
	}
	var children []childInvocation
	var settled bool
	if err == nil {
		in.EgressProfile = settings.EgressProfile
		if settings.Principal != nil {
			in.Principal = settings.Principal
		}
		settled, err = w.loop(ctx, in, settings, &result, &children)
	}
	if err != nil {
		result.Status, result.Error = "failed", err.Error()
		if e := restate.AsTerminalError(err); e != nil && (e.Code() == 409 || e.Code() == 499) {
			result.Status = "cancelled"
		}
	}
	if result.Status != "completed" {
		for _, child := range children {
			restate.ObjectSend(ctx, chatService, child.chat, "RequestStop").Send(child.turn)
		}
	}
	if in.Ephemeral && result.Sandbox.ActorName != "" && w.deps.Sandbox != nil {
		ref := result.Sandbox
		_ = restate.RunVoid(ctx, func(rc restate.RunContext) error { return w.deps.Sandbox.Delete(rc, ref) },
			restate.WithName("delete-ephemeral-actor"), restate.WithMaxRetryAttempts(1))
		result.Sandbox = SandboxRef{}
	}
	if !settled {
		commit, err := restate.Object[CommitResult](ctx, chatService, in.ChatID, "CommitTurnResult").Request(result)
		if err != nil {
			return result, err
		}
		if commit.Status != "" {
			result.Status = commit.Status
		}
	}
	w.phase(ctx, in, result.Status)
	if result.Status == "completed" && in.SubagentID == "" && (in.Kind == "" || in.Kind == "user_message") {
		if store, ok := w.deps.Store.(ThreadTitleStore); ok {
			_ = restate.RunVoid(ctx, func(rc restate.RunContext) error {
				return store.NameThread(rc, in.SubmitRequest, func(ctx context.Context, first string) string {
					return w.generateTitle(ctx, in.SubmitRequest, settings, first)
				})
			}, restate.WithName("name-thread"), restate.WithMaxRetryAttempts(3))
		}
	}
	result.Messages = nil
	if w.deps.Telemetry != nil || w.deps.Push != nil {
		restate.WorkflowSend(ctx, turnService, in.MessageID, "RunPostTurnHooks").Send(PostTurnInput{Turn: in.SubmitRequest, Result: result})
	}
	return result, nil
}

func (w *TurnWorkflow) generateTitle(ctx context.Context, in SubmitRequest, settings TurnSettings, first string) string {
	var client *http.Client
	if w.deps.TitleModel != nil && w.deps.LLM != nil {
		auth, err := w.deps.auth(ctx, in, settings)
		if err != nil {
			return runtime.DeriveTitleFromMessage(first)
		}
		client = runtime.NewGatewayAuthHTTPClient(w.deps.LLM.HTTPClient, w.deps.TitleModel.URL,
			12*time.Second, false, auth.InternalKey, []string{w.deps.LLM.BaseURL}, auth.CallerIdentity)
	}
	title, err := runtime.GenerateThreadTitle(ctx, first, w.deps.TitleModel, client)
	if err != nil || title == "" {
		return runtime.DeriveTitleFromMessage(first)
	}
	return title
}

func (w *TurnWorkflow) settings(ctx restate.WorkflowContext, in TurnInput) (TurnSettings, error) {
	return restate.Run(ctx, func(rc restate.RunContext) (TurnSettings, error) {
		settings, err := w.deps.Store.Settings(rc, in.SubmitRequest)
		if err != nil {
			return settings, err
		}
		if w.deps.Prompt != nil {
			sections, err := w.deps.Prompt.Sections(rc, in.SubmitRequest)
			if err != nil {
				return settings, err
			}
			settings.Sections = sections
		}
		for _, executor := range []any{w.deps.GuildTools, w.deps.Machine} {
			if provider, ok := executor.(ToolDefinitionProvider); ok {
				tools, err := provider.ToolDefinitions(rc, in.SubmitRequest)
				if err != nil {
					return settings, err
				}
				settings.Tools = append(settings.Tools, tools...)
			}
		}
		return settings, nil
	}, restate.WithName("resolve-turn-settings"), restate.WithMaxRetryAttempts(3))
}

func (w *TurnWorkflow) CleanupSandbox(ctx restate.WorkflowSharedContext, ref SandboxRef) error {
	if w.deps.Sandbox == nil || !ref.Ephemeral || ref.ActorName == "" {
		return nil
	}
	return restate.RunVoid(ctx, func(rc restate.RunContext) error { return w.deps.Sandbox.Delete(rc, ref) },
		restate.WithName("delete-cancelled-ephemeral-actor"), restate.WithMaxRetryAttempts(1))
}

func (w *TurnWorkflow) RunPostTurnHooks(ctx restate.WorkflowSharedContext, post PostTurnInput) error {
	in, result := TurnInput{SubmitRequest: post.Turn}, post.Result
	return restate.RunVoid(ctx, func(rc restate.RunContext) error {
		if w.deps.Telemetry != nil {
			w.deps.Telemetry.TurnEnded(rc, in.SubmitRequest, result)
		}
		if w.deps.Push != nil && !in.Ephemeral {
			w.deps.Push.OnTurnEnded(rc, in.SubmitRequest, result)
		}
		return nil
	}, restate.WithName("post-turn-hooks"), restate.WithMaxRetryAttempts(1))
}

func hookInput(in TurnInput) agentloop.HookInput {
	principal := agentloop.HookPrincipal{UserID: in.UserID, PrincipalKind: "user"}
	if p := in.Principal; p != nil {
		principal = agentloop.HookPrincipal{UserID: p.UserID, PrincipalKind: p.PrincipalKind, Email: p.Email,
			Role: p.Role, Teams: p.Teams, CanonicalID: p.CanonicalID, Roles: p.OIDCRoles}
	}
	return agentloop.HookInput{OrgID: in.OrgID, ThreadID: in.ChatID, TurnID: in.MessageID, SubagentRunID: in.SubagentID, UserText: in.Text,
		Principal: principal}
}

func (w *TurnWorkflow) loop(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, result *TurnResult, children *[]childInvocation) (bool, error) {
	if w.deps.LLM == nil {
		return false, badRequest("model gateway is unavailable", 503)
	}
	if w.deps.Hooks != nil {
		w.phase(ctx, in, "recalling_memory")
		recall, err := restate.Run(ctx, func(rc restate.RunContext) (string, error) {
			events := []agentloop.HookEvent{"before_turn"}
			if in.StartSession {
				events = []agentloop.HookEvent{"on_session_start", "before_turn"}
			}
			hooks, err := w.deps.loadHooks(rc, in.SubmitRequest)
			if err != nil {
				return "", err
			}
			return w.deps.Hooks.RunRecallHooks(rc, &hooks, hookInput(in), events...)
		}, restate.WithName("recall-hooks"), restate.WithMaxRetryAttempts(1))
		if err != nil {
			return false, err
		}
		settings.Sections.RecalledMemory = recall
	}
	var catalog agentloop.ToolCatalog
	if w.deps.MCP != nil {
		found, err := restate.Run(ctx, func(rc restate.RunContext) (agentloop.ToolCatalog, error) {
			auth, err := w.deps.auth(rc, in.SubmitRequest, settings)
			if err != nil {
				return agentloop.ToolCatalog{}, err
			}
			reserved := make([]string, 0, len(settings.Tools))
			for _, tool := range settings.Tools {
				reserved = append(reserved, tool.Name)
			}
			result, err := w.deps.MCP.Discover(rc, auth, settings.Policy, "", reserved...)
			return result, terminal(err)
		}, restate.WithName("discover-mcp-tools"), restate.WithMaxRetryAttempts(3))
		if err != nil {
			return false, err
		}
		catalog = found
	}
	result.Occupancy.ContextLimit = settings.ContextLimit
	result.Occupancy.Model = settings.Model
	stop := restate.Promise[bool](ctx, "stop")
	for step := 1; w.cfg.MaxSteps <= 0 || step <= w.cfg.MaxSteps; step++ {
		drain, drainErr := restate.Object[DrainResult](ctx, chatService, in.ChatID, "DrainSteers").Request(in.MessageID)
		if drainErr != nil {
			return false, drainErr
		}
		if drain.StopRequested {
			result.Status = "cancelled"
			return false, nil
		}
		var steerErr error
		result.Messages, steerErr = w.appendResolvedSteers(ctx, in.ChatID, result.Messages, drain.Steers)
		if steerErr != nil {
			return false, steerErr
		}
		if agentloop.ShouldCompact(result.Occupancy, result.Messages) {
			w.phase(ctx, in, "compacting")
			if err := w.deps.compact(ctx, in, settings, result, step, agentloop.CompactProactive); err != nil {
				return false, err
			}
		}
		w.phase(ctx, in, "working")
		llm, err := w.modelStep(ctx, in, settings, catalog, result.Messages, step, "")
		if err != nil {
			return false, err
		}
		if llm.Overflow {
			w.phase(ctx, in, "compacting")
			if err := w.deps.compact(ctx, in, settings, result, step, agentloop.CompactOverflow); err != nil {
				return false, err
			}
			llm, err = w.modelStep(ctx, in, settings, catalog, result.Messages, step, "-overflow-retry")
			if err != nil {
				return false, err
			}
			if llm.Overflow {
				return false, badRequest("model context still overflows after compaction", 422)
			}
		}
		addUsage(&result.Usage, llm.Usage)
		result.Occupancy.Tokens = llm.ContextTokens
		if result.Occupancy.Tokens <= 0 {
			result.Occupancy.Tokens = agentloop.EstimateHistoryTokens(result.Messages)
		}
		result.Occupancy.UpdatedAt = llm.CompletedAt
		result.Text = llm.Text
		if err := w.commitStep(ctx, in, step, llm.LLMStepResult); err != nil {
			return false, err
		}
		result.Messages = append(result.Messages, agentloop.ModelMessage{Role: "assistant", Text: llm.Text, Thinking: llm.Thinking, ToolCalls: llm.ToolCalls})
		if llm.Interrupted {
			for _, call := range llm.ToolCalls {
				result.Messages = append(result.Messages, agentloop.ModelMessage{Role: "tool", ToolCallID: call.ID, Name: call.Name, Text: "Tool execution was interrupted before a result was recorded.", IsError: true})
			}
			result.Status = "cancelled"
			return false, nil
		}
		if llm.Truncated {
			for _, call := range llm.ToolCalls {
				result.Messages = append(result.Messages, agentloop.ModelMessage{Role: "tool", ToolCallID: call.ID, Name: call.Name, Text: "Tool execution was skipped because the model response was truncated.", IsError: true})
			}
			result.Status = "failed"
			result.Error = "output_truncated: model response reached maximum output token limit (truncated)"
			return false, nil
		}
		if len(llm.ToolCalls) == 0 {
			commit, err := restate.Object[CommitResult](ctx, chatService, in.ChatID, "CommitTurnResult").Request(*result)
			if err != nil {
				return false, err
			}
			if commit.Settled {
				if commit.Status != "" {
					result.Status = commit.Status
				}
				return true, nil
			}
			var steerErr error
			result.Messages, steerErr = w.appendResolvedSteers(ctx, in.ChatID, result.Messages, commit.Steers)
			if steerErr != nil {
				return false, steerErr
			}
			continue
		}
		if err := w.runTools(ctx, in, settings, catalog, result, step, llm.ToolCalls, stop, children); err != nil {
			return false, err
		}
	}
	return false, badRequest("turn reached its model step limit", 422)
}

func addUsage(total *agentloop.Usage, u agentloop.Usage) {
	total.InputTokens += u.InputTokens
	total.OutputTokens += u.OutputTokens
	total.ReasoningTokens += u.ReasoningTokens
	total.CachedTokens += u.CachedTokens
	total.TotalTokens += u.TotalTokens
	if u.Model != "" {
		total.Model = u.Model
	}
}

func (w *TurnWorkflow) modelStep(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, catalog agentloop.ToolCatalog, messages []agentloop.ModelMessage, step int, suffix string) (modelStep, error) {
	sections := settings.Sections
	sections.DeferredTools = catalog.DeferredCatalogPrompt()
	prompt := agentloop.AssembleSystemPrompt(settings.SystemPrompt, sections)
	if prompt != "" {
		messages = append([]agentloop.ModelMessage{{Role: "system", Text: prompt}}, messages...)
	}
	tools := slices.Clone(settings.Tools)
	if w.deps.Sandbox != nil {
		tools = append(tools, sandboxTools...)
	}
	tools = slices.DeleteFunc(tools, func(tool agentloop.ToolDef) bool {
		if isBuiltinTool(tool.Name) {
			return in.ChildToolPolicy != nil && !in.ChildToolPolicy.Allows("", tool.Name)
		}
		return !settings.Policy.Allows(localMCPServer(tool.Name), tool.Name)
	})
	tools = append(tools, catalog.ToolDefs()...)
	req := agentloop.LLMStepRequest{ChatID: in.ChatID, TurnID: in.MessageID, Step: step, Model: settings.Model, Protocol: settings.Protocol, Messages: messages, Tools: tools, MaxOutputTokens: settings.MaxOutputTokens}
	return restate.Run(ctx, func(rc restate.RunContext) (modelStep, error) {
		bounded, cancel := context.WithTimeout(rc, 5*time.Minute)
		defer cancel()
		batch, flush := newStepPublisher(w.deps.Live)
		defer flush(bounded)
		var stop <-chan struct{}
		if w.deps.Stops != nil {
			ch, release := w.deps.Stops.Watch(in.MessageID)
			defer release()
			stop = ch
		}
		auth, err := w.deps.auth(rc, in.SubmitRequest, settings)
		if err != nil {
			return modelStep{}, err
		}
		result, err := w.deps.llm(in.SubmitRequest).Step(bounded, req, auth, batch, stop)
		return modelStep{LLMStepResult: result, CompletedAt: time.Now().UTC()}, terminal(err)
	}, restate.WithName(fmt.Sprintf("llm-step-%d%s", step, suffix)), restate.WithMaxRetryAttempts(3))
}

func (w *TurnWorkflow) commitStep(ctx restate.WorkflowContext, in TurnInput, step int, llm agentloop.LLMStepResult) error {
	blocks := make([]map[string]any, 0, len(llm.ToolCalls)+2)
	if llm.Thinking != "" {
		blocks = append(blocks, map[string]any{"type": "reasoning", "text": llm.Thinking})
	}
	if llm.Text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": llm.Text})
	}
	for _, call := range llm.ToolCalls {
		blocks = append(blocks, map[string]any{"type": "tool_call", "id": call.ID, "name": call.Name, "arguments": call.Arguments})
	}

	msg := Event{ID: eventID(in.MessageID, step, "assistant"), Type: "assistant_message", Payload: map[string]any{
		"type": "assistant_message", "step": step, "blocks": blocks, "turn": in.Number, "model": llm.Model, "usage": map[string]int64{"tokens_in": llm.Usage.InputTokens, "tokens_out": llm.Usage.OutputTokens}, "interrupted": llm.Interrupted}}
	return w.deps.events(ctx, in.ChatID, fmt.Sprintf("pg-step-%d", step), msg)
}

func waitInteraction[T any](ctx restate.WorkflowContext, future restate.Future, result func() (T, restate.TerminalError), stop restate.DurablePromise[bool], timeout time.Duration) (T, error) {
	var zero T
	timer := restate.After(ctx, timeout)
	winner, err := restate.WaitFirst(ctx, future, stop, timer)
	if err != nil {
		return zero, err
	}
	if winner == stop {
		return zero, badRequest("turn cancelled", 409)
	}
	if winner == timer {
		return zero, badRequest("interaction timed out", 408)
	}
	return result()
}

func (d Deps) loadHooks(ctx context.Context, in SubmitRequest) (agentloop.HooksConfig, error) {
	if store, ok := d.Store.(HookStore); ok {
		return store.Hooks(ctx, in)
	}
	return agentloop.HooksConfig{}, nil
}

func (d Deps) llm(in SubmitRequest) *agentloop.LLMClient {
	client := *d.LLM
	if d.HydrateAttachment != nil {
		client.Hydrate = func(ctx context.Context, id string) ([]byte, string, error) { return d.HydrateAttachment(ctx, in, id) }
	}
	return &client
}
