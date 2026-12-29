package restateexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/agentloop"
)

const apecService = "APECCompactionWorkflow"

// APECStore persists immutable append-only APEC chunks and supports
// long-horizon chunk archiving (never merging summaries).
type APECStore interface {
	SaveAPECChunk(ctx context.Context, orgID, chatID string, chunk agentloop.APECChunk) (agentloop.APECChunk, error)
	ListAPECChunks(ctx context.Context, chatID string) (active []agentloop.APECChunk, archivedCount int, err error)
	ArchiveAPECChunks(ctx context.Context, chatID string, chunkIndices []int) error
}

// ExternalHarnessSessionState stores the persisted ACP session binding for a chat.
type ExternalHarnessSessionState struct {
	ChatID            string          `json:"chat_id"`
	OrgID             string          `json:"org_id"`
	MachineID         string          `json:"machine_id"`
	Harness           string          `json:"harness"`
	ExternalSessionID string          `json:"external_session_id"`
	Model             string          `json:"model,omitempty"`
	Mode              string          `json:"mode,omitempty"`
	ThoughtLevel      string          `json:"thought_level,omitempty"`
	OptionsJSON       json.RawMessage `json:"options_json,omitempty"`
}

// ExternalHarnessSessionStore loads and persists external ACP session bindings in Postgres.
type ExternalHarnessSessionStore interface {
	LoadExternalSession(ctx context.Context, chatID string) (*ExternalHarnessSessionState, error)
	SaveExternalSession(ctx context.Context, sess ExternalHarnessSessionState) error
}

// LoadExternalSession loads the persisted ACP session for chatID, or (nil, nil) if none exists.
func (s *PGStore) LoadExternalSession(ctx context.Context, chatID string) (*ExternalHarnessSessionState, error) {
	if s == nil || s.Pool == nil || strings.TrimSpace(chatID) == "" {
		return nil, nil
	}
	var out ExternalHarnessSessionState
	var optsRaw []byte
	err := s.Pool.QueryRow(ctx, `
		SELECT chat_id::text, org_id::text, machine_id, harness, external_session_id,
		       model, mode, thought_level, COALESCE(options_json, '{}'::jsonb)
		FROM chat_external_sessions
		WHERE chat_id = $1::uuid`, chatID).Scan(
		&out.ChatID, &out.OrgID, &out.MachineID, &out.Harness, &out.ExternalSessionID,
		&out.Model, &out.Mode, &out.ThoughtLevel, &optsRaw,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.OptionsJSON = optsRaw
	return &out, nil
}

// SaveExternalSession upserts the persisted ACP session binding for a chat.
func (s *PGStore) SaveExternalSession(ctx context.Context, sess ExternalHarnessSessionState) error {
	if s == nil || s.Pool == nil || strings.TrimSpace(sess.ChatID) == "" || strings.TrimSpace(sess.ExternalSessionID) == "" {
		return nil
	}
	opts := sess.OptionsJSON
	if len(opts) == 0 || !json.Valid(opts) {
		opts = json.RawMessage(`{}`)
	}
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO chat_external_sessions (
			chat_id, org_id, machine_id, harness, external_session_id,
			model, mode, thought_level, options_json, updated_at
		) VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9::jsonb, now())
		ON CONFLICT (chat_id) DO UPDATE SET
			machine_id = EXCLUDED.machine_id,
			harness = EXCLUDED.harness,
			external_session_id = EXCLUDED.external_session_id,
			model = CASE WHEN EXCLUDED.model <> '' THEN EXCLUDED.model ELSE chat_external_sessions.model END,
			mode = CASE WHEN EXCLUDED.mode <> '' THEN EXCLUDED.mode ELSE chat_external_sessions.mode END,
			thought_level = CASE WHEN EXCLUDED.thought_level <> '' THEN EXCLUDED.thought_level ELSE chat_external_sessions.thought_level END,
			options_json = CASE WHEN EXCLUDED.options_json <> '{}'::jsonb THEN EXCLUDED.options_json ELSE chat_external_sessions.options_json END,
			updated_at = now()`,
		sess.ChatID, sess.OrgID, sess.MachineID, sess.Harness, sess.ExternalSessionID,
		strings.TrimSpace(sess.Model), strings.TrimSpace(sess.Mode), strings.TrimSpace(sess.ThoughtLevel), string(opts),
	)
	return err
}

// ExternalHarnessToolRecord captures one tool call and its settled output from an ACP turn.
type ExternalHarnessToolRecord struct {
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Kind      string `json:"kind,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Content   string `json:"content,omitempty"`
	IsError   bool   `json:"is_error,omitempty"`
}

// ExternalHarnessRequest dispatches a persistent turn to an external CLI/ACP
// harness (`agy`, `claude`, `codex`, `pi`) running on a Team Machine.
type ExternalHarnessRequest struct {
	OrgID           string            `json:"org_id"`
	UserID          string            `json:"user_id"`
	ChatID          string            `json:"chat_id"`
	TurnID          string            `json:"turn_id"`
	ProfileID       string            `json:"profile_id"`
	Harness         string            `json:"harness"`
	Pool            string            `json:"pool"`
	MachineID       string            `json:"machine_id,omitempty"`
	ResumeSessionID string            `json:"resume_session_id,omitempty"`
	Model           string            `json:"model,omitempty"`
	Mode            string            `json:"mode,omitempty"`
	ThoughtLevel    string            `json:"thought_level,omitempty"`
	Prompt          string            `json:"prompt"`
	WorkingDir      string            `json:"working_dir,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
}

// ExternalHarnessResult is returned by an external harness run on a Team Machine.
type ExternalHarnessResult struct {
	MachineID    string                      `json:"machine_id"`
	SessionID    string                      `json:"session_id,omitempty"`
	Model        string                      `json:"model,omitempty"`
	Mode         string                      `json:"mode,omitempty"`
	ThoughtLevel string                      `json:"thought_level,omitempty"`
	OptionsJSON  json.RawMessage             `json:"options_json,omitempty"`
	Text         string                      `json:"text"`
	Thinking     string                      `json:"thinking,omitempty"`
	StopReason   string                      `json:"stop_reason,omitempty"`
	Interrupted  bool                        `json:"interrupted,omitempty"`
	Usage        agentloop.Usage             `json:"usage,omitempty"`
	ToolCalls    []ExternalHarnessToolRecord `json:"tool_calls,omitempty"`
}

// ExternalHarnessSteerRequest sends a live steering prompt to an active ACP turn.
type ExternalHarnessSteerRequest struct {
	OrgID     string `json:"org_id"`
	ChatID    string `json:"chat_id"`
	TurnID    string `json:"turn_id"`
	MachineID string `json:"machine_id,omitempty"`
	Text      string `json:"text"`
}

// ExternalHarnessSetOptionRequest updates a live ACP session config option.
type ExternalHarnessSetOptionRequest struct {
	OrgID     string `json:"org_id"`
	ChatID    string `json:"chat_id"`
	TurnID    string `json:"turn_id,omitempty"`
	MachineID string `json:"machine_id,omitempty"`
	ConfigID  string `json:"config_id"`
	Value     string `json:"value"`
}

// ExternalHarnessBridge executes external_harness profile turns on a Team Machine.
type ExternalHarnessBridge interface {
	RunExternalHarness(ctx context.Context, req ExternalHarnessRequest) (ExternalHarnessResult, error)
}

// ExternalHarnessStreamBridge is optionally implemented by bridges that emit
// live streaming chunks directly into the worker's LivePublisher.
type ExternalHarnessStreamBridge interface {
	RunExternalHarnessStream(ctx context.Context, req ExternalHarnessRequest, onChunk func(agentloop.LiveChunk)) (ExternalHarnessResult, error)
}

// ExternalHarnessControlBridge is optionally implemented by bridges that support
// live steering and session option updates.
type ExternalHarnessControlBridge interface {
	SteerExternalHarness(ctx context.Context, req ExternalHarnessSteerRequest) error
	SetExternalHarnessOption(ctx context.Context, req ExternalHarnessSetOptionRequest) error
}

// APECBackgroundRequest schedules one off-critical-path immutable chunk compaction.
type APECBackgroundRequest struct {
	Turn           SubmitRequest            `json:"turn"`
	ChunkIndex     int                      `json:"chunk_index"`
	StartSeq       int64                    `json:"start_seq"`
	EndSeq         int64                    `json:"end_seq"`
	Segment        []agentloop.ModelMessage `json:"segment"`
	Model      string                   `json:"model"`
	Protocol   agentloop.LLMProtocol    `json:"protocol"`
}

// APECBackgroundTrigger is sent from TurnWorkflow to ChatSession after a step
// when the thread crosses ~30% context utilization.
type APECBackgroundTrigger struct {
	Turn         SubmitRequest            `json:"turn"`
	Messages     []agentloop.ModelMessage `json:"messages"`
	ContextLimit int64                    `json:"context_limit"`
	Model        string                   `json:"model"`
	Protocol     agentloop.LLMProtocol    `json:"protocol"`
}

// APECSwapRequest asks ChatSession to atomically mount ready APEC chunks onto
// the stable prefix when the active thread reaches ~70% context utilization.
type APECSwapRequest struct {
	Messages     []agentloop.ModelMessage `json:"messages"`
	ContextLimit int64                    `json:"context_limit"`
}

// APECSwapResult returns the swapped prompt history (with [Chunks 1..K] intact).
type APECSwapResult struct {
	Swapped       bool                     `json:"swapped"`
	Messages      []agentloop.ModelMessage `json:"messages,omitempty"`
	TokensAfter   int64                    `json:"tokens_after,omitempty"`
	ArchivedCount int                      `json:"archived_count,omitempty"`
}

// PassiveEventInput appends a wake:false FYI event to a persistent thread's
// history without triggering a new Turn.
type PassiveEventInput struct {
	ID      string `json:"id"`
	Source  string `json:"source,omitempty"`
	Content string `json:"content"`
}

// APECCompactionWorkflow runs progressive background chunk summarization off the
// critical turn path, persists the immutable chunk, registers it on ChatSession,
// and optionally feeds the async Space Curator.
type APECCompactionWorkflow struct{ deps Deps }

func (w *APECCompactionWorkflow) Run(ctx restate.WorkflowContext, in APECBackgroundRequest) (agentloop.APECChunk, error) {
	if w.deps.LLM == nil {
		return agentloop.APECChunk{}, badRequest("model gateway is unavailable", 503)
	}
	if len(in.Segment) == 0 {
		return agentloop.APECChunk{}, nil
	}
	chunk, err := restate.Run(ctx, func(rc restate.RunContext) (agentloop.APECChunk, error) {
		settings, err := w.deps.Store.Settings(rc, in.Turn)
		if err != nil {
			return agentloop.APECChunk{}, err
		}
		model := in.Model
		if model == "" {
			model = settings.Model
		}
		protocol := in.Protocol
		if protocol == "" {
			protocol = settings.Protocol
		}
		req := agentloop.APECChunkRequest{
			ChunkIndex: in.ChunkIndex,
			StartSeq:   in.StartSeq,
			EndSeq:     in.EndSeq,
			Segment:    in.Segment,
			Step: agentloop.LLMStepRequest{
				ChatID:   in.Turn.ChatID,
				TurnID:   in.Turn.MessageID,
				Model:    model,
				Protocol: protocol,
			},
		}
		res, _, err := agentloop.SummarizeAPECChunk(rc, req, func(c context.Context, callStep agentloop.LLMStepRequest) (agentloop.LLMStepResult, error) {
			auth, authErr := w.deps.auth(c, in.Turn, settings)
			if authErr != nil {
				return agentloop.LLMStepResult{}, authErr
			}
			return w.deps.llm(in.Turn).Step(c, callStep, auth, nil, nil)
		})
		if errors.Is(err, agentloop.ErrEmptyCompactionSummary) || errors.Is(err, agentloop.ErrTruncatedCompactionSummary) {
			return res, restate.ToTerminalError(err)
		}
		return res, terminal(err)
	}, restate.WithName(fmt.Sprintf("apec-summarize-chunk-%d", in.ChunkIndex)), restate.WithMaxRetryAttempts(3))
	if err != nil {
		return agentloop.APECChunk{}, err
	}

	if store, ok := w.deps.Store.(APECStore); ok {
		saved, saveErr := restate.Run(ctx, func(rc restate.RunContext) (agentloop.APECChunk, error) {
			return store.SaveAPECChunk(rc, in.Turn.OrgID, in.Turn.ChatID, chunk)
		}, restate.WithName(fmt.Sprintf("apec-save-chunk-%d", in.ChunkIndex)), restate.WithMaxRetryAttempts(3))
		if saveErr != nil {
			return agentloop.APECChunk{}, saveErr
		}
		chunk = saved
	}

	restate.ObjectSend(ctx, chatService, in.Turn.ChatID, "RegisterAPECChunk").Send(chunk)
	return chunk, nil
}

// runExternalHarness executes a Turn on an external ACP harness (agy, claude,
// codex, pi) running on a Team Machine, delegating conversation persistence to
// that harness's native ACP session while streaming live deltas/thoughts/tools,
// recording tool calls & results in Guild's immutable event log, storing one
// assistant_message at settle with real model & usage, and persisting the real
// ACP session ID and options.
func (w *TurnWorkflow) runExternalHarness(ctx restate.WorkflowContext, in TurnInput, settings TurnSettings, result *TurnResult) (bool, error) {
	firstNonEmpty := func(vals ...string) string {
		for _, v := range vals {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
		return ""
	}

	var prevSession *ExternalHarnessSessionState
	if sessStore, ok := w.deps.Store.(ExternalHarnessSessionStore); ok {
		loaded, loadErr := restate.Run(ctx, func(rc restate.RunContext) (*ExternalHarnessSessionState, error) {
			return sessStore.LoadExternalSession(rc, in.ChatID)
		}, restate.WithName("external-harness-load-session"), restate.WithMaxRetryAttempts(2))
		if loadErr != nil {
			return false, loadErr
		}
		prevSession = loaded
	}

	var resumeSessionID, machineID string
	var prevModel, prevMode, prevThought string
	if prevSession != nil && strings.EqualFold(prevSession.Harness, settings.ExternalHarness) {
		resumeSessionID = prevSession.ExternalSessionID
		machineID = prevSession.MachineID
		prevModel = prevSession.Model
		prevMode = prevSession.Mode
		prevThought = prevSession.ThoughtLevel
	}

	metaModel := ""
	metaMode := ""
	metaThought := ""
	workingDir := ""
	if in.Metadata != nil {
		metaModel = in.Metadata["model"]
		metaMode = in.Metadata["mode"]
		metaThought = in.Metadata["thought_level"]
		workingDir = in.Metadata["working_dir"]
	}
	model := firstNonEmpty(in.ModelOverride, metaModel, settings.Model, prevModel)
	mode := firstNonEmpty(in.Mode, metaMode, prevMode)
	thoughtLevel := firstNonEmpty(metaThought, prevThought)

	currentPrompt := in.Text
	for step := 1; ; step++ {
		w.phaseStep(ctx, in, step, "working")

		req := ExternalHarnessRequest{
			OrgID:           in.OrgID,
			UserID:          in.UserID,
			ChatID:          in.ChatID,
			TurnID:          in.MessageID,
			ProfileID:       settings.ProfileID,
			Harness:         settings.ExternalHarness,
			Pool:            settings.MachinePool,
			MachineID:       machineID,
			ResumeSessionID: resumeSessionID,
			Model:           model,
			Mode:            mode,
			ThoughtLevel:    thoughtLevel,
			Prompt:          currentPrompt,
			WorkingDir:      workingDir,
			Metadata:        in.Metadata,
		}

		res, err := restate.Run(ctx, func(rc restate.RunContext) (ExternalHarnessResult, error) {
			runCtx, cancel := context.WithCancel(rc)
			defer cancel()
			if w.deps.Stops != nil {
				stopCh, release := w.deps.Stops.Watch(in.MessageID)
				defer release()
				go func() {
					select {
					case <-stopCh:
						cancel()
					case <-runCtx.Done():
					}
				}()
			}

			if streamBridge, ok := w.deps.ExternalHarness.(ExternalHarnessStreamBridge); ok {
				batch, flush := newStepPublisher(w.deps.Live, in.ChatID, in.MessageID, step)
				defer flush()
				out, runErr := streamBridge.RunExternalHarnessStream(runCtx, req, func(chunk agentloop.LiveChunk) {
					if chunk.ChatID == "" {
						chunk.ChatID = in.ChatID
					}
					if chunk.TurnID == "" {
						chunk.TurnID = in.MessageID
					}
					if chunk.Step == 0 {
						chunk.Step = step
					}
					_ = batch.Publish(runCtx, chunk)
				})
				return out, terminal(runErr)
			}
			out, runErr := w.deps.ExternalHarness.RunExternalHarness(runCtx, req)
			return out, terminal(runErr)
		}, restate.WithName(fmt.Sprintf("external-harness-run-%d", step)), restate.WithMaxRetryAttempts(1))
		if err != nil {
			if isCancellationError(err) {
				return false, badRequest("turn cancelled", 499)
			}
			return false, err
		}

		if res.SessionID != "" {
			resumeSessionID = res.SessionID
		}
		if res.MachineID != "" {
			machineID = res.MachineID
		}
		resolvedModel := firstNonEmpty(res.Model, model, settings.ExternalHarness)
		resolvedMode := firstNonEmpty(res.Mode, mode)
		resolvedThought := firstNonEmpty(res.ThoughtLevel, thoughtLevel)

		if res.SessionID != "" {
			if sessStore, ok := w.deps.Store.(ExternalHarnessSessionStore); ok {
				saveErr := restate.RunVoid(ctx, func(rc restate.RunContext) error {
					return sessStore.SaveExternalSession(rc, ExternalHarnessSessionState{
						ChatID:            in.ChatID,
						OrgID:             in.OrgID,
						MachineID:         machineID,
						Harness:           settings.ExternalHarness,
						ExternalSessionID: res.SessionID,
						Model:             firstNonEmpty(res.Model, model),
						Mode:              resolvedMode,
						ThoughtLevel:      resolvedThought,
						OptionsJSON:       res.OptionsJSON,
					})
				}, restate.WithName(fmt.Sprintf("external-harness-save-session-%d", step)), restate.WithMaxRetryAttempts(2))
				if saveErr != nil {
					return false, saveErr
				}
			}
		}

		addUsage(&result.Usage, res.Usage)
		result.Text = res.Text

		toolCalls := make([]agentloop.ToolCall, 0, len(res.ToolCalls))
		toolResultEvents := make([]Event, 0, len(res.ToolCalls))
		for idx, tc := range res.ToolCalls {
			callID := strings.TrimSpace(tc.CallID)
			if callID == "" {
				callID = fmt.Sprintf("acp-tc-%d-%d", step, idx)
			}
			toolName := firstNonEmpty(tc.Name, tc.Kind, "acp_tool")
			toolCalls = append(toolCalls, agentloop.ToolCall{
				ID:        callID,
				Name:      toolName,
				Arguments: tc.Arguments,
			})
			boundedContent := agentloop.BoundToolResultForHistory(tc.Content)
			toolResultEvents = append(toolResultEvents, Event{
				ID:    eventID(in.MessageID, step, callID, "result"),
				Type:  "tool_result",
				RunID: in.MessageID,
				Payload: map[string]any{
					"type":     "tool_result",
					"call_id":  callID,
					"name":     toolName,
					"content":  boundedContent,
					"is_error": tc.IsError,
					"turn":     in.Number,
					"step":     step,
				},
			})
		}

		if err := w.commitStep(ctx, in, step, agentloop.LLMStepResult{
			Text:        res.Text,
			Thinking:    res.Thinking,
			Model:       resolvedModel,
			Usage:       res.Usage,
			ToolCalls:   toolCalls,
			Interrupted: res.Interrupted,
		}); err != nil {
			return false, err
		}

		if len(toolResultEvents) > 0 {
			if err := w.deps.events(ctx, in.ChatID, fmt.Sprintf("external-harness-tool-results-%d", step), toolResultEvents...); err != nil {
				return false, err
			}
		}

		result.Messages = append(result.Messages, agentloop.ModelMessage{
			Role:      "assistant",
			Text:      res.Text,
			Thinking:  res.Thinking,
			ToolCalls: toolCalls,
		})
		for i, tc := range res.ToolCalls {
			result.Messages = append(result.Messages, agentloop.ModelMessage{
				Role:       "tool",
				ToolCallID: toolCalls[i].ID,
				Name:       toolCalls[i].Name,
				Text:       agentloop.BoundToolResultForHistory(tc.Content),
				IsError:    tc.IsError,
			})
		}

		if res.Interrupted {
			return false, badRequest("turn cancelled", 499)
		}

		// Drain any steers that arrived while the external harness turn was running.
		drain, drainErr := restate.Object[DrainResult](ctx, chatService, in.ChatID, "DrainSteers").Request(in.MessageID)
		if drainErr != nil {
			return false, drainErr
		}
		if drain.StopRequested {
			return false, badRequest("turn cancelled", 499)
		}
		if len(drain.Steers) == 0 {
			return false, nil
		}
		var steerParts []string
		for _, st := range drain.Steers {
			if txt := strings.TrimSpace(st.Text); txt != "" {
				steerParts = append(steerParts, txt)
			}
		}
		if len(steerParts) == 0 {
			return false, nil
		}
		currentPrompt = strings.Join(steerParts, "\n\n")
		model = firstNonEmpty(res.Model, model)
		mode = resolvedMode
		thoughtLevel = resolvedThought
	}
}
