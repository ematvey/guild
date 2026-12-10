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
	"github.com/jackc/pgx/v5/pgconn"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/org"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/telemetry"
	"guild.dev/server/pkg/threads"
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

// StreamSink receives live streaming deltas, phase updates, tool activity, buffer resets, and completion during active Turn execution.
type StreamSink interface {
	OnLiveDelta(chatID, commandID, kind, content string)
	OnLivePhase(chatID, commandID, phase string)
	OnLiveToolStarted(chatID, commandID, callID, name, arguments, executor string)
	OnLiveToolCompleted(chatID, commandID, callID, name, content string, isError bool)
	OnLiveReset(chatID, commandID string)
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

// UserMessageAppender persists a user_message event for a Turn command.
type UserMessageAppender func(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error)

// UsageRecorderTx persists an execution's usage_events row inside a settlement transaction.
type UsageRecorderTx func(ctx context.Context, tx pgx.Tx, in threads.UsageEventInput) (bool, error)

// TurnCommandLookup reads a TurnCommand by (commandID, chatID).
type TurnCommandLookup func(ctx context.Context, commandID, chatID string) (*threads.TurnCommand, error)

// NextKagentAdmitter atomically claims the next pending kagent command for chatID.
type NextKagentAdmitter func(ctx context.Context, chatID string) (*threads.KagentCommand, error)

// TaskLinker persists the Thread's kagent Agent, Session ID, and Turn command Task ID.
type TaskLinker func(ctx context.Context, chatID, orgID, commandID, agent, sessionID, taskID string) error

// CommandTaskOnlyLinker persists the kagent Task ID (and command-scoped Session ID) without changing chat binding.
type CommandTaskOnlyLinker func(ctx context.Context, chatID, commandID, sessionID, taskID string) error

// SessionReplacer replaces a Thread's bound kagent Session ID and clears stale context occupancy.
type SessionReplacer func(ctx context.Context, chatID, agent, newSessionID string) error

// SessionRestoredRecorder persists the durable session-restored compaction event for a replacement Session.
type SessionRestoredRecorder func(ctx context.Context, chatID, newSessionID string) (*threads.ThreadEventRow, bool, error)

// CommandFinisher marks a running Turn command terminal.
type CommandFinisher func(ctx context.Context, chatID, orgID, userID, commandID, invocationID, terminalStatus string) (bool, error)

// PauseEventAppender persists a pause-related thread event (question_request,
// approval_request, or auto approval_decision) idempotently.
type PauseEventAppender func(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error)

// ApprovalPolicyLookup resolves the effective approval policy for chatID.
type ApprovalPolicyLookup func(ctx context.Context, chatID string) (*threads.EffectiveApprovalPolicy, error)

// ApprovalDecisionLookup reads the latest approval_decision for (chatID, callID).
type ApprovalDecisionLookup func(ctx context.Context, chatID, callID string) (*threads.ApprovalDecision, error)

// ApprovalRequestChecker checks whether an approval_request exists for (chatID, callID).
type ApprovalRequestChecker func(ctx context.Context, chatID, callID string) (bool, error)

// CompactionPersister persists a confirmed compaction's event, occupancy update, and notification (test hook).
type CompactionPersister func(ctx context.Context, chatID, evID string, ev map[string]any, occ *ContextOccupancyReport) error

type pendingCompaction struct {
	mu               sync.Mutex
	orgID            string
	chatID           string
	taskID           string
	evID             string
	event            map[string]any
	updatedOccupancy *ContextOccupancyReport
	res              *threads.CompactionResult
	eventPersisted   bool
	occupancyCleared bool
	occupancyUpdated bool
	notified         bool
	retrying         bool
}

// AppFunctionApprovalInfo describes the approval classification of an app_call_function invocation.
type AppFunctionApprovalInfo struct {
	ReadOnlyAutoAllow bool
	AlwaysAsk         bool
}

// AppApprovalClassifier resolves the approval classification for an app_call_function tool call.
type AppApprovalClassifier func(ctx context.Context, orgID, userID, appID, fnName string) (AppFunctionApprovalInfo, error)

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
	execPolicy    *machines.ExecPolicy
	approvalJudge ApprovalJudgeFunc
	appClassifier AppApprovalClassifier
	emitter       *telemetry.Emitter
	logger        *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	liveMu      sync.RWMutex
	liveBuffers map[string]threads.LiveBuffers

	cmdStateMu sync.Mutex
	cmdStates  map[string]*commandStreamState

	settlingMu sync.Mutex
	settling   map[string]struct{}

	followingMu sync.Mutex
	following   map[string]struct{}

	resumingMu sync.Mutex
	resuming   map[string]struct{}

	drainingMu sync.Mutex
	draining   map[string]bool

	cancelingMu sync.Mutex
	canceling   map[string]struct{}

	compactMu          sync.RWMutex
	compactionCache    map[string]*threads.CompactionResult
	pendingCompactions map[string]*pendingCompaction

	// Optional test tuning hooks.
	admissionAbsentWindow     time.Duration
	pollBackoff               time.Duration
	persistRetryBackoff       time.Duration
	settlementRetryBackoff    time.Duration
	cancelWaitTimeout         time.Duration
	userMessageAppender       UserMessageAppender
	usageRecorderTx           UsageRecorderTx
	turnCommandLookup         TurnCommandLookup
	nextKagentAdmitter        NextKagentAdmitter
	taskLinker                TaskLinker
	commandTaskOnlyLinker     CommandTaskOnlyLinker
	sessionReplacer           SessionReplacer
	sessionRestoredRecorder   SessionRestoredRecorder
	commandFinisher           CommandFinisher
	pauseEventAppender        PauseEventAppender
	toolActivityEventAppender PauseEventAppender
	approvalPolicyLookup      ApprovalPolicyLookup
	approvalDecisionLookup    ApprovalDecisionLookup
	approvalRequestChecker    ApprovalRequestChecker
	compactionPersister       CompactionPersister
}

// RuntimeOption configures optional collaborators on Runtime.
type RuntimeOption func(*Runtime)

func WithK8sManager(m K8sManager) RuntimeOption               { return func(r *Runtime) { r.k8s = m } }
func WithOrgSettings(o OrgSettingsReader) RuntimeOption       { return func(r *Runtime) { r.orgStore = o } }
func WithInstructionAssembler(a InstructionAssembler) RuntimeOption { return func(r *Runtime) { r.assembler = a } }
func WithStreamSink(s StreamSink) RuntimeOption               { return func(r *Runtime) { r.streamSink = s } }
func WithTurnEndedHook(h TurnEndedHook) RuntimeOption         { return func(r *Runtime) { r.onTurnEnded = h } }
func WithAdmissionToken(fn AdmissionTokenProvider) RuntimeOption { return func(r *Runtime) { r.admissionTok = fn } }
func WithTelemetryEmitter(e *telemetry.Emitter) RuntimeOption    { return func(r *Runtime) { r.emitter = e } }
func WithLogger(l *slog.Logger) RuntimeOption                    { return func(r *Runtime) { r.logger = l } }
func WithPersistRetryBackoff(d time.Duration) RuntimeOption      { return func(r *Runtime) { r.persistRetryBackoff = d } }
func WithSettlementRetryBackoff(d time.Duration) RuntimeOption   { return func(r *Runtime) { r.settlementRetryBackoff = d } }
func WithUserMessageAppender(fn UserMessageAppender) RuntimeOption {
	return func(r *Runtime) { r.userMessageAppender = fn }
}
func WithUsageRecorderTx(fn UsageRecorderTx) RuntimeOption {
	return func(r *Runtime) { r.usageRecorderTx = fn }
}
func WithTurnCommandLookup(fn TurnCommandLookup) RuntimeOption {
	return func(r *Runtime) { r.turnCommandLookup = fn }
}
func WithCancelWaitTimeout(d time.Duration) RuntimeOption {
	return func(r *Runtime) { r.cancelWaitTimeout = d }
}
func WithNextKagentAdmitter(fn NextKagentAdmitter) RuntimeOption {
	return func(r *Runtime) { r.nextKagentAdmitter = fn }
}
func WithTaskLinker(fn TaskLinker) RuntimeOption {
	return func(r *Runtime) { r.taskLinker = fn }
}
func WithCommandTaskOnlyLinker(fn CommandTaskOnlyLinker) RuntimeOption {
	return func(r *Runtime) { r.commandTaskOnlyLinker = fn }
}
func WithSessionReplacer(fn SessionReplacer) RuntimeOption {
	return func(r *Runtime) { r.sessionReplacer = fn }
}
func WithSessionRestoredRecorder(fn SessionRestoredRecorder) RuntimeOption {
	return func(r *Runtime) { r.sessionRestoredRecorder = fn }
}
func WithCommandFinisher(fn CommandFinisher) RuntimeOption {
	return func(r *Runtime) { r.commandFinisher = fn }
}
func WithPauseEventAppender(fn PauseEventAppender) RuntimeOption {
	return func(r *Runtime) { r.pauseEventAppender = fn }
}
func WithToolActivityEventAppender(fn PauseEventAppender) RuntimeOption {
	return func(r *Runtime) { r.toolActivityEventAppender = fn }
}
func WithApprovalPolicyLookup(fn ApprovalPolicyLookup) RuntimeOption {
	return func(r *Runtime) { r.approvalPolicyLookup = fn }
}
func WithApprovalDecisionLookup(fn ApprovalDecisionLookup) RuntimeOption {
	return func(r *Runtime) { r.approvalDecisionLookup = fn }
}
func WithApprovalRequestChecker(fn ApprovalRequestChecker) RuntimeOption {
	return func(r *Runtime) { r.approvalRequestChecker = fn }
}
func WithCompactionPersister(fn CompactionPersister) RuntimeOption {
	return func(r *Runtime) { r.compactionPersister = fn }
}

// WithAppApprovalClassifier configures the classifier used on app_call_function HITL pauses.
func WithAppApprovalClassifier(fn AppApprovalClassifier) RuntimeOption {
	return func(r *Runtime) { r.appClassifier = fn }
}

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
		cmdStates:             make(map[string]*commandStreamState),
		settling:              make(map[string]struct{}),
		following:             make(map[string]struct{}),
		resuming:              make(map[string]struct{}),
		draining:              make(map[string]bool),
		canceling:             make(map[string]struct{}),
		compactionCache:        make(map[string]*threads.CompactionResult),
		pendingCompactions:     make(map[string]*pendingCompaction),
		admissionAbsentWindow:  30 * time.Second,
		pollBackoff:            100 * time.Millisecond,
		persistRetryBackoff:    50 * time.Millisecond,
		settlementRetryBackoff: 250 * time.Millisecond,
		cancelWaitTimeout:      5 * time.Second,
		usageRecorderTx:       threads.RecordUsageEventTx,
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
	buf := r.liveBuffers[chatID]
	buf.Text = text
	buf.Thinking = thinking
	r.liveBuffers[chatID] = buf
	r.liveMu.Unlock()
}

func (r *Runtime) setLivePhase(chatID, commandID, phase string) {
	r.liveMu.Lock()
	buf := r.liveBuffers[chatID]
	changed := buf.Phase != phase
	buf.Phase = phase
	r.liveBuffers[chatID] = buf
	r.liveMu.Unlock()
	if changed && phase != "" && r.streamSink != nil {
		r.streamSink.OnLivePhase(chatID, commandID, phase)
	}
}

func (r *Runtime) clearLiveBuffers(chatID string) {
	r.liveMu.Lock()
	delete(r.liveBuffers, chatID)
	r.liveMu.Unlock()
}

func (r *Runtime) thinkingAllowed(ctx context.Context, target string) bool {
	if r.k8s == nil {
		return true
	}
	enabled, known, err := ResolveThinkingEnabled(ctx, r.k8s, target)
	if err != nil {
		return false
	}
	if !known {
		return true
	}
	return enabled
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
	var target string
	var forceTarget bool
	if forced := strings.TrimSpace(req.KagentAgent); forced != "" {
		target = forced
		forceTarget = true
	} else {
		var err error
		target, _, err = r.ResolveThreadTarget(ctx, orgID, chatID)
		if err != nil {
			return nil, err
		}
	}
	stopAndSend := req.SendMode == "stop_and_send" || req.SendMode == "steer"
	payload := threads.TurnPayload{
		UserMessage:       req.Content,
		AttachmentIDs:     req.AttachmentIDs,
		KagentTarget:      target,
		ForceKagentTarget: forceTarget,
		ProjectID:         req.ProjectID,
		Unattended:        req.Unattended,
		SendMode:          req.SendMode,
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

func shouldPreserveChatBinding(cmd *threads.KagentCommand, session *threads.SessionInfo) bool {
	if cmd == nil || !cmd.Payload.ForceKagentTarget {
		return false
	}
	forced := strings.TrimSpace(cmd.KagentTarget)
	if forced == "" || session == nil || session.Agent == nil {
		return false
	}
	bound := strings.TrimSpace(*session.Agent)
	return bound != "" && bound != forced
}

func (r *Runtime) recoverRunningCommand(cmd *threads.KagentCommand) {
	if err := r.projectHostedRun(r.ctx, cmd, nil); err != nil {
		r.logger.Warn("project hosted run recovery admission failed", "chat_id", cmd.ChatID, "command_id", cmd.ID, "err", err)
	}
	if cmd.KagentTaskID != nil && *cmd.KagentTaskID != "" {
		r.followTask(cmd, true, TaskUsage{})
		return
	}
	session, err := r.store.GetSession(r.ctx, cmd.OrgID, cmd.ChatID)
	preserveChatBinding := err == nil && shouldPreserveChatBinding(cmd, session)
	var sessionID string
	if !preserveChatBinding && err == nil && session != nil && session.SessionID != nil {
		sessionID = *session.SessionID
	}
	r.recoverUncertainAdmission(cmd, sessionID, preserveChatBinding)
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

func cloneKagentCommand(cmd *threads.KagentCommand) *threads.KagentCommand {
	if cmd == nil {
		return nil
	}
	cp := *cmd
	if cmd.KagentTaskID != nil {
		tid := *cmd.KagentTaskID
		cp.KagentTaskID = &tid
	}
	return &cp
}

func isNonRetryablePGError(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && len(pgErr.Code) >= 2 {
		// Integrity constraint violations (23xxx) and data exceptions (22xxx) will not succeed on retry.
		return strings.HasPrefix(pgErr.Code, "23") || strings.HasPrefix(pgErr.Code, "22")
	}
	return false
}

func (r *Runtime) retryBackoffBase() time.Duration {
	if r.persistRetryBackoff > 0 {
		return r.persistRetryBackoff
	}
	return 50 * time.Millisecond
}

func (r *Runtime) admitNextKagent(ctx context.Context, chatID string) (*threads.KagentCommand, error) {
	if r.nextKagentAdmitter != nil {
		return r.nextKagentAdmitter(ctx, chatID)
	}
	return r.store.AdmitNextKagent(ctx, chatID)
}

func (r *Runtime) linkTask(ctx context.Context, chatID, orgID, commandID, agent, sessionID, taskID string) error {
	if r.taskLinker != nil {
		return r.taskLinker(ctx, chatID, orgID, commandID, agent, sessionID, taskID)
	}
	return r.store.LinkTask(ctx, chatID, orgID, commandID, agent, sessionID, taskID)
}

func (r *Runtime) linkCommandTaskOnly(ctx context.Context, chatID, commandID, sessionID, taskID string) error {
	if r.commandTaskOnlyLinker != nil {
		return r.commandTaskOnlyLinker(ctx, chatID, commandID, sessionID, taskID)
	}
	return r.store.LinkCommandTaskOnly(ctx, chatID, commandID, sessionID, taskID)
}

func (r *Runtime) replaceKagentSession(ctx context.Context, chatID, agent, newSessionID string) error {
	if r.sessionReplacer != nil {
		return r.sessionReplacer(ctx, chatID, agent, newSessionID)
	}
	return r.store.ReplaceKagentSession(ctx, chatID, agent, newSessionID)
}

func (r *Runtime) recordSessionRestored(ctx context.Context, chatID, newSessionID string) (*threads.ThreadEventRow, bool, error) {
	if r.sessionRestoredRecorder != nil {
		return r.sessionRestoredRecorder(ctx, chatID, newSessionID)
	}
	return r.store.RecordSessionRestored(ctx, chatID, newSessionID)
}

func (r *Runtime) finishCommand(ctx context.Context, chatID, orgID, userID, commandID, invocationID, terminalStatus string) (bool, error) {
	if r.commandFinisher != nil {
		return r.commandFinisher(ctx, chatID, orgID, userID, commandID, invocationID, terminalStatus)
	}
	return r.store.FinishCommand(ctx, chatID, orgID, userID, commandID, invocationID, terminalStatus)
}

func (r *Runtime) appendPauseEvent(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error) {
	if r.pauseEventAppender != nil {
		return r.pauseEventAppender(ctx, chatID, eventID, eventType, payload)
	}
	return r.store.AppendEvent(ctx, chatID, eventID, eventType, payload)
}

func (r *Runtime) approvalPolicyOf(ctx context.Context, chatID string) (*threads.EffectiveApprovalPolicy, error) {
	if r.approvalPolicyLookup != nil {
		return r.approvalPolicyLookup(ctx, chatID)
	}
	return r.store.ApprovalPolicyOf(ctx, chatID)
}

func (r *Runtime) latestApprovalDecision(ctx context.Context, chatID, callID string) (*threads.ApprovalDecision, error) {
	if r.approvalDecisionLookup != nil {
		return r.approvalDecisionLookup(ctx, chatID, callID)
	}
	return r.store.LatestApprovalDecision(ctx, chatID, callID)
}

func (r *Runtime) hasApprovalRequest(ctx context.Context, chatID, callID string) (bool, error) {
	if r.approvalRequestChecker != nil {
		return r.approvalRequestChecker(ctx, chatID, callID)
	}
	return r.store.HasApprovalRequest(ctx, chatID, callID)
}

func (r *Runtime) claimCanceling(commandID string) bool {
	if commandID == "" {
		return true
	}
	r.cancelingMu.Lock()
	defer r.cancelingMu.Unlock()
	if _, exists := r.canceling[commandID]; exists {
		return false
	}
	r.canceling[commandID] = struct{}{}
	return true
}

func (r *Runtime) releaseCanceling(commandID string) {
	if commandID == "" {
		return
	}
	r.cancelingMu.Lock()
	delete(r.canceling, commandID)
	r.cancelingMu.Unlock()
}

func (r *Runtime) ensureCancelRetry(cmd *threads.KagentCommand, cancelSent bool) {
	if cmd == nil || r.ctx.Err() != nil {
		return
	}
	if !r.claimCanceling(cmd.ID) {
		return
	}
	cp := cloneKagentCommand(cmd)
	r.spawn(func() {
		defer r.releaseCanceling(cp.ID)
		r.cancelRetryLoop(cp, cancelSent)
	})
}

func (r *Runtime) cancelRetryLoop(cmd *threads.KagentCommand, cancelSent bool) {
	lookup := r.turnCommandLookup
	if lookup == nil {
		lookup = r.store.GetTurnCommand
	}
	initialBackoff := r.retryBackoffBase()
	maxBackoff := max(initialBackoff, 2*time.Second)
	backoff := initialBackoff

	var knownTaskID string
	if cmd.KagentTaskID != nil {
		knownTaskID = *cmd.KagentTaskID
	}

	trySettle := func(taskID string, task *A2ATask) bool {
		if task == nil || !IsTerminalState(task.Status.State) {
			return false
		}
		tid := taskID
		cmd.KagentTaskID = &tid
		err := r.settle(cmd, task, ParseTaskUsage(task.Metadata))
		if err == nil {
			return true
		}
		if r.ctx.Err() == nil && !errors.Is(err, errSettleInProgress) {
			r.logger.Warn("background cancel settlement failed; retrying",
				"chat_id", cmd.ChatID, "command_id", cmd.ID, "task_id", taskID, "err", err)
		}
		return false
	}

	for r.ctx.Err() == nil {
		cur, err := lookup(r.ctx, cmd.ID, cmd.ChatID)
		if err != nil {
			if r.ctx.Err() != nil {
				return
			}
			r.logger.Warn("background cancel command lookup failed; retrying",
				"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", err)
		} else {
			if cur == nil || cur.Status != "running" {
				return
			}
			if cur.KagentTaskID != nil && *cur.KagentTaskID != "" {
				knownTaskID = *cur.KagentTaskID
			}
		}

		if knownTaskID != "" && cmd.KagentTarget != "" {
			bearer := r.bearerFor(r.ctx, cmd.OrgID, cmd.UserID)
			if !cancelSent {
				task, cerr := r.client.CancelTask(r.ctx, cmd.KagentTarget, knownTaskID, bearer, r.traceparentFor(cmd.ID))
				if cerr != nil {
					if r.ctx.Err() != nil {
						return
					}
					r.logger.Warn("background cancel kagent task failed; retrying",
						"chat_id", cmd.ChatID, "command_id", cmd.ID, "task_id", knownTaskID, "err", cerr)
					if curTask, gerr := r.client.GetTask(r.ctx, cmd.KagentTarget, knownTaskID, bearer, r.traceparentFor(cmd.ID)); gerr == nil && curTask != nil && IsTerminalState(curTask.Status.State) {
						if trySettle(knownTaskID, curTask) {
							return
						}
					}
					r.sleep(backoff)
					backoff = min(backoff*2, maxBackoff)
					continue
				}
				cancelSent = true
				backoff = initialBackoff
				if trySettle(knownTaskID, task) {
					return
				}
			} else {
				task, gerr := r.client.GetTask(r.ctx, cmd.KagentTarget, knownTaskID, bearer, r.traceparentFor(cmd.ID))
				if gerr != nil {
					if r.ctx.Err() != nil {
						return
					}
					r.logger.Warn("background cancel GetTask failed; retrying",
						"chat_id", cmd.ChatID, "command_id", cmd.ID, "task_id", knownTaskID, "err", gerr)
					r.sleep(backoff)
					backoff = min(backoff*2, maxBackoff)
					continue
				}
				if trySettle(knownTaskID, task) {
					return
				}
			}
		}

		r.sleep(backoff)
		backoff = min(backoff*2, maxBackoff)
	}
}

func (r *Runtime) cancelAndAwaitSettlement(ctx context.Context, cmd *threads.KagentCommand) error {
	lookup := r.turnCommandLookup
	if lookup == nil {
		lookup = r.store.GetTurnCommand
	}

	cancelSent := false
	cancelBackoff := r.retryBackoffBase()
	maxCancelBackoff := max(cancelBackoff, time.Second)
	var nextCancelAt time.Time
	var knownTaskID string
	if cmd.KagentTaskID != nil {
		knownTaskID = *cmd.KagentTaskID
	}

	trySettle := func(taskID string, task *A2ATask) bool {
		if task == nil || !IsTerminalState(task.Status.State) {
			return false
		}
		tid := taskID
		cmd.KagentTaskID = &tid
		return r.settle(cmd, task, ParseTaskUsage(task.Metadata)) == nil
	}

	tryCancel := func(taskID string) bool {
		if taskID == "" || cmd.KagentTarget == "" {
			return false
		}
		bearer := r.bearerFor(ctx, cmd.OrgID, cmd.UserID)
		task, err := r.client.CancelTask(ctx, cmd.KagentTarget, taskID, bearer, r.traceparentFor(cmd.ID))
		if err != nil {
			r.logger.Warn("cancel kagent task failed; will retry",
				"chat_id", cmd.ChatID, "command_id", cmd.ID, "task_id", taskID, "err", err)
			nextCancelAt = time.Now().Add(cancelBackoff)
			cancelBackoff = min(cancelBackoff*2, maxCancelBackoff)
			if curTask, gerr := r.client.GetTask(ctx, cmd.KagentTarget, taskID, bearer, r.traceparentFor(cmd.ID)); gerr == nil && curTask != nil && IsTerminalState(curTask.Status.State) {
				return trySettle(taskID, curTask)
			}
			return false
		}
		cancelSent = true
		return trySettle(taskID, task)
	}

	if knownTaskID != "" {
		if tryCancel(knownTaskID) {
			return nil
		}
	}

	waitTimeout := r.cancelWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = 5 * time.Second
	}
	// Wait for LinkTask (if admission was still in flight), cancellation retries, and terminal settlement.
	deadline := time.NewTimer(waitTimeout)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		cur, err := lookup(ctx, cmd.ID, cmd.ChatID)
		if err != nil {
			if ctx.Err() != nil {
				if r.ctx.Err() == nil {
					if knownTaskID != "" {
						tid := knownTaskID
						cmd.KagentTaskID = &tid
					}
					r.ensureCancelRetry(cmd, cancelSent)
				}
				return ctx.Err()
			}
			r.logger.Warn("cancel await command lookup failed; retrying",
				"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", err)
		} else {
			if cur == nil || cur.Status != "running" {
				return nil
			}
			if cur.KagentTaskID != nil && *cur.KagentTaskID != "" {
				knownTaskID = *cur.KagentTaskID
				tid := knownTaskID
				cmd.KagentTaskID = &tid
			}
		}

		if knownTaskID != "" && cmd.KagentTarget != "" {
			if !cancelSent {
				if nextCancelAt.IsZero() || !time.Now().Before(nextCancelAt) {
					if tryCancel(knownTaskID) {
						return nil
					}
				}
			} else {
				bearer := r.bearerFor(ctx, cmd.OrgID, cmd.UserID)
				if task, gerr := r.client.GetTask(ctx, cmd.KagentTarget, knownTaskID, bearer, r.traceparentFor(cmd.ID)); gerr == nil && task != nil && IsTerminalState(task.Status.State) {
					if trySettle(knownTaskID, task) {
						return nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			if r.ctx.Err() == nil {
				if knownTaskID != "" {
					tid := knownTaskID
					cmd.KagentTaskID = &tid
				}
				r.ensureCancelRetry(cmd, cancelSent)
			}
			return ctx.Err()
		case <-r.ctx.Done():
			return r.ctx.Err()
		case <-deadline.C:
			if knownTaskID != "" {
				tid := knownTaskID
				cmd.KagentTaskID = &tid
			}
			r.ensureCancelRetry(cmd, cancelSent)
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
	if chatID == "" || r.ctx.Err() != nil {
		return
	}
	r.drainingMu.Lock()
	if _, active := r.draining[chatID]; active {
		r.draining[chatID] = true
		r.drainingMu.Unlock()
		return
	}
	r.draining[chatID] = false
	r.drainingMu.Unlock()
	r.spawn(func() {
		r.drain(chatID)
	})
}

func (r *Runtime) admitNextWithRetry(chatID string) (*threads.KagentCommand, bool) {
	backoff := r.retryBackoffBase()
	maxBackoff := max(backoff, 2*time.Second)
	for r.ctx.Err() == nil {
		cmd, err := r.admitNextKagent(r.ctx, chatID)
		if err == nil {
			return cmd, true
		}
		if r.ctx.Err() != nil {
			return nil, false
		}
		r.logger.Warn("admit next kagent command failed; retrying",
			"chat_id", chatID, "backoff", backoff, "err", err)
		r.sleep(backoff)
		backoff = min(backoff*2, maxBackoff)
	}
	return nil, false
}

func (r *Runtime) drain(chatID string) {
	for {
		cmd, ok := r.admitNextWithRetry(chatID)
		if !ok {
			r.drainingMu.Lock()
			delete(r.draining, chatID)
			r.drainingMu.Unlock()
			return
		}
		if cmd != nil {
			r.drainingMu.Lock()
			dirty := r.draining[chatID]
			if !dirty {
				delete(r.draining, chatID)
				r.drainingMu.Unlock()
				r.executeCommand(cmd)
				return
			}
			r.draining[chatID] = false
			r.drainingMu.Unlock()
			r.spawn(func() {
				r.executeCommand(cmd)
			})
			continue
		}
		r.drainingMu.Lock()
		if r.draining[chatID] {
			r.draining[chatID] = false
			r.drainingMu.Unlock()
			continue
		}
		delete(r.draining, chatID)
		r.drainingMu.Unlock()
		return
	}
}

type streamLinkage struct {
	rt                  *Runtime
	cmd                 *threads.KagentCommand
	target              string
	bearer              string
	traceparent         string
	originalSessionID   string
	preserveChatBinding bool

	persistMu sync.Mutex

	mu                sync.Mutex
	observedTaskID    string
	observedContextID string
	linkedTaskID      string
	linkedContextID   string
	sessionReplacedID string
	sessionRestoredID string
	titleSynced       bool
	stopChecked       bool
	retryCancel       context.CancelFunc
	retryWg           sync.WaitGroup
}

func newStreamLinkage(
	rt *Runtime,
	cmd *threads.KagentCommand,
	target, bearer, traceparent, originalSessionID string,
	preserveChatBinding bool,
) *streamLinkage {
	return &streamLinkage{
		rt:                  rt,
		cmd:                 cmd,
		target:              target,
		bearer:              bearer,
		traceparent:         traceparent,
		originalSessionID:   originalSessionID,
		preserveChatBinding: preserveChatBinding,
	}
}

func (l *streamLinkage) hasPendingLocked() bool {
	if !l.preserveChatBinding && l.observedContextID != "" && l.originalSessionID != "" && l.observedContextID != l.originalSessionID {
		if l.sessionReplacedID != l.observedContextID || l.sessionRestoredID != l.observedContextID {
			return true
		}
	}
	if l.observedTaskID != "" && l.observedContextID != "" {
		if l.linkedTaskID != l.observedTaskID || l.linkedContextID != l.observedContextID {
			return true
		}
	}
	return false
}

func (l *streamLinkage) tryPersist(ctx context.Context) error {
	l.persistMu.Lock()
	defer l.persistMu.Unlock()

	l.mu.Lock()
	obsTask := l.observedTaskID
	obsCtx := l.observedContextID
	origSess := l.originalSessionID
	replacedID := l.sessionReplacedID
	restoredID := l.sessionRestoredID
	linkedTask := l.linkedTaskID
	linkedCtx := l.linkedContextID
	titleSynced := l.titleSynced
	stopChecked := l.stopChecked
	l.mu.Unlock()

	var firstErr error

	// 1. Replacement Session persistence (when upstream moved to a different Session).
	if !l.preserveChatBinding && obsCtx != "" && origSess != "" && obsCtx != origSess {
		if replacedID != obsCtx {
			if err := l.rt.replaceKagentSession(ctx, l.cmd.ChatID, l.target, obsCtx); err != nil {
				if isNonRetryablePGError(err) {
					l.rt.logger.Error("replace kagent session failed with non-retryable constraint error",
						"chat_id", l.cmd.ChatID, "command_id", l.cmd.ID, "session_id", obsCtx, "err", err)
					l.mu.Lock()
					l.sessionReplacedID = obsCtx
					l.mu.Unlock()
					replacedID = obsCtx
				} else {
					l.rt.logger.Warn("replace kagent session failed; will retry",
						"chat_id", l.cmd.ChatID, "command_id", l.cmd.ID, "session_id", obsCtx, "err", err)
					firstErr = err
				}
			} else {
				l.mu.Lock()
				l.sessionReplacedID = obsCtx
				l.mu.Unlock()
				replacedID = obsCtx
			}
		}
		if replacedID == obsCtx && restoredID != obsCtx {
			if _, _, err := l.rt.recordSessionRestored(ctx, l.cmd.ChatID, obsCtx); err != nil {
				if isNonRetryablePGError(err) {
					l.rt.logger.Error("record session restored event failed with non-retryable constraint error",
						"chat_id", l.cmd.ChatID, "command_id", l.cmd.ID, "session_id", obsCtx, "err", err)
					l.mu.Lock()
					l.sessionRestoredID = obsCtx
					l.mu.Unlock()
				} else {
					l.rt.logger.Warn("record session restored event failed; will retry",
						"chat_id", l.cmd.ChatID, "command_id", l.cmd.ID, "session_id", obsCtx, "err", err)
					if firstErr == nil {
						firstErr = err
					}
				}
			} else {
				l.mu.Lock()
				l.sessionRestoredID = obsCtx
				l.mu.Unlock()
			}
		}
	}

	// 2. Task & Session linkage persistence.
	if obsTask != "" && obsCtx != "" && (linkedTask != obsTask || linkedCtx != obsCtx) {
		var err error
		if l.preserveChatBinding {
			err = l.rt.linkCommandTaskOnly(ctx, l.cmd.ChatID, l.cmd.ID, obsCtx, obsTask)
		} else {
			err = l.rt.linkTask(ctx, l.cmd.ChatID, l.cmd.OrgID, l.cmd.ID, l.target, obsCtx, obsTask)
		}
		if err != nil {
			if isNonRetryablePGError(err) {
				l.rt.logger.Error("persist kagent task linkage failed with non-retryable constraint error",
					"chat_id", l.cmd.ChatID, "command_id", l.cmd.ID, "task_id", obsTask, "session_id", obsCtx,
					"preserve_chat_binding", l.preserveChatBinding, "err", err)
				l.mu.Lock()
				l.linkedTaskID = obsTask
				l.linkedContextID = obsCtx
				l.mu.Unlock()
				linkedTask = obsTask
			} else {
				l.rt.logger.Warn("persist kagent task linkage failed; will retry",
					"chat_id", l.cmd.ChatID, "command_id", l.cmd.ID, "task_id", obsTask, "session_id", obsCtx,
					"preserve_chat_binding", l.preserveChatBinding, "err", err)
				if firstErr == nil {
					firstErr = err
				}
			}
		} else {
			syncTitle := false
			l.mu.Lock()
			l.linkedTaskID = obsTask
			l.linkedContextID = obsCtx
			if l.originalSessionID == "" {
				l.originalSessionID = obsCtx
			}
			if !l.preserveChatBinding && !titleSynced {
				l.titleSynced = true
				syncTitle = true
			}
			l.mu.Unlock()
			linkedTask = obsTask
			if syncTitle {
				l.rt.SyncTitle(l.cmd.ChatID)
			}
		}
	}

	// 3. Once task linkage is durably persisted, check whether Stop was requested in flight.
	if linkedTask != "" && !stopChecked {
		if cur, cerr := l.rt.store.GetTurnCommand(ctx, l.cmd.ID, l.cmd.ChatID); cerr == nil {
			l.mu.Lock()
			l.stopChecked = true
			l.mu.Unlock()
			if cur != nil {
				var cp threads.TurnPayload
				if json.Unmarshal(cur.Payload, &cp) == nil && cp.KagentStopRequested {
					task, cancelErr := l.rt.client.CancelTask(ctx, l.target, linkedTask, l.bearer, l.traceparent)
					if cancelErr != nil || task == nil || !IsTerminalState(task.Status.State) {
						cmdCopy := cloneKagentCommand(l.cmd)
						tid := linkedTask
						cmdCopy.KagentTaskID = &tid
						l.rt.ensureCancelRetry(cmdCopy, cancelErr == nil)
					}
				}
			}
		}
	}

	return firstErr
}

func (l *streamLinkage) startBackgroundRetry(parentCtx context.Context) {
	l.mu.Lock()
	if l.retryCancel != nil || !l.hasPendingLocked() || parentCtx.Err() != nil {
		l.mu.Unlock()
		return
	}
	retryCtx, cancel := context.WithCancel(parentCtx)
	l.retryCancel = cancel
	l.retryWg.Add(1)
	l.mu.Unlock()

	l.rt.spawn(func() {
		defer l.retryWg.Done()
		defer func() {
			l.mu.Lock()
			l.retryCancel = nil
			l.mu.Unlock()
			cancel()
		}()
		backoff := l.rt.retryBackoffBase()
		maxBackoff := max(backoff, 2*time.Second)
		for retryCtx.Err() == nil {
			t := time.NewTimer(backoff)
			select {
			case <-retryCtx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			if retryCtx.Err() != nil {
				return
			}
			if err := l.tryPersist(retryCtx); err == nil {
				l.mu.Lock()
				stillPending := l.hasPendingLocked()
				l.mu.Unlock()
				if !stillPending {
					return
				}
			}
			backoff = min(backoff*2, maxBackoff)
		}
	})
}

func (l *streamLinkage) stopBackgroundRetry() {
	l.mu.Lock()
	cancel := l.retryCancel
	l.retryCancel = nil
	l.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	l.retryWg.Wait()
}

func (l *streamLinkage) resetForFreshSession() {
	l.stopBackgroundRetry()
	l.mu.Lock()
	l.observedTaskID = ""
	l.observedContextID = ""
	l.linkedTaskID = ""
	l.linkedContextID = ""
	l.stopChecked = false
	l.mu.Unlock()
}

func (l *streamLinkage) onUpdate(ctx context.Context, taskID, ctxID string) {
	l.mu.Lock()
	if taskID != "" {
		l.observedTaskID = taskID
	}
	if ctxID != "" {
		l.observedContextID = ctxID
	}
	pending := l.hasPendingLocked()
	l.mu.Unlock()

	if !pending {
		return
	}
	if err := l.tryPersist(ctx); err != nil && ctx.Err() == nil {
		l.startBackgroundRetry(ctx)
	}
}

func (l *streamLinkage) ensurePersisted(ctx context.Context) (string, bool) {
	l.stopBackgroundRetry()

	backoff := l.rt.retryBackoffBase()
	maxBackoff := max(backoff, 2*time.Second)
	for ctx.Err() == nil {
		l.mu.Lock()
		pending := l.hasPendingLocked()
		obsTask := l.observedTaskID
		l.mu.Unlock()
		if !pending {
			return obsTask, true
		}
		if err := l.tryPersist(ctx); err == nil {
			l.mu.Lock()
			stillPending := l.hasPendingLocked()
			obsTask = l.observedTaskID
			l.mu.Unlock()
			if !stillPending {
				return obsTask, true
			}
		}
		if ctx.Err() != nil {
			return "", false
		}
		l.rt.sleep(backoff)
		backoff = min(backoff*2, maxBackoff)
	}
	return "", false
}

func (r *Runtime) executeCommand(cmd *threads.KagentCommand) {
	ctx := r.ctx
	session, err := r.store.GetSession(ctx, cmd.OrgID, cmd.ChatID)
	if err != nil {
		r.settleWithRetry(cmd, nil, TaskUsage{}, "")
		return
	}
	target := strings.TrimSpace(cmd.KagentTarget)
	preserveChatBinding := shouldPreserveChatBinding(cmd, session)
	if !cmd.Payload.ForceKagentTarget && session.Agent != nil && strings.TrimSpace(*session.Agent) != "" {
		target = strings.TrimSpace(*session.Agent)
	}
	if target == "" && session.Agent != nil {
		target = strings.TrimSpace(*session.Agent)
	}
	if target == "" {
		r.settleWithRetry(cmd, nil, TaskUsage{}, "")
		return
	}
	cmd.KagentTarget = target

	// Project the running hosted Run into agent_runs on Turn admission.
	if err := r.projectHostedRun(ctx, cmd, nil); err != nil {
		r.logger.Warn("project hosted run admission failed", "chat_id", cmd.ChatID, "command_id", cmd.ID, "err", err)
	}

	var sessionID string
	if !preserveChatBinding && session.SessionID != nil {
		sessionID = *session.SessionID
	}

	// Build user attachment chips, inline document blocks, and raw image/audio A2A parts (G14).
	allAttachments, _ := r.store.ListAttachments(ctx, cmd.OrgID, cmd.ChatID)
	chips, inlineText, mediaParts := r.buildTurnAttachments(ctx, cmd.OrgID, cmd.Payload.AttachmentIDs, allAttachments)

	// Establish initial runtime phase before persisting user_message so the
	// first thread_state snapshot already reflects the active turn phase.
	r.setLivePhase(cmd.ChatID, cmd.ID, PhaseStarting)

	// Persist user_message event idempotently under command.ID before dispatching upstream.
	userPayload := map[string]any{
		"type":        "user_message",
		"content":     cmd.MemberText,
		"attachments": chips,
	}
	if err := r.persistUserMessage(ctx, cmd, userPayload); err != nil {
		if ctx.Err() != nil {
			return
		}
		r.logger.Error("persist user_message failed; aborting upstream dispatch",
			"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", err)
		r.settleWithRetry(cmd, nil, TaskUsage{}, "failed to persist user message before dispatch")
		return
	}

	// Fire asynchronous Thread title generation on first message.
	r.spawn(func() { r.maybeNameThread(cmd) })

	thinkingAllowed := r.thinkingAllowed(ctx, target)
	// Assemble per-Turn dynamic system instructions (G03 + G13) without mutating AgentTemplate.
	metadata := make(map[string]any)
	var extensions []string
	if thinkingAllowed {
		extensions = append(extensions, ExtThinking)
	}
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
	traceparent := r.traceparentFor(cmd.ID)
	acc := newStreamAccumulator(thinkingAllowed, r.committedArtifactsSnapshot(cmd.ID))
	linkage := newStreamLinkage(r, cmd, target, bearer, traceparent, sessionID, preserveChatBinding)
	defer linkage.stopBackgroundRetry()

	handleUpdate := func(update A2AUpdate) error {
		taskID, ctxID := extractUpdateIDs(update)
		linkage.onUpdate(ctx, taskID, ctxID)
		r.observeUpdate(ctx, cmd, update, acc)
		return nil
	}

	streamErr := r.client.SendStreamingMessage(ctx, target, msg, bearer, traceparent, handleUpdate)

	// If the upstream Session went missing (G05), create/re-send on a fresh Session and record restoration event.
	if !preserveChatBinding && errors.Is(streamErr, ErrSessionNotFound) && sessionID != "" {
		linkage.resetForFreshSession()
		msg.ContextID = ""
		acc = newStreamAccumulator(thinkingAllowed, r.committedArtifactsSnapshot(cmd.ID))
		streamErr = r.client.SendStreamingMessage(ctx, target, msg, bearer, traceparent, handleUpdate)
	}

	if streamErr != nil && ctx.Err() == nil {
		r.logger.Warn("kagent send stream interrupted", "chat_id", cmd.ChatID, "err", streamErr)
	}
	if ctx.Err() != nil {
		return
	}

	linkedTaskID, ok := linkage.ensurePersisted(ctx)
	if !ok {
		return
	}
	if linkedTaskID != "" {
		tid := linkedTaskID
		cmd.KagentTaskID = &tid
	}

	// Check if Task paused for HITL (approval or ask_user).
	if acc.finalTask != nil && IsInputRequiredState(acc.finalTask.Status.State) {
		resumed, pauseErr := r.handlePause(ctx, cmd, acc.finalTask)
		if pauseErr == nil || resumed || ctx.Err() != nil {
			return
		}
		if isNonRetryablePGError(pauseErr) {
			r.logger.Error("handle pause failed with non-retryable constraint error",
				"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", pauseErr)
			return
		}
		r.logger.Warn("handle pause failed; retaining retry observer",
			"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", pauseErr)
		r.sleep(r.retryBackoffBase())
		if r.ctx.Err() != nil {
			return
		}
		if cmd.KagentTaskID != nil && *cmd.KagentTaskID != "" {
			r.followTask(cmd, true, acc.latestUsage)
			return
		}
		r.recoverUncertainAdmission(cmd, sessionID, preserveChatBinding)
		return
	}

	if acc.finalTask != nil && IsTerminalState(acc.finalTask.Status.State) {
		settledTask, usage := r.finalizeTerminalTask(ctx, cmd, bearer, acc)
		r.settleWithRetry(cmd, settledTask, usage, "")
		return
	}

	if cmd.KagentTaskID != nil && *cmd.KagentTaskID != "" {
		r.followTask(cmd, false, acc.latestUsage)
		return
	}
	r.recoverUncertainAdmission(cmd, sessionID, preserveChatBinding)
}

type streamAccumulator struct {
	order                []string
	artifacts            map[string]A2AArtifact
	committed            map[string]struct{}
	thinkingAllowed      bool
	finalTask            *A2ATask
	receivedTerminalTask bool
	latestUsage          TaskUsage
	liveText             string
	liveThink            string
}

func newStreamAccumulator(thinkingAllowed bool, committed map[string]struct{}) *streamAccumulator {
	c := make(map[string]struct{}, len(committed))
	for k := range committed {
		c[k] = struct{}{}
	}
	return &streamAccumulator{
		artifacts:       make(map[string]A2AArtifact),
		committed:       c,
		thinkingAllowed: thinkingAllowed,
	}
}

func cloneMetadata(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func mergeMetadata(dst, src map[string]any) map[string]any {
	if len(src) == 0 {
		return dst
	}
	out := cloneMetadata(dst)
	if out == nil {
		out = make(map[string]any, len(src))
	}
	for k, v := range src {
		if k == "kagent.dev/a2a/reasoning-summary" || k == ExtThinking {
			if s, ok := v.(string); ok && strings.TrimSpace(s) == "" {
				continue
			}
		}
		out[k] = v
	}
	return out
}

func cloneParts(parts []A2APart) []A2APart {
	if len(parts) == 0 {
		return nil
	}
	out := make([]A2APart, len(parts))
	for i, p := range parts {
		cp := p
		cp.Metadata = cloneMetadata(p.Metadata)
		out[i] = cp
	}
	return out
}

func cloneArtifact(art A2AArtifact) A2AArtifact {
	return A2AArtifact{
		ArtifactID: art.ArtifactID,
		Parts:      cloneParts(art.Parts),
		Metadata:   cloneMetadata(art.Metadata),
	}
}

func cloneArtifacts(arts []A2AArtifact) []A2AArtifact {
	if len(arts) == 0 {
		return nil
	}
	out := make([]A2AArtifact, len(arts))
	for i, art := range arts {
		out[i] = cloneArtifact(art)
	}
	return out
}

func cloneTask(t *A2ATask) *A2ATask {
	if t == nil {
		return nil
	}
	cp := *t
	if len(t.History) > 0 {
		cp.History = append([]A2AMessage(nil), t.History...)
	}
	cp.Artifacts = cloneArtifacts(t.Artifacts)
	cp.Metadata = cloneMetadata(t.Metadata)
	return &cp
}

func (a *streamAccumulator) applyArtifactUpdate(upd *A2AArtifactUpdate) {
	art := cloneArtifact(upd.Artifact)
	artID := art.ArtifactID
	if artID == "" {
		artID = "stream-artifact"
		art.ArtifactID = artID
	}
	if upd.Append {
		if prev, ok := a.artifacts[artID]; ok {
			prev.Parts = append(prev.Parts, art.Parts...)
			prev.Metadata = mergeMetadata(prev.Metadata, art.Metadata)
			a.artifacts[artID] = prev
			return
		}
	}
	if _, exists := a.artifacts[artID]; !exists {
		a.order = append(a.order, artID)
	}
	a.artifacts[artID] = art
}

func (a *streamAccumulator) syncFromTask(task *A2ATask) {
	if task == nil || len(task.Artifacts) == 0 {
		return
	}
	a.order = a.order[:0]
	clear(a.artifacts)
	for i, raw := range task.Artifacts {
		art := cloneArtifact(raw)
		artID := art.ArtifactID
		if artID == "" {
			artID = fmt.Sprintf("task-artifact-%d", i)
			art.ArtifactID = artID
		}
		if _, exists := a.artifacts[artID]; !exists {
			a.order = append(a.order, artID)
		}
		a.artifacts[artID] = art
	}
}

func (a *streamAccumulator) orderedArtifacts() []A2AArtifact {
	if len(a.order) == 0 {
		return nil
	}
	out := make([]A2AArtifact, 0, len(a.order))
	for _, id := range a.order {
		if art, ok := a.artifacts[id]; ok {
			out = append(out, cloneArtifact(art))
		}
	}
	return out
}

func artifactHasContent(art A2AArtifact) bool {
	if AnswerText(art.Parts) != "" || ThinkingText(art) != "" {
		return true
	}
	return len(art.Parts) > 0
}

func artifactIsRicher(candidate, existing A2AArtifact) bool {
	candText := AnswerText(candidate.Parts)
	existText := AnswerText(existing.Parts)
	if existText == "" && candText != "" {
		return true
	}
	candThink := ThinkingText(candidate)
	existThink := ThinkingText(existing)
	if existThink == "" && candThink != "" && existText == "" {
		return true
	}
	return len(existing.Parts) == 0 && len(candidate.Parts) > 0
}

func (a *streamAccumulator) mergedArtifacts(base []A2AArtifact) []A2AArtifact {
	if len(a.artifacts) == 0 {
		return cloneArtifacts(base)
	}
	if len(base) == 0 {
		return a.orderedArtifacts()
	}
	out := make([]A2AArtifact, 0, len(base)+len(a.order))
	seen := make(map[string]struct{}, len(base))
	for _, raw := range base {
		art := cloneArtifact(raw)
		if art.ArtifactID != "" {
			seen[art.ArtifactID] = struct{}{}
			if streamed, ok := a.artifacts[art.ArtifactID]; ok {
				if artifactIsRicher(streamed, art) {
					merged := cloneArtifact(streamed)
					merged.Metadata = mergeMetadata(merged.Metadata, art.Metadata)
					art = merged
				} else {
					art.Metadata = mergeMetadata(streamed.Metadata, art.Metadata)
				}
			}
		}
		out = append(out, art)
	}
	for _, id := range a.order {
		if _, ok := seen[id]; ok {
			continue
		}
		if streamed, ok := a.artifacts[id]; ok {
			out = append(out, cloneArtifact(streamed))
		}
	}
	return out
}

func (a *streamAccumulator) liveTextAndThinking() (string, string) {
	var textParts []string
	var thinkParts []string
	for _, id := range a.order {
		if _, done := a.committed[id]; done {
			continue
		}
		art, ok := a.artifacts[id]
		if !ok {
			continue
		}
		if t := AnswerText(art.Parts); t != "" {
			textParts = append(textParts, t)
		}
		if a.thinkingAllowed {
			if th := ThinkingText(art); th != "" {
				thinkParts = append(thinkParts, th)
			}
		}
	}
	return strings.Join(textParts, ""), strings.Join(thinkParts, "\n")
}

func taskHasArtifactContent(task *A2ATask) bool {
	if task == nil {
		return false
	}
	for _, art := range task.Artifacts {
		if artifactHasContent(art) {
			return true
		}
	}
	return false
}

func (r *Runtime) finalizeTerminalTask(
	ctx context.Context,
	cmd *threads.KagentCommand,
	bearer string,
	acc *streamAccumulator,
) (*A2ATask, TaskUsage) {
	task := cloneTask(acc.finalTask)
	if task == nil {
		return nil, acc.latestUsage
	}
	taskID := task.ID
	if taskID == "" && cmd.KagentTaskID != nil {
		taskID = *cmd.KagentTaskID
	}
	needFetch := !acc.receivedTerminalTask || !taskHasArtifactContent(task)
	fetchedUsed := false
	if needFetch && taskID != "" && cmd.KagentTarget != "" {
		if fetched, err := r.client.GetTask(ctx, cmd.KagentTarget, taskID, bearer, r.traceparentFor(cmd.ID)); err == nil && fetched != nil {
			r.recordOccupancyFromMetadata(ctx, cmd.ChatID, fetched.Metadata)
			for _, art := range fetched.Artifacts {
				r.recordOccupancyFromMetadata(ctx, cmd.ChatID, art.Metadata)
			}
			task.Metadata = mergeMetadata(task.Metadata, fetched.Metadata)
			if len(fetched.Artifacts) > 0 {
				task.Artifacts = cloneArtifacts(fetched.Artifacts)
				fetchedUsed = true
			}
			if len(task.History) == 0 && len(fetched.History) > 0 {
				task.History = append([]A2AMessage(nil), fetched.History...)
			}
			if task.Status.Message == nil && fetched.Status.Message != nil {
				task.Status.Message = fetched.Status.Message
			}
		}
	}
	// Always merge accumulated streamed artifacts so streamed text, reasoning, and tool
	// activity are preserved even if the terminal update or GetTask omitted them.
	if fetchedUsed {
		task.Artifacts = acc.mergedArtifacts(task.Artifacts)
	} else if len(acc.artifacts) > 0 {
		task.Artifacts = acc.orderedArtifacts()
	}

	usage := ParseTaskUsage(task.Metadata)
	if !usage.Known {
		usage = acc.latestUsage
	}
	return task, usage
}

type commandStreamState struct {
	turn               int
	startedTools       map[string]struct{}
	completedTools     map[string]struct{}
	committedArtifacts map[string]struct{}
	lastStepText       string
}

func (r *Runtime) getCommandStateLocked(commandID string) *commandStreamState {
	st := r.cmdStates[commandID]
	if st == nil {
		st = &commandStreamState{
			startedTools:       make(map[string]struct{}),
			completedTools:     make(map[string]struct{}),
			committedArtifacts: make(map[string]struct{}),
		}
		r.cmdStates[commandID] = st
	}
	return st
}

func (r *Runtime) markArtifactCommitted(commandID, artifactID, stepText string) {
	r.cmdStateMu.Lock()
	st := r.getCommandStateLocked(commandID)
	st.committedArtifacts[artifactID] = struct{}{}
	if strings.TrimSpace(stepText) != "" {
		st.lastStepText = stepText
	}
	r.cmdStateMu.Unlock()
}

func (r *Runtime) isArtifactCommitted(commandID, artifactID string) bool {
	r.cmdStateMu.Lock()
	defer r.cmdStateMu.Unlock()
	if st := r.cmdStates[commandID]; st != nil {
		_, ok := st.committedArtifacts[artifactID]
		return ok
	}
	return false
}

func (r *Runtime) committedArtifactsSnapshot(commandID string) map[string]struct{} {
	r.cmdStateMu.Lock()
	defer r.cmdStateMu.Unlock()
	st := r.cmdStates[commandID]
	if st == nil || len(st.committedArtifacts) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(st.committedArtifacts))
	for k := range st.committedArtifacts {
		out[k] = struct{}{}
	}
	return out
}

func (r *Runtime) lastCommittedStepText(commandID string) string {
	r.cmdStateMu.Lock()
	defer r.cmdStateMu.Unlock()
	if st := r.cmdStates[commandID]; st != nil {
		return st.lastStepText
	}
	return ""
}

func (r *Runtime) commandTurn(ctx context.Context, cmd *threads.KagentCommand) int {
	r.cmdStateMu.Lock()
	if st := r.cmdStates[cmd.ID]; st != nil && st.turn > 0 {
		turn := st.turn
		r.cmdStateMu.Unlock()
		return turn
	}
	r.cmdStateMu.Unlock()

	latest, err := r.store.LatestTurn(ctx, cmd.ChatID)
	turn := 1
	if err == nil && latest >= 0 {
		turn = latest + 1
	}

	r.cmdStateMu.Lock()
	st := r.getCommandStateLocked(cmd.ID)
	if st.turn == 0 {
		st.turn = turn
	}
	turn = st.turn
	r.cmdStateMu.Unlock()
	return turn
}

func (r *Runtime) markToolStarted(commandID, callID string) bool {
	r.cmdStateMu.Lock()
	defer r.cmdStateMu.Unlock()
	st := r.getCommandStateLocked(commandID)
	if _, exists := st.startedTools[callID]; exists {
		return false
	}
	st.startedTools[callID] = struct{}{}
	return true
}

func (r *Runtime) markToolCompleted(commandID, callID string) bool {
	r.cmdStateMu.Lock()
	defer r.cmdStateMu.Unlock()
	st := r.getCommandStateLocked(commandID)
	if _, exists := st.completedTools[callID]; exists {
		return false
	}
	st.completedTools[callID] = struct{}{}
	return true
}

func (r *Runtime) clearCommandState(commandID string) {
	r.cmdStateMu.Lock()
	delete(r.cmdStates, commandID)
	r.cmdStateMu.Unlock()
}

type structuredToolActivity struct {
	Kind       string
	ToolCallID string
	Name       string
	ArgsJSON   string
	Content    string
	IsError    bool
}

func toolExecutor(name string) string {
	switch name {
	case "read_file", "execute", "edit_file", "write_file":
		return "client"
	default:
		return "server"
	}
}

func messageActivity(msg *A2AMessage) []A2APart {
	if msg == nil || msg.Role != "ROLE_AGENT" {
		return nil
	}
	if msg.Metadata != nil {
		if _, hasHITL := msg.Metadata[ExtHITL]; hasHITL {
			return nil
		}
	}
	return msg.Parts
}

func taskActivity(task *A2ATask) []A2APart {
	if task == nil {
		return nil
	}
	var out []A2APart
	for i := range task.History {
		out = append(out, messageActivity(&task.History[i])...)
	}
	out = append(out, messageActivity(task.Status.Message)...)
	for _, art := range task.Artifacts {
		out = append(out, art.Parts...)
	}
	return out
}

func isTruthy(v any) bool {
	switch val := v.(type) {
	case nil:
		return false
	case bool:
		return val
	case string:
		return val != ""
	case int:
		return val != 0
	case int64:
		return val != 0
	case float64:
		return val != 0
	case json.Number:
		s := val.String()
		return s != "" && s != "0"
	default:
		return true
	}
}

func extractToolActivity(commandID string, parts []A2APart) []structuredToolActivity {
	if len(parts) == 0 {
		return nil
	}
	var out []structuredToolActivity
	for _, part := range parts {
		if part.Metadata == nil {
			continue
		}
		kind, _ := part.Metadata["kagent.dev/a2a/part-type"].(string)
		if kind != "function_call" && kind != "function_response" {
			continue
		}
		data, ok := part.Data.(map[string]any)
		if !ok || data == nil {
			continue
		}
		rawID, _ := data["id"].(string)
		name, _ := data["name"].(string)
		if rawID == "" || name == "" || name == "ask_user" {
			continue
		}
		if kind == "function_response" {
			if respMap, ok := data["response"].(map[string]any); ok && len(respMap) == 1 {
				if errStr, ok := respMap["error"].(string); ok &&
					errStr == `error tool "`+name+`" requires confirmation, please approve or reject` {
					continue
				}
			}
		}
		toolCallID := threads.KagentEventID("tool:" + commandID + ":" + rawID)
		item := structuredToolActivity{
			Kind:       kind,
			ToolCallID: toolCallID,
			Name:       name,
		}
		if kind == "function_call" {
			argsJSON := "{}"
			if args, exists := data["args"]; exists && args != nil {
				if b, err := json.Marshal(args); err == nil {
					argsJSON = string(b)
				}
			}
			item.ArgsJSON = argsJSON
		} else {
			resp := data["response"]
			if s, ok := resp.(string); ok {
				item.Content = s
			} else if resp == nil {
				item.Content = "null"
			} else if b, err := json.Marshal(resp); err == nil {
				item.Content = string(b)
			} else {
				item.Content = "null"
			}
			if fields, ok := resp.(map[string]any); ok && fields != nil {
				if b, ok := fields["isError"].(bool); ok && b {
					item.IsError = true
				} else if isTruthy(fields["error"]) {
					item.IsError = true
				}
			}
		}
		out = append(out, item)
	}
	return out
}

func (r *Runtime) appendToolActivityEvent(ctx context.Context, chatID, eventID, eventType string, payload any) (*threads.ThreadEventRow, bool, error) {
	if r.toolActivityEventAppender != nil {
		return r.toolActivityEventAppender(ctx, chatID, eventID, eventType, payload)
	}
	return r.store.AppendEvent(ctx, chatID, eventID, eventType, payload)
}

func (r *Runtime) projectToolActivity(ctx context.Context, cmd *threads.KagentCommand, parts []A2APart) error {
	items := extractToolActivity(cmd.ID, parts)
	if len(items) == 0 {
		return nil
	}
	turn := r.commandTurn(ctx, cmd)
	var firstErr error
	for _, item := range items {
		switch item.Kind {
		case "function_call":
			eventID := threads.KagentEventID("tool_call:" + item.ToolCallID)
			payload := map[string]any{
				"type": "assistant_message",
				"turn": turn,
				"step": 1,
				"blocks": []map[string]any{{
					"type":      "tool_call",
					"id":        item.ToolCallID,
					"name":      item.Name,
					"arguments": item.ArgsJSON,
				}},
				"usage": map[string]any{
					"tokens_in":  0,
					"tokens_out": 0,
					"cost_usd":   0,
				},
				"model": "",
			}
			_, inserted, err := r.appendToolActivityEvent(ctx, cmd.ChatID, eventID, "assistant_message", payload)
			if err != nil {
				r.logger.Warn("persist tool_call event failed", "chat_id", cmd.ChatID, "call_id", item.ToolCallID, "err", err)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if inserted && r.markToolStarted(cmd.ID, item.ToolCallID) && r.streamSink != nil {
				r.streamSink.OnLiveToolStarted(cmd.ChatID, cmd.ID, item.ToolCallID, item.Name, item.ArgsJSON, toolExecutor(item.Name))
			}

		case "function_response":
			eventID := threads.KagentEventID("tool_result:" + item.ToolCallID)
			payload := map[string]any{
				"type":     "tool_result",
				"turn":     turn,
				"step":     1,
				"call_id":  item.ToolCallID,
				"name":     item.Name,
				"content":  item.Content,
				"is_error": item.IsError,
			}
			_, inserted, err := r.appendToolActivityEvent(ctx, cmd.ChatID, eventID, "tool_result", payload)
			if err != nil {
				r.logger.Warn("persist tool_result event failed", "chat_id", cmd.ChatID, "call_id", item.ToolCallID, "err", err)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if inserted && r.markToolCompleted(cmd.ID, item.ToolCallID) && r.streamSink != nil {
				r.streamSink.OnLiveToolCompleted(cmd.ChatID, cmd.ID, item.ToolCallID, item.Name, item.Content, item.IsError)
			}
		}
	}
	return firstErr
}

func (r *Runtime) syncLiveOutput(ctx context.Context, cmd *threads.KagentCommand, acc *streamAccumulator) {
	nextText, nextThink := acc.liveTextAndThinking()
	if nextText == acc.liveText && nextThink == acc.liveThink {
		return
	}
	prevText, prevThink := acc.liveText, acc.liveThink
	acc.liveText = nextText
	acc.liveThink = nextThink
	r.setLiveBuffers(cmd.ChatID, acc.liveText, acc.liveThink)

	textExtends := nextText == prevText || strings.HasPrefix(nextText, prevText)
	thinkExtends := nextThink == prevThink || strings.HasPrefix(nextThink, prevThink)

	if textExtends && thinkExtends {
		if r.streamSink != nil {
			if nextText != prevText {
				r.streamSink.OnLiveDelta(cmd.ChatID, cmd.ID, "delta", nextText[len(prevText):])
			}
			if nextThink != prevThink {
				r.streamSink.OnLiveDelta(cmd.ChatID, cmd.ID, "thinking_delta", nextThink[len(prevThink):])
			}
		}
		return
	}

	if err := r.store.AdvanceStateSeq(ctx, cmd.ChatID); err != nil {
		r.logger.Warn("advance state_seq for live buffer reset failed", "chat_id", cmd.ChatID, "err", err)
	}
	if r.streamSink != nil {
		r.streamSink.OnLiveReset(cmd.ChatID, cmd.ID)
	}
}

func hasFunctionCall(commandID string, parts []A2APart) bool {
	for _, item := range extractToolActivity(commandID, parts) {
		if item.Kind == "function_call" {
			return true
		}
	}
	return false
}

func (r *Runtime) persistStepArtifact(
	ctx context.Context,
	cmd *threads.KagentCommand,
	artID string,
	thinking, text string,
) error {
	if thinking == "" && text == "" {
		return nil
	}
	blocks := make([]map[string]any, 0, 2)
	if thinking != "" {
		blocks = append(blocks, map[string]any{
			"type": "reasoning",
			"text": thinking,
		})
	}
	if text != "" {
		blocks = append(blocks, map[string]any{
			"type": "text",
			"text": text,
		})
	}
	turn := r.commandTurn(ctx, cmd)
	eventID := threads.KagentEventID("step:" + cmd.ID + ":" + artID)
	payload := map[string]any{
		"type":   "assistant_message",
		"turn":   turn,
		"step":   1,
		"blocks": blocks,
		"usage": map[string]any{
			"tokens_in":  0,
			"tokens_out": 0,
			"cost_usd":   0,
		},
		"model": "",
	}
	if _, _, err := r.appendToolActivityEvent(ctx, cmd.ChatID, eventID, "assistant_message", payload); err != nil {
		r.logger.Warn("persist step assistant_message failed", "chat_id", cmd.ChatID, "artifact_id", artID, "err", err)
		return err
	}
	r.markArtifactCommitted(cmd.ID, artID, text)
	return nil
}

// commitPendingStepArtifacts persists any uncommitted commentary text and
// thinking accumulated before a tool call as durable assistant_message step
// events so chronological order is preserved and settled turns fold commentary.
func (r *Runtime) commitPendingStepArtifacts(
	ctx context.Context,
	cmd *threads.KagentCommand,
	acc *streamAccumulator,
	upToArtifactID string,
) {
	if acc == nil || len(acc.order) == 0 {
		return
	}
	committedAny := false
	for _, id := range acc.order {
		if _, done := acc.committed[id]; !done {
			if art, ok := acc.artifacts[id]; ok {
				var think string
				if acc.thinkingAllowed {
					think = ThinkingText(art)
				}
				text := AnswerText(art.Parts)
				if think != "" || text != "" {
					if err := r.persistStepArtifact(ctx, cmd, id, think, text); err == nil {
						acc.committed[id] = struct{}{}
						committedAny = true
					}
				}
			}
		}
		if upToArtifactID != "" && id == upToArtifactID {
			break
		}
	}
	if committedAny {
		r.syncLiveOutput(ctx, cmd, acc)
	}
}

func (r *Runtime) observeUpdate(
	ctx context.Context,
	cmd *threads.KagentCommand,
	update A2AUpdate,
	acc *streamAccumulator,
) {
	if update.ArtifactUpdate != nil {
		acc.applyArtifactUpdate(update.ArtifactUpdate)
		artID := update.ArtifactUpdate.Artifact.ArtifactID
		if artID == "" {
			artID = "stream-artifact"
		}
		if artifactHasContent(update.ArtifactUpdate.Artifact) {
			r.setLivePhase(cmd.ChatID, cmd.ID, PhaseWorking)
		}
		if hasFunctionCall(cmd.ID, update.ArtifactUpdate.Artifact.Parts) {
			r.commitPendingStepArtifacts(ctx, cmd, acc, artID)
		} else {
			r.syncLiveOutput(ctx, cmd, acc)
		}
		r.projectToolActivity(ctx, cmd, update.ArtifactUpdate.Artifact.Parts)
		r.recordOccupancyFromMetadata(ctx, cmd.ChatID, update.ArtifactUpdate.Artifact.Metadata)
	}
	if update.StatusUpdate != nil {
		if IsTerminalState(update.StatusUpdate.Status.State) || IsInputRequiredState(update.StatusUpdate.Status.State) {
			r.setLivePhase(cmd.ChatID, cmd.ID, "")
		} else if phase := ParseTurnPhase(update.StatusUpdate.Status.State, update.StatusUpdate.Metadata); phase != "" {
			r.setLivePhase(cmd.ChatID, cmd.ID, phase)
		}
		r.recordOccupancyFromMetadata(ctx, cmd.ChatID, update.StatusUpdate.Metadata)
		if u := ParseTaskUsage(update.StatusUpdate.Metadata); u.Known {
			acc.latestUsage = u
		}
		if parts := messageActivity(update.StatusUpdate.Status.Message); len(parts) > 0 {
			if hasFunctionCall(cmd.ID, parts) {
				r.commitPendingStepArtifacts(ctx, cmd, acc, "")
			}
			r.projectToolActivity(ctx, cmd, parts)
		}
		if IsTerminalState(update.StatusUpdate.Status.State) || IsInputRequiredState(update.StatusUpdate.Status.State) {
			if acc.finalTask == nil {
				acc.finalTask = &A2ATask{
					ID:        update.StatusUpdate.TaskID,
					ContextID: update.StatusUpdate.ContextID,
					Status:    update.StatusUpdate.Status,
					Metadata:  cloneMetadata(update.StatusUpdate.Metadata),
				}
			} else {
				acc.finalTask.Status = update.StatusUpdate.Status
				if acc.finalTask.ID == "" {
					acc.finalTask.ID = update.StatusUpdate.TaskID
				}
				if acc.finalTask.ContextID == "" {
					acc.finalTask.ContextID = update.StatusUpdate.ContextID
				}
				acc.finalTask.Metadata = mergeMetadata(acc.finalTask.Metadata, update.StatusUpdate.Metadata)
			}
			if len(acc.artifacts) > 0 {
				acc.finalTask.Artifacts = acc.orderedArtifacts()
			}
		}
	}
	if update.Task != nil {
		t := cloneTask(update.Task)
		if IsTerminalState(t.Status.State) || IsInputRequiredState(t.Status.State) {
			r.setLivePhase(cmd.ChatID, cmd.ID, "")
		} else if phase := ParseTurnPhase(t.Status.State, t.Metadata); phase != "" {
			r.setLivePhase(cmd.ChatID, cmd.ID, phase)
		}
		r.recordOccupancyFromMetadata(ctx, cmd.ChatID, t.Metadata)
		for _, art := range t.Artifacts {
			r.recordOccupancyFromMetadata(ctx, cmd.ChatID, art.Metadata)
		}
		if u := ParseTaskUsage(t.Metadata); u.Known {
			acc.latestUsage = u
		}
		if len(t.Artifacts) > 0 {
			acc.syncFromTask(t)
			if !IsTerminalState(t.Status.State) {
				lastToolArtID := ""
				for i, art := range t.Artifacts {
					if hasFunctionCall(cmd.ID, art.Parts) {
						lastToolArtID = art.ArtifactID
						if lastToolArtID == "" {
							lastToolArtID = fmt.Sprintf("task-artifact-%d", i)
						}
					}
				}
				if lastToolArtID != "" {
					r.commitPendingStepArtifacts(ctx, cmd, acc, lastToolArtID)
				} else {
					r.syncLiveOutput(ctx, cmd, acc)
				}
			}
		} else if len(acc.artifacts) > 0 {
			t.Artifacts = acc.mergedArtifacts(t.Artifacts)
		}
		if parts := taskActivity(t); len(parts) > 0 {
			r.projectToolActivity(ctx, cmd, parts)
		}
		if acc.finalTask != nil && acc.finalTask.Metadata != nil {
			t.Metadata = mergeMetadata(cloneMetadata(acc.finalTask.Metadata), t.Metadata)
		}
		if IsTerminalState(t.Status.State) && (len(update.Task.Artifacts) > 0 || t.Status.State == "TASK_STATE_CANCELED" || t.Status.State == "canceled" || t.Status.State == "TASK_STATE_FAILED" || t.Status.State == "TASK_STATE_REJECTED" || t.Status.State == "failed" || t.Status.State == "rejected") {
			acc.receivedTerminalTask = true
		}
		acc.finalTask = t
	}
}

func (r *Runtime) recordOccupancyFromMetadata(ctx context.Context, chatID string, metadata map[string]any) {
	occ, ok := ParseContextOccupancy(metadata)
	if !ok {
		return
	}
	_, _ = r.store.UpdateContextOccupancy(ctx, chatID, occ.SessionID, occ.OccupiedTokens, occ.ContextLimit, occ.Model)
}

func isMachineWriteTool(name string) bool {
	switch name {
	case "project_write", "project_edit", "project_exec":
		return true
	default:
		return false
	}
}

func validMachineBinding(b *threads.MachineBinding) *threads.MachineBinding {
	if b == nil || b.ProjectID == "" || b.MachineID == "" || b.FolderPath == "" {
		return nil
	}
	cp := *b
	return &cp
}

// resolveMachineApprovalBinding returns the immutable Project target tuple
// (project_id, machine_id, folder_path) captured at Turn admission on
// cmd.MachineBinding / turn_commands.payload->'machine_binding', falling back
// to the command's admitted project_id or the Thread's current chats JOIN projects
// row only when machine_binding is absent. Returns nil when no Project is bound.
func (r *Runtime) resolveMachineApprovalBinding(ctx context.Context, cmd *threads.KagentCommand) (*threads.MachineBinding, error) {
	if b := validMachineBinding(cmd.MachineBinding); b != nil {
		return b, nil
	}
	if b := validMachineBinding(cmd.Payload.MachineBinding); b != nil {
		return b, nil
	}

	pool := r.store.Pool()
	if crypto.IsUUID(cmd.ID) && crypto.IsUUID(cmd.ChatID) {
		var rawBinding []byte
		err := pool.QueryRow(ctx,
			`SELECT payload->'machine_binding'
			 FROM turn_commands
			 WHERE id = $1::uuid AND chat_id = $2::uuid`,
			cmd.ID, cmd.ChatID,
		).Scan(&rawBinding)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if len(rawBinding) > 0 {
			var decoded threads.MachineBinding
			if json.Unmarshal(rawBinding, &decoded) == nil {
				if b := validMachineBinding(&decoded); b != nil {
					return b, nil
				}
			}
		}
	}

	var b threads.MachineBinding
	if cmd.Payload.ProjectID != nil && strings.TrimSpace(*cmd.Payload.ProjectID) != "" {
		projID := strings.TrimSpace(*cmd.Payload.ProjectID)
		if !crypto.IsUUID(projID) {
			return nil, nil
		}
		err := pool.QueryRow(ctx,
			`SELECT p.id::text, p.machine_id, p.folder
			 FROM projects p
			 WHERE p.id = $1::uuid
			   AND p.org_id = $2::uuid
			   AND p.user_id = $3::uuid
			   AND p.archived_at IS NULL`,
			projID, cmd.OrgID, cmd.UserID,
		).Scan(&b.ProjectID, &b.MachineID, &b.FolderPath)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	} else {
		err := pool.QueryRow(ctx,
			`SELECT p.id::text, p.machine_id, p.folder
			 FROM chats c
			 JOIN projects p
			   ON p.id = c.project_id
			  AND p.org_id = c.org_id
			  AND p.user_id = c.user_id
			  AND p.archived_at IS NULL
			 WHERE c.id = $1::uuid
			   AND c.org_id = $2::uuid
			   AND c.user_id = $3::uuid
			   AND c.archived_at IS NULL
			   AND c.deleted_at IS NULL`,
			cmd.ChatID, cmd.OrgID, cmd.UserID,
		).Scan(&b.ProjectID, &b.MachineID, &b.FolderPath)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}

	if validMachineBinding(&b) == nil {
		return nil, nil
	}

	// Lock the resolved immutable tuple onto turn_commands.payload when absent so
	// downstream approval claim verification checks the exact same Project tuple.
	if crypto.IsUUID(cmd.ID) && crypto.IsUUID(cmd.ChatID) {
		if _, err := pool.Exec(ctx,
			`UPDATE turn_commands
			 SET payload = payload || jsonb_build_object(
			       'machine_binding', jsonb_build_object(
			         'project_id', $3::text,
			         'machine_id', $4::text,
			         'folder_path', $5::text
			       )
			     )
			 WHERE id = $1::uuid AND chat_id = $2::uuid
			   AND (payload->'machine_binding' IS NULL OR payload->'machine_binding' = 'null'::jsonb)`,
			cmd.ID, cmd.ChatID, b.ProjectID, b.MachineID, b.FolderPath,
		); err != nil {
			return nil, err
		}
	}
	return &b, nil
}

func (r *Runtime) classifyAppCall(ctx context.Context, cmd *threads.KagentCommand, call HITLApprovalCall) (AppFunctionApprovalInfo, bool) {
	if r.appClassifier == nil || call.Name != "app_call_function" {
		return AppFunctionApprovalInfo{}, false
	}
	argsMap, ok := call.Args.(map[string]any)
	if !ok || argsMap == nil {
		return AppFunctionApprovalInfo{}, false
	}
	appID, _ := argsMap["app_id"].(string)
	fnName, _ := argsMap["function"].(string)
	appID = strings.TrimSpace(appID)
	fnName = strings.TrimSpace(fnName)
	if appID == "" || fnName == "" {
		return AppFunctionApprovalInfo{}, false
	}
	info, err := r.appClassifier(ctx, cmd.OrgID, cmd.UserID, appID, fnName)
	if err != nil {
		r.logger.Warn("app_call_function approval classification failed; failing closed",
			"chat_id", cmd.ChatID, "command_id", cmd.ID, "app_id", appID, "function", fnName, "err", err)
		return AppFunctionApprovalInfo{}, false
	}
	return info, true
}

func (r *Runtime) handlePause(ctx context.Context, cmd *threads.KagentCommand, task *A2ATask) (bool, error) {
	return r.handlePauseWithRelease(ctx, cmd, task, nil)
}

func (r *Runtime) handlePauseWithRelease(ctx context.Context, cmd *threads.KagentCommand, task *A2ATask, beforeResume func()) (bool, error) {
	calls := ParseHITLApprovalCalls(task)
	question := ParseHITLAskUser(task)
	taskID := task.ID
	if taskID == "" && cmd.KagentTaskID != nil {
		taskID = *cmd.KagentTaskID
	}

	// Unattended Routine execution hook (G09): immediately auto-deny any HITL pause
	// requiring Member confirmation and NEVER create a Member approval wait.
	if cmd.Payload.Unattended {
		if len(calls) > 0 {
			approvals := make([]map[string]any, 0, len(calls))
			for _, c := range calls {
				if info, ok := r.classifyAppCall(ctx, cmd, c); ok && info.ReadOnlyAutoAllow && !info.AlwaysAsk {
					approvals = append(approvals, map[string]any{
						"id":       c.ID,
						"approved": true,
					})
					continue
				}
				approvals = append(approvals, map[string]any{
					"id":               c.ID,
					"approved":         false,
					"rejection_reason": "Unattended Routine runs cannot approve actions requiring Member confirmation.",
				})
			}
			denyMsg := A2AMessage{
				MessageID:  threads.KagentEventID("unattended-deny:" + taskID + ":" + calls[0].ID),
				TaskID:     taskID,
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
			if beforeResume != nil {
				beforeResume()
			}
			r.resumeAfterHITL(ctx, cmd, denyMsg)
			return true, nil
		}
		if question != nil {
			answers := make([]map[string]any, len(question.Questions))
			for i := range question.Questions {
				answers[i] = map[string]any{"answer": []string{"(Denied: unattended run cannot answer interactive questions)"}}
			}
			denyQ := A2AMessage{
				MessageID:  threads.KagentEventID("unattended-question-deny:" + taskID + ":" + question.ID),
				TaskID:     taskID,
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
			if beforeResume != nil {
				beforeResume()
			}
			r.resumeAfterHITL(ctx, cmd, denyQ)
			return true, nil
		}
	}

	// Interactive Member thread: project question_request or approval_request events.
	if question != nil {
		reqID := threads.KagentEventID("question:" + taskID + ":" + question.ID)
		payload := map[string]any{
			"type":       "question_request",
			"request_id": reqID,
			"questions":  question.Questions,
		}
		if question.AskedBy != "" {
			payload["asked_by"] = question.AskedBy
		}
		if _, _, err := r.appendPauseEvent(ctx, cmd.ChatID, reqID, "question_request", payload); err != nil {
			return false, fmt.Errorf("persist question_request %s: %w", reqID, err)
		}
		return false, nil
	}

	if len(calls) == 0 {
		return false, nil
	}

	hasMachineWrite := false
	for _, call := range calls {
		if isMachineWriteTool(call.Name) {
			hasMachineWrite = true
			break
		}
	}

	var machineBinding *threads.MachineBinding
	if hasMachineWrite {
		var err error
		machineBinding, err = r.resolveMachineApprovalBinding(ctx, cmd)
		if err != nil {
			return false, fmt.Errorf("resolve machine approval binding: %w", err)
		}
		if machineBinding == nil {
			approvals := make([]map[string]any, 0, len(calls))
			for _, c := range calls {
				approvals = append(approvals, map[string]any{
					"id":               c.ID,
					"approved":         false,
					"rejection_reason": "No paired-Machine Project is bound to this Thread.",
				})
			}
			denyMsg := A2AMessage{
				MessageID:  threads.KagentEventID("unbound-project-deny:" + taskID + ":" + calls[0].ID),
				TaskID:     taskID,
				ContextID:  task.ContextID,
				Role:       "ROLE_USER",
				Extensions: []string{ExtHITL},
				Parts:      []A2APart{{Text: "Approval request denied because no paired-Machine Project is bound to this Thread."}},
				Metadata: map[string]any{
					ExtHITL: map[string]any{
						"type":      "tool_approval_response",
						"approvals": approvals,
					},
				},
			}
			if beforeResume != nil {
				beforeResume()
			}
			r.resumeAfterHITL(ctx, cmd, denyMsg)
			return true, nil
		}
	}

	policy, polErr := r.approvalPolicyOf(ctx, cmd.ChatID)
	if polErr != nil {
		return false, fmt.Errorf("resolve thread approval policy: %w", polErr)
	}

	for _, call := range calls {
		cid := fmt.Sprintf("kagent:%s:%s", taskID, call.ID)
		existingDec, err := r.latestApprovalDecision(ctx, cmd.ChatID, cid)
		if err != nil {
			return false, fmt.Errorf("lookup approval decision for %s: %w", cid, err)
		}
		if existingDec != nil {
			// Already decided (by Member or earlier auto-policy); never override on retry/recovery.
			continue
		}
		canonicalArgs, argsHash, err := machines.ArgsHash(call.Args)
		if err != nil {
			argsJSON, _ := json.Marshal(call.Args)
			canonicalArgs = string(argsJSON)
			argsHash = crypto.SHA256HexString(canonicalArgs)
		}

		alreadyRequested, err := r.hasApprovalRequest(ctx, cmd.ChatID, cid)
		if err != nil {
			return false, fmt.Errorf("check approval request for %s: %w", cid, err)
		}

		var approved *bool
		var reason string
		var execDenied bool
		var humanOnly bool
		var readOnlyAutoAllow bool
		if call.Name == "app_call_function" && r.appClassifier != nil {
			if info, ok := r.classifyAppCall(ctx, cmd, call); ok {
				readOnlyAutoAllow = info.ReadOnlyAutoAllow
				humanOnly = info.AlwaysAsk
			}
		}
		if (call.Name == "project_exec" || call.Name == "project_execute") && r.execPolicy != nil {
			if argsMap, ok := call.Args.(map[string]any); ok {
				if cmdStr, ok := argsMap["command"].(string); ok {
					dec := r.execPolicy.EvaluateCommand(cmdStr)
					switch dec.Kind {
					case machines.DecisionDeny:
						v := false
						approved = &v
						reason = dec.Reason
						if reason == "" {
							reason = "Denied by exec policy"
						}
						execDenied = true
					case machines.DecisionAllow:
						v := true
						approved = &v
					}
				}
			}
		}

		var verdict *JudgeVerdict
		if !execDenied {
			mode := effectiveApprovalMode(policy, call.Name)
			switch mode {
			case "never":
				v := false
				approved = &v
				reason = "Denied by approval policy"
			case "full_access", "allow":
				if approved == nil && !humanOnly {
					v := true
					approved = &v
				}
			case "approve_for_me":
				if approved == nil && readOnlyAutoAllow && !humanOnly {
					v := true
					approved = &v
				} else if approved == nil && !humanOnly && !alreadyRequested {
					policyPrompt := r.approvalPolicyPrompt(ctx, cmd.OrgID)
					var jErr error
					if r.approvalJudge != nil {
						verdict, jErr = r.approvalJudge(ctx, call.Name, canonicalArgs, policyPrompt, r.traceparentFor(cmd.ID))
					} else if r.cfg != nil && r.cfg.Kagent.TitleModel != nil {
						verdict, jErr = judgeToolApproval(ctx, r.cfg.Kagent.TitleModel, nil, call.Name, canonicalArgs, policyPrompt, r.traceparentFor(cmd.ID))
					}
					if jErr != nil {
						r.logger.Warn("approval judge unavailable; waiting for member",
							"chat_id", cmd.ChatID, "call_id", cid, "tool", call.Name, "err", jErr)
						verdict = nil
					}
					if verdict != nil && verdict.Approve {
						v := true
						approved = &v
						reason = verdict.Reason
					}
				}
			case "ask":
				if approved == nil && readOnlyAutoAllow && !humanOnly {
					v := true
					approved = &v
				}
				// Otherwise leave approved as-is (nil unless statically allowed by ExecPolicy).
			}
		}

		payload := map[string]any{
			"type":      "approval_request",
			"call_id":   cid,
			"name":      call.Name,
			"arguments": canonicalArgs,
			"args_hash": argsHash,
		}
		if isMachineWriteTool(call.Name) && machineBinding != nil {
			payload["project_id"] = machineBinding.ProjectID
			payload["machine_id"] = machineBinding.MachineID
			payload["folder_path"] = machineBinding.FolderPath
		}
		if call.AskedBy != "" {
			payload["asked_by"] = call.AskedBy
		}
		if verdict != nil {
			payload["judge"] = verdict
		}
		if _, _, err := r.appendPauseEvent(ctx, cmd.ChatID, threads.KagentEventID("approval:"+cid), "approval_request", payload); err != nil {
			return false, fmt.Errorf("persist approval_request %s: %w", cid, err)
		}

		if approved != nil {
			decPayload := map[string]any{
				"type":     "approval_decision",
				"call_id":  cid,
				"approved": *approved,
			}
			if reason != "" {
				decPayload["reason"] = reason
			}
			if _, _, err := r.appendPauseEvent(ctx, cmd.ChatID, threads.KagentEventID("approval-auto:"+cid), "approval_decision", decPayload); err != nil {
				return false, fmt.Errorf("persist auto approval_decision %s: %w", cid, err)
			}
		}
	}

	approvals := make([]map[string]any, 0, len(calls))
	for _, call := range calls {
		cid := fmt.Sprintf("kagent:%s:%s", taskID, call.ID)
		dec, err := r.latestApprovalDecision(ctx, cmd.ChatID, cid)
		if err != nil {
			return false, fmt.Errorf("reload approval decision for %s: %w", cid, err)
		}
		if dec == nil {
			return false, nil
		}
		item := map[string]any{"id": call.ID, "approved": dec.Approved}
		if !dec.Approved && dec.Reason != nil && *dec.Reason != "" {
			item["rejection_reason"] = *dec.Reason
		}
		approvals = append(approvals, item)
	}
	resumeMsg := A2AMessage{
		MessageID:  threads.KagentEventID("approval-response:" + taskID + ":" + calls[0].ID),
		TaskID:     taskID,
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
	if r.claimResuming(resumeMsg.MessageID) {
		defer r.releaseResuming(resumeMsg.MessageID)
		if beforeResume != nil {
			beforeResume()
		}
		r.resumeAfterHITL(ctx, cmd, resumeMsg)
	}
	return true, nil
}

func (r *Runtime) resumeAfterHITL(ctx context.Context, cmd *threads.KagentCommand, msg A2AMessage) {
	if (cmd.KagentTaskID == nil || *cmd.KagentTaskID == "") && msg.TaskID != "" {
		tid := msg.TaskID
		cmd.KagentTaskID = &tid
	}
	bearer := r.bearerFor(ctx, cmd.OrgID, cmd.UserID)
	thinkingAllowed := r.thinkingAllowed(ctx, cmd.KagentTarget)
	r.setLivePhase(cmd.ChatID, cmd.ID, PhaseWorking)
	acc := newStreamAccumulator(thinkingAllowed, r.committedArtifactsSnapshot(cmd.ID))
	err := r.client.SendStreamingMessage(ctx, cmd.KagentTarget, msg, bearer, r.traceparentFor(cmd.ID), func(update A2AUpdate) error {
		r.observeUpdate(ctx, cmd, update, acc)
		return nil
	})
	if err != nil && ctx.Err() == nil {
		r.logger.Warn("kagent HITL resume interrupted", "chat_id", cmd.ChatID, "err", err)
	}
	if ctx.Err() != nil {
		return
	}
	if acc.finalTask != nil && IsInputRequiredState(acc.finalTask.Status.State) {
		if (cmd.KagentTaskID == nil || *cmd.KagentTaskID == "") && acc.finalTask.ID != "" {
			tid := acc.finalTask.ID
			cmd.KagentTaskID = &tid
		}
		resumed, pauseErr := r.handlePause(ctx, cmd, acc.finalTask)
		if pauseErr == nil || resumed || ctx.Err() != nil {
			return
		}
		if isNonRetryablePGError(pauseErr) {
			r.logger.Error("handle pause after HITL resume failed with non-retryable constraint error",
				"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", pauseErr)
			return
		}
		r.logger.Warn("handle pause after HITL resume failed; retaining retry observer",
			"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", pauseErr)
		r.sleep(r.retryBackoffBase())
		if r.ctx.Err() != nil {
			return
		}
		r.spawnFollowTask(cmd, true, acc.latestUsage)
		return
	}
	if acc.finalTask != nil && IsTerminalState(acc.finalTask.Status.State) {
		settledTask, u := r.finalizeTerminalTask(ctx, cmd, bearer, acc)
		r.settleWithRetry(cmd, settledTask, u, "")
		return
	}
	if err != nil {
		backoff := r.pollBackoff
		if backoff <= 0 {
			backoff = 100 * time.Millisecond
		}
		r.sleep(backoff)
		if r.ctx.Err() != nil {
			return
		}
		r.spawnFollowTask(cmd, true, acc.latestUsage)
		return
	}
	r.followTask(cmd, false, acc.latestUsage)
}

func (r *Runtime) claimFollowing(commandID string) bool {
	if commandID == "" {
		return true
	}
	r.followingMu.Lock()
	defer r.followingMu.Unlock()
	if _, exists := r.following[commandID]; exists {
		return false
	}
	r.following[commandID] = struct{}{}
	return true
}

func (r *Runtime) releaseFollowing(commandID string) {
	if commandID == "" {
		return
	}
	r.followingMu.Lock()
	delete(r.following, commandID)
	r.followingMu.Unlock()
}

func (r *Runtime) claimResuming(messageID string) bool {
	if messageID == "" {
		return true
	}
	r.resumingMu.Lock()
	defer r.resumingMu.Unlock()
	if _, exists := r.resuming[messageID]; exists {
		return false
	}
	r.resuming[messageID] = struct{}{}
	return true
}

func (r *Runtime) releaseResuming(messageID string) {
	if messageID == "" {
		return
	}
	r.resumingMu.Lock()
	delete(r.resuming, messageID)
	r.resumingMu.Unlock()
}

func (r *Runtime) resumePending(cmd *threads.KagentCommand, msg A2AMessage) {
	if cmd == nil || !r.claimResuming(msg.MessageID) {
		return
	}
	cp := *cmd
	if cmd.KagentTaskID != nil {
		tid := *cmd.KagentTaskID
		cp.KagentTaskID = &tid
	}
	r.spawn(func() {
		defer r.releaseResuming(msg.MessageID)
		r.resumeAfterHITL(r.ctx, &cp, msg)
	})
}

func (r *Runtime) spawnFollowTask(cmd *threads.KagentCommand, recoverDecision bool, usage TaskUsage) {
	if cmd == nil || !r.claimFollowing(cmd.ID) {
		return
	}
	cp := *cmd
	if cmd.KagentTaskID != nil {
		tid := *cmd.KagentTaskID
		cp.KagentTaskID = &tid
	}
	r.spawn(func() {
		r.followTaskOwned(&cp, recoverDecision, usage)
	})
}

func (r *Runtime) followTask(cmd *threads.KagentCommand, recoverDecision bool, usage TaskUsage) {
	if cmd == nil || !r.claimFollowing(cmd.ID) {
		return
	}
	r.followTaskOwned(cmd, recoverDecision, usage)
}

func (r *Runtime) followTaskOwned(cmd *threads.KagentCommand, recoverDecision bool, usage TaskUsage) {
	released := false
	release := func() {
		if !released {
			released = true
			r.releaseFollowing(cmd.ID)
		}
	}
	defer release()

	if cmd.KagentTaskID == nil || *cmd.KagentTaskID == "" {
		if err := r.settle(cmd, nil, usage); err != nil && r.ctx.Err() == nil {
			r.settleWithRetryOwned(cmd, nil, usage, "")
		}
		return
	}
	taskID := *cmd.KagentTaskID
	initialBackoff := r.pollBackoff
	if initialBackoff <= 0 {
		initialBackoff = 100 * time.Millisecond
	}
	pollBackoff := initialBackoff
	errBackoff := initialBackoff
	lookup := r.turnCommandLookup
	if lookup == nil {
		lookup = r.store.GetTurnCommand
	}
	for r.ctx.Err() == nil {
		cur, err := lookup(r.ctx, cmd.ID, cmd.ChatID)
		if err != nil {
			if r.ctx.Err() != nil {
				return
			}
			r.logger.Warn("follow task command lookup failed; retrying",
				"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", err)
			r.sleep(errBackoff)
			errBackoff = min(errBackoff*2, 2*time.Second)
			continue
		}
		if cur == nil || cur.Status != "running" {
			return
		}
		var curPayload threads.TurnPayload
		_ = json.Unmarshal(cur.Payload, &curPayload)
		bearer := r.bearerFor(r.ctx, cmd.OrgID, cmd.UserID)

		task, err := r.client.GetTask(r.ctx, cmd.KagentTarget, taskID, bearer, r.traceparentFor(cmd.ID))
		if err != nil {
			r.sleep(errBackoff)
			errBackoff = min(errBackoff*2, 2*time.Second)
			continue
		}
		r.recordOccupancyFromMetadata(r.ctx, cmd.ChatID, task.Metadata)
		for _, art := range task.Artifacts {
			r.recordOccupancyFromMetadata(r.ctx, cmd.ChatID, art.Metadata)
		}
		if phase := ParseTurnPhase(task.Status.State, task.Metadata); phase != "" {
			r.setLivePhase(cmd.ChatID, cmd.ID, phase)
		}
		if IsTerminalState(task.Status.State) {
			u := ParseTaskUsage(task.Metadata)
			if !u.Known {
				u = usage
			}
			if serr := r.settle(cmd, task, u); serr != nil {
				if r.ctx.Err() != nil {
					return
				}
				r.logger.Warn("follow task settlement failed; retrying",
					"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", serr)
				r.sleep(errBackoff)
				errBackoff = min(errBackoff*2, 2*time.Second)
				continue
			}
			return
		}
		if curPayload.KagentStopRequested {
			stopped, cerr := r.client.CancelTask(r.ctx, cmd.KagentTarget, taskID, bearer, r.traceparentFor(cmd.ID))
			if cerr == nil && stopped != nil && IsTerminalState(stopped.Status.State) {
				u := ParseTaskUsage(stopped.Metadata)
				if !u.Known {
					u = usage
				}
				if serr := r.settle(cmd, stopped, u); serr != nil {
					if r.ctx.Err() != nil {
						return
					}
					r.logger.Warn("follow task settlement failed; retrying",
						"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", serr)
					r.sleep(errBackoff)
					errBackoff = min(errBackoff*2, 2*time.Second)
					continue
				}
				return
			}
			if cerr != nil {
				r.sleep(errBackoff)
				errBackoff = min(errBackoff*2, 2*time.Second)
				continue
			}
			errBackoff = initialBackoff
			r.sleep(pollBackoff)
			pollBackoff = min(pollBackoff*2, 2*time.Second)
			continue
		}
		if IsInputRequiredState(task.Status.State) {
			if toolErr := r.projectToolActivity(r.ctx, cmd, taskActivity(task)); toolErr != nil {
				if r.ctx.Err() != nil {
					return
				}
				if !isNonRetryablePGError(toolErr) {
					r.logger.Warn("project tool activity before pause failed; retrying",
						"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", toolErr)
					r.sleep(errBackoff)
					errBackoff = min(errBackoff*2, 2*time.Second)
					continue
				}
			}
			resumed, pauseErr := r.handlePauseWithRelease(r.ctx, cmd, task, release)
			if pauseErr != nil {
				if r.ctx.Err() != nil {
					return
				}
				if isNonRetryablePGError(pauseErr) {
					r.logger.Error("follow task handle pause failed with non-retryable constraint error",
						"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", pauseErr)
					return
				}
				r.logger.Warn("follow task handle pause failed; retrying",
					"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", pauseErr)
				r.sleep(errBackoff)
				errBackoff = min(errBackoff*2, 2*time.Second)
				continue
			}
			if !resumed && recoverDecision && !cmd.Payload.Unattended {
				// If a question answer was already persisted, replay it immediately so paused
				// Tasks resume automatically instead of staying wedged. Persisted approval
				// decisions are collected and replayed directly by handlePause.
				if q := ParseHITLAskUser(task); q != nil {
					qTaskID := task.ID
					if qTaskID == "" {
						qTaskID = taskID
					}
					reqID := threads.KagentEventID("question:" + qTaskID + ":" + q.ID)
					answers, qerr := r.store.QuestionAnswer(r.ctx, cmd.ChatID, reqID)
					if qerr != nil {
						if r.ctx.Err() != nil {
							return
						}
						if isNonRetryablePGError(qerr) {
							r.logger.Error("lookup persisted question answer failed with non-retryable constraint error",
								"chat_id", cmd.ChatID, "request_id", reqID, "err", qerr)
							return
						}
						r.logger.Warn("lookup persisted question answer failed; retrying",
							"chat_id", cmd.ChatID, "request_id", reqID, "err", qerr)
						r.sleep(errBackoff)
						errBackoff = min(errBackoff*2, 2*time.Second)
						continue
					}
					if len(answers) == len(q.Questions) {
						msg := buildQuestionResponseMessage(task, q, reqID, answers)
						release()
						r.resumePending(cmd, msg)
					}
				}
			}
			return
		}
		errBackoff = initialBackoff
		r.sleep(pollBackoff)
		pollBackoff = min(pollBackoff*2, 2*time.Second)
	}
}

func (r *Runtime) recoverUncertainAdmission(cmd *threads.KagentCommand, sessionID string, preserveChatBinding bool) {
	since := cmd.CreatedAt.Add(-1 * time.Minute)
	var absentSince time.Time
	backoff := r.pollBackoff
	if backoff <= 0 {
		backoff = 100 * time.Millisecond
	}
	for r.ctx.Err() == nil {
		bearer := r.bearerFor(r.ctx, cmd.OrgID, cmd.UserID)
		task, err := r.client.FindTask(r.ctx, cmd.KagentTarget, sessionID, cmd.ID, since, bearer, r.traceparentFor(cmd.ID))
		if err == nil {
			if task != nil {
				var linkErr error
				if preserveChatBinding {
					linkErr = r.linkCommandTaskOnly(r.ctx, cmd.ChatID, cmd.ID, task.ContextID, task.ID)
				} else {
					linkErr = r.linkTask(r.ctx, cmd.ChatID, cmd.OrgID, cmd.ID, cmd.KagentTarget, task.ContextID, task.ID)
				}
				if linkErr != nil {
					if isNonRetryablePGError(linkErr) {
						r.logger.Error("recover uncertain admission task linkage failed with non-retryable constraint error",
							"chat_id", cmd.ChatID, "command_id", cmd.ID, "task_id", task.ID, "err", linkErr)
					} else {
						if r.ctx.Err() != nil {
							return
						}
						r.logger.Warn("recover uncertain admission task linkage failed; retrying",
							"chat_id", cmd.ChatID, "command_id", cmd.ID, "task_id", task.ID, "err", linkErr)
						absentSince = time.Time{}
						r.sleep(backoff)
						backoff = min(backoff*2, 2*time.Second)
						continue
					}
				}
				tid := task.ID
				cmd.KagentTaskID = &tid
				r.followTask(cmd, true, ParseTaskUsage(task.Metadata))
				return
			}
			if absentSince.IsZero() {
				absentSince = time.Now()
			}
			if time.Since(absentSince) >= r.admissionAbsentWindow {
				r.settleWithRetry(cmd, nil, TaskUsage{}, "")
				return
			}
		} else {
			absentSince = time.Time{}
		}
		r.sleep(backoff)
		backoff = min(backoff*2, 2*time.Second)
	}
}

type hostedRunOutcome struct {
	Status       string
	Summary      *string
	ErrorMessage *string
	Tokens       int64
}

func truncateRunSummary(text string, maxRunes int) *string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	runes := []rune(trimmed)
	if len(runes) > maxRunes {
		trimmed = string(runes[:maxRunes])
	}
	return &trimmed
}

func totalRunTokens(u TaskUsage) int64 {
	if !u.Known {
		return 0
	}
	if u.TotalTokens != nil && *u.TotalTokens > 0 {
		return *u.TotalTokens
	}
	var total int64
	if u.InputTokens != nil {
		total += *u.InputTokens
	}
	if u.OutputTokens != nil {
		total += *u.OutputTokens
	}
	if u.ReasoningTokens != nil {
		total += *u.ReasoningTokens
	}
	return total
}

func (r *Runtime) resolveHostedRunIdentityTx(ctx context.Context, tx pgx.Tx, cmd *threads.KagentCommand) (agentID, threadID, kagentAgent *string, err error) {
	target := strings.TrimSpace(cmd.KagentTarget)
	if target == "" {
		var bound string
		qerr := tx.QueryRow(ctx,
			`SELECT COALESCE(kagent_agent, '') FROM chats WHERE id = $1::uuid AND org_id = $2::uuid`,
			cmd.ChatID, cmd.OrgID,
		).Scan(&bound)
		if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
			return nil, nil, nil, qerr
		}
		target = strings.TrimSpace(bound)
	}
	if target != "" {
		t := target
		kagentAgent = &t
	}

	var existingAgentID, existingThreadID string
	qerr := tx.QueryRow(ctx,
		`SELECT t.agent_id::text, t.id::text
		 FROM agent_threads t
		 JOIN agents a ON a.id = t.agent_id
		 WHERE t.chat_id = $1::uuid AND a.org_id = $2::uuid`,
		cmd.ChatID, cmd.OrgID,
	).Scan(&existingAgentID, &existingThreadID)
	if qerr == nil {
		tid := existingThreadID
		threadID = &tid
		if !cmd.Payload.ForceKagentTarget {
			aid := existingAgentID
			agentID = &aid
		}
		return agentID, threadID, kagentAgent, nil
	}
	if !errors.Is(qerr, pgx.ErrNoRows) {
		return nil, nil, nil, qerr
	}

	if !cmd.Payload.ForceKagentTarget && crypto.IsUUID(cmd.Payload.AgentID) {
		var resolved string
		qerr := tx.QueryRow(ctx,
			`SELECT id::text FROM agents WHERE id = $1::uuid AND org_id = $2::uuid`,
			cmd.Payload.AgentID, cmd.OrgID,
		).Scan(&resolved)
		if qerr == nil {
			aid := resolved
			agentID = &aid
		} else if !errors.Is(qerr, pgx.ErrNoRows) {
			return nil, nil, nil, qerr
		}
	}

	return agentID, threadID, kagentAgent, nil
}

func (r *Runtime) projectHostedRunTx(ctx context.Context, tx pgx.Tx, cmd *threads.KagentCommand, outcome *hostedRunOutcome) error {
	if !crypto.IsUUID(cmd.ID) || !crypto.IsUUID(cmd.OrgID) || !crypto.IsUUID(cmd.ChatID) {
		return nil
	}
	agentID, threadID, kagentAgent, err := r.resolveHostedRunIdentityTx(ctx, tx, cmd)
	if err != nil {
		return err
	}
	trigger := "message"
	if cmd.Payload.Unattended {
		trigger = "routine"
	}
	startedAt := cmd.CreatedAt
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	var userID *string
	if crypto.IsUUID(cmd.UserID) {
		uid := cmd.UserID
		userID = &uid
	}

	var rowsAffected int64
	if outcome == nil {
		tag, err := tx.Exec(ctx,
			`INSERT INTO agent_runs
			   (id, org_id, chat_id, kagent_agent, agent_id, user_id, thread_id, trigger, status, started_at)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6::uuid, $7::uuid, $8, 'running', $9)
			 ON CONFLICT (id) DO NOTHING`,
			cmd.ID, cmd.OrgID, cmd.ChatID, kagentAgent, agentID, userID, threadID, trigger, startedAt,
		)
		if err != nil {
			return err
		}
		rowsAffected = tag.RowsAffected()
	} else {
		tag, err := tx.Exec(ctx,
			`INSERT INTO agent_runs
			   (id, org_id, chat_id, kagent_agent, agent_id, user_id, thread_id, trigger, status, started_at, finished_at, summary, error_message, tokens)
			 VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5::uuid, $6::uuid, $7::uuid, $8, $9, $10, now(), $11, $12, $13)
			 ON CONFLICT (id) DO UPDATE SET
			   org_id = COALESCE(agent_runs.org_id, EXCLUDED.org_id),
			   chat_id = COALESCE(agent_runs.chat_id, EXCLUDED.chat_id),
			   kagent_agent = COALESCE(agent_runs.kagent_agent, EXCLUDED.kagent_agent),
			   status = EXCLUDED.status,
			   started_at = COALESCE(agent_runs.started_at, EXCLUDED.started_at),
			   finished_at = COALESCE(agent_runs.finished_at, EXCLUDED.finished_at),
			   summary = COALESCE(EXCLUDED.summary, agent_runs.summary),
			   error_message = COALESCE(EXCLUDED.error_message, agent_runs.error_message),
			   tokens = CASE WHEN EXCLUDED.tokens > 0 THEN EXCLUDED.tokens ELSE agent_runs.tokens END
			 WHERE agent_runs.status IN ('queued', 'running')`,
			cmd.ID, cmd.OrgID, cmd.ChatID, kagentAgent, agentID, userID, threadID, trigger,
			outcome.Status, startedAt, outcome.Summary, outcome.ErrorMessage, outcome.Tokens,
		)
		if err != nil {
			return err
		}
		rowsAffected = tag.RowsAffected()
	}

	if threadID != nil {
		if _, err := tx.Exec(ctx, `UPDATE agent_threads SET last_activity_at = now() WHERE id = $1::uuid`, *threadID); err != nil {
			return err
		}
	}
	if rowsAffected > 0 {
		// The agent_runs_notify trigger emits guild_agent_runs automatically on INSERT/UPDATE.
		// Emit guild_activity_list in the same transaction so activity views refresh live.
		actPayload, _ := json.Marshal(map[string]string{"org_id": cmd.OrgID})
		if err := db.Notify(ctx, tx, "guild_activity_list", string(actPayload)); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runtime) projectHostedRun(ctx context.Context, cmd *threads.KagentCommand, outcome *hostedRunOutcome) error {
	return db.WithTx(ctx, r.store.Pool(), func(tx pgx.Tx) error {
		return r.projectHostedRunTx(ctx, tx, cmd, outcome)
	})
}

func (r *Runtime) persistTerminalSettlement(
	ctx context.Context,
	cmd *threads.KagentCommand,
	resultEventID string,
	turn int,
	reasoningParts []string,
	finalText string,
	usage TaskUsage,
	usageIn threads.UsageEventInput,
	failed, interrupted bool,
	errMsg string,
	outcome hostedRunOutcome,
) error {
	recordUsage := r.usageRecorderTx
	if recordUsage == nil {
		recordUsage = threads.RecordUsageEventTx
	}

	stagedFiles, err := r.store.HostedFilesForCommand(ctx, cmd.ChatID, cmd.ID)
	if err != nil {
		return fmt.Errorf("load hosted files for command: %w", err)
	}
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

	if finalText != "" || len(outputChips) > 0 || !failed {
		blocks := make([]map[string]any, 0, 2)
		if len(reasoningParts) > 0 {
			blocks = append(blocks, map[string]any{
				"type": "reasoning",
				"text": strings.Join(reasoningParts, "\n"),
			})
		}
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
			"turn":   turn,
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
		evBytes, err := json.Marshal(ev)
		if err != nil {
			return fmt.Errorf("marshal assistant_message event: %w", err)
		}
		return db.WithTx(ctx, r.store.Pool(), func(tx pgx.Tx) error {
			if _, _, err := threads.AppendEventTx(ctx, tx, cmd.ChatID, resultEventID, "assistant_message", evBytes); err != nil {
				return err
			}
			if err := threads.PublishHostedFilesTx(ctx, tx, cmd.ChatID, cmd.ID, resultEventID, outputIDs); err != nil {
				return err
			}
			if err := r.projectHostedRunTx(ctx, tx, cmd, &outcome); err != nil {
				return err
			}
			if _, err := recordUsage(ctx, tx, usageIn); err != nil {
				return fmt.Errorf("record usage event: %w", err)
			}
			return nil
		})
	}

	errEv, err := json.Marshal(map[string]any{
		"type":    "turn_error",
		"message": errMsg,
	})
	if err != nil {
		return fmt.Errorf("marshal turn_error event: %w", err)
	}
	return db.WithTx(ctx, r.store.Pool(), func(tx pgx.Tx) error {
		if _, _, err := threads.AppendEventTx(ctx, tx, cmd.ChatID, resultEventID, "turn_error", errEv); err != nil {
			return err
		}
		if err := r.projectHostedRunTx(ctx, tx, cmd, &outcome); err != nil {
			return err
		}
		if _, err := recordUsage(ctx, tx, usageIn); err != nil {
			return fmt.Errorf("record usage event: %w", err)
		}
		return nil
	})
}

func (r *Runtime) persistUserMessage(ctx context.Context, cmd *threads.KagentCommand, userPayload map[string]any) error {
	appender := r.userMessageAppender
	if appender == nil {
		appender = r.store.AppendEvent
	}
	const maxPersistAttempts = 3
	retryBackoff := r.persistRetryBackoff
	if retryBackoff <= 0 {
		retryBackoff = 50 * time.Millisecond
	}
	var lastErr error
	for attempt := 0; attempt < maxPersistAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt > 0 {
			t := time.NewTimer(retryBackoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-r.ctx.Done():
				t.Stop()
				return r.ctx.Err()
			case <-t.C:
			}
			retryBackoff *= 2
		}
		if _, _, lastErr = appender(ctx, cmd.ChatID, cmd.ID, "user_message", userPayload); lastErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.logger.Warn("persist user_message attempt failed",
			"chat_id", cmd.ChatID, "command_id", cmd.ID, "attempt", attempt+1, "err", lastErr)
	}
	return lastErr
}

var errSettleInProgress = errors.New("settlement already in progress for command")

// settleWithRetry attempts terminal settlement and, if persistence or FinishCommand
// fails transiently, retains a retrying observer with bounded exponential backoff
// until settlement succeeds (or another observer settles the command) or r.ctx closes.
func (r *Runtime) settleWithRetry(cmd *threads.KagentCommand, task *A2ATask, usage TaskUsage, failureReason string) {
	if err := r.settleWithFailure(cmd, task, usage, failureReason); err == nil {
		return
	} else if r.ctx.Err() != nil {
		return
	} else if !errors.Is(err, errSettleInProgress) {
		r.logger.Warn("terminal settlement failed; retaining retry observer",
			"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", err)
	}
	if !r.claimFollowing(cmd.ID) {
		return
	}
	defer r.releaseFollowing(cmd.ID)
	r.settleWithRetryOwned(cmd, task, usage, failureReason)
}

func (r *Runtime) settleWithRetryOwned(cmd *threads.KagentCommand, task *A2ATask, usage TaskUsage, failureReason string) {
	backoff := r.settlementRetryBackoff
	if backoff <= 0 {
		backoff = 250 * time.Millisecond
	}
	maxBackoff := max(backoff, 2*time.Second)
	for r.ctx.Err() == nil {
		r.sleep(backoff)
		if r.ctx.Err() != nil {
			return
		}
		err := r.settleWithFailure(cmd, task, usage, failureReason)
		if err == nil {
			return
		}
		if r.ctx.Err() != nil {
			return
		}
		if !errors.Is(err, errSettleInProgress) {
			r.logger.Warn("terminal settlement retry failed; retrying",
				"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", err)
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func (r *Runtime) settleFailed(cmd *threads.KagentCommand, reason string) error {
	return r.settleWithFailure(cmd, nil, TaskUsage{}, reason)
}

// settle ensures single terminal settlement per Run, binds staged hosted files to
// the completing assistant_message event (even on file-less turns!), projects the
// terminal agent_runs row atomically, records PG usage_events once per execution,
// and drains the next queued command.
func (r *Runtime) settle(cmd *threads.KagentCommand, task *A2ATask, usage TaskUsage) error {
	return r.settleWithFailure(cmd, task, usage, "")
}

func (r *Runtime) settleWithFailure(cmd *threads.KagentCommand, task *A2ATask, usage TaskUsage, failureReason string) error {
	r.settlingMu.Lock()
	if _, active := r.settling[cmd.ID]; active {
		r.settlingMu.Unlock()
		return errSettleInProgress
	}
	r.settling[cmd.ID] = struct{}{}
	r.settlingMu.Unlock()
	defer func() {
		r.settlingMu.Lock()
		delete(r.settling, cmd.ID)
		r.settlingMu.Unlock()
	}()

	ctx := r.ctx

	terminalStatus := "completed"
	runStatus := "succeeded"
	failed := false
	interrupted := false
	var errMsg string
	if task == nil {
		terminalStatus = "failed"
		runStatus = "failed"
		failed = true
		errMsg = failureReason
		if errMsg == "" {
			errMsg = "upstream task did not settle"
		}
	} else {
		switch task.Status.State {
		case "TASK_STATE_CANCELED", "canceled":
			terminalStatus = "cancelled"
			runStatus = "cancelled"
			interrupted = true
		case "TASK_STATE_FAILED", "TASK_STATE_REJECTED", "failed", "rejected":
			terminalStatus = "failed"
			runStatus = "failed"
			failed = true
			if task.Status.Message != nil {
				errMsg = AnswerText(task.Status.Message.Parts)
			}
			if errMsg == "" {
				errMsg = "task failed"
			}
		}
	}

	// Collect assistant text and reasoning from Task artifacts (or terminal status message),
	// keeping pre-tool commentary/thinking as separate step events ordered before tools.
	thinkingAllowed := r.thinkingAllowed(ctx, cmd.KagentTarget)
	type pendingStep struct {
		artID    string
		thinking string
		text     string
	}
	var preToolSteps []pendingStep
	var answerParts []string
	var reasoningParts []string
	var toolParts []A2APart
	if task != nil {
		toolParts = taskActivity(task)
		lastToolArtIdx := -1
		for i, art := range task.Artifacts {
			if len(extractToolActivity(cmd.ID, art.Parts)) > 0 {
				lastToolArtIdx = i
			}
		}
		// When tools lived in task.History/status rather than task.Artifacts and
		// live streaming didn't already commit step artifacts (e.g., cold crash
		// recovery), treat all text-bearing artifacts before the final text
		// artifact as commentary steps.
		lastTextArtIdx := -1
		if lastToolArtIdx < 0 && len(extractToolActivity(cmd.ID, toolParts)) > 0 && len(r.committedArtifactsSnapshot(cmd.ID)) == 0 {
			textArtCount := 0
			for i, art := range task.Artifacts {
				if AnswerText(art.Parts) != "" {
					textArtCount++
					lastTextArtIdx = i
				}
			}
			if textArtCount <= 1 {
				lastTextArtIdx = -1
			}
		}
		for i, art := range task.Artifacts {
			artID := art.ArtifactID
			if artID == "" {
				artID = fmt.Sprintf("task-artifact-%d", i)
			}
			if r.isArtifactCommitted(cmd.ID, artID) {
				continue
			}
			t := AnswerText(art.Parts)
			var th string
			if thinkingAllowed {
				th = ThinkingText(art)
			}
			isPreTool := (lastToolArtIdx >= 0 && i <= lastToolArtIdx) ||
				(lastTextArtIdx >= 0 && i < lastTextArtIdx)
			if isPreTool {
				if th != "" || t != "" {
					preToolSteps = append(preToolSteps, pendingStep{artID: artID, thinking: th, text: t})
				}
				continue
			}
			if t != "" {
				answerParts = append(answerParts, t)
			}
			if th != "" {
				reasoningParts = append(reasoningParts, th)
			}
		}
		if len(answerParts) == 0 && len(preToolSteps) == 0 && len(r.committedArtifactsSnapshot(cmd.ID)) == 0 && task.Status.Message != nil {
			if t := AnswerText(task.Status.Message.Parts); t != "" {
				answerParts = append(answerParts, t)
			}
		}
	}

	resultEventID := threads.KagentEventID("result:" + cmd.ID)

	// Persist terminal transcript, hosted output files, agent_runs projection, and usage event
	// BEFORE marking turn_commands terminal so observers seeing status != 'running' always see
	// the complete transcript, bound files, run outcome, and usage event.
	cur, err := r.store.GetTurnCommand(ctx, cmd.ID, cmd.ChatID)
	if err != nil {
		return err
	}
	if cur == nil || cur.Status != "running" {
		r.clearLiveBuffers(cmd.ChatID)
		r.clearCommandState(cmd.ID)
		return nil
	}

	turn := r.commandTurn(ctx, cmd)

	finalText := strings.Join(answerParts, "")
	summaryText := finalText
	if summaryText == "" {
		for i := len(preToolSteps) - 1; i >= 0; i-- {
			if strings.TrimSpace(preToolSteps[i].text) != "" {
				summaryText = preToolSteps[i].text
				break
			}
		}
	}
	if summaryText == "" {
		summaryText = r.lastCommittedStepText(cmd.ID)
	}
	outcome := hostedRunOutcome{
		Status: runStatus,
		Tokens: totalRunTokens(usage),
	}
	if runStatus == "succeeded" {
		outcome.Summary = truncateRunSummary(summaryText, 500)
	} else if runStatus == "failed" && errMsg != "" {
		msgCopy := errMsg
		outcome.ErrorMessage = &msgCopy
	}

	execKey := "kagent-cmd:" + cmd.ID
	if task != nil && task.ID != "" {
		execKey = "kagent:" + task.ID
	}
	chatID := cmd.ChatID
	userID := cmd.UserID
	var runIDPtr *string
	if crypto.IsUUID(cmd.ID) {
		rid := cmd.ID
		runIDPtr = &rid
	}
	usageIn := threads.UsageEventInput{
		OrgID:           cmd.OrgID,
		UserID:          &userID,
		ChatID:          &chatID,
		RunID:           runIDPtr,
		ExecutionKey:    execKey,
		Model:           usage.Model,
		InputTokens:     usage.InputTokens,
		OutputTokens:    usage.OutputTokens,
		ReasoningTokens: usage.ReasoningTokens,
		CachedTokens:    usage.CachedTokens,
		TokenKnown:      usage.Known,
	}

	const maxPersistAttempts = 3
	retryBackoff := r.persistRetryBackoff
	if retryBackoff <= 0 {
		retryBackoff = 50 * time.Millisecond
	}
	var persistErr error
	for attempt := 0; attempt < maxPersistAttempts; attempt++ {
		if attempt > 0 {
			r.sleep(retryBackoff)
			if ctx.Err() != nil {
				persistErr = ctx.Err()
				break
			}
			retryBackoff *= 2
		}
		var stepErr error
		for _, st := range preToolSteps {
			if err := r.persistStepArtifact(ctx, cmd, st.artID, st.thinking, st.text); err != nil {
				stepErr = err
				break
			}
		}
		if stepErr != nil {
			persistErr = fmt.Errorf("persist pre-tool commentary step: %w", stepErr)
			r.logger.Warn("persist terminal settlement step commentary failed",
				"chat_id", cmd.ChatID, "command_id", cmd.ID, "attempt", attempt+1, "err", stepErr)
			continue
		}
		if len(toolParts) > 0 {
			if toolErr := r.projectToolActivity(ctx, cmd, toolParts); toolErr != nil {
				persistErr = fmt.Errorf("project tool activity: %w", toolErr)
				r.logger.Warn("persist terminal settlement tool activity failed",
					"chat_id", cmd.ChatID, "command_id", cmd.ID, "attempt", attempt+1, "err", toolErr)
				continue
			}
		}
		persistErr = r.persistTerminalSettlement(
			ctx, cmd, resultEventID, turn, reasoningParts, finalText, usage, usageIn, failed, interrupted, errMsg, outcome,
		)
		if persistErr == nil {
			break
		}
		r.logger.Warn("persist terminal settlement attempt failed",
			"chat_id", cmd.ChatID, "command_id", cmd.ID, "attempt", attempt+1, "err", persistErr)
	}
	if persistErr != nil {
		// Keep turn_commands running and live buffers intact so recovery can safely repair it.
		r.logger.Error("persist terminal settlement failed; leaving command running for recovery",
			"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", persistErr)
		return persistErr
	}

	transitioned, err := r.finishCommand(ctx, cmd.ChatID, cmd.OrgID, cmd.UserID, cmd.ID, cmd.InvocationID, terminalStatus)
	if err != nil {
		r.logger.Warn("finish turn command failed", "command_id", cmd.ID, "err", err)
		return err
	}
	if !transitioned {
		return nil
	}

	r.recordTurnSpan(ctx, cmd, task, summaryText, errMsg, runStatus, failed)

	r.clearLiveBuffers(cmd.ChatID)
	r.clearCommandState(cmd.ID)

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
	return nil
}

// RecordApproval prepares any delegated approval metadata (no-op when unused).
func (r *Runtime) RecordApproval(_ context.Context, _, _ string, _ bool) error { return nil }

// ResolveApproval resumes a paused HITL Task once all pending calls have decisions recorded.
func (r *Runtime) ResolveApproval(ctx context.Context, chatID, callID string) error {
	active, err := r.store.ActiveKagentCommands(ctx, chatID)
	if err != nil {
		r.logger.Warn("resolve approval active command lookup failed", "chat_id", chatID, "call_id", callID, "err", err)
		return err
	}
	if len(active) == 0 {
		return nil
	}
	cmd := active[0]
	if cmd.KagentTaskID == nil || *cmd.KagentTaskID == "" {
		return nil
	}
	bearer := r.bearerFor(ctx, cmd.OrgID, cmd.UserID)
	task, err := r.client.GetTask(ctx, cmd.KagentTarget, *cmd.KagentTaskID, bearer, r.traceparentFor(cmd.ID))
	if err != nil || task == nil {
		r.logger.Warn("resolve approval GetTask failed; scheduling background recovery",
			"chat_id", chatID, "command_id", cmd.ID, "call_id", callID, "err", err)
		r.spawnFollowTask(&cmd, true, TaskUsage{})
		return nil
	}
	if IsTerminalState(task.Status.State) {
		r.spawnFollowTask(&cmd, true, ParseTaskUsage(task.Metadata))
		return nil
	}
	if !IsInputRequiredState(task.Status.State) {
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
		if err != nil {
			r.logger.Warn("resolve approval decision lookup failed; scheduling background recovery",
				"chat_id", chatID, "command_id", cmd.ID, "call_id", fullID, "err", err)
			r.spawnFollowTask(&cmd, true, TaskUsage{})
			return nil
		}
		if dec == nil {
			return nil // wait until all calls have decisions
		}
		item := map[string]any{"id": c.ID, "approved": dec.Approved}
		if !dec.Approved && dec.Reason != nil && *dec.Reason != "" {
			item["rejection_reason"] = *dec.Reason
		}
		approvals = append(approvals, item)
	}
	msg := A2AMessage{
		MessageID:  threads.KagentEventID("approval-response:" + task.ID + ":" + calls[0].ID),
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
	r.resumePending(&cmd, msg)
	return nil
}

func buildQuestionResponseMessage(task *A2ATask, q *HITLAskUser, requestID string, answers [][]string) A2AMessage {
	wireAnswers := make([]map[string]any, len(answers))
	for i, a := range answers {
		if len(a) == 0 {
			a = []string{"(Skipped by the user)"}
		}
		wireAnswers[i] = map[string]any{"answer": a}
	}
	return A2AMessage{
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
	task, err := r.client.GetTask(ctx, cmd.KagentTarget, *cmd.KagentTaskID, bearer, r.traceparentFor(cmd.ID))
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
	row, _, err := r.store.AppendEvent(ctx, chatID, threads.KagentEventID("question-answer:"+requestID), "question_answer", evPayload)
	if err != nil {
		return err
	}
	var persistedAnswers [][]string
	if row != nil {
		var parsed struct {
			Answers [][]string `json:"answers"`
		}
		if err := json.Unmarshal(row.Event, &parsed); err != nil {
			return fmt.Errorf("decode persisted question answer: %w", err)
		}
		persistedAnswers = parsed.Answers
	} else {
		persistedAnswers, err = r.store.QuestionAnswer(ctx, chatID, requestID)
		if err != nil {
			return fmt.Errorf("load persisted question answer: %w", err)
		}
	}
	if len(persistedAnswers) == 0 || len(persistedAnswers) != len(q.Questions) {
		return fmt.Errorf("persisted question answer is empty or invalid for request %s", requestID)
	}
	msg := buildQuestionResponseMessage(task, q, requestID, persistedAnswers)
	r.resumePending(&cmd, msg)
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
	// If a previously confirmed compaction for this Thread is still awaiting durable
	// persistence, finish persisting it instead of resending the compaction command.
	r.compactMu.RLock()
	existingPending := r.pendingCompactions[chatID]
	r.compactMu.RUnlock()
	if existingPending != nil && existingPending.orgID == orgID {
		return r.completePendingCompaction(ctx, existingPending)
	}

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

	err = r.client.SendStreamingMessage(ctx, *sess.Agent, msg, bearer, r.traceparentFor(msg.MessageID), func(update A2AUpdate) error {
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
		pending := &pendingCompaction{
			orgID:            orgID,
			chatID:           chatID,
			taskID:           taskID,
			evID:             evID,
			event:            ev,
			updatedOccupancy: updatedOccupancy,
			res:              res,
		}
		r.compactMu.Lock()
		r.pendingCompactions[chatID] = pending
		r.compactMu.Unlock()
		return r.completePendingCompaction(ctx, pending)
	}

	res.OK = false
	res.Compacted = false
	if outcome != nil && outcome.Reason != "" {
		res.Reason = outcome.Reason
	} else {
		res.Reason = "harness did not confirm compaction"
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

func (r *Runtime) persistConfirmedCompaction(ctx context.Context, p *pendingCompaction) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.compactionPersister != nil {
		if err := r.compactionPersister(ctx, p.chatID, p.evID, p.event, p.updatedOccupancy); err != nil {
			return err
		}
		p.eventPersisted = true
		p.occupancyCleared = true
		p.occupancyUpdated = true
		p.notified = true
		return nil
	}
	if !p.eventPersisted {
		if _, _, err := r.store.AppendEvent(ctx, p.chatID, p.evID, "compaction", p.event); err != nil {
			return fmt.Errorf("persist compaction event: %w", err)
		}
		p.eventPersisted = true
	}
	if !p.occupancyCleared {
		if err := r.store.ClearContextOccupancy(ctx, p.chatID); err != nil {
			return fmt.Errorf("clear context occupancy: %w", err)
		}
		p.occupancyCleared = true
	}
	if p.updatedOccupancy != nil && !p.occupancyUpdated {
		if _, err := r.store.UpdateContextOccupancy(
			ctx,
			p.chatID,
			p.updatedOccupancy.SessionID,
			p.updatedOccupancy.OccupiedTokens,
			p.updatedOccupancy.ContextLimit,
			p.updatedOccupancy.Model,
		); err != nil {
			return fmt.Errorf("update context occupancy: %w", err)
		}
		p.occupancyUpdated = true
	}
	if !p.notified {
		if err := db.Notify(ctx, r.store.Pool(), "guild_compaction", p.chatID); err != nil {
			return fmt.Errorf("notify guild_compaction: %w", err)
		}
		p.notified = true
	}
	return nil
}

func (r *Runtime) finalizeConfirmedCompaction(ctx context.Context, p *pendingCompaction) *threads.CompactionResult {
	resCopy := *p.res
	if wm, err := r.store.Watermark(ctx); err == nil {
		resCopy.Seq = wm
	}
	r.compactMu.Lock()
	if r.pendingCompactions[p.chatID] == p {
		delete(r.pendingCompactions, p.chatID)
	}
	if p.taskID != "" {
		r.compactionCache[p.chatID+":"+p.taskID] = &resCopy
	}
	r.compactMu.Unlock()
	return &resCopy
}

func (r *Runtime) completePendingCompaction(ctx context.Context, p *pendingCompaction) (*threads.CompactionResult, error) {
	const maxPersistAttempts = 3
	backoff := r.persistRetryBackoff
	if backoff <= 0 {
		backoff = 50 * time.Millisecond
	}
	var lastErr error
	for attempt := 0; attempt < maxPersistAttempts; attempt++ {
		if attempt > 0 {
			if !sleepContext(ctx, backoff) {
				lastErr = ctx.Err()
				break
			}
			backoff *= 2
		}
		lastErr = r.persistConfirmedCompaction(ctx, p)
		if lastErr == nil {
			return r.finalizeConfirmedCompaction(ctx, p), nil
		}
		r.logger.Warn("persist confirmed compaction attempt failed",
			"chat_id", p.chatID, "task_id", p.taskID, "attempt", attempt+1, "err", lastErr)
		if isNonRetryablePGError(lastErr) {
			break
		}
	}
	if !isNonRetryablePGError(lastErr) {
		r.ensureCompactionRetry(p)
	} else {
		r.compactMu.Lock()
		if r.pendingCompactions[p.chatID] == p {
			delete(r.pendingCompactions, p.chatID)
		}
		r.compactMu.Unlock()
	}
	return nil, threads.ErrInternal("compaction confirmed by harness, but failed to persist result: " + lastErr.Error())
}

func (r *Runtime) ensureCompactionRetry(p *pendingCompaction) {
	p.mu.Lock()
	if p.retrying {
		p.mu.Unlock()
		return
	}
	p.retrying = true
	p.mu.Unlock()

	r.spawn(func() {
		defer func() {
			p.mu.Lock()
			p.retrying = false
			p.mu.Unlock()
		}()
		backoff := r.retryBackoffBase()
		for {
			if r.ctx.Err() != nil {
				return
			}
			r.compactMu.RLock()
			stillPending := r.pendingCompactions[p.chatID] == p
			r.compactMu.RUnlock()
			if !stillPending {
				return
			}
			r.sleep(backoff)
			if r.ctx.Err() != nil {
				return
			}
			err := r.persistConfirmedCompaction(r.ctx, p)
			if err == nil {
				r.finalizeConfirmedCompaction(r.ctx, p)
				return
			}
			r.logger.Warn("background confirmed compaction persistence retry failed",
				"chat_id", p.chatID, "task_id", p.taskID, "err", err)
			if isNonRetryablePGError(err) {
				r.compactMu.Lock()
				if r.pendingCompactions[p.chatID] == p {
					delete(r.pendingCompactions, p.chatID)
				}
				r.compactMu.Unlock()
				return
			}
			backoff = min(backoff*2, 2*time.Second)
		}
	})
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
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

func (r *Runtime) traceparentFor(runID string) string {
	if runID == "" {
		return ""
	}
	if r.emitter != nil && r.emitter.Enabled() {
		return r.emitter.RunTraceparent(runID, runID)
	}
	h := crypto.SHA256HexString(runID)
	return fmt.Sprintf("00-%s-%s-01", h[:32], h[:16])
}

func (r *Runtime) recordTurnSpan(
	ctx context.Context,
	cmd *threads.KagentCommand,
	task *A2ATask,
	finalText, errMsg, runStatus string,
	failed bool,
) {
	if r.emitter == nil || !r.emitter.Enabled() {
		return
	}
	now := time.Now().UTC()
	startedAt := cmd.CreatedAt
	if startedAt.IsZero() {
		startedAt = now
	}
	trigger := "message"
	if cmd.Payload.Unattended {
		trigger = "routine"
	}
	var taskID, kagentSessionID string
	if task != nil {
		taskID = task.ID
		kagentSessionID = task.ContextID
	}
	if taskID == "" && cmd.KagentTaskID != nil {
		taskID = *cmd.KagentTaskID
	}
	output := finalText
	if output == "" && failed && errMsg != "" {
		output = errMsg
	}

	in := telemetry.SpanInput{
		TraceID:         cmd.ID,
		SpanID:          cmd.ID,
		Name:            "invoke_agent",
		OrgID:           cmd.OrgID,
		UserID:          cmd.UserID,
		AgentName:       cmd.KagentTarget,
		SessionID:       cmd.ChatID,
		ThreadID:        cmd.ChatID,
		KagentTaskID:    taskID,
		KagentSessionID: kagentSessionID,
		Trigger:         trigger,
		Status:          runStatus,
		Failed:          failed,
		Input:           cmd.MemberText,
		Output:          output,
		StartedAt:       startedAt,
		FinishedAt:      now,
	}

	pool := r.store.Pool()
	if crypto.IsUUID(cmd.ID) {
		var agentID, agentName, threadID, routineID, parentRunID, dbSessID, userEmail string
		var dbStartedAt, dbFinishedAt *time.Time
		if err := pool.QueryRow(ctx,
			`SELECT COALESCE(ar.agent_id::text, ''),
			        COALESCE(
			          NULLIF(a.name, ''),
			          NULLIF(split_part(COALESCE(ar.kagent_agent, c.kagent_agent, ''), '/', 2), ''),
			          COALESCE(ar.kagent_agent, c.kagent_agent, '')
			        ),
			        COALESCE(ar.thread_id::text, ''),
			        COALESCE(ar.routine_id::text, ''),
			        COALESCE(ar.parent_run_id::text, ''),
			        COALESCE(c.kagent_session_id, ''),
			        COALESCE(u.email, ''),
			        ar.started_at,
			        ar.finished_at
			 FROM agent_runs ar
			 LEFT JOIN agents a ON a.id = ar.agent_id
			 LEFT JOIN agent_threads at ON at.id = ar.thread_id
			 LEFT JOIN chats c ON c.id = COALESCE(ar.chat_id, at.chat_id)
			 LEFT JOIN users u ON u.id = ar.user_id
			 WHERE ar.id = $1::uuid`,
			cmd.ID,
		).Scan(
			&agentID, &agentName, &threadID, &routineID, &parentRunID,
			&dbSessID, &userEmail, &dbStartedAt, &dbFinishedAt,
		); err == nil {
			if agentID != "" {
				in.AgentID = agentID
			}
			if agentName != "" {
				in.AgentName = agentName
			}
			if threadID != "" {
				in.ThreadID = threadID
			}
			if routineID != "" {
				in.RoutineID = routineID
			}
			if parentRunID != "" {
				in.ParentSpanID = parentRunID
			}
			if in.KagentSessionID == "" && dbSessID != "" {
				in.KagentSessionID = dbSessID
			}
			if userEmail != "" {
				in.UserEmail = userEmail
			}
			if dbStartedAt != nil && !dbStartedAt.IsZero() {
				in.StartedAt = dbStartedAt.UTC()
			}
			if dbFinishedAt != nil && !dbFinishedAt.IsZero() {
				in.FinishedAt = dbFinishedAt.UTC()
			}
		}
	}
	if in.UserEmail == "" && crypto.IsUUID(cmd.UserID) {
		var email string
		if err := pool.QueryRow(ctx, `SELECT email FROM users WHERE id = $1::uuid`, cmd.UserID).Scan(&email); err == nil {
			in.UserEmail = email
		}
	}
	if taskID != "" && crypto.IsUUID(cmd.ChatID) {
		var okCount, denyCount int
		if err := pool.QueryRow(ctx,
			`SELECT
			   COUNT(*) FILTER (WHERE payload->>'approved' = 'true' AND COALESCE(payload->>'expired', 'false') = 'false'),
			   COUNT(*) FILTER (WHERE payload->>'approved' = 'false' OR COALESCE(payload->>'expired', 'false') = 'true')
			 FROM thread_events
			 WHERE chat_id = $1::uuid
			   AND type = 'approval_decision'
			   AND starts_with(payload->>'call_id', 'kagent:' || $2::text || ':')`,
			cmd.ChatID, taskID,
		).Scan(&okCount, &denyCount); err == nil {
			in.ApprovalsOK = okCount
			in.ApprovalsDenied = denyCount
		}
	}

	r.emitter.RecordSpan(in)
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
