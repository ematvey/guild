package restateexec

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/threads"
)

type CompactWorkflow struct{ deps Deps }

func (d Deps) compact(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, catalog agentloop.ToolCatalog, result *TurnResult, step int, mode agentloop.CompactionMode) error {
	if d.LLM == nil {
		return badRequest("model gateway is unavailable", 503)
	}
	if mode == agentloop.CompactManual && len(result.Messages) == 0 {
		return nil
	}
	tools := d.turnTools(in, settings, catalog)
	systemPrompt := buildTurnSystemPromptForTurn(in, settings, d.Sandbox != nil, tools)
	req := agentloop.CompactionRequest{
		History:      result.Messages,
		Mode:         mode,
		Occupancy:    result.Occupancy,
		SystemPrompt: systemPrompt,
		Step: agentloop.LLMStepRequest{
			ChatID:          in.ChatID,
			TurnID:          in.MessageID,
			Step:            step,
			Model:           settings.Model,
			Protocol:        settings.Protocol,
			Tools:           tools,
			MaxOutputTokens: settings.MaxOutputTokens,
		},
	}
	compacted, err := restate.Run(ctx, func(rc restate.RunContext) (agentloop.CompactionResult, error) {
		chunkIndex := 0
		res, err := agentloop.Compact(rc, req, func(c context.Context, callStep agentloop.LLMStepRequest) (agentloop.LLMStepResult, error) {
			var llmSpanID string
			if mode == agentloop.CompactManual && chunkIndex == 0 {
				llmSpanID = eventID(in.MessageID, "compact-llm")
			} else if chunkIndex == 0 {
				llmSpanID = eventID(in.MessageID, step, mode, "compact-llm")
			} else {
				llmSpanID = eventID(in.MessageID, step, mode, "compact-llm", chunkIndex)
			}
			chunkIndex++
			callStep.Traceparent = d.traceparent(RootTraceID(in.SubmitRequest), llmSpanID)
			auth, err := d.auth(c, in.SubmitRequest, settings)
			if err != nil {
				return agentloop.LLMStepResult{}, err
			}
			started := time.Now().UTC()
			stepRes, stepErr := d.llm(in.SubmitRequest).Step(c, callStep, auth, nil, nil)
			finished := time.Now().UTC()
			if obs := d.traceObserver(); obs != nil {
				errMsg := ""
				failed := stepErr != nil || stepRes.Interrupted || stepRes.Truncated || stepRes.Overflow
				if stepErr != nil {
					errMsg = stepErr.Error()
				}
				respModel := stepRes.Model
				if respModel == "" {
					respModel = stepRes.Usage.Model
				}
				var sysPrompt string
				for _, m := range callStep.Messages {
					if m.Role == "system" {
						sysPrompt = m.Text
						break
					}
				}
				obs.ModelStepEnded(c, ModelStepTrace{
					Turn:            in.SubmitRequest,
					SpanID:          llmSpanID,
					ParentSpanID:    in.MessageID,
					Operation:       "chat",
					Model:           callStep.Model,
					ResponseModel:   respModel,
					RequestMessages: callStep.Messages,
					SystemPrompt:    sysPrompt,
					ResponseText:    stepRes.Text,
					Thinking:        stepRes.Thinking,
					ToolCalls:       stepRes.ToolCalls,
					Usage:           stepRes.Usage,
					CostUSD:         computeModelCostUSD(settings, stepRes.Usage),
					Failed:          failed,
					Error:           errMsg,
					StartedAt:       started,
					FinishedAt:      finished,
				})
			}
			return stepRes, stepErr
		})
		if errors.Is(err, agentloop.ErrEmptyCompactionSummary) || errors.Is(err, agentloop.ErrTruncatedCompactionSummary) {
			return res, restate.ToTerminalError(err)
		}
		return res, terminal(err)
	}, restate.WithName(fmt.Sprintf("%s-compact-%d", mode, step)), restate.WithMaxRetryAttempts(3))
	if err != nil {
		return err
	}
	if len(compacted.Summary) > 64<<10 {
		return badRequest("compaction summary exceeds 64 KiB", 422)
	}
	if !compacted.Compacted {
		return nil
	}
	payload := map[string]any{
		"type":          "compaction",
		"summary":       compacted.Summary,
		"tokens_before": compacted.TokensBefore,
		"reason":        string(mode),
	}
	if compacted.Model != "" {
		payload["model"] = compacted.Model
	}
	if err := d.events(ctx, in.ChatID, "persist-compaction", Event{ID: eventID(in.MessageID, step, mode), Type: "compaction", RunID: in.MessageID, CompactionTail: compacted.Messages[min(agentloop.SummaryMessageCount, len(compacted.Messages)):],
		Payload: payload}); err != nil {
		return err
	}
	if _, err := restate.Object[restate.Void](ctx, chatService, in.ChatID, "InvalidateAPEC").Request(restate.Void{}); err != nil {
		return err
	}
	result.Messages = compacted.Messages
	result.Compaction = &threads.CompactionResult{OK: true, Status: "completed", TaskID: in.MessageID, Compacted: true, Summary: compacted.Summary}
	before, after := int(compacted.TokensBefore), int(compacted.TokensAfter)
	result.Compaction.BeforeTokens, result.Compaction.AfterTokens = &before, &after
	result.Occupancy.Tokens = compacted.TokensAfter
	for _, usage := range compacted.Usage {
		addUsage(&result.Usage, usage)
	}
	return nil
}

func (w *CompactWorkflow) Run(ctx restate.WorkflowContext, in TurnInput) (threads.CompactionResult, error) {
	in.MessageID = restate.Key(ctx)
	startedAt, _ := restate.Run(ctx, func(restate.RunContext) (time.Time, error) { return time.Now().UTC(), nil },
		restate.WithName("compaction-started-at"), restate.WithMaxRetryAttempts(1))
	result := TurnResult{TurnID: in.MessageID, Status: "completed", Messages: in.Messages, Occupancy: in.Occupancy, Sandbox: in.Sandbox, StartedAt: startedAt}
	settings, runErr := restate.Run(ctx, func(rc restate.RunContext) (TurnSettings, error) { return w.deps.Store.Settings(rc, in.SubmitRequest) },
		restate.WithName("resolve-compaction-settings"), restate.WithMaxRetryAttempts(3))
	var err error = runErr
	if err == nil {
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
		result.Occupancy.ContextLimit = settings.ContextLimit
		err = w.deps.compact(ctx, in, settings, agentloop.ToolCatalog{}, &result, 0, agentloop.CompactManual)
	}
	if err != nil {
		result.Status, result.Error = "failed", err.Error()
	} else if result.Compaction == nil {
		result.Compaction = &threads.CompactionResult{
			OK:        true,
			Status:    "noop",
			TaskID:    in.MessageID,
			Compacted: false,
			Reason:    "nothing to compact",
		}
	}
	if _, err := restate.Object[CommitResult](ctx, chatService, in.ChatID, "ApplyCompaction").Request(result); err != nil {
		return threads.CompactionResult{}, err
	}
	if w.deps.Telemetry != nil {
		traceResult := result
		traceResult.Messages = nil
		if result.Compaction != nil {
			traceResult.Text = result.Compaction.Summary
		}
		_ = restate.RunVoid(ctx, func(rc restate.RunContext) error {
			w.deps.Telemetry.TurnEnded(rc, in.SubmitRequest, traceResult)
			return nil
		}, restate.WithName("compaction-telemetry"), restate.WithMaxRetryAttempts(1))
	}
	if result.Compaction != nil {
		return *result.Compaction, nil
	}
	return threads.CompactionResult{OK: result.Status == "completed", Status: result.Status, TaskID: in.MessageID, Reason: result.Error}, nil
}
