package restateexec

import (
	"context"
	"errors"
	"fmt"

	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/agentloop"
	"guild.dev/server/pkg/threads"
)

type CompactWorkflow struct{ deps Deps }

func (d Deps) compact(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, result *TurnResult, step int, mode agentloop.CompactionMode) error {
	if d.LLM == nil {
		return badRequest("model gateway is unavailable", 503)
	}
	if mode == agentloop.CompactManual && len(result.Messages) == 0 {
		return nil
	}
	req := agentloop.CompactionRequest{History: result.Messages, Mode: mode, Occupancy: result.Occupancy, Step: agentloop.LLMStepRequest{
		ChatID: in.ChatID, TurnID: in.MessageID, Step: step, Model: settings.Model, Protocol: settings.Protocol}}
	compacted, err := restate.Run(ctx, func(rc restate.RunContext) (agentloop.CompactionResult, error) {
		res, err := agentloop.Compact(rc, req, func(c context.Context, step agentloop.LLMStepRequest) (agentloop.LLMStepResult, error) {
			auth, err := d.auth(c, in.SubmitRequest, settings)
			if err != nil {
				return agentloop.LLMStepResult{}, err
			}
			return d.llm(in.SubmitRequest).Step(c, step, auth, nil, nil)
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
	if err := d.events(ctx, in.ChatID, "persist-compaction", Event{ID: eventID(in.MessageID, step, mode), Type: "compaction", RunID: in.MessageID, CompactionTail: compacted.Messages[min(2, len(compacted.Messages)):],
		Payload: payload}); err != nil {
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
	result := TurnResult{TurnID: in.MessageID, Status: "completed", Messages: in.Messages, Occupancy: in.Occupancy, Sandbox: in.Sandbox}
	settings, runErr := restate.Run(ctx, func(rc restate.RunContext) (TurnSettings, error) { return w.deps.Store.Settings(rc, in.SubmitRequest) },
		restate.WithName("resolve-compaction-settings"), restate.WithMaxRetryAttempts(3))
	var err error = runErr
	if err == nil {
		result.Occupancy.ContextLimit = settings.ContextLimit
		err = w.deps.compact(ctx, in, settings, &result, 0, agentloop.CompactManual)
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
	if result.Compaction != nil {
		return *result.Compaction, nil
	}
	return threads.CompactionResult{OK: result.Status == "completed", Status: result.Status, TaskID: in.MessageID, Reason: result.Error}, nil
}
