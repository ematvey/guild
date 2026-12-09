package kagent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"guild.dev/server/internal/config"
	"guild.dev/server/internal/db"
	"guild.dev/server/internal/org"
	"guild.dev/server/internal/s3"
	"guild.dev/server/internal/threads"
)

const (
	attachmentInlineLimit = 80_000
	documentCharsPerTurn  = 4 * attachmentInlineLimit
	mediaBytesPerTurn     = 8 * 1024 * 1024
	threadFilesGuidance   = "Thread files (send the listed headers with each request, GET to list or download, POST application/octet-stream bytes to upload with a filename query parameter):"
)

// TurnInstructionInput carries per-Turn context for dynamic system instruction assembly (G03, G13).
type TurnInstructionInput struct {
	OrgID          string
	UserID         string
	ChatID         string
	CommandID      string
	UserText       string
	ProjectContext *threads.ProjectContext
	Unattended     bool
}

// InstructionAssembler builds per-Turn dynamic system instructions (OpenUI + Skills + Project AGENTS.md).
// Implementations are plugged in at server wiring time.
type InstructionAssembler interface {
	AssembleTurnInstructions(ctx context.Context, in TurnInstructionInput) (string, error)
}

// StreamSink receives live streaming deltas during active Turn execution.
type StreamSink interface {
	OnLiveDelta(chatID, commandID, kind, content string)
	OnLiveDone(chatID, commandID, messageID string)
}

// TurnEndedHook is invoked asynchronously when a Turn settles terminally (e.g., Web Push).
type TurnEndedHook func(ctx context.Context, orgID, userID, chatID, title string, failed bool)

// AdmissionTokenProvider resolves a Member's verified OIDC ID token for kagent admission.
type AdmissionTokenProvider func(ctx context.Context, orgID, userID string) (string, error)

// OrgSettingsReader reads Control Center Thread target Agent settings (satisfied by *org.Store).
type OrgSettingsReader interface {
	GetIdentity(ctx context.Context, orgID string) (*org.Identity, error)
}

// Runtime orchestrates hosted kagent Turns, queue drain, stop-and-send, compaction,
// context occupancy, usage persistence, and startup recovery.
type Runtime struct {
	cfg           *config.Config
	store         *threads.Store
	objects       s3.Store
	client        *Client
	k8s           K8sManager
	orgStore      OrgSettingsReader
	assembler     InstructionAssembler
	streamSink    StreamSink
	onTurnEnded   TurnEndedHook
	admissionTok  AdmissionTokenProvider
	logger        *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	liveMu      sync.RWMutex
	liveBuffers map[string]threads.LiveBuffers

	settlingMu sync.Mutex
	settling   map[string]struct{}

	compactMu       sync.RWMutex
	compactionCache map[string]*threads.CompactionResult

	// Optional test tuning hooks.
	admissionAbsentWindow time.Duration
	pollBackoff           time.Duration
}

// RuntimeOption configures optional collaborators on Runtime.
type RuntimeOption func(*Runtime)

func WithK8sManager(m K8sManager) RuntimeOption               { return func(r *Runtime) { r.k8s = m } }
func WithOrgSettings(o OrgSettingsReader) RuntimeOption       { return func(r *Runtime) { r.orgStore = o } }
func WithInstructionAssembler(a InstructionAssembler) RuntimeOption { return func(r *Runtime) { r.assembler = a } }
func WithStreamSink(s StreamSink) RuntimeOption               { return func(r *Runtime) { r.streamSink = s } }
func WithTurnEndedHook(h TurnEndedHook) RuntimeOption         { return func(r *Runtime) { r.onTurnEnded = h } }
func WithAdmissionToken(fn AdmissionTokenProvider) RuntimeOption { return func(r *Runtime) { r.admissionTok = fn } }
func WithLogger(l *slog.Logger) RuntimeOption                 { return func(r *Runtime) { r.logger = l } }

// NewRuntime creates a hosted kagent Turn orchestrator.
func NewRuntime(
	cfg *config.Config,
	store *threads.Store,
	objects s3.Store,
	client *Client,
	opts ...RuntimeOption,
) *Runtime {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runtime{
		cfg:                   cfg,
		store:                 store,
		objects:               objects,
		client:                client,
		logger:                slog.Default(),
		ctx:                   ctx,
		cancel:                cancel,
		liveBuffers:           make(map[string]threads.LiveBuffers),
		settling:              make(map[string]struct{}),
		compactionCache:       make(map[string]*threads.CompactionResult),
		admissionAbsentWindow: 30 * time.Second,
		pollBackoff:           100 * time.Millisecond,
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// Close cancels background goroutines and waits for active Turn observers to stop cleanly.
func (r *Runtime) Close() {
	r.cancel()
	r.wg.Wait()
}

// LiveBuffers returns the current unpersisted streaming text/thinking buffers for chatID.
func (r *Runtime) LiveBuffers(chatID string) threads.LiveBuffers {
	r.liveMu.RLock()
	defer r.liveMu.RUnlock()
	return r.liveBuffers[chatID]
}

func (r *Runtime) setLiveBuffers(chatID, text, thinking string) {
	r.liveMu.Lock()
	r.liveBuffers[chatID] = threads.LiveBuffers{Text: text, Thinking: thinking}
	r.liveMu.Unlock()
}

func (r *Runtime) clearLiveBuffers(chatID string) {
	r.liveMu.Lock()
	delete(r.liveBuffers, chatID)
	r.liveMu.Unlock()
}

// ResolveThreadTarget returns the effective kagent "namespace/name" target for chatID:
// existing Threads preserve their bound Session agent; new Threads use Control Center's
// thread_kagent_agent setting, falling back to GUILD_KAGENT_PERSONAL_AGENT (G05).
func (r *Runtime) ResolveThreadTarget(ctx context.Context, orgID, chatID string) (string, *string, error) {
	session, err := r.store.GetSession(ctx, orgID, chatID)
	if err != nil {
		return "", nil, err
	}
	if session.Agent != nil && strings.TrimSpace(*session.Agent) != "" {
		return strings.TrimSpace(*session.Agent), session.SessionID, nil
	}
	var target string
	if r.orgStore != nil {
		if id, err := r.orgStore.GetIdentity(ctx, orgID); err == nil && id != nil {
			target = strings.TrimSpace(id.ThreadKagentAgent)
		}
	}
	if target == "" && r.cfg != nil {
		target = strings.TrimSpace(r.cfg.Kagent.PersonalAgent)
	}
	if target == "" {
		return "", nil, threads.ErrConflict(
			"thread_agent_not_configured",
			"No default Thread kagent Agent is configured. Set thread_kagent_agent in Control Center or GUILD_KAGENT_PERSONAL_AGENT.",
		)
	}
	return target, session.SessionID, nil
}

// Submit durably accepts a Turn command and kicks off queue admission (G11, G12).
func (r *Runtime) Submit(ctx context.Context, orgID, userID, chatID string, req threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
	target, _, err := r.ResolveThreadTarget(ctx, orgID, chatID)
	if err != nil {
		return nil, err
	}
	stopAndSend := req.SendMode == "stop_and_send" || req.SendMode == "steer"
	payload := threads.TurnPayload{
		UserMessage:   req.Content,
		AttachmentIDs: req.AttachmentIDs,
		KagentTarget:  target,
		ProjectID:     req.ProjectID,
		Unattended:    req.Unattended,
		SendMode:      req.SendMode,
	}
	cmd, err := r.store.AcceptTurnCommand(ctx, req.MessageID, orgID, userID, chatID, req, payload, stopAndSend)
	if err != nil {
		return nil, err
	}
	if stopAndSend {
		// Cancel any active kagent Task so the stop_and_send command admits once settled.
		r.triggerCancelActive(ctx, chatID)
	}
	r.drainAsync(chatID)
	if refreshed, err := r.store.GetTurnCommand(ctx, cmd.ID, chatID); err == nil && refreshed != nil {
		return refreshed, nil
	}
	return cmd, nil
}

// Stop requests cancellation of the active kagent Task on chatID and awaits terminal settlement.
func (r *Runtime) Stop(ctx context.Context, orgID, userID, chatID string) error {
	running, err := r.store.RequestStop(ctx, chatID)
	if err != nil {
		return err
	}
	if running == nil {
		return nil
	}
	return r.cancelAndAwaitSettlement(ctx, running)
}

// StopAndSend durably marks a pending queued command as stop_and_send, cancels the active
// kagent Task, awaits terminal settlement, and dispatches the selected command once in
// the same Session (G11/G12).
func (r *Runtime) StopAndSend(ctx context.Context, orgID, userID, chatID, messageID string) error {
	running, err := r.store.MarkStopAndSend(ctx, chatID, messageID)
	if err != nil {
		return err
	}
	if running != nil {
		if err := r.cancelAndAwaitSettlement(ctx, running); err != nil {
			r.logger.Warn("stop_and_send cancel settlement warning", "chat_id", chatID, "err", err)
		}
	}
	r.drainAsync(chatID)
	return nil
}

// Recover reconciles active running kagent commands (including pending stop requests)
// and drains queued / stop_and_send commands after a server restart (G11/G12).
func (r *Runtime) Recover(ctx context.Context) error {
	active, err := r.store.ActiveKagentCommands(ctx, "")
	if err != nil {
		return err
	}
	for _, cmd := range active {
		c := cmd
		r.spawn(func() {
			r.recoverRunningCommand(&c)
		})
	}
	queuedChats, err := r.store.QueuedKagentChats(ctx)
	if err != nil {
		return err
	}
	for _, chatID := range queuedChats {
		r.drainAsync(chatID)
	}
	return nil
}

func (r *Runtime) recoverRunningCommand(cmd *threads.KagentCommand) {
	if cmd.KagentTaskID != nil && *cmd.KagentTaskID != "" {
		r.followTask(cmd, true, TaskUsage{})
		return
	}
	session, err := r.store.GetSession(r.ctx, cmd.OrgID, cmd.ChatID)
	var sessionID string
	if err == nil && session != nil && session.SessionID != nil {
		sessionID = *session.SessionID
	}
	r.recoverUncertainAdmission(cmd, sessionID)
}

func (r *Runtime) triggerCancelActive(ctx context.Context, chatID string) {
	active, err := r.store.ActiveKagentCommands(ctx, chatID)
	if err != nil || len(active) == 0 {
		return
	}
	for i := range active {
		cmd := active[i]
		r.spawn(func() {
			_ = r.cancelAndAwaitSettlement(r.ctx, &cmd)
		})
	}
}

func (r *Runtime) cancelAndAwaitSettlement(ctx context.Context, cmd *threads.KagentCommand) error {
	cancelSent := false
	tryCancel := func(taskID string) bool {
		if taskID == "" || cmd.KagentTarget == "" {
			return false
		}
		bearer := r.bearerFor(ctx, cmd.OrgID, cmd.UserID)
		task, err := r.client.CancelTask(ctx, cmd.KagentTarget, taskID, bearer, "")
		cancelSent = true
		if err == nil && task != nil && IsTerminalState(task.Status.State) {
			tid := taskID
			cmd.KagentTaskID = &tid
			r.settle(cmd, task, ParseTaskUsage(task.Metadata))
			return true
		}
		return false
	}

	if cmd.KagentTaskID != nil && *cmd.KagentTaskID != "" {
		if tryCancel(*cmd.KagentTaskID) {
			return nil
		}
	}
	// Wait for LinkTask (if admission was still in flight) and terminal settlement.
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		cur, err := r.store.GetTurnCommand(ctx, cmd.ID, cmd.ChatID)
		if err != nil || cur == nil || cur.Status != "running" {
			return nil
		}
		if cur.KagentTaskID != nil && *cur.KagentTaskID != "" && cmd.KagentTarget != "" {
			if !cancelSent {
				if tryCancel(*cur.KagentTaskID) {
					return nil
				}
			} else {
				bearer := r.bearerFor(ctx, cmd.OrgID, cmd.UserID)
				if task, err := r.client.GetTask(ctx, cmd.KagentTarget, *cur.KagentTaskID, bearer, ""); err == nil && task != nil && IsTerminalState(task.Status.State) {
					cmd.KagentTaskID = cur.KagentTaskID
					r.settle(cmd, task, ParseTaskUsage(task.Metadata))
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.ctx.Done():
			return r.ctx.Err()
		case <-deadline.C:
			return nil
		case <-ticker.C:
		}
	}
}

func (r *Runtime) spawn(fn func()) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		fn()
	}()
}

func (r *Runtime) drainAsync(chatID string) {
	if r.ctx.Err() != nil {
		return
	}
	r.spawn(func() {
		r.drain(chatID)
	})
}

func (r *Runtime) drain(chatID string) {
	if r.ctx.Err() != nil {
		return
	}
	cmd, err := r.store.AdmitNextKagent(r.ctx, chatID)
	if err != nil {
		r.logger.Warn("admit next kagent command failed", "chat_id", chatID, "err", err)
		return
	}
	if cmd == nil {
		return
	}
	r.executeCommand(cmd)
}

func (r *Runtime) executeCommand(cmd *threads.KagentCommand) {
	ctx := r.ctx
	session, err := r.store.GetSession(ctx, cmd.OrgID, cmd.ChatID)
	if err != nil {
		r.settle(cmd, nil, TaskUsage{})
		return
	}
	target := cmd.KagentTarget
	if session.Agent != nil && *session.Agent != "" {
		target = *session.Agent
	}
	if target == "" {
		r.settle(cmd, nil, TaskUsage{})
		return
	}
	cmd.KagentTarget = target

	var sessionID string
	if session.SessionID != nil {
		sessionID = *session.SessionID
	}

	// Build user attachment chips, inline document blocks, and raw image/audio A2A parts (G14).
	allAttachments, _ := r.store.ListAttachments(ctx, cmd.OrgID, cmd.ChatID)
	chips, inlineText, mediaParts := r.buildTurnAttachments(ctx, cmd.OrgID, cmd.Payload.AttachmentIDs, allAttachments)

	// Persist user_message event idempotently under command.ID.
	userPayload := map[string]any{
		"type":        "user_message",
		"content":     cmd.MemberText,
		"attachments": chips,
	}
	if _, _, err := r.store.AppendEvent(ctx, cmd.ChatID, cmd.ID, "user_message", userPayload); err != nil {
		r.logger.Warn("append user_message failed", "chat_id", cmd.ChatID, "err", err)
	}

	// Fire asynchronous Thread title generation on first message.
	r.spawn(func() { r.maybeNameThread(cmd) })

	// Assemble per-Turn dynamic system instructions (G03 + G13) without mutating AgentTemplate.
	metadata := make(map[string]any)
	var extensions []string
	if r.assembler != nil {
		if instr, err := r.assembler.AssembleTurnInstructions(ctx, TurnInstructionInput{
			OrgID:          cmd.OrgID,
			UserID:         cmd.UserID,
			ChatID:         cmd.ChatID,
			CommandID:      cmd.ID,
			UserText:       cmd.MemberText,
			ProjectContext: cmd.ProjectContext,
			Unattended:     cmd.Payload.Unattended,
		}); err == nil && strings.TrimSpace(instr) != "" {
			metadata[ExtTurnInstructions] = map[string]any{"instructions": instr}
			extensions = append(extensions, ExtTurnInstructions)
		}
	}

	// Always include hosted-files download/upload guidance on EVERY Turn — even file-less turns! (G14)
	filesGuidance := r.buildHostedFilesGuidance(target, cmd.ID, cmd.Payload.AttachmentIDs, allAttachments)
	var textParts []string
	if strings.TrimSpace(cmd.MemberText) != "" {
		textParts = append(textParts, cmd.MemberText)
	}
	if inlineText != "" {
		textParts = append(textParts, inlineText)
	}
	if filesGuidance != "" {
		textParts = append(textParts, filesGuidance)
	}
	parts := make([]A2APart, 0, 1+len(mediaParts))
	parts = append(parts, A2APart{Text: strings.Join(textParts, "\n\n")})
	parts = append(parts, mediaParts...)

	msg := A2AMessage{
		MessageID:  cmd.ID,
		Role:       "ROLE_USER",
		Parts:      parts,
		ContextID:  sessionID,
		Extensions: extensions,
		Metadata:   metadata,
	}

	bearer := r.bearerFor(ctx, cmd.OrgID, cmd.UserID)
	var finalTask *A2ATask
	var latestUsage TaskUsage
	var textBuf, thinkBuf strings.Builder

	streamErr := r.client.SendStreamingMessage(ctx, target, msg, bearer, "", func(update A2AUpdate) error {
		taskID, ctxID := extractUpdateIDs(update)
		if ctxID != "" && sessionID != "" && ctxID != sessionID {
			// Upstream moved to a replacement Session: record one durable restoration event (G05).
			_ = r.store.ReplaceKagentSession(ctx, cmd.ChatID, target, ctxID)
			_, _, _ = r.store.RecordSessionRestored(ctx, cmd.ChatID, ctxID)
			sessionID = ctxID
		}
		if (cmd.KagentTaskID == nil || *cmd.KagentTaskID == "") && taskID != "" && ctxID != "" {
			_ = r.store.LinkTask(ctx, cmd.ChatID, cmd.OrgID, cmd.ID, target, ctxID, taskID)
			tid := taskID
			cmd.KagentTaskID = &tid
			if sessionID == "" {
				sessionID = ctxID
			}
			r.SyncTitle(cmd.ChatID)
			if cur, cerr := r.store.GetTurnCommand(ctx, cmd.ID, cmd.ChatID); cerr == nil && cur != nil {
				var cp threads.TurnPayload
				if json.Unmarshal(cur.Payload, &cp) == nil && cp.KagentStopRequested {
					_, _ = r.client.CancelTask(ctx, target, taskID, bearer, "")
				}
			}
		}
		r.observeUpdate(ctx, cmd, update, &textBuf, &thinkBuf, &finalTask, &latestUsage)
		return nil
	})

	// If the upstream Session went missing (G05), create/re-send on a fresh Session and record restoration event.
	if errors.Is(streamErr, ErrSessionNotFound) && sessionID != "" {
		msg.ContextID = ""
		streamErr = r.client.SendStreamingMessage(ctx, target, msg, bearer, "", func(update A2AUpdate) error {
			taskID, ctxID := extractUpdateIDs(update)
			if ctxID != "" && ctxID != sessionID {
				_ = r.store.ReplaceKagentSession(ctx, cmd.ChatID, target, ctxID)
				_, _, _ = r.store.RecordSessionRestored(ctx, cmd.ChatID, ctxID)
				sessionID = ctxID
			}
			if (cmd.KagentTaskID == nil || *cmd.KagentTaskID == "") && taskID != "" && ctxID != "" {
				_ = r.store.LinkTask(ctx, cmd.ChatID, cmd.OrgID, cmd.ID, target, ctxID, taskID)
				tid := taskID
				cmd.KagentTaskID = &tid
			}
			r.observeUpdate(ctx, cmd, update, &textBuf, &thinkBuf, &finalTask, &latestUsage)
			return nil
		})
	}

	if streamErr != nil && ctx.Err() == nil {
		r.logger.Warn("kagent send stream interrupted", "chat_id", cmd.ChatID, "err", streamErr)
	}
	if ctx.Err() != nil {
		return
	}

	// Check if Task paused for HITL (approval or ask_user).
	if finalTask != nil && IsInputRequiredState(finalTask.Status.State) {
		r.handlePause(ctx, cmd, finalTask)
		return
	}

	if finalTask != nil && IsTerminalState(finalTask.Status.State) {
		usage := ParseTaskUsage(finalTask.Metadata)
		if !usage.Known {
			usage = latestUsage
		}
		r.settle(cmd, finalTask, usage)
		return
	}

	if cmd.KagentTaskID != nil && *cmd.KagentTaskID != "" {
		r.followTask(cmd, false, latestUsage)
		return
	}
	r.recoverUncertainAdmission(cmd, sessionID)
}

func (r *Runtime) observeUpdate(
	ctx context.Context,
	cmd *threads.KagentCommand,
	update A2AUpdate,
	textBuf, thinkBuf *strings.Builder,
	finalTask **A2ATask,
	latestUsage *TaskUsage,
) {
	if update.ArtifactUpdate != nil {
		art := update.ArtifactUpdate.Artifact
		if delta := AnswerText(art.Parts); delta != "" {
			textBuf.WriteString(delta)
			if r.streamSink != nil {
				r.streamSink.OnLiveDelta(cmd.ChatID, cmd.ID, "delta", delta)
			}
		}
		if thought := ReasoningSummary(art); thought != "" {
			thinkBuf.WriteString(thought)
			if r.streamSink != nil {
				r.streamSink.OnLiveDelta(cmd.ChatID, cmd.ID, "thinking_delta", thought)
			}
		}
		r.setLiveBuffers(cmd.ChatID, textBuf.String(), thinkBuf.String())
		r.recordOccupancyFromMetadata(ctx, cmd.ChatID, art.Metadata)
	}
	if update.StatusUpdate != nil {
		r.recordOccupancyFromMetadata(ctx, cmd.ChatID, update.StatusUpdate.Metadata)
		if IsTerminalState(update.StatusUpdate.Status.State) {
			if u := ParseTaskUsage(update.StatusUpdate.Metadata); u.Known {
				*latestUsage = u
			}
			// Synthesize a Task snapshot when server only streams StatusUpdate without a full Task object.
			if *finalTask == nil {
				t := &A2ATask{
					ID:        update.StatusUpdate.TaskID,
					ContextID: update.StatusUpdate.ContextID,
					Status:    update.StatusUpdate.Status,
					Metadata:  update.StatusUpdate.Metadata,
				}
				if textBuf.Len() > 0 {
					t.Artifacts = []A2AArtifact{{
						ArtifactID: "stream-text",
						Parts:      []A2APart{{Text: textBuf.String()}},
					}}
				}
				*finalTask = t
			} else {
				(*finalTask).Status = update.StatusUpdate.Status
				if update.StatusUpdate.Metadata != nil {
					if (*finalTask).Metadata == nil {
						(*finalTask).Metadata = update.StatusUpdate.Metadata
					}
				}
			}
		} else if IsInputRequiredState(update.StatusUpdate.Status.State) {
			*finalTask = &A2ATask{
				ID:        update.StatusUpdate.TaskID,
				ContextID: update.StatusUpdate.ContextID,
				Status:    update.StatusUpdate.Status,
				Metadata:  update.StatusUpdate.Metadata,
			}
		}
	}
	if update.Task != nil {
		*finalTask = update.Task
		r.recordOccupancyFromMetadata(ctx, cmd.ChatID, update.Task.Metadata)
		for _, art := range update.Task.Artifacts {
			r.recordOccupancyFromMetadata(ctx, cmd.ChatID, art.Metadata)
		}
		if u := ParseTaskUsage(update.Task.Metadata); u.Known {
			*latestUsage = u
		}
	}
}

func (r *Runtime) recordOccupancyFromMetadata(ctx context.Context, chatID string, metadata map[string]any) {
	occ, ok := ParseContextOccupancy(metadata)
	if !ok {
		return
	}
	_, _ = r.store.UpdateContextOccupancy(ctx, chatID, occ.SessionID, occ.OccupiedTokens, occ.ContextLimit, occ.Model)
}

func (r *Runtime) handlePause(ctx context.Context, cmd *threads.KagentCommand, task *A2ATask) {
	calls := ParseHITLApprovalCalls(task)
	question := ParseHITLAskUser(task)

	// Unattended Routine execution hook (G09): immediately auto-deny any HITL pause
	// and NEVER create a Member approval wait!
	if cmd.Payload.Unattended {
		if len(calls) > 0 {
			approvals := make([]map[string]any, 0, len(calls))
			for _, c := range calls {
				approvals = append(approvals, map[string]any{
					"id":               c.ID,
					"approved":         false,
					"rejection_reason": "Unattended Routine runs cannot approve actions requiring Member confirmation.",
				})
			}
			denyMsg := A2AMessage{
				MessageID:  threads.KagentEventID("unattended-deny:" + task.ID),
				TaskID:     task.ID,
				ContextID:  task.ContextID,
				Role:       "ROLE_USER",
				Extensions: []string{ExtHITL},
				Parts:      []A2APart{{Text: "Unattended run automatically denied the approval request."}},
				Metadata: map[string]any{
					ExtHITL: map[string]any{
						"type":      "tool_approval_response",
						"approvals": approvals,
					},
				},
			}
			r.resumeAfterHITL(ctx, cmd, denyMsg)
			return
		}
		if question != nil {
			answers := make([]map[string]any, len(question.Questions))
			for i := range question.Questions {
				answers[i] = map[string]any{"answer": []string{"(Denied: unattended run cannot answer interactive questions)"}}
			}
			denyQ := A2AMessage{
				MessageID:  threads.KagentEventID("unattended-question-deny:" + task.ID + ":" + question.ID),
				TaskID:     task.ID,
				ContextID:  task.ContextID,
				Role:       "ROLE_USER",
				Extensions: []string{ExtHITL},
				Parts:      []A2APart{{Text: "Unattended run cannot answer interactive questions."}},
				Metadata: map[string]any{
					ExtHITL: map[string]any{
						"type":    "ask_user_response",
						"id":      question.ID,
						"answers": answers,
					},
				},
			}
			r.resumeAfterHITL(ctx, cmd, denyQ)
			return
		}
	}

	// Interactive Member thread: project question_request or approval_request events.
	if question != nil {
		reqID := threads.KagentEventID("question:" + task.ID + ":" + question.ID)
		payload := map[string]any{
			"type":       "question_request",
			"request_id": reqID,
			"questions":  question.Questions,
		}
		if question.AskedBy != "" {
			payload["asked_by"] = question.AskedBy
		}
		_, _, _ = r.store.AppendEvent(ctx, cmd.ChatID, reqID, "question_request", payload)
		return
	}
	for _, call := range calls {
		cid := fmt.Sprintf("kagent:%s:%s", task.ID, call.ID)
		argsJSON, _ := json.Marshal(call.Args)
		payload := map[string]any{
			"type":      "approval_request",
			"call_id":   cid,
			"name":      call.Name,
			"arguments": string(argsJSON),
		}
		if call.AskedBy != "" {
			payload["asked_by"] = call.AskedBy
		}
		_, _, _ = r.store.AppendEvent(ctx, cmd.ChatID, threads.KagentEventID("approval:"+cid), "approval_request", payload)
	}
}

func (r *Runtime) resumeAfterHITL(ctx context.Context, cmd *threads.KagentCommand, msg A2AMessage) {
	bearer := r.bearerFor(ctx, cmd.OrgID, cmd.UserID)
	var finalTask *A2ATask
	var latestUsage TaskUsage
	var textBuf, thinkBuf strings.Builder
	err := r.client.SendStreamingMessage(ctx, cmd.KagentTarget, msg, bearer, "", func(update A2AUpdate) error {
		r.observeUpdate(ctx, cmd, update, &textBuf, &thinkBuf, &finalTask, &latestUsage)
		return nil
	})
	if err != nil && ctx.Err() == nil {
		r.logger.Warn("kagent HITL resume interrupted", "chat_id", cmd.ChatID, "err", err)
	}
	if ctx.Err() != nil {
		return
	}
	if finalTask != nil && IsInputRequiredState(finalTask.Status.State) {
		r.handlePause(ctx, cmd, finalTask)
		return
	}
	if finalTask != nil && IsTerminalState(finalTask.Status.State) {
		u := ParseTaskUsage(finalTask.Metadata)
		if !u.Known {
			u = latestUsage
		}
		r.settle(cmd, finalTask, u)
		return
	}
	r.followTask(cmd, false, latestUsage)
}

func (r *Runtime) followTask(cmd *threads.KagentCommand, recoverDecision bool, usage TaskUsage) {
	if cmd.KagentTaskID == nil || *cmd.KagentTaskID == "" {
		r.settle(cmd, nil, usage)
		return
	}
	taskID := *cmd.KagentTaskID
	backoff := r.pollBackoff
	if backoff <= 0 {
		backoff = 100 * time.Millisecond
	}
	for r.ctx.Err() == nil {
		cur, err := r.store.GetTurnCommand(r.ctx, cmd.ID, cmd.ChatID)
		if err != nil || cur == nil || cur.Status != "running" {
			return
		}
		var curPayload threads.TurnPayload
		_ = json.Unmarshal(cur.Payload, &curPayload)
		bearer := r.bearerFor(r.ctx, cmd.OrgID, cmd.UserID)

		task, err := r.client.GetTask(r.ctx, cmd.KagentTarget, taskID, bearer, "")
		if err != nil {
			r.sleep(backoff)
			backoff = min(backoff*2, 2*time.Second)
			continue
		}
		r.recordOccupancyFromMetadata(r.ctx, cmd.ChatID, task.Metadata)
		for _, art := range task.Artifacts {
			r.recordOccupancyFromMetadata(r.ctx, cmd.ChatID, art.Metadata)
		}
		if IsTerminalState(task.Status.State) {
			u := ParseTaskUsage(task.Metadata)
			if !u.Known {
				u = usage
			}
			r.settle(cmd, task, u)
			return
		}
		if curPayload.KagentStopRequested {
			stopped, cerr := r.client.CancelTask(r.ctx, cmd.KagentTarget, taskID, bearer, "")
			if cerr == nil && stopped != nil && IsTerminalState(stopped.Status.State) {
				u := ParseTaskUsage(stopped.Metadata)
				if !u.Known {
					u = usage
				}
				r.settle(cmd, stopped, u)
				return
			}
			r.sleep(backoff)
			backoff = min(backoff*2, 2*time.Second)
			continue
		}
		if IsInputRequiredState(task.Status.State) {
			r.handlePause(r.ctx, cmd, task)
			if recoverDecision {
				// If a decision was already recorded before restart, resume immediately.
				if calls := ParseHITLApprovalCalls(task); len(calls) > 0 {
					_ = r.ResolveApproval(r.ctx, cmd.ChatID, fmt.Sprintf("kagent:%s:%s", task.ID, calls[0].ID))
				}
			}
			return
		}
		r.sleep(backoff)
		backoff = min(backoff*2, 2*time.Second)
	}
}

func (r *Runtime) recoverUncertainAdmission(cmd *threads.KagentCommand, sessionID string) {
	since := cmd.CreatedAt.Add(-1 * time.Minute)
	var absentSince time.Time
	backoff := r.pollBackoff
	if backoff <= 0 {
		backoff = 100 * time.Millisecond
	}
	for r.ctx.Err() == nil {
		bearer := r.bearerFor(r.ctx, cmd.OrgID, cmd.UserID)
		task, err := r.client.FindTask(r.ctx, cmd.KagentTarget, sessionID, cmd.ID, since, bearer, "")
		if err == nil {
			if task != nil {
				_ = r.store.LinkTask(r.ctx, cmd.ChatID, cmd.OrgID, cmd.ID, cmd.KagentTarget, task.ContextID, task.ID)
				tid := task.ID
				cmd.KagentTaskID = &tid
				r.followTask(cmd, true, ParseTaskUsage(task.Metadata))
				return
			}
			if absentSince.IsZero() {
				absentSince = time.Now()
			}
			if time.Since(absentSince) >= r.admissionAbsentWindow {
				r.settle(cmd, nil, TaskUsage{})
				return
			}
		} else {
			absentSince = time.Time{}
		}
		r.sleep(backoff)
		backoff = min(backoff*2, 2*time.Second)
	}
}

// settle ensures single terminal settlement per Run, binds staged hosted files to
// the completing assistant_message event (even on file-less turns!), records PG usage_events
// once per execution, and drains the next queued command.
func (r *Runtime) settle(cmd *threads.KagentCommand, task *A2ATask, usage TaskUsage) {
	r.settlingMu.Lock()
	if _, active := r.settling[cmd.ID]; active {
		r.settlingMu.Unlock()
		return
	}
	r.settling[cmd.ID] = struct{}{}
	r.settlingMu.Unlock()
	defer func() {
		r.settlingMu.Lock()
		delete(r.settling, cmd.ID)
		r.settlingMu.Unlock()
	}()

	ctx := r.ctx
	r.clearLiveBuffers(cmd.ChatID)

	terminalStatus := "completed"
	failed := false
	interrupted := false
	var errMsg string
	if task == nil {
		terminalStatus = "failed"
		failed = true
		errMsg = "upstream task did not settle"
	} else {
		switch task.Status.State {
		case "TASK_STATE_CANCELED", "canceled":
			terminalStatus = "cancelled"
			interrupted = true
		case "TASK_STATE_FAILED", "TASK_STATE_REJECTED", "failed", "rejected":
			terminalStatus = "failed"
			failed = true
			if task.Status.Message != nil {
				errMsg = AnswerText(task.Status.Message.Parts)
			}
			if errMsg == "" {
				errMsg = "task failed"
			}
		}
	}

	// Collect assistant text, reasoning, and staged output files (G14 — works even on file-less turns!).
	var answerParts []string
	var reasoningParts []string
	if task != nil {
		for _, art := range task.Artifacts {
			if t := AnswerText(art.Parts); t != "" {
				answerParts = append(answerParts, t)
			}
			if rs := ReasoningSummary(art); rs != "" {
				reasoningParts = append(reasoningParts, rs)
			}
		}
		if len(answerParts) == 0 && task.Status.Message != nil {
			if t := AnswerText(task.Status.Message.Parts); t != "" {
				answerParts = append(answerParts, t)
			}
		}
	}

	stagedFiles, _ := r.store.HostedFilesForCommand(ctx, cmd.ChatID, cmd.ID)
	outputChips := make([]threads.MessageAttachment, 0, len(stagedFiles))
	outputIDs := make([]string, 0, len(stagedFiles))
	for _, f := range stagedFiles {
		outputIDs = append(outputIDs, f.ID)
		outputChips = append(outputChips, threads.MessageAttachment{
			ID:          f.ID,
			Filename:    f.Filename,
			ContentType: f.ContentType,
			SizeBytes:   f.SizeBytes,
			Modality:    threads.ModalityOf(f.ContentType),
		})
	}

	resultEventID := threads.KagentEventID("result:" + cmd.ID)

	// Persist terminal assistant_message (and bind any staged hosted output files atomically)
	// BEFORE marking turn_commands terminal so observers seeing status != 'running' always see
	// the complete transcript, bound files, and usage event.
	cur, err := r.store.GetTurnCommand(ctx, cmd.ID, cmd.ChatID)
	if err != nil || cur == nil || cur.Status != "running" {
		return
	}

	var blocks []map[string]any
	if len(reasoningParts) > 0 {
		blocks = append(blocks, map[string]any{
			"type": "reasoning",
			"text": strings.Join(reasoningParts, "\n"),
		})
	}
	finalText := strings.Join(answerParts, "")
	if finalText != "" || len(outputChips) > 0 || !failed {
		if finalText != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": finalText})
		}
		usageMap := map[string]any{}
		if usage.Known {
			if usage.InputTokens != nil {
				usageMap["tokens_in"] = *usage.InputTokens
			}
			if usage.OutputTokens != nil {
				usageMap["tokens_out"] = *usage.OutputTokens
			}
		}
		ev := map[string]any{
			"type":   "assistant_message",
			"turn":   1,
			"step":   0,
			"blocks": blocks,
			"usage":  usageMap,
			"model":  usage.Model,
		}
		if interrupted {
			ev["interrupted"] = true
		}
		if errMsg != "" {
			ev["error"] = errMsg
		}
		if len(outputChips) > 0 {
			ev["attachments"] = outputChips
		}
		evBytes, _ := json.Marshal(ev)
		_ = db.WithTx(ctx, r.store.Pool(), func(tx pgx.Tx) error {
			if _, _, err := threads.AppendEventTx(ctx, tx, cmd.ChatID, resultEventID, "assistant_message", evBytes); err != nil {
				return err
			}
			return threads.PublishHostedFilesTx(ctx, tx, cmd.ChatID, cmd.ID, resultEventID, outputIDs)
		})
	} else if failed {
		errEv, _ := json.Marshal(map[string]any{
			"type":    "turn_error",
			"message": errMsg,
		})
		_, _, _ = r.store.AppendEvent(ctx, cmd.ChatID, resultEventID, "turn_error", json.RawMessage(errEv))
	}

	// Record once-per-execution usage into PostgreSQL usage_events (G17).
	execKey := "kagent-cmd:" + cmd.ID
	if task != nil && task.ID != "" {
		execKey = "kagent:" + task.ID
	}
	chatID := cmd.ChatID
	userID := cmd.UserID
	_, _ = r.store.RecordUsageEvent(ctx, threads.UsageEventInput{
		OrgID:           cmd.OrgID,
		UserID:          &userID,
		ChatID:          &chatID,
		ExecutionKey:    execKey,
		Model:           usage.Model,
		InputTokens:     usage.InputTokens,
		OutputTokens:    usage.OutputTokens,
		ReasoningTokens: usage.ReasoningTokens,
		CachedTokens:    usage.CachedTokens,
		TokenKnown:      usage.Known,
	})

	transitioned, err := r.store.FinishCommand(ctx, cmd.ChatID, cmd.OrgID, cmd.UserID, cmd.ID, cmd.InvocationID, terminalStatus)
	if err != nil {
		r.logger.Warn("finish turn command failed", "command_id", cmd.ID, "err", err)
		return
	}
	if !transitioned {
		return
	}

	if r.streamSink != nil {
		r.streamSink.OnLiveDone(cmd.ChatID, cmd.ID, resultEventID)
	}
	if r.onTurnEnded != nil {
		sess, _ := r.store.GetSessionByChatID(ctx, cmd.ChatID)
		title := ""
		if sess != nil && sess.Title != nil {
			title = *sess.Title
		}
		r.spawn(func() { r.onTurnEnded(r.ctx, cmd.OrgID, cmd.UserID, cmd.ChatID, title, failed) })
	}

	// Drain next queued (or stop_and_send) command for this Thread!
	r.drainAsync(cmd.ChatID)
}

// RecordApproval prepares any delegated approval metadata (no-op when unused).
func (r *Runtime) RecordApproval(_ context.Context, _, _ string, _ bool) error { return nil }

// ResolveApproval resumes a paused HITL Task once all pending calls have decisions recorded.
func (r *Runtime) ResolveApproval(ctx context.Context, chatID, callID string) error {
	active, err := r.store.ActiveKagentCommands(ctx, chatID)
	if err != nil || len(active) == 0 {
		return nil
	}
	cmd := active[0]
	if cmd.KagentTaskID == nil || *cmd.KagentTaskID == "" {
		return nil
	}
	bearer := r.bearerFor(ctx, cmd.OrgID, cmd.UserID)
	task, err := r.client.GetTask(ctx, cmd.KagentTarget, *cmd.KagentTaskID, bearer, "")
	if err != nil || !IsInputRequiredState(task.Status.State) {
		return nil
	}
	calls := ParseHITLApprovalCalls(task)
	if len(calls) == 0 {
		return nil
	}
	approvals := make([]map[string]any, 0, len(calls))
	for _, c := range calls {
		fullID := fmt.Sprintf("kagent:%s:%s", task.ID, c.ID)
		dec, err := r.store.LatestApprovalDecision(ctx, chatID, fullID)
		if err != nil || dec == nil {
			return nil // wait until all calls have decisions
		}
		item := map[string]any{"id": c.ID, "approved": dec.Approved}
		if !dec.Approved && dec.Reason != nil && *dec.Reason != "" {
			item["rejection_reason"] = *dec.Reason
		}
		approvals = append(approvals, item)
	}
	msg := A2AMessage{
		MessageID:  threads.KagentEventID("approval-response:" + task.ID + ":" + callID),
		TaskID:     task.ID,
		ContextID:  task.ContextID,
		Role:       "ROLE_USER",
		Extensions: []string{ExtHITL},
		Parts:      []A2APart{{Text: "Guild resolved the tool approval request."}},
		Metadata: map[string]any{
			ExtHITL: map[string]any{
				"type":      "tool_approval_response",
				"approvals": approvals,
			},
		},
	}
	r.spawn(func() { r.resumeAfterHITL(r.ctx, &cmd, msg) })
	return nil
}

// AnswerQuestion persists a Member's answers to an ask_user_request pause and resumes the Task.
func (r *Runtime) AnswerQuestion(ctx context.Context, chatID, requestID string, answers [][]string) error {
	active, err := r.store.ActiveKagentCommands(ctx, chatID)
	if err != nil || len(active) == 0 {
		if existing, _ := r.store.QuestionAnswer(ctx, chatID, requestID); existing != nil {
			return nil
		}
		return threads.ErrConflict("question_not_pending", "The Agent is no longer waiting for this answer")
	}
	cmd := active[0]
	if cmd.KagentTaskID == nil || *cmd.KagentTaskID == "" {
		return threads.ErrConflict("question_not_pending", "The Agent is no longer waiting for this answer")
	}
	bearer := r.bearerFor(ctx, cmd.OrgID, cmd.UserID)
	task, err := r.client.GetTask(ctx, cmd.KagentTarget, *cmd.KagentTaskID, bearer, "")
	if err != nil || !IsInputRequiredState(task.Status.State) {
		return threads.ErrConflict("question_not_pending", "The Agent is no longer waiting for this answer")
	}
	q := ParseHITLAskUser(task)
	if q == nil || threads.KagentEventID("question:"+task.ID+":"+q.ID) != requestID {
		return threads.ErrConflict("question_not_pending", "The Agent is no longer waiting for this answer")
	}
	if len(answers) != len(q.Questions) {
		return threads.ErrBadRequest("answers length must match questions")
	}
	evPayload := map[string]any{
		"type":       "question_answer",
		"request_id": requestID,
		"answers":    answers,
	}
	if _, _, err := r.store.AppendEvent(ctx, chatID, threads.KagentEventID("question-answer:"+requestID), "question_answer", evPayload); err != nil {
		return err
	}
	wireAnswers := make([]map[string]any, len(answers))
	for i, a := range answers {
		if len(a) == 0 {
			a = []string{"(Skipped by the user)"}
		}
		wireAnswers[i] = map[string]any{"answer": a}
	}
	msg := A2AMessage{
		MessageID:  threads.KagentEventID("question-response:" + requestID),
		TaskID:     task.ID,
		ContextID:  task.ContextID,
		Role:       "ROLE_USER",
		Extensions: []string{ExtHITL},
		Parts:      []A2APart{{Text: "The Thread owner answered the questions."}},
		Metadata: map[string]any{
			ExtHITL: map[string]any{
				"type":    "ask_user_response",
				"id":      q.ID,
				"answers": wireAnswers,
			},
		},
	}
	r.spawn(func() { r.resumeAfterHITL(r.ctx, &cmd, msg) })
	return nil
}

// CompactionAvailable reports whether manual compaction is advertised by the active Session's Harness (G11).
func (r *Runtime) CompactionAvailable(ctx context.Context, chatID string) bool {
	cmd, err := r.compactionCommandForChat(ctx, chatID)
	return err == nil && cmd != ""
}

func (r *Runtime) compactionCommandForChat(ctx context.Context, chatID string) (string, error) {
	if r.k8s == nil {
		return "", nil
	}
	sess, err := r.store.GetSessionByChatID(ctx, chatID)
	if err != nil || sess == nil || sess.Agent == nil || *sess.Agent == "" || sess.SessionID == nil || *sess.SessionID == "" {
		return "", nil
	}
	return r.k8s.CompactionCommand(ctx, *sess.Agent)
}

// Compact revalidates the active Session's Harness annotation `guild.dev/compaction-command`,
// sends the exact command unchanged WITHOUT prompt enrichment along with manual-compaction
// extension metadata, and persists a durable compaction event + clears occupancy ONLY when
// `compacted == true` is confirmed (G11, G16).
func (r *Runtime) Compact(ctx context.Context, orgID, userID, chatID string) (*threads.CompactionResult, error) {
	sess, err := r.store.GetSession(ctx, orgID, chatID)
	if err != nil {
		return nil, err
	}
	if sess.Agent == nil || *sess.Agent == "" || sess.SessionID == nil || *sess.SessionID == "" {
		return nil, threads.ErrConflict("compaction_unavailable", "No active Session to compact")
	}
	if r.k8s == nil {
		return nil, threads.ErrConflict("compaction_unavailable", "Harness compaction is unavailable")
	}
	cmdStr, err := r.k8s.CompactionCommand(ctx, *sess.Agent)
	if err != nil || cmdStr == "" {
		return nil, threads.ErrConflict("compaction_unavailable", "The active Session's Harness does not advertise manual compaction")
	}

	// Send exact configured command unchanged, with NO prompt enrichment.
	msg := A2AMessage{
		MessageID:  threads.KagentEventID("compact:" + chatID + ":" + *sess.SessionID + ":" + fmt.Sprint(time.Now().UnixNano())),
		Role:       "ROLE_USER",
		ContextID:  *sess.SessionID,
		Parts:      []A2APart{{Text: cmdStr}},
		Extensions: []string{ExtManualCompaction},
		Metadata: map[string]any{
			ExtManualCompaction: map[string]any{
				"command": cmdStr,
			},
		},
	}

	bearer := r.bearerFor(ctx, orgID, userID)
	var finalTask *A2ATask
	var outcome *CompactionOutcome
	var updatedOccupancy *ContextOccupancyReport

	err = r.client.SendStreamingMessage(ctx, *sess.Agent, msg, bearer, "", func(update A2AUpdate) error {
		if update.ArtifactUpdate != nil {
			if o, ok := ParseCompactionOutcome(update.ArtifactUpdate.Artifact.Metadata); ok {
				outcome = o
			}
			if occ, ok := ParseContextOccupancy(update.ArtifactUpdate.Artifact.Metadata); ok {
				updatedOccupancy = occ
			}
		}
		if update.StatusUpdate != nil {
			if o, ok := ParseCompactionOutcome(update.StatusUpdate.Metadata); ok {
				outcome = o
			}
			if occ, ok := ParseContextOccupancy(update.StatusUpdate.Metadata); ok {
				updatedOccupancy = occ
			}
		}
		if update.Task != nil {
			finalTask = update.Task
			if o, ok := ParseCompactionOutcome(update.Task.Metadata); ok {
				outcome = o
			}
			if occ, ok := ParseContextOccupancy(update.Task.Metadata); ok {
				updatedOccupancy = occ
			}
			for _, art := range update.Task.Artifacts {
				if o, ok := ParseCompactionOutcome(art.Metadata); ok {
					outcome = o
				}
				if occ, ok := ParseContextOccupancy(art.Metadata); ok {
					updatedOccupancy = occ
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, threads.ErrConflict("compaction_failed", "Manual compaction request failed: "+err.Error())
	}

	taskID := ""
	if finalTask != nil {
		taskID = finalTask.ID
	}

	res := &threads.CompactionResult{
		TaskID: taskID,
	}

	// Persist compaction event ONLY when Task/Artifact metadata confirms compacted == true!
	if outcome != nil && outcome.Compacted {
		res.OK = true
		res.Compacted = true
		res.BeforeTokens = outcome.BeforeTokens
		res.AfterTokens = outcome.AfterTokens
		res.Summary = outcome.Summary
		summary := outcome.Summary
		if summary == "" {
			summary = "Context compacted"
		}
		ev := map[string]any{
			"type":    "compaction",
			"summary": summary,
		}
		if outcome.BeforeTokens != nil {
			ev["tokens_before"] = *outcome.BeforeTokens
		}
		if outcome.AfterTokens != nil {
			ev["tokens_after"] = *outcome.AfterTokens
		}
		evID := threads.KagentEventID("compaction:" + chatID + ":" + taskID)
		if taskID == "" {
			evID = threads.KagentEventID("compaction:" + chatID + ":" + msg.MessageID)
		}
		_, _, _ = r.store.AppendEvent(ctx, chatID, evID, "compaction", ev)

		// Clear occupancy on confirmed compaction, then apply updated occupancy if reported.
		_ = r.store.ClearContextOccupancy(ctx, chatID)
		if updatedOccupancy != nil {
			_, _ = r.store.UpdateContextOccupancy(ctx, chatID, updatedOccupancy.SessionID, updatedOccupancy.OccupiedTokens, updatedOccupancy.ContextLimit, updatedOccupancy.Model)
		}
		_ = db.Notify(ctx, r.store.Pool(), "guild_compaction", chatID)
	} else {
		res.OK = false
		res.Compacted = false
		if outcome != nil && outcome.Reason != "" {
			res.Reason = outcome.Reason
		} else {
			res.Reason = "harness did not confirm compaction"
		}
	}

	if wm, err := r.store.Watermark(ctx); err == nil {
		res.Seq = wm
	}
	if taskID != "" {
		r.compactMu.Lock()
		r.compactionCache[chatID+":"+taskID] = res
		r.compactMu.Unlock()
	}
	return res, nil
}

// CompactionStatus looks up a previously executed compaction result by (chatID, taskID).
func (r *Runtime) CompactionStatus(_ context.Context, chatID, taskID string) (*threads.CompactionResult, error) {
	r.compactMu.RLock()
	defer r.compactMu.RUnlock()
	res, ok := r.compactionCache[chatID+":"+taskID]
	if !ok {
		return nil, threads.ErrNotFound("no such compaction")
	}
	return res, nil
}

// SyncTitle synchronizes the Thread's title to its upstream kagent Session asynchronously.
func (r *Runtime) SyncTitle(chatID string) {
	r.spawn(func() {
		sess, err := r.store.GetSessionByChatID(r.ctx, chatID)
		if err != nil || sess == nil || sess.SessionID == nil || *sess.SessionID == "" {
			return
		}
		title := ""
		if sess.Title != nil {
			title = *sess.Title
		}
		bearer := r.bearerFor(r.ctx, sess.OrgID, sess.UserID)
		if err := r.client.UpdateSessionName(r.ctx, *sess.SessionID, title, bearer); err != nil {
			r.logger.Debug("sync kagent session title skipped", "chat_id", chatID, "err", err)
		}
	})
}

func (r *Runtime) maybeNameThread(cmd *threads.KagentCommand) {
	first, err := r.store.FirstMessageForTitle(r.ctx, cmd.OrgID, cmd.ChatID)
	if err != nil || first == "" {
		return
	}
	var titleCfg *config.TitleModelConfig
	if r.cfg != nil {
		titleCfg = r.cfg.Kagent.TitleModel
	}
	title, err := GenerateThreadTitle(r.ctx, first, titleCfg, nil)
	if err != nil || title == "" {
		title = DeriveTitleFromMessage(first)
	}
	if title == "" {
		return
	}
	if updated, err := r.store.SetGeneratedTitle(r.ctx, cmd.OrgID, cmd.ChatID, title); err == nil && updated {
		r.SyncTitle(cmd.ChatID)
	}
}

func (r *Runtime) buildTurnAttachments(
	ctx context.Context,
	orgID string,
	requestedIDs []string,
	all []threads.AttachmentRow,
) ([]threads.MessageAttachment, string, []A2APart) {
	reqSet := make(map[string]struct{}, len(requestedIDs))
	for _, id := range requestedIDs {
		reqSet[id] = struct{}{}
	}
	chips := make([]threads.MessageAttachment, 0, len(requestedIDs))
	var blocks []string
	var mediaParts []A2APart
	remMedia := mediaBytesPerTurn
	remDocChars := documentCharsPerTurn

	for _, row := range all {
		if _, ok := reqSet[row.ID]; !ok {
			continue
		}
		modality := threads.ModalityOf(row.ContentType)
		chips = append(chips, threads.MessageAttachment{
			ID:          row.ID,
			Filename:    row.Filename,
			ContentType: row.ContentType,
			SizeBytes:   row.SizeBytes,
			Modality:    modality,
		})
		label := fmt.Sprintf("[Attachment: %s (%s, %d bytes)", row.Filename, row.ContentType, row.SizeBytes)
		key := threads.AttachmentObjectKey(orgID, row.ID, row.Filename)

		isImage := modality == "image" && int(row.SizeBytes) <= remMedia
		isAudio := modality == "audio" && int(row.SizeBytes) <= remMedia
		isDoc := modality == "document" && remDocChars > 0 && threads.IsTextual(row.ContentType, row.Filename)

		if (isImage || isAudio) && r.objects != nil {
			if data, err := r.objects.Get(ctx, key); err == nil && len(data) > 0 && len(data) <= remMedia {
				mediaParts = append(mediaParts, A2APart{
					Raw:       base64.StdEncoding.EncodeToString(data),
					MediaType: row.ContentType,
					Filename:  row.Filename,
				})
				remMedia -= len(data)
				kindLabel := "an image"
				if isAudio {
					kindLabel = "an audio file"
				}
				blocks = append(blocks, fmt.Sprintf("%s — included as %s]", label, kindLabel))
				continue
			}
		} else if isDoc && r.objects != nil {
			if data, err := r.objects.Get(ctx, key); err == nil && len(data) > 0 {
				text := string(data)
				limit := min(attachmentInlineLimit, remDocChars)
				runes := []rune(text)
				truncated := len(runes) > limit
				if truncated {
					text = string(runes[:limit]) + "\n…[truncated]"
					remDocChars -= limit
				} else {
					remDocChars -= len(runes)
				}
				blocks = append(blocks, fmt.Sprintf("%s]\n%s", label, text))
				continue
			}
		}
		blocks = append(blocks, fmt.Sprintf("%s — original bytes available through hosted file transfer]", label))
	}
	return chips, strings.Join(blocks, "\n\n"), mediaParts
}

// buildHostedFilesGuidance ALWAYS emits hosted-files list/upload URLs on every Turn when
// an origin is configured, including file-less turns so Agents can publish output files (G14).
func (r *Runtime) buildHostedFilesGuidance(target, commandID string, currentIDs []string, all []threads.AttachmentRow) string {
	var origin string
	if r.cfg != nil {
		origin = r.cfg.Kagent.HostedFilesOriginFor(target)
		if origin == "" {
			origin = r.cfg.SelfBaseURL
		}
	}
	if origin == "" {
		return ""
	}
	currentSet := make(map[string]struct{}, len(currentIDs))
	for _, id := range currentIDs {
		currentSet[id] = struct{}{}
	}
	currentFiles := make([]map[string]any, 0)
	earlierFiles := make([]map[string]any, 0)
	for _, row := range all {
		entry := map[string]any{
			"id":           row.ID,
			"filename":     row.Filename,
			"content_type": row.ContentType,
			"modality":     threads.ModalityOf(row.ContentType),
			"download_url": threads.HostedFileURL(origin, row.ID),
		}
		if _, ok := currentSet[row.ID]; ok {
			currentFiles = append(currentFiles, entry)
		} else {
			earlierFiles = append(earlierFiles, entry)
		}
	}
	info := map[string]any{
		"headers":    threads.HostedFileHeaders,
		"list_url":   threads.HostedFileURL(origin, ""),
		"upload_url": threads.HostedFileURL(origin, commandID),
		"current":    currentFiles,
		"earlier":    earlierFiles,
	}
	b, _ := json.Marshal(info)
	return threadFilesGuidance + "\n" + string(b)
}

func (r *Runtime) bearerFor(ctx context.Context, orgID, userID string) string {
	if r.admissionTok == nil {
		return ""
	}
	tok, err := r.admissionTok(ctx, orgID, userID)
	if err != nil {
		return ""
	}
	return tok
}

func (r *Runtime) sleep(d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-r.ctx.Done():
	case <-t.C:
	}
}

func extractUpdateIDs(u A2AUpdate) (taskID, contextID string) {
	if u.Task != nil {
		return u.Task.ID, u.Task.ContextID
	}
	if u.StatusUpdate != nil {
		return u.StatusUpdate.TaskID, u.StatusUpdate.ContextID
	}
	if u.ArtifactUpdate != nil {
		return u.ArtifactUpdate.TaskID, u.ArtifactUpdate.ContextID
	}
	return "", ""
}
