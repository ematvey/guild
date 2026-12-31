package restateexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/machines"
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
	promise := restate.Promise[QuestionAnswer](ctx, "question:"+in.QuestionID)
	existing, err := promise.Peek()
	if err != nil || existing.QuestionID != "" {
		return err
	}
	return promise.Resolve(in)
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

func userEvent(id, text string, ids []string, spaceRefs ...SpaceRef) Event {
	refs := make([]agentloop.AttachmentRef, 0, len(ids))
	for _, id := range ids {
		refs = append(refs, agentloop.AttachmentRef{ID: id})
	}
	payload := map[string]any{"type": "user_message", "content": text, "attachments": refs}
	if len(spaceRefs) > 0 {
		payload["space_refs"] = spaceRefs
	}
	return Event{ID: id, Type: "user_message", Payload: payload}
}
func turnUserEvent(in SubmitRequest) Event {
	ev := userEvent(in.MessageID, in.Text, in.AttachmentIDs, in.SpaceRefs...)
	if in.Kind != "" && in.Kind != "user_message" {
		ev.Payload["automated"] = true
		ev.Payload["trigger_source"] = in.Kind
	} else if in.SubagentID != "" {
		ev.Payload["automated"] = true
		ev.Payload["trigger_source"] = "subagent"
	}
	return ev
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
func systemEvent(id, content string) Event {
	return Event{
		ID:      threads.RuntimeEventID("system:" + id),
		Type:    "system_message",
		Payload: map[string]any{"type": "system_message", "content": content},
	}
}
func (w *TurnWorkflow) appendResolvedSteers(ctx restate.WorkflowContext, chat string, messages []agentloop.ModelMessage, steers []SteerInput) ([]agentloop.ModelMessage, error) {
	var events []Event
	for _, steer := range steers {
		if steer.Internal {
			events = append(events, systemEvent(steer.ID, steer.Text))
		} else {
			events = append(events, userEvent(steer.ID, steer.Text, steer.AttachmentIDs))
		}
	}
	if len(events) > 0 {
		if err := w.deps.events(ctx, chat, "persist-steers", events...); err != nil {
			return nil, err
		}
	}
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
	if err := d.flushEventSink(ctx, chat); err != nil {
		return err
	}
	return runWrite(ctx, name, func(rc restate.RunContext) error { return d.Store.Events(rc, chat, events) })
}
func (d Deps) sinkEvents(ctx restate.WorkflowContext, chat string, events ...Event) {
	if len(events) == 0 {
		return
	}
	restate.ObjectSend(ctx, eventSinkService, chat, "Persist").Send(events)
}
func (d Deps) flushEventSink(ctx restate.WorkflowContext, chat string) error {
	_, err := restate.Object[restate.Void](ctx, eventSinkService, chat, "Flush").Request(restate.Void{})
	return err
}
func (w *TurnWorkflow) phase(ctx restate.WorkflowContext, in TurnInput, phase string) {
	w.phaseStep(ctx, in, 0, phase)
}

func (w *TurnWorkflow) phaseStep(ctx restate.WorkflowContext, in TurnInput, step int, phase string) {
	restate.Set(ctx, "status", TurnStatus{ChatID: in.ChatID, Phase: phase})
	if w.deps.Live == nil {
		return
	}
	_ = restate.RunVoid(ctx, func(rc restate.RunContext) error {
		chunk := agentloop.LiveChunk{ChatID: in.ChatID, TurnID: in.MessageID, Step: step, Kind: agentloop.LivePhase, Phase: phase}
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
	startedAt, _ := restate.Run(ctx, func(restate.RunContext) (time.Time, error) { return time.Now().UTC(), nil },
		restate.WithName("turn-started-at"), restate.WithMaxRetryAttempts(1))
	result := TurnResult{TurnID: in.MessageID, Status: "completed", Messages: in.Messages, Occupancy: in.Occupancy, Sandbox: in.Sandbox, StartedAt: startedAt}
	var settings TurnSettings
	var err error
	if in.Text != "" || len(in.AttachmentIDs) > 0 {
		if in.Kind == "subagent_result" {
			w.deps.sinkEvents(ctx, in.ChatID, systemEvent(in.MessageID, in.Text))
		} else {
			w.deps.sinkEvents(ctx, in.ChatID, turnUserEvent(in.SubmitRequest))
		}
		var msg agentloop.ModelMessage
		msg, err = w.resolveUserMessage(ctx, in.ChatID, in.Text, in.AttachmentIDs)
		if err == nil {
			result.Messages = append(result.Messages, msg)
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
		if settings.ProfileID != "" && (in.ProfileID == nil || *in.ProfileID == "") {
			profileID := settings.ProfileID
			in.ProfileID = &profileID
		}
		if settings.ProfileSlug != "" {
			in.ProfileSlug = settings.ProfileSlug
		}
		if settings.SubagentRole != "" {
			in.SubagentRole = settings.SubagentRole
		}
		if in.SubagentID == "" && (in.Kind == "" || in.Kind == "user_message") {
			if _, ok := w.deps.Store.(ThreadTitleStore); ok {
				restate.WorkflowSend(ctx, turnService, in.MessageID, "NameThread").Send(NameThreadInput{Turn: in.SubmitRequest, Settings: settings})
			}
		}
		if settings.RuntimeKind == "external_harness" {
			if w.deps.ExternalHarness == nil {
				err = restate.ToTerminalError(fmt.Errorf("external harness runner is not configured on this worker"), restate.WithErrorCode(restate.Code(503)))
			} else {
				settled, err = w.runExternalHarness(ctx, in, settings, &result)
			}
		} else {
			settled, err = w.loop(ctx, in, settings, &result, &children)
		}
	}
	if err != nil {
		result.Status, result.Error = "failed", err.Error()
		if e := restate.AsTerminalError(err); e != nil && e.Code() == 499 {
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
			slog.Warn("thread title auth failed, falling back to derived title", "chat_id", in.ChatID, "err", err)
			return runtime.DeriveTitleFromMessage(first)
		}
		client = runtime.NewGatewayAuthHTTPClient(w.deps.LLM.HTTPClient, w.deps.TitleModel.URL,
			12*time.Second, false, auth.InternalKey, []string{w.deps.LLM.BaseURL}, auth.CallerIdentity)
	}
	title, err := runtime.GenerateThreadTitle(ctx, first, w.deps.TitleModel, client)
	if err != nil {
		slog.Warn("thread title generation failed, falling back to derived title", "chat_id", in.ChatID, "err", err)
		return runtime.DeriveTitleFromMessage(first)
	}
	if title == "" {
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

func (w *TurnWorkflow) NameThread(ctx restate.WorkflowSharedContext, in NameThreadInput) error {
	store, ok := w.deps.Store.(ThreadTitleStore)
	if !ok {
		return nil
	}
	return restate.RunVoid(ctx, func(rc restate.RunContext) error {
		return store.NameThread(rc, in.Turn, func(ctx context.Context, first string) string {
			return w.generateTitle(ctx, in.Turn, in.Settings, first)
		})
	}, restate.WithName("name-thread"), restate.WithMaxRetryAttempts(3))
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

func (w *TurnWorkflow) loop(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, result *TurnResult, children *[]childInvocation) (bool, error) {
	if w.deps.LLM == nil {
		return false, badRequest("model gateway is unavailable", 503)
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
			result, err := w.deps.MCP.Discover(rc, auth, settings.Policy, w.deps.traceparent(RootTraceID(in.SubmitRequest), in.MessageID), reserved...)
			return result, terminal(err)
		}, restate.WithName("discover-mcp-tools"), restate.WithMaxRetryAttempts(3))
		if err != nil {
			slog.Warn("mcp tool discovery failed; continuing without discovered MCP tools", "chat_id", in.ChatID, "err", err)
		} else {
			catalog = found
		}
	}
	result.Occupancy.ContextLimit = settings.ContextLimit
	result.Occupancy.Model = settings.Model
	stop := restate.Promise[bool](ctx, "stop")
	maxSteps := settings.EffectiveMaxSteps(w.cfg.MaxSteps)
	maxCostUSD := settings.EffectiveMaxCostUSD()
	var truncatedTextPrefix strings.Builder
	for step := 1; maxSteps <= 0 || step <= maxSteps; step++ {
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
		if agentloop.ShouldSwapAPECHead(result.Occupancy, result.Messages) {
			swap, swapErr := restate.Object[APECSwapResult](ctx, chatService, in.ChatID, "SwapAPECHead").Request(APECSwapRequest{
				Messages:     result.Messages,
				ContextLimit: result.Occupancy.ContextLimit,
			})
			if swapErr == nil && swap.Swapped {
				result.Messages = swap.Messages
				result.Occupancy.Tokens = swap.TokensAfter
			} else if agentloop.ShouldCompact(result.Occupancy, result.Messages) {
				w.phaseStep(ctx, in, step, "compacting")
				if err := w.deps.compact(ctx, in, settings, catalog, result, step, agentloop.CompactProactive); err != nil {
					slog.Warn("proactive compaction failed; proceeding without compaction", "chat_id", in.ChatID, "step", step, "err", err)
				}
			}
		} else if agentloop.ShouldCompact(result.Occupancy, result.Messages) {
			w.phaseStep(ctx, in, step, "compacting")
			if err := w.deps.compact(ctx, in, settings, catalog, result, step, agentloop.CompactProactive); err != nil {
				slog.Warn("proactive compaction failed; proceeding without compaction", "chat_id", in.ChatID, "step", step, "err", err)
			}
		}
		if err := w.ensureContextMessages(ctx, in, settings, catalog, result, step); err != nil {
			return false, err
		}
		w.phaseStep(ctx, in, step, "working")
		llm, err := w.modelStep(ctx, in, settings, catalog, result.Messages, result.StartedAt, step, "")
		if err != nil {
			return false, err
		}
		if llm.Overflow {
			w.phaseStep(ctx, in, step, "compacting")
			if err := w.deps.compact(ctx, in, settings, catalog, result, step, agentloop.CompactOverflow); err != nil {
				return false, err
			}
			if err := w.ensureContextMessages(ctx, in, settings, catalog, result, step); err != nil {
				return false, err
			}
			llm, err = w.modelStep(ctx, in, settings, catalog, result.Messages, result.StartedAt, step, "-overflow-retry")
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
		if llm.Truncated && len(llm.ToolCalls) == 0 && !llm.Interrupted {
			truncatedTextPrefix.WriteString(llm.Text)
			result.Text = truncatedTextPrefix.String()
			result.Messages = append(result.Messages, agentloop.ModelMessage{Role: "assistant", Text: llm.Text, Thinking: llm.Thinking})
			result.Messages = append(result.Messages, agentloop.ModelMessage{
				Role: "user",
				Text: "Your previous response was truncated at the output token limit. Continue directly from where you left off and finish the task.",
			})
			continue
		}
		stepToCommit := llm.LLMStepResult
		if truncatedTextPrefix.Len() > 0 {
			truncatedTextPrefix.WriteString(llm.Text)
			stepToCommit.Text = truncatedTextPrefix.String()
			truncatedTextPrefix.Reset()
		}
		result.Text = stepToCommit.Text
		if err := w.commitStep(ctx, in, step, stepToCommit); err != nil {
			return false, err
		}
		result.Messages = append(result.Messages, agentloop.ModelMessage{Role: "assistant", Text: llm.Text, Thinking: llm.Thinking, ToolCalls: llm.ToolCalls})
		if agentloop.ShouldStartAPECBackground(result.Occupancy, result.Messages) {
			restate.ObjectSend(ctx, chatService, in.ChatID, "ScheduleAPECBackground").Send(APECBackgroundTrigger{
				Turn:         in.SubmitRequest,
				Messages:     result.Messages,
				ContextLimit: result.Occupancy.ContextLimit,
				Model:        settings.Model,
				Protocol:     settings.Protocol,
			})
		}
		if llm.Interrupted {
			for _, call := range llm.ToolCalls {
				result.Messages = append(result.Messages, agentloop.ModelMessage{Role: "tool", ToolCallID: call.ID, Name: call.Name, Text: "Tool execution was interrupted before a result was recorded.", IsError: true})
			}
			result.Status = "cancelled"
			return false, nil
		}
		if llm.Truncated {
			if len(llm.ToolCalls) > 0 {
				for _, call := range llm.ToolCalls {
					result.Messages = append(result.Messages, agentloop.ModelMessage{
						Role:       "tool",
						ToolCallID: call.ID,
						Name:       call.Name,
						Text:       "Error: your response hit the maximum output token limit and was truncated before tool arguments completed. Split large edits, files, or commands into smaller incremental steps and continue.",
						IsError:    true,
					})
				}
				continue
			}
			// Pure text was truncated without tool calls; nudge the model to continue
			// rather than aborting the turn.
			result.Messages = append(result.Messages, agentloop.ModelMessage{
				Role: "user",
				Text: "Your previous response was truncated at the output token limit. Continue directly from where you left off and finish the task.",
			})
			continue
		}
		if maxCostUSD > 0 {
			if costUSD := computeModelCostUSD(settings, result.Usage); costUSD > maxCostUSD {
				for _, call := range llm.ToolCalls {
					result.Messages = append(result.Messages, agentloop.ModelMessage{
						Role:       "tool",
						ToolCallID: call.ID,
						Name:       call.Name,
						Text:       "Tool execution was skipped because the per-turn cost budget was exceeded.",
						IsError:    true,
					})
				}
				reason := fmt.Sprintf("turn cost ($%.4f) exceeded per-turn budget limit ($%.2f)", costUSD, maxCostUSD)
				return w.terminateLoop(ctx, in, result, step, "budget_exceeded", reason)
			}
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
			fillMissingToolResults(result, llm.ToolCalls, err.Error())
			return false, err
		}
		if call, count := agentloop.RepeatedToolCallStreak(result.Messages); count == 3 || count == 5 || count == 8 {
			content := agentloop.RepeatToolReminder(call, count)
			digest := agentloop.ContextDigest(content)
			const source = "repeat_tool_reminder"
			if !agentloop.HasContextMessage(result.Messages, source, digest) {
				message := agentloop.ContextModelMessage(source, digest, content)
				event := Event{
					ID:      eventID(in.MessageID, "context", step, len(result.Messages), source, digest),
					Type:    "context_message",
					RunID:   in.MessageID,
					Payload: map[string]any{"type": "context_message", "source": source, "digest": digest, "content": content},
				}
				w.deps.sinkEvents(ctx, in.ChatID, event)
				result.Messages = append(result.Messages, message)
			}
		}
	}
	reason := fmt.Sprintf("turn reached its model step limit (%d steps)", maxSteps)
	return w.terminateLoop(ctx, in, result, maxSteps, "max_steps_exceeded", reason)
}

func (w *TurnWorkflow) terminateLoop(ctx restate.WorkflowContext, in TurnInput, result *TurnResult, step int, code, reason string) (bool, error) {
	explanation := fmt.Sprintf("Stopped early (%s): %s", code, reason)
	payload := map[string]any{
		"type":                 "assistant_message",
		"step":                 step,
		"blocks":               []map[string]any{{"type": "text", "text": explanation}},
		"turn":                 in.Number,
		"circuit_breaker":      code,
		"circuit_breaker_note": reason,
	}
	event := Event{
		ID:           eventID(in.MessageID, "circuit-breaker", step, code),
		Type:         "assistant_message",
		RunID:        in.MessageID,
		AttachStaged: true,
		Payload:      payload,
	}
	if err := w.deps.events(ctx, in.ChatID, "persist-circuit-breaker", event); err != nil {
		return false, err
	}
	result.Messages = append(result.Messages, agentloop.ModelMessage{Role: "assistant", Text: explanation})
	result.Text = explanation
	result.Status = "failed"
	result.Error = fmt.Sprintf("%s: %s", code, reason)
	return false, nil
}

func extractStepToolResults(messages []agentloop.ModelMessage, calls []agentloop.ToolCall) []agentloop.ToolResult {
	results := make([]agentloop.ToolResult, len(calls))
	byID := make(map[string]agentloop.ToolResult, len(calls))
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "tool" {
			break
		}
		if _, seen := byID[messages[i].ToolCallID]; !seen {
			byID[messages[i].ToolCallID] = agentloop.ToolResult{
				Content: messages[i].Text,
				IsError: messages[i].IsError,
			}
		}
	}
	for i, call := range calls {
		results[i] = byID[call.ID]
	}
	return results
}

func addUsage(total *agentloop.Usage, u agentloop.Usage) {
	total.InputTokens += u.InputTokens
	total.OutputTokens += u.OutputTokens
	total.ReasoningTokens += u.ReasoningTokens
	total.CachedTokens += u.CachedTokens
	total.CacheWriteTokens += u.CacheWriteTokens
	total.TotalTokens += u.TotalTokens
	if u.Model != "" {
		total.Model = u.Model
	}
}

func buildRoutineGuidance(in SubmitRequest, startedAt time.Time) string {
	tz := strings.TrimSpace(in.RoutineTimezone)
	loc := time.UTC
	if tz != "" {
		if loaded, err := time.LoadLocation(tz); err == nil {
			loc = loaded
		} else {
			tz = "UTC"
		}
	} else {
		tz = "UTC"
	}
	delivery := strings.TrimSpace(in.RoutineDelivery)
	if delivery == "" {
		delivery = "thread"
	}

	var b strings.Builder
	b.WriteString("## Routine execution\n")
	if name := strings.TrimSpace(in.RoutineName); name != "" {
		fmt.Fprintf(&b, "- Routine: %s\n", name)
	}
	fmt.Fprintf(&b, "- Delivery mode: %s\n", delivery)
	if !startedAt.IsZero() {
		localTime := startedAt.In(loc)
		zone, _ := localTime.Zone()
		timeLabel := localTime.Format("Monday, 2006-01-02 15:04 MST")
		if zone != tz {
			timeLabel = fmt.Sprintf("%s (%s)", timeLabel, tz)
		}
		fmt.Fprintf(&b, "- Current local time: %s\n", timeLabel)
	} else {
		fmt.Fprintf(&b, "- Timezone: %s\n", tz)
	}
	b.WriteString("- Delivery rule: Your final assistant response is automatically delivered to the user's Guild thread. Do not send messages via external messaging services (such as Slack or email) unless the task explicitly names that service and destination. If the task indicates staying silent or there is nothing to report, reply with exactly `NO_REPLY` and nothing else so no message or notification is sent.")
	return b.String()
}

func applyHistoryGuidance(sections *agentloop.PromptSections, policy agentloop.ToolPolicy) {
	if policy.HistoryToolsDisabled() {
		sections.HistoryGuidance = ""
		return
	}
	if sections.HistoryGuidance != "" {
		return
	}
	if policy.Allows("guild-tools", "recent_threads") ||
		policy.Allows("guild-tools", "thread_search") ||
		policy.Allows("guild-tools", "thread_history") {
		sections.HistoryGuidance = agentloop.DefaultHistoryGuidance
	}
}

type contextBlock struct {
	source  string
	content string
}

func dynamicContextBlocks(in TurnInput, settings TurnSettings, catalog agentloop.ToolCatalog, startedAt time.Time) []contextBlock {
	audience := ResolvePromptAudience(in, settings)
	var blocks []contextBlock
	if audience == agentloop.AudienceUserChat {
		if content := strings.TrimSpace(settings.Sections.SkillsCatalog); content != "" {
			blocks = append(blocks, contextBlock{source: "skills", content: content})
		}
	}
	if !settings.Policy.SpaceToolsDisabled() {
		if content := strings.TrimSpace(settings.Sections.SpacesCatalog); content != "" {
			blocks = append(blocks, contextBlock{source: "spaces", content: content})
		}
	}
	if content := strings.TrimSpace(settings.Sections.MachineInstructions); content != "" {
		blocks = append(blocks, contextBlock{source: "project_instructions", content: content})
	}
	if audience != agentloop.AudienceSubagent {
		if content := strings.TrimSpace(catalog.DeferredCatalogPrompt()); content != "" {
			blocks = append(blocks, contextBlock{source: "deferred_tools", content: content})
		}
	}
	if in.Kind == "routine" {
		if content := strings.TrimSpace(buildRoutineGuidance(in.SubmitRequest, startedAt)); content != "" {
			blocks = append(blocks, contextBlock{source: "routine", content: content})
		}
	}
	return blocks
}

// ResolvePromptAudience classifies a Turn into one of four isolated prompt
// audiences so 1:1 user chat instructions, OpenUI widgets, and personal MCP
// catalogs never pollute autonomous channel agents, subagents, or routines.
func ResolvePromptAudience(in TurnInput, settings TurnSettings) agentloop.PromptAudience {
	if in.SubagentID != "" || in.Kind == "async_subagent" {
		return agentloop.AudienceSubagent
	}
	if in.RoutineID != "" || in.Kind == "routine" || (in.Metadata != nil && strings.TrimSpace(in.Metadata["source"]) == "routine") {
		return agentloop.AudienceRoutine
	}
	if in.Metadata != nil {
		switch strings.TrimSpace(in.Metadata["source"]) {
		case "channel", "channel_mention", "channel_subscription", "channel_task",
			"task_comment", "task_swarm", "task_swarm_lead", "swarm_worker",
			"coordinator_feedback", "task_coordinator_feedback":
			return agentloop.AudienceChannelAgent
		}
	}
	if settings.SessionMode == "singleton" || in.Kind == "subagent_result" || (in.Kind == "headless_run" && in.Unattended) {
		return agentloop.AudienceChannelAgent
	}
	if in.Unattended {
		return agentloop.AudienceRoutine
	}
	return agentloop.AudienceUserChat
}

func runtimeInstanceHandle(in TurnInput, settings TurnSettings) string {
	if title := strings.TrimSpace(settings.ChatTitle); title != "" {
		return title
	}
	if in.Metadata != nil {
		if handle := strings.TrimSpace(in.Metadata["swarm_handle"]); handle != "" {
			return handle
		}
		if slug := strings.TrimSpace(in.Metadata["swarm_instance_slug"]); slug != "" {
			return slug
		}
	}
	return ""
}

func buildTurnSystemPromptForTurn(in TurnInput, settings TurnSettings, hasSandbox bool, tools []agentloop.ToolDef) string {
	audience := ResolvePromptAudience(in, settings)
	if audience == agentloop.AudienceUserChat {
		return buildTurnSystemPrompt(settings, hasSandbox, tools)
	}
	sections := settings.Sections
	sections.SkillsCatalog = ""
	sections.SpacesCatalog = ""
	sections.MachineInstructions = ""
	sections.RoutineGuidance = ""
	sections.DeferredTools = ""
	sections.OpenUIGuidance = ""
	sections.CommunicationGuidance = ""
	sections.HistoryGuidance = ""
	sections.ToolGuidance = agentloop.ToolGuidance(tools)
	if hasSandbox {
		sections.SandboxGuidance = "A cloud sandbox at `/data/workspace` is available via `exec`, `read`, `write`, `edit`. For GPU/host tasks on a connected Team Machine, prefer `machine_list` / `machine_read` / `machine_exec` over the cloud sandbox."
	}
	var base string
	switch audience {
	case agentloop.AudienceSubagent:
		base = agentloop.SubagentPrompt
	case agentloop.AudienceRoutine:
		base = agentloop.RoutinePrompt
	default:
		base = agentloop.AutonomousAgentPrompt
	}
	if p := strings.TrimSpace(settings.SystemPrompt); p != "" {
		base = base + "\n\n## Profile Role\n" + p
	}
	if inst := runtimeInstanceHandle(in, settings); inst != "" {
		base = base + fmt.Sprintf("\n\n## Runtime Instance\nYou are running as instance %q.", inst)
	}
	if mem := strings.TrimSpace(settings.AgentMemoryContext); mem != "" {
		base = base + "\n\n" + mem
	}
	return agentloop.AssembleSystemPrompt(base, sections)
}

func buildTurnSystemPrompt(settings TurnSettings, hasSandbox bool, tools []agentloop.ToolDef) string {
	sections := settings.Sections
	if sections.CommunicationGuidance == "" {
		sections.CommunicationGuidance = agentloop.DefaultCommunicationGuidance
	}
	sections.SkillsCatalog = ""
	sections.SpacesCatalog = ""
	sections.MachineInstructions = ""
	sections.RoutineGuidance = ""
	sections.DeferredTools = ""
	sections.ToolGuidance = agentloop.ToolGuidance(tools)
	if hasSandbox {
		sections.SandboxGuidance = "A private workspace at `/data/workspace` is available when a task requires running commands or creating/editing files (via `exec`, `read`, `write`, `edit`, `stage_attachment`, `upload_file`); attach generated files with `upload_file`. Only use it when needed, and keep workspace paths and tool names out of user-facing replies unless asked."
	}
	applyHistoryGuidance(&sections, settings.Policy)
	basePrompt := settings.SystemPrompt
	if strings.TrimSpace(basePrompt) == "" {
		basePrompt = agentloop.DefaultSystemPrompt
	}
	if mem := strings.TrimSpace(settings.AgentMemoryContext); mem != "" {
		basePrompt = basePrompt + "\n\n" + mem
	}
	return agentloop.AssembleSystemPrompt(basePrompt, sections)
}

var contextSources = []string{"skills", "spaces", "project_instructions", "deferred_tools", "routine"}

func clearingContextBlocks(messages []agentloop.ModelMessage, activeSources map[string]bool) []contextBlock {
	var blocks []contextBlock
	for _, source := range contextSources {
		if activeSources[source] || !agentloop.HasContextSource(messages, source) {
			continue
		}
		content := fmt.Sprintf("No %s context is available for this turn.", source)
		if agentloop.HasContextMessage(messages, source, agentloop.ContextDigest(content)) {
			continue
		}
		blocks = append(blocks, contextBlock{source: source, content: content})
	}
	return blocks
}

func (w *TurnWorkflow) ensureContextMessages(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, catalog agentloop.ToolCatalog, result *TurnResult, step int) error {
	blocks := dynamicContextBlocks(in, settings, catalog, result.StartedAt)
	activeSources := make(map[string]bool, len(blocks))
	for _, block := range blocks {
		activeSources[block.source] = true
	}
	blocks = append(blocks, clearingContextBlocks(result.Messages, activeSources)...)
	var messages []agentloop.ModelMessage
	var events []Event
	for _, block := range blocks {
		digest := agentloop.ContextDigest(block.content)
		if agentloop.HasContextMessage(result.Messages, block.source, digest) {
			continue
		}
		messages = append(messages, agentloop.ContextModelMessage(block.source, digest, block.content))
		events = append(events, Event{
			ID:      eventID(in.MessageID, "context", step, len(result.Messages), block.source, digest),
			Type:    "context_message",
			RunID:   in.MessageID,
			Payload: map[string]any{"type": "context_message", "source": block.source, "digest": digest, "content": block.content},
		})
	}
	if len(events) == 0 {
		return nil
	}
	w.deps.sinkEvents(ctx, in.ChatID, events...)
	result.Messages = append(result.Messages, messages...)
	return nil
}

// preferMachineOverSandbox reports whether this turn is bound to a Team Machine
// pool with paired-Machine tools available, so redundant cloud sandbox tools
// and sandbox prompt guidance can be omitted to keep the tool catalog compact
// and maximize KV-cache reuse.
func preferMachineOverSandbox(in TurnInput, settings TurnSettings) bool {
	pool := strings.TrimSpace(settings.MachinePool)
	if pool == "" && in.Metadata != nil {
		pool = strings.TrimSpace(in.Metadata["machine_pool"])
	}
	if pool == "" {
		return false
	}
	return slices.ContainsFunc(settings.Tools, func(t agentloop.ToolDef) bool {
		return machines.IsMachineTool(t.Name)
	})
}

func (d Deps) turnTools(in TurnInput, settings TurnSettings, catalog agentloop.ToolCatalog) []agentloop.ToolDef {
	tools := slices.Clone(settings.Tools)
	if d.Sandbox != nil && !preferMachineOverSandbox(in, settings) {
		tools = append(tools, sandboxTools...)
	}
	tools = slices.DeleteFunc(tools, func(tool agentloop.ToolDef) bool {
		if isBuiltinTool(tool.Name) {
			return in.ChildToolPolicy != nil && !in.ChildToolPolicy.Allows("", tool.Name)
		}
		return !settings.Policy.Allows(localMCPServer(tool.Name), tool.Name)
	})
	return append(tools, catalog.ToolDefs()...)
}

func (w *TurnWorkflow) modelStep(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, catalog agentloop.ToolCatalog, messages []agentloop.ModelMessage, startedAt time.Time, step int, suffix string) (modelStep, error) {
	tools := w.deps.turnTools(in, settings, catalog)
	hasSandbox := w.deps.Sandbox != nil && !preferMachineOverSandbox(in, settings)
	prompt := buildTurnSystemPromptForTurn(in, settings, hasSandbox, tools)
	if prompt != "" {
		messages = append([]agentloop.ModelMessage{{Role: "system", Text: prompt}}, messages...)
	}
	llmSpanID := eventID(in.MessageID, step, "llm"+suffix)
	req := agentloop.LLMStepRequest{
		ChatID:          in.ChatID,
		TurnID:          in.MessageID,
		Step:            step,
		Model:           settings.Model,
		Protocol:        settings.Protocol,
		Messages:        messages,
		Tools:           tools,
		MaxOutputTokens: settings.MaxOutputTokens,
		Traceparent:     w.deps.traceparent(RootTraceID(in.SubmitRequest), llmSpanID),
	}
	return restate.Run(ctx, func(rc restate.RunContext) (modelStep, error) {
		bounded, cancel := context.WithTimeout(rc, 15*time.Minute)
		defer cancel()
		batch, flush := newStepPublisher(w.deps.Live, in.ChatID, in.MessageID, step)
		defer flush()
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
		started := time.Now().UTC()
		result, err := w.deps.llm(in.SubmitRequest).Step(bounded, req, auth, batch, stop)
		finished := time.Now().UTC()
		if obs := w.deps.traceObserver(); obs != nil {
			errMsg := ""
			failed := err != nil || result.Interrupted || result.Truncated || result.Overflow
			if err != nil {
				errMsg = err.Error()
			} else if result.Interrupted {
				errMsg = "interrupted"
			} else if result.Truncated {
				errMsg = "output_truncated"
			} else if result.Overflow {
				errMsg = "context_overflow"
			}
			respModel := result.Model
			if respModel == "" {
				respModel = result.Usage.Model
			}
			obs.ModelStepEnded(rc, ModelStepTrace{
				Turn:            in.SubmitRequest,
				SpanID:          llmSpanID,
				ParentSpanID:    in.MessageID,
				Operation:       "chat",
				Model:           settings.Model,
				ResponseModel:   respModel,
				RequestMessages: messages,
				SystemPrompt:    prompt,
				Tools:           tools,
				ResponseText:    result.Text,
				Thinking:        result.Thinking,
				ToolCalls:       result.ToolCalls,
				Usage:           result.Usage,
				CostUSD:         computeModelCostUSD(settings, result.Usage),
				Failed:          failed,
				Error:           errMsg,
				StartedAt:       started,
				FinishedAt:      finished,
			})
		}
		return modelStep{LLMStepResult: result, CompletedAt: finished}, terminal(err)
	}, restate.WithName(fmt.Sprintf("llm-step-%d%s", step, suffix)),
		restate.WithInitialRetryInterval(1*time.Second),
		restate.WithMaxRetryInterval(30*time.Second),
		restate.WithMaxRetryAttempts(8))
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

	payload := map[string]any{
		"type": "assistant_message", "step": step, "blocks": blocks, "turn": in.Number, "model": llm.Model,
		"usage": map[string]int64{"tokens_in": llm.Usage.InputTokens, "tokens_out": llm.Usage.OutputTokens},
	}
	if llm.Interrupted {
		payload["interrupted"] = true
	}
	msg := Event{
		ID:           eventID(in.MessageID, step, "assistant"),
		Type:         "assistant_message",
		RunID:        in.MessageID,
		AttachStaged: len(llm.ToolCalls) == 0 || llm.Interrupted || llm.Truncated,
		Payload:      payload,
	}
	w.deps.sinkEvents(ctx, in.ChatID, msg)
	return nil
}

func fillMissingToolResults(result *TurnResult, calls []agentloop.ToolCall, reason string) {
	if result == nil || len(calls) == 0 {
		return
	}
	recorded := make(map[string]bool, len(calls))
	for i := len(result.Messages) - 1; i >= 0; i-- {
		if result.Messages[i].Role != "tool" {
			break
		}
		recorded[result.Messages[i].ToolCallID] = true
	}
	text := "Tool execution was interrupted before a result was recorded."
	if reason != "" {
		text = "Tool execution did not complete: " + reason
	}
	for _, call := range calls {
		if recorded[call.ID] {
			continue
		}
		result.Messages = append(result.Messages, agentloop.ModelMessage{
			Role:       "tool",
			ToolCallID: call.ID,
			Name:       call.Name,
			Text:       text,
			IsError:    true,
		})
	}
}

func waitInteraction[T any](ctx restate.WorkflowContext, future restate.Future, result func() (T, restate.TerminalError), stop restate.DurablePromise[bool], timeout time.Duration) (T, error) {
	var zero T
	timer := restate.After(ctx, timeout)
	winner, err := restate.WaitFirst(ctx, future, stop, timer)
	if err != nil {
		return zero, err
	}
	if winner == stop {
		return zero, badRequest("turn cancelled", 499)
	}
	if winner == timer {
		return zero, badRequest("interaction timed out", 408)
	}
	return result()
}

func (d Deps) llm(in SubmitRequest) *agentloop.LLMClient {
	client := *d.LLM
	if d.HydrateAttachment != nil {
		client.Hydrate = func(ctx context.Context, id string) ([]byte, string, error) { return d.HydrateAttachment(ctx, in, id) }
	}
	return &client
}
