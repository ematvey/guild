package restateexec

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/restatedev/sdk-go"
	"guild.dev/server/pkg/acp"
	"guild.dev/server/pkg/agentloop"
)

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
	FallbackPrompt  string            `json:"fallback_prompt,omitempty"`
	Attachments     []acp.ContentBlock `json:"attachments,omitempty"`
	WorkingDir      string                  `json:"working_dir,omitempty"`
	Metadata        map[string]string       `json:"metadata,omitempty"`
	Approval        agentloop.ApprovalModes `json:"approval,omitempty"`
}

// ExternalHarnessResult is returned by an external harness run on a Team Machine.
type ExternalHarnessResult struct {
	MachineID       string                      `json:"machine_id"`
	SessionID       string                      `json:"session_id,omitempty"`
	Model           string                      `json:"model,omitempty"`
	Mode            string                      `json:"mode,omitempty"`
	ThoughtLevel    string                      `json:"thought_level,omitempty"`
	OptionsJSON     json.RawMessage             `json:"options_json,omitempty"`
	Text            string                      `json:"text"`
	FinalPromptText string                      `json:"final_prompt_text,omitempty"`
	Thinking        string                      `json:"thinking,omitempty"`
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

// ExternalHarnessTrace captures one completed external ACP harness step for
// OTLP/Langfuse tracing.
type ExternalHarnessTrace struct {
	Turn          SubmitRequest
	SpanID        string
	ParentSpanID  string
	Provider      string
	Harness       string
	SessionID     string
	MachineID     string
	Model         string
	ResponseModel string
	Prompt        string
	SystemPrompt  string
	ResponseText  string
	Thinking      string
	ToolCalls     []ExternalHarnessToolRecord
	Usage         agentloop.Usage
	CostUSD       float64
	Failed        bool
	Error         string
	StartedAt     time.Time
	FinishedAt    time.Time
}

// ExternalHarnessTraceObserver is optionally implemented by Deps.Telemetry to
// emit Langfuse-compatible generation and tool spans for external ACP harness
// steps.
type ExternalHarnessTraceObserver interface {
	ExternalHarnessStepEnded(context.Context, ExternalHarnessTrace)
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func normalizeExternalHarnessToolCalls(step int, raw []ExternalHarnessToolRecord) []ExternalHarnessToolRecord {
	if len(raw) == 0 {
		return nil
	}
	out := make([]ExternalHarnessToolRecord, len(raw))
	for idx, tc := range raw {
		tc.CallID = strings.TrimSpace(tc.CallID)
		if tc.CallID == "" {
			tc.CallID = fmt.Sprintf("acp-tc-%d-%d", step, idx)
		}
		tc.Name = firstNonEmptyString(tc.Name, tc.Kind, "acp_tool")
		out[idx] = tc
	}
	return out
}

func externalHarnessProvider(harness string) string {
	if h := strings.TrimSpace(harness); h != "" {
		return "external_harness:" + h
	}
	return "external_harness"
}

func (w *TurnWorkflow) emitExternalHarnessTrace(
	ctx context.Context,
	in TurnInput,
	settings TurnSettings,
	step int,
	req ExternalHarnessRequest,
	systemPrompt string,
	res ExternalHarnessResult,
	runErr error,
	started time.Time,
	finished time.Time,
) {
	if w.deps.Telemetry == nil {
		return
	}
	turn := in.SubmitRequest
	if settings.ProfileID != "" && (turn.ProfileID == nil || *turn.ProfileID == "") {
		pid := settings.ProfileID
		turn.ProfileID = &pid
	}
	if settings.ProfileSlug != "" && turn.ProfileSlug == "" {
		turn.ProfileSlug = settings.ProfileSlug
	}
	harness := strings.TrimSpace(firstNonEmptyString(settings.ExternalHarness, req.Harness))
	provider := externalHarnessProvider(harness)
	spanID := eventID(in.MessageID, step, "external-harness")
	model := firstNonEmptyString(res.Model, req.Model, harness)
	respModel := firstNonEmptyString(res.Model, res.Usage.Model, req.Model, harness)
	failed := runErr != nil || res.Interrupted
	errMsg := ""
	if runErr != nil {
		errMsg = runErr.Error()
	} else if res.Interrupted {
		errMsg = "interrupted"
	}
	costUSD := computeModelCostUSD(settings, res.Usage)

	if obs, ok := w.deps.Telemetry.(ExternalHarnessTraceObserver); ok {
		obs.ExternalHarnessStepEnded(ctx, ExternalHarnessTrace{
			Turn:          turn,
			SpanID:        spanID,
			ParentSpanID:  in.MessageID,
			Provider:      provider,
			Harness:       harness,
			SessionID:     firstNonEmptyString(res.SessionID, req.ResumeSessionID),
			MachineID:     firstNonEmptyString(res.MachineID, req.MachineID),
			Model:         model,
			ResponseModel: respModel,
			Prompt:        req.Prompt,
			SystemPrompt:  systemPrompt,
			ResponseText:  res.Text,
			Thinking:      res.Thinking,
			ToolCalls:     res.ToolCalls,
			Usage:         res.Usage,
			CostUSD:       costUSD,
			Failed:        failed,
			Error:         errMsg,
			StartedAt:     started,
			FinishedAt:    finished,
		})
		return
	}

	obs := w.deps.traceObserver()
	if obs == nil {
		return
	}
	toolCalls := make([]agentloop.ToolCall, 0, len(res.ToolCalls))
	for _, tc := range res.ToolCalls {
		toolCalls = append(toolCalls, agentloop.ToolCall{
			ID:        tc.CallID,
			Name:      tc.Name,
			Arguments: tc.Arguments,
		})
	}
	var reqMsgs []agentloop.ModelMessage
	if req.Prompt != "" {
		reqMsgs = []agentloop.ModelMessage{{Role: "user", Text: req.Prompt}}
	}
	obs.ModelStepEnded(ctx, ModelStepTrace{
		Turn:            turn,
		SpanID:          spanID,
		ParentSpanID:    in.MessageID,
		Operation:       "chat",
		Model:           model,
		ResponseModel:   respModel,
		RequestMessages: reqMsgs,
		SystemPrompt:    systemPrompt,
		ResponseText:    res.Text,
		Thinking:        res.Thinking,
		ToolCalls:       toolCalls,
		Usage:           res.Usage,
		CostUSD:         costUSD,
		Failed:          failed,
		Error:           errMsg,
		StartedAt:       started,
		FinishedAt:      finished,
	})
	for i, tc := range res.ToolCalls {
		obs.ToolCallEnded(ctx, ToolCallTrace{
			Turn:         turn,
			SpanID:       eventID(in.MessageID, step, toolCalls[i].ID, "tool"),
			ParentSpanID: in.MessageID,
			Call:         toolCalls[i],
			Executor:     provider,
			Output: agentloop.ToolResult{
				Content: tc.Content,
				IsError: tc.IsError,
			},
			StartedAt:  started,
			FinishedAt: finished,
		})
	}
}

func (w *TurnWorkflow) executeExternalHarnessStep(
	ctx context.Context,
	in TurnInput,
	settings TurnSettings,
	step int,
	req ExternalHarnessRequest,
	systemPrompt string,
) (ExternalHarnessResult, error) {
	runCtx, cancel := context.WithCancel(ctx)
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

	started := time.Now().UTC()
	var (
		out    ExternalHarnessResult
		runErr error
	)
	if streamBridge, ok := w.deps.ExternalHarness.(ExternalHarnessStreamBridge); ok {
		batch, flush := newStepPublisher(w.deps.Live, in.ChatID, in.MessageID, step)
		defer flush()
		out, runErr = streamBridge.RunExternalHarnessStream(runCtx, req, func(chunk agentloop.LiveChunk) {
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
	} else {
		out, runErr = w.deps.ExternalHarness.RunExternalHarness(runCtx, req)
	}
	finished := time.Now().UTC()
	out.ToolCalls = normalizeExternalHarnessToolCalls(step, out.ToolCalls)
	w.emitExternalHarnessTrace(ctx, in, settings, step, req, systemPrompt, out, runErr, started, finished)
	return out, runErr
}

const externalSessionInstructionsDigestKey = "_guild_instructions_digest"

func externalInstructionsBlock(systemPrompt, agentMemoryContext string) string {
	block := strings.TrimSpace(systemPrompt)
	if memCtx := strings.TrimSpace(agentMemoryContext); memCtx != "" {
		if block != "" {
			block += "\n\n" + memCtx
		} else {
			block = memCtx
		}
	}
	return block
}

func externalInstructionsDigest(block string) string {
	trimmed := strings.TrimSpace(block)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])
}

func extractExternalSessionInstructionsDigest(opts json.RawMessage) string {
	if len(opts) == 0 || !json.Valid(opts) {
		return ""
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(opts, &m); err != nil {
		return ""
	}
	raw, ok := m[externalSessionInstructionsDigestKey]
	if !ok {
		return ""
	}
	var digest string
	if err := json.Unmarshal(raw, &digest); err != nil {
		return ""
	}
	return strings.TrimSpace(digest)
}

func mergeExternalSessionOptions(prevOpts, nextOpts json.RawMessage, instructionsDigest string) json.RawMessage {
	merged := make(map[string]json.RawMessage)
	if len(prevOpts) > 0 && json.Valid(prevOpts) {
		_ = json.Unmarshal(prevOpts, &merged)
	}
	if len(nextOpts) > 0 && json.Valid(nextOpts) {
		var nextMap map[string]json.RawMessage
		if json.Unmarshal(nextOpts, &nextMap) == nil {
			for k, v := range nextMap {
				merged[k] = v
			}
		}
	}
	if instructionsDigest != "" {
		if raw, err := json.Marshal(instructionsDigest); err == nil {
			merged[externalSessionInstructionsDigestKey] = raw
		}
	} else {
		delete(merged, externalSessionInstructionsDigestKey)
	}
	if len(merged) == 0 {
		return json.RawMessage(`{}`)
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return out
}

const externalHarnessNoSubagentsGuardrail = "System note: Native harness subagents are disabled and must never be invoked. Coordinate with existing teammates through task_swarm_post. Any participant can add a teammate via Guild's `task_swarm_spawn_worker` MCP tool."

func injectExternalHarnessGuardrail(prompt string) string {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" {
		return externalHarnessNoSubagentsGuardrail
	}
	if strings.Contains(trimmed, externalHarnessNoSubagentsGuardrail) {
		return prompt
	}
	return trimmed + "\n\n" + externalHarnessNoSubagentsGuardrail
}

func buildExternalHarnessPrompt(userText, systemPrompt, resumeSessionID string) string {
	prompt := userText
	if strings.TrimSpace(resumeSessionID) == "" {
		if sys := strings.TrimSpace(systemPrompt); sys != "" {
			if strings.TrimSpace(prompt) != "" {
				prompt = "<system_instructions>\n" + sys + "\n</system_instructions>\n\n" + prompt
			} else {
				prompt = "<system_instructions>\n" + sys + "\n</system_instructions>"
			}
		}
	}
	return injectExternalHarnessGuardrail(prompt)
}

// buildExternalHarnessFallbackPrompt constructs a self-contained prompt with
// system instructions and prior conversation history for the case where an
// external ACP session cannot be resumed (e.g. runner restart or idle eviction).
func buildExternalHarnessFallbackPrompt(userText, systemPrompt string, history []agentloop.ModelMessage) string {
	var b strings.Builder
	if sys := strings.TrimSpace(systemPrompt); sys != "" {
		b.WriteString("<system_instructions>\n")
		b.WriteString(sys)
		b.WriteString("\n</system_instructions>\n\n")
	}
	var prior []string
	for _, m := range history {
		text := strings.TrimSpace(m.Text)
		if text == "" {
			continue
		}
		if m.Role == "user" || m.Role == "assistant" {
			prior = append(prior, fmt.Sprintf("[%s]: %s", m.Role, text))
		}
	}
	if len(prior) > 0 {
		// Keep a bounded recent window so the fallback prompt stays compact.
		const maxPrior = 40
		if len(prior) > maxPrior {
			prior = prior[len(prior)-maxPrior:]
		}
		b.WriteString("<prior_conversation>\n")
		for _, line := range prior {
			b.WriteString(line)
			b.WriteByte('\n')
		}
		b.WriteString("</prior_conversation>\n\n")
	}
	if u := strings.TrimSpace(userText); u != "" {
		b.WriteString(u)
	}
	return injectExternalHarnessGuardrail(b.String())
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
	metaPool := ""
	if in.Metadata != nil {
		metaModel = in.Metadata["model"]
		metaMode = in.Metadata["mode"]
		metaThought = in.Metadata["thought_level"]
		workingDir = in.Metadata["working_dir"]
		metaPool = in.Metadata["machine_pool"]
	}
	acpInputMode := strings.TrimSpace(in.Mode)
	switch strings.ToLower(acpInputMode) {
	case "queue", "stop_and_send", "steer":
		acpInputMode = ""
	}
	model := firstNonEmpty(in.ModelOverride, metaModel, settings.Model, prevModel)
	mode := firstNonEmpty(metaMode, acpInputMode, prevMode)
	thoughtLevel := firstNonEmpty(metaThought, prevThought)
	pool := firstNonEmpty(metaPool, settings.MachinePool)

	var inputAttRefs []agentloop.AttachmentRef
	if len(in.AttachmentIDs) > 0 && len(result.Messages) > 0 {
		lastMsg := result.Messages[len(result.Messages)-1]
		for _, part := range lastMsg.Parts {
			if part.Type == "attachment" && part.Attachment != nil && part.Attachment.ID != "" {
				inputAttRefs = append(inputAttRefs, *part.Attachment)
			}
		}
	}

	prevMsgCount := len(result.Messages)
	_ = w.ensureContextMessages(ctx, in, settings, agentloop.ToolCatalog{}, result, 0)
	newContextMsgs := result.Messages[prevMsgCount:]

	instructionsBlock := externalInstructionsBlock(settings.SystemPrompt, settings.AgentMemoryContext)
	instructionsDigest := externalInstructionsDigest(instructionsBlock)
	effectiveSystemPrompt := instructionsBlock
	for _, block := range dynamicContextBlocks(in, settings, agentloop.ToolCatalog{}, result.StartedAt) {
		if c := strings.TrimSpace(block.content); c != "" {
			if effectiveSystemPrompt != "" {
				effectiveSystemPrompt += "\n\n" + c
			} else {
				effectiveSystemPrompt = c
			}
		}
	}

	turnInputText := in.Text
	if strings.TrimSpace(resumeSessionID) != "" {
		var resumePrefixParts []string
		prevDigest := ""
		if prevSession != nil {
			prevDigest = extractExternalSessionInstructionsDigest(prevSession.OptionsJSON)
		}
		if instructionsBlock != "" && prevDigest != instructionsDigest {
			resumePrefixParts = append(resumePrefixParts, "<updated_system_instructions>\n"+instructionsBlock+"\n</updated_system_instructions>")
		}
		for _, m := range newContextMsgs {
			if txt := strings.TrimSpace(m.Text); txt != "" {
				resumePrefixParts = append(resumePrefixParts, txt)
			}
		}
		if len(resumePrefixParts) > 0 {
			joined := strings.Join(resumePrefixParts, "\n\n")
			if strings.TrimSpace(turnInputText) != "" {
				turnInputText = joined + "\n\n" + turnInputText
			} else {
				turnInputText = joined
			}
		}
	}

	currentPrompt := buildExternalHarnessPrompt(turnInputText, effectiveSystemPrompt, resumeSessionID)
	fallbackPrompt := ""
	if strings.TrimSpace(resumeSessionID) != "" {
		fallbackPrompt = buildExternalHarnessFallbackPrompt(in.Text, effectiveSystemPrompt, in.Messages)
	} else if len(in.Messages) > 0 {
		// Fresh external-harness session on a conversation with existing history
		// (e.g. profile switched from Guild runtime or changed external harness):
		// seed the new session with the prior conversation history.
		currentPrompt = buildExternalHarnessFallbackPrompt(in.Text, effectiveSystemPrompt, in.Messages)
	}

	var promptAttachments []acp.ContentBlock
	if len(inputAttRefs) > 0 {
		attRefs := inputAttRefs
		if len(attRefs) > 0 {
			hydrated, _ := restate.Run(ctx, func(rc restate.RunContext) ([]acp.ContentBlock, error) {
				const maxInlineAttachmentBytes = 1536 * 1024 // ~2 MiB base64
				const maxInlineTextBytes = 256 * 1024
				const maxTotalEncodedAttachmentBytes = 2 * 1024 * 1024 // leaves headroom under workerCallback 4 MiB body limit
				attStore, hasHydrate := w.deps.Store.(interface {
					HydrateAttachment(ctx context.Context, in SubmitRequest, id string) ([]byte, string, error)
				})
				var blocks []acp.ContentBlock
				totalEncoded := 0
				for _, ref := range attRefs {
					var data []byte
					mime := ref.ContentType
					if hasHydrate {
						if raw, ct, hErr := attStore.HydrateAttachment(rc, in.SubmitRequest, ref.ID); hErr == nil {
							data = raw
							if ct != "" {
								mime = ct
							}
						}
					}
					if len(data) == 0 {
						blocks = append(blocks, acp.ContentBlock{
							Type: "text",
							Text: fmt.Sprintf("[Attached file: %s (%s, %d bytes)]", ref.Filename, mime, ref.SizeBytes),
						})
						continue
					}
					b64Len := ((len(data) + 2) / 3) * 4
					if strings.HasPrefix(strings.ToLower(mime), "image/") && len(data) <= maxInlineAttachmentBytes && totalEncoded+b64Len <= maxTotalEncodedAttachmentBytes {
						blocks = append(blocks, acp.ContentBlock{
							Type:     "image",
							MimeType: mime,
							Data:     base64.StdEncoding.EncodeToString(data),
						})
						totalEncoded += b64Len
						continue
					}
					uri := fmt.Sprintf("guild://attachment/%s/%s", ref.ID, ref.Filename)
					if utf8.Valid(data) && len(data) <= maxInlineTextBytes && totalEncoded+len(data) <= maxTotalEncodedAttachmentBytes {
						blocks = append(blocks, acp.ContentBlock{
							Type: "resource",
							Resource: &acp.EmbeddedResource{
								URI:      uri,
								MimeType: mime,
								Text:     string(data),
							},
						})
						totalEncoded += len(data)
						continue
					}
					if len(data) <= maxInlineAttachmentBytes && totalEncoded+b64Len <= maxTotalEncodedAttachmentBytes {
						blocks = append(blocks, acp.ContentBlock{
							Type: "resource",
							Resource: &acp.EmbeddedResource{
								URI:      uri,
								MimeType: mime,
								Blob:     base64.StdEncoding.EncodeToString(data),
							},
						})
						totalEncoded += b64Len
						continue
					}
					blocks = append(blocks, acp.ContentBlock{
						Type: "text",
						Text: fmt.Sprintf("[Attached file: %s (%s, %d bytes — too large to inline)]", ref.Filename, mime, len(data)),
					})
				}
				return blocks, nil
			}, restate.WithName("external-harness-hydrate-attachments"), restate.WithMaxRetryAttempts(2))
			promptAttachments = hydrated
		}
	}

	for step := 1; ; step++ {
		w.phaseStep(ctx, in, step, "working")

		var stepAttachments []acp.ContentBlock
		if step == 1 {
			stepAttachments = promptAttachments
		}
		req := ExternalHarnessRequest{
			OrgID:           in.OrgID,
			UserID:          in.UserID,
			ChatID:          in.ChatID,
			TurnID:          in.MessageID,
			ProfileID:       settings.ProfileID,
			Harness:         settings.ExternalHarness,
			Pool:            pool,
			MachineID:       machineID,
			ResumeSessionID: resumeSessionID,
			Model:           model,
			Mode:            mode,
			ThoughtLevel:    thoughtLevel,
			Prompt:          currentPrompt,
			FallbackPrompt:  fallbackPrompt,
			Attachments:     stepAttachments,
			WorkingDir:      workingDir,
			Metadata:        in.Metadata,
			Approval:        settings.Approval,
		}

		stepSystemPrompt := ""
		if step == 1 && strings.TrimSpace(resumeSessionID) == "" {
			stepSystemPrompt = strings.TrimSpace(settings.SystemPrompt)
		}

		res, err := restate.Run(ctx, func(rc restate.RunContext) (ExternalHarnessResult, error) {
			out, runErr := w.executeExternalHarnessStep(rc, in, settings, step, req, stepSystemPrompt)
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
			var prevOpts json.RawMessage
			if prevSession != nil {
				prevOpts = prevSession.OptionsJSON
			}
			mergedOpts := mergeExternalSessionOptions(prevOpts, res.OptionsJSON, instructionsDigest)
			if prevSession == nil {
				prevSession = &ExternalHarnessSessionState{}
			}
			prevSession.ExternalSessionID = res.SessionID
			prevSession.OptionsJSON = mergedOpts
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
						OptionsJSON:       mergedOpts,
					})
				}, restate.WithName(fmt.Sprintf("external-harness-save-session-%d", step)), restate.WithMaxRetryAttempts(2))
				if saveErr != nil {
					return false, saveErr
				}
			}
		}

		addUsage(&result.Usage, res.Usage)
		fullText := strings.TrimSpace(res.Text)
		terminalText := firstNonEmpty(strings.TrimSpace(res.FinalPromptText), fullText)
		result.Text = terminalText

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

		// When a live steer caused an ACP continuation prompt, persist the
		// pre-steer transcript prefix and the terminal continuation reply as
		// separate assistant_message events so both RunResult.Text and restart
		// transcript recovery see the clean terminal continuation reply.
		priorText := ""
		if terminalText != "" && fullText != "" && terminalText != fullText {
			priorText = strings.TrimSpace(strings.TrimSuffix(fullText, terminalText))
		}
		if priorText != "" {
			if err := w.commitStep(ctx, in, step, agentloop.LLMStepResult{
				Text:        priorText,
				Thinking:    res.Thinking,
				Model:       resolvedModel,
				Usage:       res.Usage,
				ToolCalls:   toolCalls,
				Interrupted: false,
			}); err != nil {
				return false, err
			}
			if len(toolResultEvents) > 0 {
				w.deps.sinkEvents(ctx, in.ChatID, toolResultEvents...)
			}
			w.deps.sinkEvents(ctx, in.ChatID, Event{
				ID:    eventID(in.MessageID, step, "assistant-final"),
				Type:  "assistant_message",
				RunID: in.MessageID,
				Payload: map[string]any{
					"type":   "assistant_message",
					"blocks": []map[string]any{{"type": "text", "text": terminalText}},
					"model":  resolvedModel,
					"turn":   in.Number,
					"step":   step,
				},
			})
		} else {
			if err := w.commitStep(ctx, in, step, agentloop.LLMStepResult{
				Text:        terminalText,
				Thinking:    res.Thinking,
				Model:       resolvedModel,
				Usage:       res.Usage,
				ToolCalls:   toolCalls,
				Interrupted: res.Interrupted,
			}); err != nil {
				return false, err
			}
			if len(toolResultEvents) > 0 {
				w.deps.sinkEvents(ctx, in.ChatID, toolResultEvents...)
			}
		}

		result.Messages = append(result.Messages, agentloop.ModelMessage{
			Role:      "assistant",
			Text:      fullText,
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
		steers := drain.Steers
		if len(steers) == 0 {
			// Atomically settle the turn with ChatSession so any steer enqueued
			// after DrainSteers is returned here instead of leaving the turn unsettled.
			commit, commitErr := restate.Object[CommitResult](ctx, chatService, in.ChatID, "CommitTurnResult").Request(*result)
			if commitErr != nil {
				return false, commitErr
			}
			if commit.Settled {
				if commit.Status != "" {
					result.Status = commit.Status
				}
				return true, nil
			}
			steers = commit.Steers
		}
		var steerErr error
		result.Messages, steerErr = w.appendResolvedSteers(ctx, in.ChatID, result.Messages, steers)
		if steerErr != nil {
			return false, steerErr
		}
		var steerParts []string
		for _, st := range steers {
			if txt := strings.TrimSpace(st.Text); txt != "" {
				steerParts = append(steerParts, txt)
			}
		}
		if len(steerParts) == 0 {
			commit, commitErr := restate.Object[CommitResult](ctx, chatService, in.ChatID, "CommitTurnResult").Request(*result)
			if commitErr != nil {
				return false, commitErr
			}
			if commit.Settled {
				if commit.Status != "" {
					result.Status = commit.Status
				}
				return true, nil
			}
			continue
		}
		priorHistory := result.Messages
		if len(steers) > 0 && len(priorHistory) >= len(steers) {
			priorHistory = priorHistory[:len(priorHistory)-len(steers)]
		}
		steerText := strings.Join(steerParts, "\n\n")
		currentPrompt = steerText
		fallbackPrompt = buildExternalHarnessFallbackPrompt(steerText, effectiveSystemPrompt, priorHistory)
		model = firstNonEmpty(res.Model, model)
		mode = resolvedMode
		thoughtLevel = resolvedThought
	}
}
