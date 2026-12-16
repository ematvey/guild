package runtime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	ateapipb "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"guild.dev/server/pkg/auth"
	"guild.dev/server/pkg/config"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/db"
	"guild.dev/server/pkg/gateway"
	"guild.dev/server/pkg/harnesspb"
	"guild.dev/server/pkg/machines"
	"guild.dev/server/pkg/s3"
	"guild.dev/server/pkg/substrate"
	"guild.dev/server/pkg/telemetry"
	"guild.dev/server/pkg/threads"
)

const (
	defaultCancelGracePeriod      = 5 * time.Second
	defaultStreamReconnectMax     = 5
	defaultStreamReconnectBackoff = 100 * time.Millisecond
	maxStreamReconnectBackoff     = 2 * time.Second
	defaultRunStreamRetention     = 10 * time.Minute
	defaultMaxCompletedStreams    = 256
	inlineAttachmentMaxBytes      = 256 * 1024
	inlineTextExcerptMaxRunes     = 32_000
)

// RuntimeConfig configures Direct-Substrate execution, gateway/control endpoints, and retry bounds.
type RuntimeConfig struct {
	Atespace                   string
	DefaultModelRoute          string // fallback org/deployment model route when profile.ModelRoute is blank
	GatewayBaseURL             string // e.g. "http://guild-gateway.guild.svc/v1"
	GatewayMCPURL              string // e.g. "http://guild-gateway.guild.svc/mcp"
	GatewayHost                string // derived from GatewayBaseURL if empty
	GatewayPort                int32  // derived from GatewayBaseURL if 0
	ServerHost                 string // derived from SelfBaseURL if empty
	ServerPort                 int32  // derived from SelfBaseURL if 0
	SelfBaseURL                string
	HostedFilesBaseURL         string
	GuildToolsMCPURL           string
	MachineToolsMCPURL         string
	MachineWriteToolsMCPURL    string
	PersonalMCPURL             string
	GatewayInternalURL         string
	GatewayInternalKey         string
	TitleModel                 *config.TitleModelConfig
	ApprovalJudgeModel         *config.TitleModelConfig
	CancelGracePeriod          time.Duration
	StreamReconnectMaxAttempts int
	StreamReconnectBaseBackoff time.Duration
	RunStreamRetention         time.Duration
	MaxCompletedStreams        int
	PendingMemoryRetryInterval time.Duration
	HTTPClient                 *http.Client
}

func (c RuntimeConfig) normalized() RuntimeConfig {
	out := c
	if strings.TrimSpace(out.Atespace) == "" {
		out.Atespace = substrate.DefaultAtespace
	}
	if strings.TrimSpace(out.GatewayBaseURL) == "" {
		out.GatewayBaseURL = "http://guild-gateway.guild.svc/v1"
	}
	if strings.TrimSpace(out.GatewayMCPURL) == "" {
		base := strings.TrimRight(out.GatewayBaseURL, "/")
		base = strings.TrimSuffix(base, "/v1")
		out.GatewayMCPURL = base + "/mcp"
	}
	if strings.TrimSpace(out.GatewayHost) == "" {
		host, port := parseHostPort(out.GatewayBaseURL, "guild-gateway.guild.svc", 80)
		out.GatewayHost = host
		if out.GatewayPort == 0 {
			out.GatewayPort = port
		}
	}
	if out.GatewayPort == 0 {
		out.GatewayPort = 80
	}
	if strings.TrimSpace(out.ServerHost) == "" && strings.TrimSpace(out.SelfBaseURL) != "" {
		host, port := parseHostPort(out.SelfBaseURL, "", 8080)
		out.ServerHost = host
		if out.ServerPort == 0 {
			out.ServerPort = port
		}
	}
	if strings.TrimSpace(out.HostedFilesBaseURL) == "" && strings.TrimSpace(out.SelfBaseURL) != "" {
		out.HostedFilesBaseURL = strings.TrimRight(out.SelfBaseURL, "/") + threads.HostedFilesPath
	}
	if out.CancelGracePeriod <= 0 {
		out.CancelGracePeriod = defaultCancelGracePeriod
	}
	if out.StreamReconnectMaxAttempts <= 0 {
		out.StreamReconnectMaxAttempts = defaultStreamReconnectMax
	}
	if out.StreamReconnectBaseBackoff <= 0 {
		out.StreamReconnectBaseBackoff = defaultStreamReconnectBackoff
	}
	if out.RunStreamRetention <= 0 {
		out.RunStreamRetention = defaultRunStreamRetention
	}
	if out.MaxCompletedStreams <= 0 {
		out.MaxCompletedStreams = defaultMaxCompletedStreams
	}
	if out.PendingMemoryRetryInterval <= 0 {
		out.PendingMemoryRetryInterval = 30 * time.Second
	}
	return out
}

func parseHostPort(rawURL, defaultHost string, defaultPort int32) (string, int32) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return defaultHost, defaultPort
	}
	port := defaultPort
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n <= 65535 {
			port = int32(n)
		}
	} else if u.Scheme == "https" {
		port = 443
	} else if u.Scheme == "http" {
		port = 80
	}
	return u.Hostname(), port
}

// Runtime orchestrates Direct-Substrate Turn execution, Stateless Profiles & Harnesses,
// Swappable MCP Lifecycle Hooks, Native Thread-scoped Subagents, and Headless Runs.
type Runtime struct {
	cfg           RuntimeConfig
	store         *Store
	threadsStore  *threads.Store
	objects       s3.Store
	subMgr        substrate.Manager
	hookRunner    *HookRunner
	orgStore      OrgSettingsReader
	assembler     InstructionAssembler
	streamSink    StreamSink
	subagentSink  SubagentSink
	onTurnEnded   TurnEndedHook
	execPolicy    *machines.ExecPolicy
	approvalJudge ApprovalJudgeFunc
	appClassifier AppApprovalClassifier
	modelLookup   ModelRouteLookup
	principalFn   PrincipalResolver
	emitter       *telemetry.Emitter
	logger        *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	liveMu      sync.RWMutex
	liveBuffers map[string]threads.LiveBuffers

	drainingMu   sync.Mutex
	draining     map[string]bool
	drainPending map[string]bool

	activeMu        sync.RWMutex
	activeByChat    map[string]*activeTurn
	activeByRunID   map[string]*activeTurn
	activeSubagents map[string]*activeTurn // keyed by subagent_run_id

	// Pending interactive approvals recorded before/during ResolveApproval.
	recordedApprovalsMu sync.Mutex
	recordedApprovals   map[string]recordedApprovalDecision // key: chatID + ":" + callID

	compactMu        sync.RWMutex
	compactingByChat map[string]bool
	compactionCache  map[string]*threads.CompactionResult
	onThreadStateMu  sync.RWMutex
	onThreadState    func(ctx context.Context, chatID string)

	runStreamsMu sync.Mutex
	runStreams   map[string]*runStreamHub

	idleUnit   time.Duration
	idleMu     sync.Mutex
	idleTimers map[string]*time.Timer

	endedSessionsMu sync.Mutex
	endedSessions   map[string]struct{}

	pendingMemMu       sync.Mutex
	pendingMemInFlight map[string]bool
	pendingMemWake     chan struct{}

	atespaceEnsured atomic.Bool
	shuttingDown    atomic.Bool
}

func (r *Runtime) ensureAtespace(ctx context.Context) error {
	if r.atespaceEnsured.Load() {
		return nil
	}
	if err := r.subMgr.EnsureAtespace(ctx, r.cfg.Atespace); err != nil {
		return fmt.Errorf("ensure atespace %q: %w", r.cfg.Atespace, err)
	}
	r.atespaceEnsured.Store(true)
	return nil
}

var _ threads.TurnRuntime = (*Runtime)(nil)

type recordedApprovalDecision struct {
	Approved         bool
	Reason           string
	ModifiedArgsJSON string
}

// RuntimeOption configures optional collaborators on Runtime.
type RuntimeOption func(*Runtime)

func WithStreamSink(s StreamSink) RuntimeOption         { return func(r *Runtime) { r.streamSink = s } }
func WithSubagentSink(s SubagentSink) RuntimeOption     { return func(r *Runtime) { r.subagentSink = s } }
func WithHookRunner(h *HookRunner) RuntimeOption        { return func(r *Runtime) { r.hookRunner = h } }
func WithOrgSettings(o OrgSettingsReader) RuntimeOption { return func(r *Runtime) { r.orgStore = o } }
func WithInstructionAssembler(a InstructionAssembler) RuntimeOption {
	return func(r *Runtime) { r.assembler = a }
}
func WithTurnEndedHook(h TurnEndedHook) RuntimeOption { return func(r *Runtime) { r.onTurnEnded = h } }
func WithAppApprovalClassifier(fn AppApprovalClassifier) RuntimeOption {
	return func(r *Runtime) { r.appClassifier = fn }
}
func WithModelRouteLookup(fn ModelRouteLookup) RuntimeOption {
	return func(r *Runtime) { r.modelLookup = fn }
}
func WithPrincipalResolver(fn PrincipalResolver) RuntimeOption {
	return func(r *Runtime) { r.principalFn = fn }
}
func WithTelemetryEmitter(e *telemetry.Emitter) RuntimeOption {
	return func(r *Runtime) { r.emitter = e }
}
func WithLogger(l *slog.Logger) RuntimeOption { return func(r *Runtime) { r.logger = l } }
func WithIdleTimeoutUnit(d time.Duration) RuntimeOption {
	return func(r *Runtime) {
		if d > 0 {
			r.idleUnit = d
		}
	}
}
func WithThreadStateNotifier(fn func(ctx context.Context, chatID string)) RuntimeOption {
	return func(r *Runtime) {
		r.onThreadState = fn
	}
}

// NewRuntime creates a Direct-Substrate Guild v0.9 TurnRuntime.
func NewRuntime(
	cfg RuntimeConfig,
	store *Store,
	threadsStore *threads.Store,
	objects s3.Store,
	subMgr substrate.Manager,
	opts ...RuntimeOption,
) *Runtime {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runtime{
		cfg:                cfg.normalized(),
		store:              store,
		threadsStore:       threadsStore,
		objects:            objects,
		subMgr:             subMgr,
		logger:             slog.Default(),
		ctx:                ctx,
		cancel:             cancel,
		liveBuffers:        make(map[string]threads.LiveBuffers),
		draining:           make(map[string]bool),
		drainPending:       make(map[string]bool),
		activeByChat:       make(map[string]*activeTurn),
		activeByRunID:      make(map[string]*activeTurn),
		activeSubagents:    make(map[string]*activeTurn),
		recordedApprovals:  make(map[string]recordedApprovalDecision),
		compactingByChat:   make(map[string]bool),
		compactionCache:    make(map[string]*threads.CompactionResult),
		runStreams:         make(map[string]*runStreamHub),
		idleUnit:           time.Second,
		idleTimers:         make(map[string]*time.Timer),
		endedSessions:      make(map[string]struct{}),
		pendingMemInFlight: make(map[string]bool),
		pendingMemWake:     make(chan struct{}, 1),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	if r.subagentSink == nil && r.streamSink != nil {
		if ss, ok := r.streamSink.(SubagentSink); ok {
			r.subagentSink = ss
		}
	}
	if r.hookRunner == nil {
		r.hookRunner = NewHookRunner(nil, r.logger)
	}
	if r.store != nil {
		r.startPendingMemoryWorker()
	}
	return r
}

// EndSession flushes configured on_session_end lifecycle hooks when a thread is
// archived or deleted, guarding against double-dispatch for the same session/actor,
// and tears down the persistent Substrate Actor when the thread is deleted.
func (r *Runtime) EndSession(ctx context.Context, orgID, userID, chatID, reason string) {
	if r == nil || r.store == nil || !crypto.IsUUID(chatID) {
		return
	}
	r.cancelIdleTimer(chatID)

	binding, err := r.store.GetChatBinding(ctx, chatID)
	if err != nil || binding == nil {
		return
	}
	if orgID != "" && binding.OrgID != orgID {
		return
	}
	actorUID := ""
	if binding.ActiveActorUID != nil {
		actorUID = strings.TrimSpace(*binding.ActiveActorUID)
	}
	actorName := ""
	if binding.ActiveActorName != nil {
		actorName = strings.TrimSpace(*binding.ActiveActorName)
	}
	profile, _ := r.resolveProfileForChat(ctx, binding)
	effectiveUserID := userID
	if effectiveUserID == "" {
		effectiveUserID = binding.UserID
	}
	principal := r.resolvePrincipalForSubmit(ctx, binding.OrgID, effectiveUserID)
	r.dispatchSessionEnd(ctx, binding, profile, principal, actorUID, reason)

	if reason == "thread_deleted" && actorName != "" {
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if actorUID != "" {
			_ = r.store.RevokeActorBinding(bgCtx, actorUID)
		}
		if r.subMgr != nil {
			_ = r.subMgr.DeleteActor(bgCtx, r.cfg.Atespace, actorName)
		}
		_ = r.store.ClearChatActor(bgCtx, chatID)
	}
}

func (r *Runtime) dispatchSessionEnd(
	ctx context.Context,
	binding *ChatBinding,
	profile *ProfileRow,
	principal PrincipalInfo,
	actorUID string,
	reason string,
) {
	if r == nil || r.hookRunner == nil || binding == nil {
		return
	}
	hooksCfg := r.effectiveHooksConfig(ctx, binding.OrgID, profile)
	if hooksCfg == nil || len(hooksCfg.HooksForEvent(HookEventSessionEnd)) == 0 {
		return
	}
	sessionKey := binding.ChatID + ":" + strings.TrimSpace(actorUID)
	r.endedSessionsMu.Lock()
	if _, already := r.endedSessions[sessionKey]; already {
		r.endedSessionsMu.Unlock()
		return
	}
	r.endedSessions[sessionKey] = struct{}{}
	r.endedSessionsMu.Unlock()

	profileSlug := ""
	if profile != nil {
		profileSlug = profile.Slug
	}
	r.hookRunner.RunRetainHooks(ctx, hooksCfg, HookEventSessionEnd, HookInput{
		OrgID:       binding.OrgID,
		ThreadID:    binding.ChatID,
		ProfileSlug: profileSlug,
		Principal:   principal,
		Status:      reason,
		Metadata: map[string]string{
			"reason":    reason,
			"actor_uid": actorUID,
		},
	})
}

// Store returns the runtime Store.
func (r *Runtime) Store() *Store { return r.store }

// SetThreadStateNotifier registers a callback invoked when in-memory thread
// state (such as active manual compaction) transitions so connected clients
// receive an immediate thread_state update.
func (r *Runtime) SetThreadStateNotifier(fn func(ctx context.Context, chatID string)) {
	r.onThreadStateMu.Lock()
	r.onThreadState = fn
	r.onThreadStateMu.Unlock()
}

func (r *Runtime) notifyThreadState(ctx context.Context, chatID string) {
	r.onThreadStateMu.RLock()
	fn := r.onThreadState
	r.onThreadStateMu.RUnlock()
	if fn != nil && chatID != "" {
		fn(ctx, chatID)
	}
}

// IsCompacting reports whether manual session compaction is currently running for chatID.
func (r *Runtime) IsCompacting(chatID string) bool {
	r.compactMu.RLock()
	defer r.compactMu.RUnlock()
	return r.compactingByChat[chatID]
}

// Close cancels background goroutines, stops idle timers, and waits for active turns and async retain hooks to settle.
func (r *Runtime) Close() error {
	r.cancelAllIdleTimers()
	r.cancel()
	r.wg.Wait()
	if r.hookRunner != nil {
		r.hookRunner.Wait()
	}
	return nil
}

// Shutdown stops local runtime work without settling active Turns. Running
// turn_commands stay recoverable by Recover on the next server.
func (r *Runtime) Shutdown() error {
	r.shuttingDown.Store(true)
	r.cancelAllIdleTimers()
	r.cancel()
	r.wg.Wait()
	if r.hookRunner != nil {
		r.hookRunner.Wait()
	}
	return nil
}

func (r *Runtime) cancelIdleTimer(chatID string) {
	if chatID == "" {
		return
	}
	r.idleMu.Lock()
	if t, ok := r.idleTimers[chatID]; ok {
		t.Stop()
		delete(r.idleTimers, chatID)
	}
	r.idleMu.Unlock()
}

func (r *Runtime) cancelAllIdleTimers() {
	r.idleMu.Lock()
	for chatID, t := range r.idleTimers {
		t.Stop()
		delete(r.idleTimers, chatID)
	}
	r.idleMu.Unlock()
}

func (r *Runtime) scheduleIdleSuspend(chatID, actorName string, delay time.Duration) {
	chatID = strings.TrimSpace(chatID)
	actorName = strings.TrimSpace(actorName)
	if chatID == "" || actorName == "" || delay < 0 || r.subMgr == nil {
		return
	}
	if r.ctx.Err() != nil {
		return
	}
	r.cancelIdleTimer(chatID)
	if delay == 0 {
		r.spawn(func() {
			r.suspendActorIfIdle(chatID, actorName)
		})
		return
	}
	r.idleMu.Lock()
	defer r.idleMu.Unlock()
	if r.ctx.Err() != nil {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		r.idleMu.Lock()
		if r.idleTimers[chatID] == timer {
			delete(r.idleTimers, chatID)
		}
		r.idleMu.Unlock()
		if r.ctx.Err() != nil {
			return
		}
		r.spawn(func() {
			r.suspendActorIfIdle(chatID, actorName)
		})
	})
	r.idleTimers[chatID] = timer
}

func (r *Runtime) suspendActorIfIdle(chatID, actorName string) {
	if r.ctx.Err() != nil {
		return
	}
	r.activeMu.RLock()
	busy := r.activeByChat[chatID] != nil
	r.activeMu.RUnlock()
	if busy {
		return
	}
	ctx, cancel := context.WithTimeout(r.ctx, 15*time.Second)
	defer cancel()

	if r.store != nil {
		binding, err := r.store.GetChatBinding(ctx, chatID)
		if err != nil || binding == nil || binding.Generating {
			return
		}
		if binding.ActiveActorName == nil || strings.TrimSpace(*binding.ActiveActorName) != actorName {
			return
		}
	}
	info, err := r.subMgr.GetActor(ctx, r.cfg.Atespace, actorName)
	if err != nil || info == nil || info.State != ateapipb.ActorState_ACTOR_STATE_RUNNING {
		return
	}
	if err := r.subMgr.SuspendActor(ctx, r.cfg.Atespace, actorName, false); err != nil {
		r.logger.Warn("idle suspend actor failed", "chat_id", chatID, "actor", actorName, "err", err)
	}
}

func (r *Runtime) spawn(fn func()) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		fn()
	}()
}

// LiveBuffers implements threads.TurnRuntime.
func (r *Runtime) LiveBuffers(chatID string) threads.LiveBuffers {
	r.liveMu.RLock()
	defer r.liveMu.RUnlock()
	return r.liveBuffers[chatID]
}

func (r *Runtime) appendLiveDelta(chatID, commandID, kind, delta string) {
	if delta == "" {
		return
	}
	r.liveMu.Lock()
	buf := r.liveBuffers[chatID]
	if kind == "thinking_delta" {
		buf.Thinking += delta
	} else {
		buf.Text += delta
	}
	r.liveBuffers[chatID] = buf
	r.liveMu.Unlock()
	if r.streamSink != nil {
		r.streamSink.OnLiveDelta(chatID, commandID, kind, delta)
	}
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

func (r *Runtime) resetLiveTextBuffers(chatID, commandID string) {
	r.liveMu.Lock()
	buf := r.liveBuffers[chatID]
	buf.Text = ""
	buf.Thinking = ""
	r.liveBuffers[chatID] = buf
	r.liveMu.Unlock()
	if r.threadsStore != nil {
		_ = r.threadsStore.AdvanceStateSeq(context.Background(), chatID)
	}
	if r.streamSink != nil {
		r.streamSink.OnLiveReset(chatID, commandID)
	}
}

func (r *Runtime) clearLiveBuffers(chatID string) {
	r.liveMu.Lock()
	delete(r.liveBuffers, chatID)
	r.liveMu.Unlock()
}

// ============================================================================
// activeTurn & Run Stream Hub (for SSE subscribers)
// ============================================================================

type pendingApproval struct {
	approvalID     string
	callID         string
	requestEventID string
	toolName       string
	argsJSON       string
	ch             chan recordedApprovalDecision
}

type pendingQuestion struct {
	questionID string
	requestID  string
	items      []*harnesspb.QuestionItem
	ch         chan [][]string
}

type pendingAsyncWakeup struct {
	subagentRunID string
	parentChatID  string
	input         RuntimeTurnInput
}

type activeTurn struct {
	cmd                      *AdmittedTurn
	profile                  *ProfileRow
	harness                  *HarnessRow
	principal                PrincipalInfo
	actorUID                 string
	actorName                string
	depth                    int
	rootParentChatID         string
	rootParentTurnID         string
	maxDepth                 int
	maxConcurrent            int
	maxTotalPerTurn          int
	subagentRunID            string
	toolAllowlist            []string
	toolDenylist             []string
	approvalRequiredTools    []string
	includeGuildHistoryTools bool
	includeMachineTools      bool
	includeAppTools          bool

	ctx             context.Context
	cancel          context.CancelFunc
	doneCh          chan struct{}
	cancelRequested atomic.Bool
	provisioning    atomic.Bool

	sendMu sync.Mutex
	stream harnesspb.HarnessService_RunTurnClient

	pendingMu           sync.Mutex
	pendingApprovals    map[string]*pendingApproval
	pendingQuestions    map[string]*pendingQuestion
	pendingAsyncWakeups map[string]pendingAsyncWakeup
	asyncClosed         bool
	waitersWG           sync.WaitGroup
}

func (t *activeTurn) setStream(s harnesspb.HarnessService_RunTurnClient) {
	t.sendMu.Lock()
	t.stream = s
	t.sendMu.Unlock()
}

func (t *activeTurn) sendFrame(frame *harnesspb.ClientFrame) error {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()
	if t.stream == nil {
		return errors.New("harness stream is not active")
	}
	return t.stream.Send(frame)
}

func (t *activeTurn) registerApproval(p *pendingApproval) {
	t.pendingMu.Lock()
	if t.pendingApprovals == nil {
		t.pendingApprovals = make(map[string]*pendingApproval)
	}
	if p.callID != "" {
		t.pendingApprovals[p.callID] = p
	}
	if p.requestEventID != "" {
		t.pendingApprovals[p.requestEventID] = p
	}
	t.pendingMu.Unlock()
}

func (t *activeTurn) unregisterApproval(p *pendingApproval) {
	t.pendingMu.Lock()
	delete(t.pendingApprovals, p.callID)
	delete(t.pendingApprovals, p.requestEventID)
	t.pendingMu.Unlock()
}

func (t *activeTurn) hasPendingApproval(id string) bool {
	if id == "" {
		return false
	}
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	if _, ok := t.pendingApprovals[id]; ok {
		return true
	}
	for _, p := range t.pendingApprovals {
		if p != nil && p.approvalID == id {
			return true
		}
	}
	return false
}

func (t *activeTurn) deliverApproval(id string, dec recordedApprovalDecision) bool {
	t.pendingMu.Lock()
	p := t.pendingApprovals[id]
	t.pendingMu.Unlock()
	if p == nil {
		return false
	}
	select {
	case p.ch <- dec:
		return true
	default:
		return false
	}
}

func (t *activeTurn) registerQuestion(q *pendingQuestion) {
	t.pendingMu.Lock()
	if t.pendingQuestions == nil {
		t.pendingQuestions = make(map[string]*pendingQuestion)
	}
	if q.requestID != "" {
		t.pendingQuestions[q.requestID] = q
	}
	if q.questionID != "" {
		t.pendingQuestions[q.questionID] = q
	}
	t.pendingMu.Unlock()
}

func (t *activeTurn) unregisterQuestion(q *pendingQuestion) {
	t.pendingMu.Lock()
	delete(t.pendingQuestions, q.requestID)
	delete(t.pendingQuestions, q.questionID)
	t.pendingMu.Unlock()
}

func (t *activeTurn) hasPendingQuestion(id string) bool {
	if id == "" {
		return false
	}
	t.pendingMu.Lock()
	_, ok := t.pendingQuestions[id]
	t.pendingMu.Unlock()
	return ok
}

func (t *activeTurn) deliverQuestion(id string, answers [][]string) bool {
	t.pendingMu.Lock()
	q := t.pendingQuestions[id]
	t.pendingMu.Unlock()
	if q == nil {
		return false
	}
	select {
	case q.ch <- answers:
		return true
	default:
		return false
	}
}

func (t *activeTurn) trackAsyncWakeup(w pendingAsyncWakeup) bool {
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	if t.asyncClosed || t.ctx.Err() != nil {
		return false
	}
	if t.pendingAsyncWakeups == nil {
		t.pendingAsyncWakeups = make(map[string]pendingAsyncWakeup)
	}
	t.pendingAsyncWakeups[w.subagentRunID] = w
	return true
}

func (t *activeTurn) untrackAsyncWakeup(subagentRunID string) bool {
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	if _, ok := t.pendingAsyncWakeups[subagentRunID]; !ok {
		return false
	}
	delete(t.pendingAsyncWakeups, subagentRunID)
	return true
}

func (t *activeTurn) closeAndDrainAsyncWakeups() []pendingAsyncWakeup {
	t.pendingMu.Lock()
	defer t.pendingMu.Unlock()
	t.asyncClosed = true
	if len(t.pendingAsyncWakeups) == 0 {
		return nil
	}
	out := make([]pendingAsyncWakeup, 0, len(t.pendingAsyncWakeups))
	for id, w := range t.pendingAsyncWakeups {
		out = append(out, w)
		delete(t.pendingAsyncWakeups, id)
	}
	return out
}

const maxRunStreamEvents = 4096

type runStreamSub struct {
	ch      chan RunStreamEvent
	evicted atomic.Bool
}

type runStreamHub struct {
	mu             sync.Mutex
	generation     string
	lastSeq        uint64
	events         []RunStreamEvent
	droppedCount   uint64
	lastEvictedSeq uint64
	subs           map[*runStreamSub]struct{}
	closed         bool
	completedAt    time.Time // guarded by Runtime.runStreamsMu
}

func isPinnedRunStreamEvent(ev RunStreamEvent) bool {
	switch ev.Event {
	case "approval_request", "approval_decision", "question_request", "question_answer",
		"completed", "failed", "cancelled", "run_completed", "run_failed", "run_cancelled", "error":
		return true
	default:
		return false
	}
}

func (r *Runtime) pruneCompletedRunStreamsLocked(now time.Time) {
	ttl := r.cfg.RunStreamRetention
	maxCompleted := r.cfg.MaxCompletedStreams
	type completedEntry struct {
		id          string
		completedAt time.Time
	}
	var retained []completedEntry
	for id, h := range r.runStreams {
		if h == nil || h.completedAt.IsZero() {
			continue
		}
		if ttl > 0 && now.Sub(h.completedAt) >= ttl {
			delete(r.runStreams, id)
			continue
		}
		retained = append(retained, completedEntry{id: id, completedAt: h.completedAt})
	}
	if maxCompleted > 0 && len(retained) > maxCompleted {
		sort.Slice(retained, func(i, j int) bool {
			if !retained[i].completedAt.Equal(retained[j].completedAt) {
				return retained[i].completedAt.Before(retained[j].completedAt)
			}
			return retained[i].id < retained[j].id
		})
		excess := len(retained) - maxCompleted
		for i := 0; i < excess; i++ {
			delete(r.runStreams, retained[i].id)
		}
	}
}

func (r *Runtime) getOrCreateRunStream(runID string) *runStreamHub {
	r.runStreamsMu.Lock()
	defer r.runStreamsMu.Unlock()
	r.pruneCompletedRunStreamsLocked(time.Now())
	h := r.runStreams[runID]
	if h == nil {
		h = &runStreamHub{
			generation: crypto.UUIDv7(),
			subs:       make(map[*runStreamSub]struct{}),
		}
		r.runStreams[runID] = h
	}
	return h
}

func (r *Runtime) publishRunEvent(runID string, ev RunStreamEvent) {
	if runID == "" {
		return
	}
	r.runStreamsMu.Lock()
	h := r.runStreams[runID]
	r.runStreamsMu.Unlock()
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	if ev.Seq <= h.lastSeq {
		h.lastSeq++
		ev.Seq = h.lastSeq
	} else {
		h.lastSeq = ev.Seq
	}
	if len(h.events) >= maxRunStreamEvents {
		evictIdx := -1
		for i, existing := range h.events {
			if !isPinnedRunStreamEvent(existing) {
				evictIdx = i
				break
			}
		}
		if evictIdx < 0 {
			evictIdx = 0
		}
		evicted := h.events[evictIdx]
		h.events = append(h.events[:evictIdx], h.events[evictIdx+1:]...)
		h.droppedCount++
		if evicted.Seq > h.lastEvictedSeq {
			h.lastEvictedSeq = evicted.Seq
		}
	}
	h.events = append(h.events, ev)
	for sub := range h.subs {
		select {
		case sub.ch <- ev:
		default:
			// Subscriber fell behind its channel buffer; evict and close it so
			// serveRunSSE terminates cleanly with a resync signal and SSE clients
			// reconnect with Last-Event-ID to replay all missed events.
			sub.evicted.Store(true)
			delete(h.subs, sub)
			close(sub.ch)
		}
	}
	h.mu.Unlock()
}

func (r *Runtime) finishRunStream(runID string) {
	if runID == "" {
		return
	}
	now := time.Now()
	r.runStreamsMu.Lock()
	h := r.runStreams[runID]
	if h != nil && h.completedAt.IsZero() {
		h.completedAt = now
	}
	r.pruneCompletedRunStreamsLocked(now)
	r.runStreamsMu.Unlock()
	if h == nil {
		return
	}
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		for sub := range h.subs {
			close(sub.ch)
			delete(h.subs, sub)
		}
	}
	h.mu.Unlock()
}

// RunStreamCount prunes expired completed run stream hubs and returns the number
// of currently retained hubs (active plus recently completed).
func (r *Runtime) RunStreamCount() int {
	r.runStreamsMu.Lock()
	defer r.runStreamsMu.Unlock()
	r.pruneCompletedRunStreamsLocked(time.Now())
	return len(r.runStreams)
}

// SubscribeRunEvents subscribes to live Server-Sent Events for runID (used by Headless Run API).
func (r *Runtime) SubscribeRunEvents(runID string, afterSeq uint64) ([]RunStreamEvent, <-chan RunStreamEvent, func(), bool) {
	backlog, ch, unsub, closed, _, _, _, _ := r.subscribeRunEventsWithStatus(runID, "", afterSeq, false)
	return backlog, ch, unsub, closed
}

func (r *Runtime) subscribeRunEventsWithStatus(
	runID string,
	cursorGen string,
	afterSeq uint64,
	invalidCursor bool,
) ([]RunStreamEvent, <-chan RunStreamEvent, func(), bool, bool, string, bool, func() bool) {
	r.runStreamsMu.Lock()
	r.pruneCompletedRunStreamsLocked(time.Now())
	h := r.runStreams[runID]
	r.runStreamsMu.Unlock()
	if h == nil {
		return nil, nil, func() {}, true, false, "", false, func() bool { return false }
	}
	h.mu.Lock()
	defer h.mu.Unlock()

	staleCursor := invalidCursor ||
		(cursorGen != "" && cursorGen != h.generation) ||
		afterSeq > h.lastSeq

	var backlog []RunStreamEvent
	if staleCursor {
		backlog = append(backlog, RunStreamEvent{
			Event: "resync",
			Data: map[string]any{
				"reason": "replay_cursor_stale",
				"run_id": runID,
			},
		})
		afterSeq = 0
	} else if h.droppedCount > 0 && afterSeq < h.lastEvictedSeq {
		var oldestRetainedSeq uint64
		if len(h.events) > 0 {
			oldestRetainedSeq = h.events[0].Seq
		}
		backlog = append(backlog, RunStreamEvent{
			Seq:   h.lastEvictedSeq,
			Event: "resync",
			Data: map[string]any{
				"reason":              "replay_buffer_truncated",
				"dropped_events":      h.droppedCount,
				"oldest_retained_seq": oldestRetainedSeq,
			},
		})
	}
	for _, ev := range h.events {
		if ev.Seq > afterSeq {
			backlog = append(backlog, ev)
		}
	}
	if h.closed {
		return backlog, nil, func() {}, true, true, h.generation, staleCursor, func() bool { return false }
	}
	sub := &runStreamSub{ch: make(chan RunStreamEvent, 128)}
	h.subs[sub] = struct{}{}
	unsub := func() {
		h.mu.Lock()
		if _, ok := h.subs[sub]; ok {
			delete(h.subs, sub)
			close(sub.ch)
		}
		h.mu.Unlock()
	}
	return backlog, sub.ch, unsub, false, true, h.generation, staleCursor, sub.evicted.Load
}

// ============================================================================
// Public threads.TurnRuntime Methods + Steer / Recover
// ============================================================================

func toThreadsErr(err error) error {
	if err == nil {
		return nil
	}
	var rtErr *APIError
	if errors.As(err, &rtErr) {
		return &threads.APIError{
			Status:  rtErr.Status,
			Code:    rtErr.Code,
			Message: rtErr.Message,
		}
	}
	return err
}

// Submit durably accepts a Turn command and kicks off asynchronous per-Thread queue drain.
// Implements threads.TurnRuntime.
func (r *Runtime) Submit(ctx context.Context, orgID, userID, chatID string, req threads.SubmitTurnRequest) (*threads.TurnCommand, error) {
	if req.ProjectID != nil {
		trimmed := strings.TrimSpace(*req.ProjectID)
		if trimmed == "" {
			req.ProjectID = nil
		} else if !crypto.IsUUID(trimmed) {
			return nil, threads.ErrBadRequest("invalid project_id")
		} else {
			req.ProjectID = &trimmed
		}
	}
	if r.threadsStore != nil && len(req.AttachmentIDs) > 0 {
		if err := r.threadsStore.ValidateThreadAttachments(ctx, orgID, chatID, req.AttachmentIDs); err != nil {
			return nil, err
		}
	}

	profile, err := r.resolveProfileForSubmit(ctx, orgID, chatID, req.KagentAgent, req.Unattended)
	if err != nil {
		return nil, toThreadsErr(err)
	}
	if profile != nil {
		if !req.Unattended && !profile.AvailableInWork {
			return nil, threads.ErrForbidden(fmt.Sprintf("profile %q is not available in Work", profile.Slug))
		}
		if len(profile.AllowedRoles) > 0 {
			principal := r.resolvePrincipalForSubmit(ctx, orgID, userID)
			if !principalSatisfiesRoles(principal, profile.AllowedRoles) {
				return nil, threads.ErrForbidden(fmt.Sprintf("caller is not authorized for profile %q", profile.Slug))
			}
		}
	}
	var profileID *string
	if profile != nil {
		pid := profile.ID
		profileID = &pid
	}

	msgID := strings.TrimSpace(req.MessageID)
	if msgID == "" {
		msgID = strings.TrimSpace(req.UserMessageID)
	}
	if msgID == "" {
		msgID = crypto.UUIDv7()
	}

	stopAndSend := req.SendMode == "stop_and_send"
	if req.SendMode == "steer" {
		// If a turn is already active and caller requested steer, inject mid-turn steer directly.
		if err := r.Steer(ctx, chatID, req.Content); err == nil {
			return &threads.TurnCommand{
				ID:        msgID,
				OrgID:     orgID,
				UserID:    userID,
				ChatID:    chatID,
				Status:    "completed",
				CreatedAt: time.Now().UTC(),
			}, nil
		}
		stopAndSend = true
	}

	cmd, inserted, stoppedRunningID, err := r.store.AcceptRuntimeTurnCommandDetailed(ctx, RuntimeTurnInput{
		CommandID:     msgID,
		OrgID:         orgID,
		UserID:        userID,
		ChatID:        chatID,
		Kind:          "user_message",
		ProfileID:     profileID,
		UserText:      req.Content,
		AttachmentIDs: req.AttachmentIDs,
		ProjectID:     req.ProjectID,
		Unattended:    req.Unattended,
		StopAndSend:   stopAndSend,
		SendMode:      req.SendMode,
		Request:       req,
	})
	if err != nil {
		return nil, toThreadsErr(err)
	}

	if inserted && stopAndSend && stoppedRunningID != "" {
		r.triggerCancelActiveRun(chatID, stoppedRunningID, "stop_and_send")
	}
	r.drainAsync(chatID)
	return cmd, nil
}

// SubmitHeadlessRun creates or reuses a Thread and submits a headless run command against profileSlug.
func (r *Runtime) SubmitHeadlessRun(
	ctx context.Context,
	orgID, userID, threadID, profileSlug, text string,
	attachmentIDs []string,
	unattended bool,
	metadata map[string]string,
	principal *PrincipalInfo,
) (*threads.TurnCommand, *ProfileRow, error) {
	var profile *ProfileRow
	var err error
	if strings.TrimSpace(profileSlug) != "" {
		profile, err = r.store.GetProfileBySlug(ctx, orgID, profileSlug)
		if err != nil {
			return nil, nil, err
		}
	} else {
		profile, err = r.store.GetDefaultThreadProfile(ctx, orgID)
		if err != nil {
			return nil, nil, err
		}
	}
	if principal != nil && !principalSatisfiesRoles(*principal, profile.AllowedRoles) {
		return nil, nil, ErrForbidden("caller is not authorized for this profile")
	}

	if threadID != "" && !crypto.IsUUID(threadID) {
		return nil, nil, ErrBadRequest("invalid thread_id")
	}
	if len(attachmentIDs) > 0 {
		if threadID == "" {
			return nil, nil, ErrBadRequest("attachment_ids require an existing thread_id owning those attachments")
		}
		if r.threadsStore != nil {
			if err := r.threadsStore.ValidateThreadAttachments(ctx, orgID, threadID, attachmentIDs); err != nil {
				var tErr *threads.APIError
				if errors.As(err, &tErr) && (tErr.Status == http.StatusBadRequest || tErr.Status == http.StatusNotFound) {
					return nil, nil, ErrBadRequest(tErr.Message)
				}
				return nil, nil, mapThreadsErr(err)
			}
		}
	}

	if threadID == "" {
		chat, err := r.threadsStore.CreateChat(ctx, orgID, userID, nil, nil)
		if err != nil {
			return nil, nil, err
		}
		threadID = chat.ID
		_ = r.store.SetChatProfile(ctx, threadID, profile.ID)
	}

	pid := profile.ID
	in := RuntimeTurnInput{
		CommandID:     crypto.UUIDv7(),
		OrgID:         orgID,
		UserID:        userID,
		ChatID:        threadID,
		Kind:          "headless_run",
		ProfileID:     &pid,
		UserText:      text,
		AttachmentIDs: attachmentIDs,
		Unattended:    unattended,
		Metadata:      metadata,
		Request: map[string]any{
			"profile":  profile.Slug,
			"text":     text,
			"metadata": metadata,
		},
	}
	if principal != nil {
		in.PrincipalKind = principal.PrincipalKind
		in.PrincipalRole = principal.Role
		in.PrincipalEmail = principal.Email
		in.OIDCRoles = principal.OIDCRoles
	}

	cmd, err := r.store.AcceptRuntimeTurnCommand(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	// Pre-register stream hub so SSE subscribers racing with execution never miss frame 1.
	r.getOrCreateRunStream(cmd.ID)
	r.drainAsync(threadID)
	return cmd, profile, nil
}

// Steer sends a mid-turn SteerTurn directive onto the active RunTurn stream for chatID,
// journals the member's steering guidance as a durable user_message event in thread_events
// (which emits guild_thread_committed to broadcast to all connected clients), and publishes
// a steer event on the active run's SSE stream.
func (r *Runtime) Steer(ctx context.Context, chatID, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return ErrBadRequest("steer text is required")
	}
	r.activeMu.RLock()
	turn := r.activeByChat[chatID]
	r.activeMu.RUnlock()
	if turn == nil {
		return ErrConflict("no_active_turn", "no active turn is running on this thread")
	}
	if turn.harness != nil && turn.harness.Capabilities.HarnessID != "" && !turn.harness.Capabilities.SupportsSteering {
		return ErrConflict("steering_unsupported", "active harness does not support mid-turn steering")
	}
	steerID := crypto.UUIDv7()
	if err := turn.sendFrame(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_SteerTurn{
			SteerTurn: &harnesspb.SteerTurn{
				SteerId: steerID,
				Text:    text,
			},
		},
	}); err != nil {
		return err
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.persistSteeringMessage(persistCtx, chatID, steerID, text); err != nil {
		return fmt.Errorf("persist steering message: %w", err)
	}
	if turn.cmd != nil {
		r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
			Event: "steer",
			Data: map[string]any{
				"steer_id": steerID,
				"text":     text,
			},
		})
	}
	return nil
}

// SteerRun sends a mid-turn SteerTurn directive strictly to runID if and only if
// runID is the currently active turn on chatID, journals the steering text as a durable
// user_message event, and publishes a steer event to SSE subscribers. Queued or terminal
// runs return 409 Conflict without steering any other turn on the thread.
func (r *Runtime) SteerRun(ctx context.Context, orgID, userID, chatID, runID, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return ErrBadRequest("steer text is required")
	}
	r.activeMu.RLock()
	turn := r.activeByRunID[runID]
	r.activeMu.RUnlock()
	if turn == nil || turn.cmd == nil || turn.cmd.ID != runID || turn.cmd.ChatID != chatID {
		return ErrConflict("run_not_active", "requested run is not currently active")
	}
	if turn.cmd.OrgID != orgID || turn.cmd.UserID != userID {
		return ErrForbidden("only the run owner may steer this run")
	}
	if turn.harness != nil && turn.harness.Capabilities.HarnessID != "" && !turn.harness.Capabilities.SupportsSteering {
		return ErrConflict("steering_unsupported", "active harness does not support mid-turn steering")
	}
	steerID := crypto.UUIDv7()
	if err := turn.sendFrame(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_SteerTurn{
			SteerTurn: &harnesspb.SteerTurn{
				SteerId: steerID,
				Text:    text,
			},
		},
	}); err != nil {
		return err
	}
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := r.persistSteeringMessage(persistCtx, chatID, steerID, text); err != nil {
		return fmt.Errorf("persist steering message: %w", err)
	}
	r.publishRunEvent(runID, RunStreamEvent{
		Event: "steer",
		Data: map[string]any{
			"steer_id": steerID,
			"text":     text,
		},
	})
	return nil
}

// CancelRun targets cancellation strictly at runID without disturbing unrelated runs on chatID:
//   - queued ("pending"): cancels only that queued command and closes its stream hub.
//   - terminal ("completed"/"failed"/"cancelled"): returns harmlessly without touching other runs.
//   - active ("running"/"submitted"): cancels only if runID is the active turn in activeByRunID.
func (r *Runtime) CancelRun(ctx context.Context, orgID, userID, chatID, runID string) error {
	_, ownerUserID, err := r.store.GetRunSummary(ctx, orgID, runID)
	if err != nil {
		return err
	}
	if ownerUserID != userID {
		return ErrForbidden("only the run owner may cancel this run")
	}
	outcome, err := r.store.CancelOrRequestStopRun(ctx, orgID, chatID, runID)
	if err != nil {
		return err
	}
	switch outcome {
	case "cancelled_queued":
		r.publishRunEvent(runID, RunStreamEvent{
			Event: "run_cancelled",
			Data: map[string]any{
				"run_id": runID,
				"status": "cancelled",
			},
		})
		r.finishRunStream(runID)
		return nil
	case "already_terminal":
		return nil
	case "stop_running":
		r.activeMu.RLock()
		turn := r.activeByRunID[runID]
		r.activeMu.RUnlock()
		if turn == nil || turn.cmd == nil || turn.cmd.ID != runID {
			return nil
		}
		r.CancelSubagentsForChat(ctx, chatID, "parent_turn_stopped")
		return r.cancelActiveTurn(ctx, turn, "user_requested")
	default:
		return nil
	}
}

// Stop cancels the active Turn on chatID, cascades cancellation to all active child subagents,
// and awaits cooperative settlement within the grace period.
// Implements threads.TurnRuntime.
func (r *Runtime) Stop(ctx context.Context, orgID, userID, chatID string) error {
	_, err := r.store.RequestStopTurn(ctx, chatID)
	if err != nil {
		return err
	}
	// Unconditionally cascade cancellation to all active Thread-scoped subagents.
	r.CancelSubagentsForChat(ctx, chatID, "parent_turn_stopped")

	r.activeMu.RLock()
	turn := r.activeByChat[chatID]
	r.activeMu.RUnlock()
	if turn == nil {
		return nil
	}
	return r.cancelActiveTurn(ctx, turn, "user_requested")
}

// StopAndSend marks pending messageID as stop_and_send, cancels any active Turn on chatID,
// and dispatches messageID once the active Turn settles.
// Implements threads.TurnRuntime.
func (r *Runtime) StopAndSend(ctx context.Context, orgID, userID, chatID, messageID string) error {
	running, err := r.store.MarkStopAndSendTurn(ctx, chatID, messageID)
	if err != nil {
		return err
	}
	if running != nil {
		r.CancelSubagentsForChat(ctx, chatID, "stop_and_send")
		r.activeMu.RLock()
		turn := r.activeByChat[chatID]
		r.activeMu.RUnlock()
		if turn != nil {
			if err := r.cancelActiveTurn(ctx, turn, "stop_and_send"); err != nil {
				r.logger.Warn("stop_and_send cancel warning", "chat_id", chatID, "err", err)
			}
		}
	}
	r.drainAsync(chatID)
	return nil
}

// RecordApproval records a pending approval decision prior to ResolveApproval.
// Durable settlement in thread_events always takes precedence over this cache,
// and dispatch_approvals is never mutated until the authoritative decision is resolved.
// Implements threads.TurnRuntime.
func (r *Runtime) RecordApproval(ctx context.Context, chatID, callID string, approved bool) error {
	if r.threadsStore != nil {
		if latest, err := r.threadsStore.LatestApprovalDecision(ctx, chatID, callID); err == nil && latest != nil {
			// A durable decision already won settlement; do not overwrite it in cache.
			return nil
		}
	}
	r.recordedApprovalsMu.Lock()
	if _, exists := r.recordedApprovals[chatID+":"+callID]; !exists {
		r.recordedApprovals[chatID+":"+callID] = recordedApprovalDecision{Approved: approved}
	}
	r.recordedApprovalsMu.Unlock()
	return nil
}

// ResolveApproval delivers the authoritative settled approval decision to the paused
// Harness Turn (or SYNC child subagent whose approval bubbled to chatID).
// Implements threads.TurnRuntime.
func (r *Runtime) ResolveApproval(ctx context.Context, chatID, callID string) error {
	r.recordedApprovalsMu.Lock()
	cached, hasCached := r.recordedApprovals[chatID+":"+callID]
	delete(r.recordedApprovals, chatID+":"+callID)
	r.recordedApprovalsMu.Unlock()

	var (
		dec         recordedApprovalDecision
		hasRecorded bool
	)
	// Always prefer the authoritative durable approval_decision committed in Postgres
	// over any pre-settlement cached request so concurrent Allow/Deny races cannot
	// diverge between the transcript, dispatch_approvals, and the harness stream.
	if r.threadsStore != nil {
		if latest, err := r.threadsStore.LatestApprovalDecision(ctx, chatID, callID); err == nil && latest != nil {
			dec.Approved = latest.Approved && !latest.Expired
			if latest.Reason != nil {
				dec.Reason = *latest.Reason
			}
			if hasCached && cached.Approved == dec.Approved {
				dec.ModifiedArgsJSON = cached.ModifiedArgsJSON
			}
			hasRecorded = true
		}
	}
	if !hasRecorded && hasCached {
		dec = cached
		hasRecorded = true
	}
	if !hasRecorded {
		return ErrNotFound("no approval decision recorded for call")
	}

	evID := RuntimeEventID("approval-request:" + chatID + ":" + callID)
	_, _ = r.store.ResolveDispatchApproval(ctx, evID, dec.Approved, nil, dec.Reason)

	r.activeMu.RLock()
	turn := r.activeByChat[chatID]
	var candidates []*activeTurn
	if turn != nil {
		candidates = append(candidates, turn)
	}
	// Also check active SYNC subagents whose approvals bubbled up to chatID.
	for _, sub := range r.activeSubagents {
		if sub.rootParentChatID == chatID || sub.cmd.ChatID == chatID {
			candidates = append(candidates, sub)
		}
	}
	r.activeMu.RUnlock()

	for _, c := range candidates {
		if c.deliverApproval(callID, dec) {
			return nil
		}
	}
	return nil
}

// SubmitApprovalDecision is a direct v0.9 helper that persists the durable approval_decision
// event, updates dispatch_approvals from the authoritative settled decision, and delivers
// ApprovalDecision to the waiting Harness stream.
func (r *Runtime) SubmitApprovalDecision(
	ctx context.Context,
	chatID, callID string,
	approved bool,
	reason, modifiedArgsJSON string,
) error {
	settledApproved := approved
	settledReason := reason
	wonSettlement := true

	if r.threadsStore != nil {
		var reasonPtr *string
		if reason != "" {
			reasonPtr = &reason
		}
		dec, appended, err := r.threadsStore.SettleApproval(ctx, chatID, callID, func(_ bool) threads.ApprovalDecision {
			return threads.ApprovalDecision{
				CallID:   callID,
				Approved: approved,
				Reason:   reasonPtr,
				Expired:  false,
			}
		})
		if err != nil {
			return err
		}
		if dec != nil {
			settledApproved = dec.Approved && !dec.Expired
			if dec.Reason != nil {
				settledReason = *dec.Reason
			} else {
				settledReason = ""
			}
		}
		wonSettlement = appended
	}

	if wonSettlement {
		r.recordedApprovalsMu.Lock()
		r.recordedApprovals[chatID+":"+callID] = recordedApprovalDecision{
			Approved:         settledApproved,
			Reason:           settledReason,
			ModifiedArgsJSON: modifiedArgsJSON,
		}
		r.recordedApprovalsMu.Unlock()
	}

	evID := RuntimeEventID("approval-request:" + chatID + ":" + callID)
	_, _ = r.store.ResolveDispatchApproval(ctx, evID, settledApproved, nil, settledReason)
	return r.ResolveApproval(ctx, chatID, callID)
}

// AnswerQuestion persists a question_answer event and delivers AskUserResponse onto the waiting RunTurn stream.
// Implements threads.TurnRuntime.
func (r *Runtime) AnswerQuestion(ctx context.Context, chatID, requestID string, answers [][]string) error {
	authoritative := answers
	if r.threadsStore != nil {
		ansEvID := RuntimeEventID("question-answer:" + chatID + ":" + requestID)
		ev, _, err := r.threadsStore.AppendEvent(ctx, chatID, ansEvID, "question_answer", map[string]any{
			"type":       "question_answer",
			"request_id": requestID,
			"answers":    answers,
		})
		if err != nil {
			return err
		}
		if ev != nil && len(ev.Event) > 0 {
			var persisted struct {
				Answers [][]string `json:"answers"`
			}
			if err := json.Unmarshal(ev.Event, &persisted); err == nil {
				authoritative = persisted.Answers
			}
		}
	}

	r.activeMu.RLock()
	turn := r.activeByChat[chatID]
	r.activeMu.RUnlock()
	if turn != nil {
		turn.deliverQuestion(requestID, authoritative)
	}
	return nil
}

// CompactionAvailable reports whether the Thread's resolved Harness supports manual compaction.
// Implements threads.TurnRuntime.
func (r *Runtime) CompactionAvailable(ctx context.Context, chatID string) bool {
	binding, err := r.store.GetChatBinding(ctx, chatID)
	if err != nil || binding == nil {
		return false
	}
	profile, err := r.resolveProfileForChat(ctx, binding)
	if err != nil || profile == nil {
		return false
	}
	harness, err := r.store.GetHarnessByID(ctx, profile.HarnessID)
	if err != nil || harness == nil {
		return false
	}
	return harness.Capabilities.SupportsCompaction
}

// Compact executes a verified manual session compaction against the Thread's Substrate Actor.
// Implements threads.TurnRuntime.
func (r *Runtime) Compact(ctx context.Context, orgID, userID, chatID string) (*threads.CompactionResult, error) {
	binding, err := r.store.GetChatBinding(ctx, chatID)
	if err != nil {
		return nil, err
	}
	if binding.OrgID != orgID {
		return nil, ErrNotFound("no such thread")
	}
	r.activeMu.RLock()
	busy := r.activeByChat[chatID] != nil
	r.activeMu.RUnlock()
	if busy || binding.Generating {
		return nil, ErrConflict("turn_in_progress", "cannot compact while a turn is running")
	}

	profile, err := r.resolveProfileForChat(ctx, binding)
	if err != nil {
		return nil, err
	}
	harness, err := r.store.GetHarnessByID(ctx, profile.HarnessID)
	if err != nil {
		return nil, err
	}
	if !harness.Capabilities.SupportsCompaction {
		return nil, ErrConflict("compaction_unavailable", "manual compaction is not supported by this harness")
	}
	if binding.ActiveActorName == nil || strings.TrimSpace(*binding.ActiveActorName) == "" {
		return &threads.CompactionResult{
			OK:        true,
			Status:    "noop",
			Compacted: false,
			Reason:    "no active session to compact",
		}, nil
	}

	r.compactMu.Lock()
	if r.compactingByChat[chatID] {
		r.compactMu.Unlock()
		return nil, ErrConflict("compaction_in_progress", "compaction is already in progress for this thread")
	}
	r.compactingByChat[chatID] = true
	r.compactMu.Unlock()
	r.notifyThreadState(context.WithoutCancel(ctx), chatID)
	defer func() {
		r.compactMu.Lock()
		delete(r.compactingByChat, chatID)
		r.compactMu.Unlock()
		r.clearLiveBuffers(chatID)
		r.notifyThreadState(context.Background(), chatID)
	}()

	atespace := r.cfg.Atespace
	actorName := strings.TrimSpace(*binding.ActiveActorName)
	actorUID := ""
	if binding.ActiveActorUID != nil {
		actorUID = *binding.ActiveActorUID
	}
	r.cancelIdleTimer(chatID)
	if harness.IdleTimeoutSeconds > 0 {
		defer func() {
			r.scheduleIdleSuspend(chatID, actorName, time.Duration(harness.IdleTimeoutSeconds)*r.idleUnit)
		}()
	}

	// Ensure Actor is awake before dialing.
	if info, err := r.subMgr.GetActor(ctx, atespace, actorName); err == nil && info != nil {
		if actorUID == "" && strings.TrimSpace(info.UID) != "" {
			actorUID = strings.TrimSpace(info.UID)
		}
		if info.State == ateapipb.ActorState_ACTOR_STATE_CRASHED {
			_ = r.subMgr.RevertActor(ctx, atespace, actorName)
			_, _ = r.subMgr.ResumeActor(ctx, atespace, actorName)
		} else if info.State == ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
			_, _ = r.subMgr.ResumeActor(ctx, atespace, actorName)
		}
	}

	client, dialCtx, err := r.subMgr.DialHarness(ctx, atespace, actorName)
	if err != nil {
		return nil, fmt.Errorf("dial harness for compaction: %w", err)
	}
	turnID := crypto.UUIDv7()
	dialCtx = r.withTraceMetadata(dialCtx, turnID)

	// Re-apply idempotent session configuration before manual compaction so a
	// resumed or restarted harness has its model route and persisted session loaded.
	cfgReq, err := r.buildConfigureSessionRequest(ctx, orgID, chatID, actorUID, profile, harness, 0)
	if err != nil {
		return nil, fmt.Errorf("configure harness session for compaction: %w", err)
	}
	if _, err := client.ConfigureSession(dialCtx, cfgReq); err != nil {
		return nil, fmt.Errorf("configure harness session for compaction: %w", err)
	}

	stream, err := client.RunTurn(dialCtx)
	if err != nil {
		return nil, fmt.Errorf("open compaction stream: %w", err)
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_CompactSession{
			CompactSession: &harnesspb.CompactSession{
				TurnId:  turnID,
				Command: harness.Capabilities.CompactionCommand,
			},
		},
	}); err != nil {
		return nil, fmt.Errorf("send CompactSession: %w", err)
	}

	var compRes *harnesspb.CompactionCompleted
	var latestOcc *harnesspb.ContextOccupancy
	var turnCompleted *harnesspb.TurnCompleted
	for {
		frame, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			return nil, fmt.Errorf("compaction stream error: %w", recvErr)
		}
		switch ev := frame.GetEvent().(type) {
		case *harnesspb.ServerFrame_PhaseChanged:
			if phase := TurnPhaseString(ev.PhaseChanged.GetPhase()); phase != "" {
				r.setLivePhase(chatID, turnID, phase)
			}
		case *harnesspb.ServerFrame_ContextOccupancy:
			latestOcc = ev.ContextOccupancy
		case *harnesspb.ServerFrame_CompactionCompleted:
			compRes = ev.CompactionCompleted
		case *harnesspb.ServerFrame_TurnCompleted:
			turnCompleted = ev.TurnCompleted
			goto done
		}
	}
done:
	r.clearLiveBuffers(chatID)

	if turnCompleted == nil {
		return nil, errors.New("compaction stream ended before terminal completion frame")
	}
	if turnCompleted.GetStatus() != harnesspb.TurnStatus_TURN_STATUS_COMPLETED {
		code := strings.TrimSpace(turnCompleted.GetErrorCode())
		msg := strings.TrimSpace(turnCompleted.GetErrorMessage())
		if msg == "" && compRes != nil {
			msg = strings.TrimSpace(compRes.GetReason())
		}
		if msg == "" {
			msg = turnCompleted.GetStatus().String()
		}
		if code != "" {
			return nil, fmt.Errorf("compaction failed (%s): %s", code, msg)
		}
		return nil, fmt.Errorf("compaction failed: %s", msg)
	}

	if compRes == nil || !compRes.GetCompacted() {
		reason := "no conversation history to compact"
		if compRes != nil && strings.TrimSpace(compRes.GetReason()) != "" {
			reason = compRes.GetReason()
		}
		return &threads.CompactionResult{
			OK:        true,
			Status:    "noop",
			Compacted: false,
			Reason:    reason,
		}, nil
	}

	before := int(compRes.GetTokensBefore())
	after := int(compRes.GetTokensAfter())
	evID := RuntimeEventID("compaction:" + chatID + ":" + turnID)
	evPayload := map[string]any{
		"type":          "compaction",
		"task_id":       turnID,
		"summary":       compRes.GetSummary(),
		"session_id":    actorUID,
		"before_tokens": before,
		"after_tokens":  after,
	}
	var seq int64
	if r.threadsStore != nil {
		if row, _, err := r.threadsStore.AppendEvent(ctx, chatID, evID, "compaction", evPayload); err == nil && row != nil {
			seq = row.Seq
		}
	}
	if latestOcc != nil && latestOcc.GetContextLimit() > 0 {
		_ = r.store.UpdateChatContextOccupancy(ctx, chatID, actorUID, int(latestOcc.GetOccupiedTokens()), int(latestOcc.GetContextLimit()), latestOcc.GetModel())
	} else if after > 0 && harness.Capabilities.ContextWindowTokens > 0 {
		_ = r.store.UpdateChatContextOccupancy(ctx, chatID, actorUID, after, int(harness.Capabilities.ContextWindowTokens), profile.ModelRoute)
	}

	result := &threads.CompactionResult{
		OK:           true,
		Status:       "compacted",
		TaskID:       turnID,
		Compacted:    true,
		BeforeTokens: &before,
		AfterTokens:  &after,
		Summary:      compRes.GetSummary(),
		Seq:          seq,
	}
	r.compactMu.Lock()
	r.compactionCache[chatID+":"+turnID] = result
	r.compactMu.Unlock()
	return result, nil
}

// CompactionStatus looks up a previously completed compaction result by (chatID, taskID),
// falling back to durable thread_events in PostgreSQL so status polling survives restarts.
// Implements threads.TurnRuntime.
func (r *Runtime) CompactionStatus(ctx context.Context, chatID, taskID string) (*threads.CompactionResult, error) {
	r.compactMu.RLock()
	res, ok := r.compactionCache[chatID+":"+taskID]
	r.compactMu.RUnlock()
	if ok && res != nil {
		return res, nil
	}
	if r.store != nil {
		evID := RuntimeEventID("compaction:" + chatID + ":" + taskID)
		persisted, err := r.store.LookupCompactionEvent(ctx, chatID, evID, taskID)
		if err != nil {
			return nil, err
		}
		if persisted != nil {
			r.compactMu.Lock()
			r.compactionCache[chatID+":"+taskID] = persisted
			r.compactMu.Unlock()
			return persisted, nil
		}
	}
	return nil, ErrNotFound("no such compaction")
}

// SyncTitle is a no-op hook satisfying threads.TurnRuntime (titles are persisted directly in PG).
func (r *Runtime) SyncTitle(_ string) {}

// Recover reconciles running turn_commands (reattaching via ResumeStream/RunTurn) and
// drains all chats with pending turn_commands after server startup.
func (r *Runtime) Recover(ctx context.Context) error {
	running, err := r.store.ActiveRunningTurns(ctx, "")
	if err != nil {
		return err
	}
	recoveringChats := make(map[string]bool, len(running))
	recoveringTurns := make(map[string]bool, len(running))
	var subagentTurns, parentTurns []AdmittedTurn
	for i := range running {
		cmd := running[i]
		recoveringChats[cmd.ChatID] = true
		if cmd.SubagentRunID != nil && *cmd.SubagentRunID != "" && cmd.Kind != "subagent_result" {
			subagentTurns = append(subagentTurns, cmd)
		} else {
			recoveringTurns[cmd.ID] = true
			parentTurns = append(parentTurns, cmd)
		}
	}

	// 1. Fail orphaned subagent turns & active subagent_runs synchronously FIRST so
	// surviving parent turns see their terminal failed SubagentUpdate as soon as they reconnect.
	for i := range subagentTurns {
		cmd := subagentTurns[i]
		r.recoverRunningTurn(&cmd)
	}
	if orphaned, err := r.store.FailOrphanedActiveSubagentRuns(ctx, "server restarted during subagent execution"); err == nil {
		for _, sr := range orphaned {
			r.cleanupOrphanedSubagentActor(ctx, &sr)
			r.deliverRecoveredSubagentUpdate(ctx, &sr)
		}
	}
	// 1b. Sweep any remaining undelivered terminal async subagents whose originating parent turn
	// has already settled (not recovering) and enqueue their durable parent wakeups.
	if undeliveredAsync, err := r.store.ListUndeliveredTerminalAsyncSubagents(ctx); err == nil {
		for i := range undeliveredAsync {
			sr := undeliveredAsync[i]
			if sr.ParentTurnID != nil && recoveringTurns[*sr.ParentTurnID] {
				continue
			}
			if wakeup, ok := r.buildRecoveredAsyncSubagentWakeup(ctx, &sr); ok {
				_, delivered, derr := r.store.DeliverAsyncSubagentWakeup(ctx, wakeup.subagentRunID, wakeup.input)
				if derr != nil {
					r.logger.Warn("recovery async subagent wakeup delivery failed",
						"subagent_run_id", sr.ID, "parent_chat_id", sr.ParentChatID, "err", derr)
				} else if delivered && !recoveringChats[sr.ParentChatID] {
					// Will also be picked up by QueuedChats below; drainAsync deduplicates per chat.
					r.drainAsync(sr.ParentChatID)
				}
			}
		}
	}

	// 2. Reattach surviving parent/regular turns asynchronously.
	for i := range parentTurns {
		cmd := parentTurns[i]
		r.spawn(func() {
			r.recoverRunningTurn(&cmd)
		})
	}
	queuedChats, err := r.store.QueuedChats(ctx)
	if err != nil {
		return err
	}
	queuedSet := make(map[string]bool, len(queuedChats))
	for _, chatID := range queuedChats {
		queuedSet[chatID] = true
		if recoveringChats[chatID] {
			continue
		}
		r.drainAsync(chatID)
	}

	// 3. Restore idle-suspension timers for idle persistent thread actors.
	if idleActors, err := r.store.ListIdlePersistentChatActors(ctx); err == nil {
		now := time.Now().UTC()
		for _, item := range idleActors {
			if recoveringChats[item.ChatID] || queuedSet[item.ChatID] {
				continue
			}
			binding, berr := r.store.GetChatBinding(ctx, item.ChatID)
			if berr != nil || binding == nil || binding.Generating {
				continue
			}
			profile, perr := r.resolveProfileForChat(ctx, binding)
			if perr != nil || profile == nil {
				continue
			}
			harness, herr := r.store.GetHarnessByID(ctx, profile.HarnessID)
			if herr != nil || harness == nil || harness.IdleTimeoutSeconds <= 0 {
				continue
			}
			timeout := time.Duration(harness.IdleTimeoutSeconds) * r.idleUnit
			remaining := timeout - now.Sub(item.LastActiveAt)
			if remaining < 0 {
				remaining = 0
			}
			r.scheduleIdleSuspend(item.ChatID, item.ActorName, remaining)
		}
	}

	// 4. Flush any durable pending_memory retain records left over from before restart.
	r.spawn(func() {
		_ = r.FlushPendingMemory(r.ctx)
	})
	return nil
}

func (r *Runtime) startPendingMemoryWorker() {
	interval := r.cfg.PendingMemoryRetryInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	r.spawn(func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
				_ = r.FlushPendingMemory(r.ctx)
			case <-r.pendingMemWake:
				// Brief backoff after an immediate delivery failure before retrying.
				if !sleepWithContext(r.ctx, min(interval, 2*time.Second)) {
					return
				}
				_ = r.FlushPendingMemory(r.ctx)
			}
		}
	})
}

func (r *Runtime) wakePendingMemoryWorker() {
	select {
	case r.pendingMemWake <- struct{}{}:
	default:
	}
}

func (r *Runtime) deliverPendingMemoryAsync(rec PendingMemoryRecord) {
	r.spawn(func() {
		r.deliverPendingMemoryItem(r.ctx, rec)
	})
}

// FlushPendingMemory attempts delivery of all durable completed turn pending_memory
// records in PostgreSQL, clearing each record only after its retain hooks succeed.
func (r *Runtime) FlushPendingMemory(ctx context.Context) error {
	if r == nil || r.store == nil {
		return nil
	}
	recs, err := r.store.ListPendingMemory(ctx, 50)
	if err != nil {
		return err
	}
	var errs []error
	for _, rec := range recs {
		if err := r.deliverPendingMemoryItem(ctx, rec); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *Runtime) deliverPendingMemoryItem(ctx context.Context, rec PendingMemoryRecord) error {
	if r == nil || r.store == nil || rec.CommandID == "" {
		return nil
	}
	r.pendingMemMu.Lock()
	if r.pendingMemInFlight[rec.CommandID] {
		r.pendingMemMu.Unlock()
		return nil
	}
	r.pendingMemInFlight[rec.CommandID] = true
	r.pendingMemMu.Unlock()
	defer func() {
		r.pendingMemMu.Lock()
		delete(r.pendingMemInFlight, rec.CommandID)
		r.pendingMemMu.Unlock()
	}()

	var prof *ProfileRow
	if rec.ProfileID != "" {
		if p, err := r.store.GetProfileByID(ctx, rec.ProfileID); err == nil {
			prof = p
		}
	}
	hooksCfg := r.effectiveHooksConfig(ctx, rec.Input.OrgID, prof)
	event := rec.Event
	if event == "" {
		event = HookEventAfterTurn
	}
	if hooksCfg == nil || len(hooksCfg.HooksForEvent(event)) == 0 {
		_ = r.store.ClearPendingMemory(ctx, rec.CommandID)
		return nil
	}
	if err := r.hookRunner.RunRetainHooksSync(ctx, hooksCfg, event, rec.Input); err != nil {
		_ = r.store.RecordPendingMemoryAttempt(ctx, rec.CommandID, err.Error())
		r.wakePendingMemoryWorker()
		return err
	}
	return r.store.ClearPendingMemory(ctx, rec.CommandID)
}

// ============================================================================
// Queue Drain & Core Direct-Substrate Turn Execution Loop
// ============================================================================

func (r *Runtime) drainAsync(chatID string) {
	if chatID == "" || r.ctx.Err() != nil {
		return
	}
	r.drainingMu.Lock()
	if r.draining[chatID] {
		r.drainPending[chatID] = true
		r.drainingMu.Unlock()
		return
	}
	r.draining[chatID] = true
	delete(r.drainPending, chatID)
	r.drainingMu.Unlock()

	r.spawn(func() {
		defer func() {
			r.drainingMu.Lock()
			delete(r.draining, chatID)
			delete(r.drainPending, chatID)
			r.drainingMu.Unlock()
		}()
		for r.ctx.Err() == nil {
			cmd, err := r.store.AdmitNextTurn(r.ctx, chatID)
			if err != nil {
				r.logger.Warn("admit next turn failed", "chat_id", chatID, "err", err)
				return
			}
			if cmd == nil {
				r.drainingMu.Lock()
				if r.drainPending[chatID] {
					delete(r.drainPending, chatID)
					r.drainingMu.Unlock()
					continue
				}
				delete(r.draining, chatID)
				r.drainingMu.Unlock()
				return
			}
			r.executeTurn(cmd, false)
		}
	})
}

func (r *Runtime) triggerCancelActive(chatID, reason string) {
	r.CancelSubagentsForChat(r.ctx, chatID, reason)
	r.activeMu.RLock()
	turn := r.activeByChat[chatID]
	r.activeMu.RUnlock()
	if turn == nil {
		return
	}
	r.spawn(func() {
		_ = r.cancelActiveTurn(r.ctx, turn, reason)
	})
}

func (r *Runtime) triggerCancelActiveRun(chatID, targetRunID, reason string) {
	if targetRunID == "" {
		return
	}
	r.activeMu.RLock()
	turn := r.activeByRunID[targetRunID]
	if turn == nil {
		if candidate := r.activeByChat[chatID]; candidate != nil && candidate.cmd != nil && candidate.cmd.ID == targetRunID {
			turn = candidate
		}
	}
	r.activeMu.RUnlock()
	if turn == nil || turn.cmd == nil || turn.cmd.ID != targetRunID || turn.cmd.ChatID != chatID {
		return
	}
	r.CancelSubagentsForChat(r.ctx, chatID, reason)
	r.spawn(func() {
		_ = r.cancelActiveTurn(r.ctx, turn, reason)
	})
}

func (r *Runtime) cancelActiveTurn(ctx context.Context, turn *activeTurn, reason string) error {
	if turn == nil {
		return nil
	}
	turn.sendMu.Lock()
	turn.cancelRequested.Store(true)
	hasStream := turn.stream != nil
	provisioning := turn.provisioning.Load()
	if hasStream {
		graceMs := int32(r.cfg.CancelGracePeriod.Milliseconds())
		if graceMs <= 0 {
			graceMs = 5000
		}
		_ = turn.stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_CancelTurn{
				CancelTurn: &harnesspb.CancelTurn{
					Reason:        reason,
					GracePeriodMs: graceMs,
				},
			},
		})
	}
	turn.sendMu.Unlock()

	if !hasStream && provisioning {
		if turn.cancel != nil {
			turn.cancel()
		}
		select {
		case <-turn.doneCh:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	timer := time.NewTimer(r.cfg.CancelGracePeriod)
	defer timer.Stop()
	select {
	case <-turn.doneCh:
		return nil
	case <-timer.C:
		// Cooperative deadline expired: force cancel turn context.
		turn.cancel()
		select {
		case <-turn.doneCh:
		case <-time.After(2 * time.Second):
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *Runtime) cleanupOrphanedSubagentActor(ctx context.Context, sr *SubagentRunRow) {
	if sr == nil {
		return
	}
	_ = r.store.RevokeActorBindingsBySubagent(ctx, sr.ID)
	if sr.ChildChatID != nil && strings.TrimSpace(*sr.ChildChatID) != "" {
		_ = r.store.ClearChatActor(ctx, *sr.ChildChatID)
	}
	if sr.ActorName != nil && strings.TrimSpace(*sr.ActorName) != "" && r.subMgr != nil {
		delCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_ = r.subMgr.DeleteActor(delCtx, r.cfg.Atespace, strings.TrimSpace(*sr.ActorName))
	}
}

func (r *Runtime) recoverRunningTurn(cmd *AdmittedTurn) {
	if cmd == nil {
		return
	}
	// Always resume queue draining for this chat once the recovered turn finishes
	// (including stopped/subagent early-return paths) so queued turns are never stranded.
	defer func() {
		if cmd.ChatID != "" {
			r.drainAsync(cmd.ChatID)
		}
	}()
	if cmd.SubagentRunID != nil && *cmd.SubagentRunID != "" && cmd.Kind != "subagent_result" {
		_ = r.store.CompleteSubagentRun(r.ctx, *cmd.SubagentRunID, "failed", "", "server restarted during subagent execution", nil)
		sr, srErr := r.store.GetSubagentRun(r.ctx, *cmd.SubagentRunID)
		if srErr == nil && sr != nil {
			r.cleanupOrphanedSubagentActor(r.ctx, sr)
		} else {
			_ = r.store.RevokeActorBindingsBySubagent(r.ctx, *cmd.SubagentRunID)
		}
		if r.threadsStore != nil {
			_, _ = r.threadsStore.FinishCommand(r.ctx, cmd.ChatID, cmd.OrgID, cmd.UserID, cmd.ID, cmd.InvocationID, "failed")
		}
		if srErr == nil && sr != nil {
			r.deliverRecoveredSubagentUpdate(r.ctx, sr)
		}
		return
	}
	if cmd.StopRequested {
		r.CancelSubagentsForChat(r.ctx, cmd.ChatID, "recovered_stop_requested")
		r.cancelSurvivingActorForRecoveredStop(r.ctx, cmd)
		r.settleTurn(r.ctx, cmd, nil, "", cmd.TurnNum, turnOutcome{
			Status:      "cancelled",
			RunStatus:   "cancelled",
			Interrupted: true,
		}, usageAccumulator{})
		return
	}
	r.executeTurn(cmd, true)
}

// cancelSurvivingActorForRecoveredStop ensures any turn still executing on a surviving
// Substrate Actor is cooperatively cancelled before Guild settles cmd as cancelled and
// drains replacement turns. If cancellation cannot be confirmed (unreachable Actor or
// timeout), it fails closed by revoking the Actor's JWT binding, clearing the chat's
// actor binding, and deleting the Substrate Actor so no zombie execution can continue.
func (r *Runtime) cancelSurvivingActorForRecoveredStop(ctx context.Context, cmd *AdmittedTurn) {
	if cmd == nil || cmd.ChatID == "" || r.store == nil || r.subMgr == nil {
		return
	}
	binding, err := r.store.GetChatBinding(ctx, cmd.ChatID)
	if err != nil || binding == nil || binding.ActiveActorName == nil || strings.TrimSpace(*binding.ActiveActorName) == "" {
		return
	}
	actorName := strings.TrimSpace(*binding.ActiveActorName)
	actorUID := ""
	if binding.ActiveActorUID != nil {
		actorUID = strings.TrimSpace(*binding.ActiveActorUID)
	}

	destroyZombieActor := func(reason string) {
		r.logger.Warn("destroying unconfirmed surviving actor during recovered stop",
			"chat_id", cmd.ChatID, "turn_id", cmd.ID, "actor_name", actorName, "reason", reason)
		if actorUID != "" {
			_ = r.store.RevokeActorBinding(ctx, actorUID)
		}
		_ = r.store.ClearChatActor(ctx, cmd.ChatID)
		delCtx, delCancel := context.WithTimeout(ctx, 5*time.Second)
		defer delCancel()
		_ = r.subMgr.DeleteActor(delCtx, r.cfg.Atespace, actorName)
	}

	// 1. Check whether the Actor still exists.
	getCtx, getCancel := context.WithTimeout(ctx, 5*time.Second)
	_, gerr := r.subMgr.GetActor(getCtx, r.cfg.Atespace, actorName)
	getCancel()
	if gerr != nil {
		if isSubstrateNotFound(gerr) {
			if actorUID != "" {
				_ = r.store.RevokeActorBinding(ctx, actorUID)
			}
			_ = r.store.ClearChatActor(ctx, cmd.ChatID)
			return
		}
		destroyZombieActor(fmt.Sprintf("get actor failed: %v", gerr))
		return
	}

	// 2. Dial the surviving harness and probe whether cmd.ID is actively running.
	grace := r.cfg.CancelGracePeriod
	if grace <= 0 {
		grace = 5 * time.Second
	}
	dialTimeout := grace + 5*time.Second
	opCtx, opCancel := context.WithTimeout(ctx, dialTimeout)
	defer opCancel()

	client, dialCtx, err := r.subMgr.DialHarness(opCtx, r.cfg.Atespace, actorName)
	if err != nil {
		destroyZombieActor(fmt.Sprintf("dial harness failed: %v", err))
		return
	}
	dialCtx = r.withTraceMetadata(dialCtx, cmd.ID)

	// Probe ResumeStream first so we NEVER accidentally start a cancelled turn that never
	// reached the harness before crash.
	probeCtx, probeCancel := context.WithTimeout(dialCtx, 250*time.Millisecond)
	probeStream, perr := client.ResumeStream(probeCtx, &harnesspb.ResumeStreamRequest{
		TurnId:   cmd.ID,
		AfterSeq: ^uint64(0),
	})
	if perr == nil {
		_, rerr := probeStream.Recv()
		probeCancel()
		if rerr == io.EOF || status.Code(rerr) == codes.NotFound {
			// Turn either already terminated cleanly or never started on this Actor.
			return
		}
		// DeadlineExceeded (still running) or Unimplemented: proceed to reattach + CancelTurn.
	} else {
		probeCancel()
		if status.Code(perr) == codes.NotFound {
			return
		}
	}

	// 3. Turn is active (or harness does not support ResumeStream): reattach RunTurn and send CancelTurn.
	cancelStreamCtx, cancelStreamCancel := context.WithTimeout(dialCtx, grace)
	defer cancelStreamCancel()
	stream, err := client.RunTurn(cancelStreamCtx)
	if err != nil {
		destroyZombieActor(fmt.Sprintf("open RunTurn for cancel failed: %v", err))
		return
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_StartTurn{
			StartTurn: &harnesspb.StartTurn{
				TurnId:         cmd.ID,
				MessageId:      cmd.ID,
				ResumeAfterSeq: cmd.LastHarnessSeq,
			},
		},
	}); err != nil {
		destroyZombieActor(fmt.Sprintf("send StartTurn reattach for cancel failed: %v", err))
		return
	}
	if err := stream.Send(&harnesspb.ClientFrame{
		Frame: &harnesspb.ClientFrame_CancelTurn{
			CancelTurn: &harnesspb.CancelTurn{
				Reason:        "recovered_stop_requested",
				GracePeriodMs: int32(grace.Milliseconds()),
			},
		},
	}); err != nil {
		destroyZombieActor(fmt.Sprintf("send CancelTurn failed: %v", err))
		return
	}

	// Wait until the surviving harness confirms terminal completion or closes cleanly.
	confirmed := false
	for {
		frame, rerr := stream.Recv()
		if rerr == io.EOF {
			confirmed = true
			break
		}
		if rerr != nil {
			break
		}
		if frame.GetTurnCompleted() != nil {
			confirmed = true
			break
		}
	}
	if !confirmed {
		destroyZombieActor("harness did not confirm recovered CancelTurn within grace period")
	}
}

type usageAccumulator struct {
	InputTokens     int64
	OutputTokens    int64
	CachedTokens    int64
	ReasoningTokens int64
	CostMicros      int64
	Model           string
	Known           bool
	UsageSeq        uint64
}

func (u *usageAccumulator) add(rep *harnesspb.UsageReport) {
	if rep == nil {
		return
	}
	u.InputTokens += rep.GetInputTokens()
	u.OutputTokens += rep.GetOutputTokens()
	u.CachedTokens += rep.GetCachedTokens()
	u.ReasoningTokens += rep.GetReasoningTokens()
	u.CostMicros += rep.GetCostMicros()
	if strings.TrimSpace(rep.GetModel()) != "" {
		u.Model = strings.TrimSpace(rep.GetModel())
	}
	u.Known = true
}

func (u *usageAccumulator) addAtSeq(seq uint64, rep *harnesspb.UsageReport) bool {
	if rep == nil {
		return false
	}
	if seq > 0 && seq <= u.UsageSeq {
		return false
	}
	u.add(rep)
	if seq > u.UsageSeq {
		u.UsageSeq = seq
	}
	return true
}

func (u usageAccumulator) totalTokens() int64 {
	// Provider OutputTokens already includes reasoning tokens; keep ReasoningTokens
	// as a breakdown without adding it twice to total run tokens.
	return u.InputTokens + u.OutputTokens
}

func (u usageAccumulator) toProto() *harnesspb.UsageReport {
	if !u.Known {
		return nil
	}
	return &harnesspb.UsageReport{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		CachedTokens:    u.CachedTokens,
		ReasoningTokens: u.ReasoningTokens,
		Model:           u.Model,
		CostMicros:      u.CostMicros,
	}
}

func (u usageAccumulator) toCheckpoint() *UsageCheckpoint {
	if !u.Known {
		return nil
	}
	return &UsageCheckpoint{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		CachedTokens:    u.CachedTokens,
		ReasoningTokens: u.ReasoningTokens,
		CostMicros:      u.CostMicros,
		Model:           u.Model,
		Known:           true,
		UsageSeq:        u.UsageSeq,
	}
}

func usageFromCheckpoint(cp *UsageCheckpoint) usageAccumulator {
	if cp == nil || !cp.Known {
		return usageAccumulator{}
	}
	return usageAccumulator{
		InputTokens:     cp.InputTokens,
		OutputTokens:    cp.OutputTokens,
		CachedTokens:    cp.CachedTokens,
		ReasoningTokens: cp.ReasoningTokens,
		CostMicros:      cp.CostMicros,
		Model:           cp.Model,
		Known:           true,
		UsageSeq:        cp.UsageSeq,
	}
}

type turnOutcome struct {
	Status       string // "completed" | "failed" | "cancelled"
	RunStatus    string // "succeeded" | "failed" | "cancelled"
	FinalText    string
	Reasoning    string
	FinalStep    int
	ErrorCode    string
	ErrorMessage string
	Failed       bool
	Interrupted  bool
	TerminalSeq  uint64
}

func (r *Runtime) executeTurn(cmd *AdmittedTurn, isRecovery bool) {
	r.cancelIdleTimer(cmd.ChatID)
	turnStartedAt := time.Now().UTC()
	turnCtx, turnCancel := context.WithCancel(r.ctx)
	turn := &activeTurn{
		cmd:              cmd,
		rootParentChatID: cmd.ChatID,
		depth:            0,
		ctx:              turnCtx,
		cancel:           turnCancel,
		doneCh:           make(chan struct{}),
	}
	// Mark pre-stream setup active BEFORE registering in activeByChat/activeByRunID so
	// Stop/CancelRun arriving during actor provisioning, ConfigureSession, or recall hooks
	// cancels turnCtx immediately instead of waiting for CancelGracePeriod.
	turn.provisioning.Store(true)

	r.activeMu.Lock()
	r.activeByChat[cmd.ChatID] = turn
	r.activeByRunID[cmd.ID] = turn
	r.activeMu.Unlock()
	r.getOrCreateRunStream(cmd.ID)

	// Cancel turnCtx BEFORE waiting on HITL goroutines so pending approval/question
	// waiters unblock cleanly if the harness stream disconnects mid-pause.
	// Schedule idle suspension AFTER clearing activeByChat so the timer never races
	// with post-turn hooks or active-turn cleanup.
	var idleSuspendActor string
	var idleSuspendDelay time.Duration
	abandonedForShutdown := false
	defer func() {
		turnCancel()
		turn.waitersWG.Wait()
		r.activeMu.Lock()
		if r.activeByChat[cmd.ChatID] == turn {
			delete(r.activeByChat, cmd.ChatID)
		}
		if r.activeByRunID[cmd.ID] == turn {
			delete(r.activeByRunID, cmd.ID)
		}
		r.activeMu.Unlock()
		close(turn.doneCh)
		r.finishRunStream(cmd.ID)
		if !abandonedForShutdown {
			r.flushUnconsumedAsyncWakeups(turn)
		}
		if idleSuspendActor != "" && idleSuspendDelay > 0 {
			r.scheduleIdleSuspend(cmd.ChatID, idleSuspendActor, idleSuspendDelay)
		}
	}()
	abandonOnShutdown := func() bool {
		if r.shuttingDown.Load() && !turn.cancelRequested.Load() {
			abandonedForShutdown = true
			return true
		}
		return false
	}
	if abandonOnShutdown() {
		return
	}

	// 1. Check whether this is the first turn on the thread (before journaling user_message).
	hadHistory, _ := r.store.HasConversationHistory(turnCtx, cmd.ChatID)

	// 2. Persist user_message event idempotently on both fresh turns and recovery
	// so a crash between AdmitNextTurn and persistUserMessage never drops the user's prompt.
	var attachments []threads.AttachmentRow
	if r.threadsStore != nil {
		attachments, _ = r.threadsStore.ListAttachments(turnCtx, cmd.OrgID, cmd.ChatID)
	}
	if cmd.Kind == "user_message" || cmd.Kind == "headless_run" {
		r.persistUserMessage(turnCtx, cmd, attachments)
	}
	// Allocate turnNum ONCE per turn and persist it on turn_commands.payload before
	// emitting any step/tool event so recovery after a restart reuses the original
	// turn number instead of splitting one turn into two in Work UI.
	turnNum := cmd.TurnNum
	if turnNum <= 0 {
		turnNum = r.nextTurnNumber(turnCtx, cmd.ChatID)
		cmd.TurnNum = turnNum
		if r.store != nil {
			_ = r.store.SetTurnNumber(turnCtx, cmd.ID, turnNum)
		}
	}

	preStreamCancelled := func() bool {
		return turn.cancelRequested.Load() || turnCtx.Err() != nil
	}
	settlePreStreamCancelled := func(profile *ProfileRow, actorUID string) {
		if abandonOnShutdown() {
			return
		}
		r.settleTurnWithStart(r.ctx, cmd, profile, actorUID, turnNum, turnStartedAt, turnOutcome{
			Status: "cancelled", RunStatus: "cancelled", Interrupted: true,
		}, usageAccumulator{}, nil)
	}
	settlePreStreamErr := func(profile *ProfileRow, actorUID, errMsg string) {
		if abandonOnShutdown() {
			return
		}
		if preStreamCancelled() {
			settlePreStreamCancelled(profile, actorUID)
			return
		}
		r.settleTurnWithStart(r.ctx, cmd, profile, actorUID, turnNum, turnStartedAt, turnOutcome{
			Status: "failed", RunStatus: "failed", Failed: true,
			ErrorMessage: errMsg,
		}, usageAccumulator{}, nil)
	}
	if preStreamCancelled() {
		settlePreStreamCancelled(nil, "")
		return
	}
	if r.store != nil {
		if stopReq, _ := r.store.IsTurnStopRequested(turnCtx, cmd.ID); stopReq {
			turn.cancelRequested.Store(true)
			settlePreStreamCancelled(nil, "")
			return
		}
	}

	// 3. Resolve Profile, Harness, and Principal.
	binding, err := r.store.GetChatBinding(turnCtx, cmd.ChatID)
	if err != nil {
		settlePreStreamErr(nil, "", fmt.Sprintf("load thread binding: %v", err))
		return
	}
	profile, err := r.resolveProfileForTurn(turnCtx, cmd, binding)
	if err != nil {
		settlePreStreamErr(nil, "", err.Error())
		return
	}
	harness, err := r.store.GetHarnessByID(turnCtx, profile.HarnessID)
	if err != nil {
		settlePreStreamErr(profile, "", fmt.Sprintf("resolve harness: %v", err))
		return
	}
	principal := r.resolvePrincipalForTurn(turnCtx, cmd)

	turn.profile = profile
	turn.harness = harness
	turn.principal = principal
	turn.toolAllowlist, turn.toolDenylist = effectiveMCPToolPolicy(profile.MCPPolicy)
	turn.approvalRequiredTools = mergeToolDenylist(profile.MCPPolicy.ApprovalRequiredTools)
	turn.includeGuildHistoryTools = profile.MCPPolicy.IncludeGuildHistoryTools == nil || *profile.MCPPolicy.IncludeGuildHistoryTools
	turn.includeMachineTools = profile.MCPPolicy.IncludeMachineTools == nil || *profile.MCPPolicy.IncludeMachineTools
	turn.includeAppTools = profile.MCPPolicy.IncludeAppTools == nil || *profile.MCPPolicy.IncludeAppTools
	rootSubPolicy := profile.SubagentPolicy.Normalized()
	turn.maxDepth = rootSubPolicy.MaxDepth
	turn.maxConcurrent = rootSubPolicy.MaxConcurrent
	turn.maxTotalPerTurn = rootSubPolicy.MaxTotalPerTurn

	// 4. Provision or reuse Substrate Actor (persisting actor_bindings inside OnCreated BEFORE egress & Resume).
	// If an unattended Routine turn targets a different Profile than the delivery Thread's bound Profile,
	// provision an ephemeral command-scoped Actor so the Thread's personal Actor binding stays intact
	// and the Routine Actor's JWT binding is revoked immediately upon settlement.
	r.setLivePhase(cmd.ChatID, cmd.ID, "starting")
	ephemeralRoutineActor := cmd.Unattended && (binding.Type == "routine" || (binding.ProfileID != nil && *binding.ProfileID != "" && *binding.ProfileID != profile.ID))
	var actorUID, actorName string
	var restoredFromTranscript bool
	if ephemeralRoutineActor {
		if binding.Type == "routine" {
			actorUID, actorName, err = r.ensureRoutineActor(turnCtx, binding, profile, harness, principal)
		} else if isRecovery {
			actorUID, actorName, err = r.ensureEphemeralRecoveryActor(turnCtx, binding, profile, harness, principal)
		} else {
			actorUID, actorName, err = r.provisionEphemeralActor(turnCtx, binding, profile, harness, principal, "routine")
		}
	} else {
		actorUID, actorName, restoredFromTranscript, err = r.ensureThreadActor(turnCtx, binding, profile, harness, principal)
	}
	if err != nil {
		settlePreStreamErr(profile, "", fmt.Sprintf("provision substrate actor: %v", err))
		return
	}
	if ephemeralRoutineActor {
		defer func(uid, name string) {
			if abandonedForShutdown {
				return
			}
			_ = r.store.RevokeActorBinding(r.ctx, uid)
			_ = r.subMgr.DeleteActor(r.ctx, r.cfg.Atespace, name)
		}(actorUID, actorName)
	}
	turn.actorUID = actorUID
	turn.actorName = actorName

	if preStreamCancelled() {
		settlePreStreamCancelled(profile, actorUID)
		return
	}

	// Project running agent_runs row with v0.9 profile_id and actor_uid.
	_ = r.projectAgentRun(turnCtx, cmd, profile.ID, actorUID, nil, nil)

	// 5. Dial Harness over atenet-router and call idempotent ConfigureSession.
	client, dialCtx, err := r.subMgr.DialHarness(turnCtx, r.cfg.Atespace, actorName)
	if err != nil {
		settlePreStreamErr(profile, actorUID, fmt.Sprintf("dial harness: %v", err))
		return
	}
	dialCtx = r.withTraceMetadata(dialCtx, cmd.ID)

	cfgReq, err := r.buildConfigureSessionRequest(turnCtx, cmd.OrgID, cmd.ChatID, actorUID, profile, harness, 0)
	if err != nil {
		settlePreStreamErr(profile, actorUID, fmt.Sprintf("configure session: %v", err))
		return
	}
	cfgResp, err := client.ConfigureSession(dialCtx, cfgReq)
	if err != nil {
		settlePreStreamErr(profile, actorUID, fmt.Sprintf("configure session: %v", err))
		return
	}
	if preStreamCancelled() {
		settlePreStreamCancelled(profile, actorUID)
		return
	}
	if cfgResp != nil && cfgResp.GetCapabilities() != nil {
		caps := CapabilitiesFromProto(cfgResp.GetCapabilities())
		harness.Capabilities = caps
		_ = r.store.UpdateHarnessCapabilities(turnCtx, harness.ID, caps)
	}
	if cfgResp != nil && !cfgResp.GetResumedExistingState() && hadHistory && !restoredFromTranscript && r.threadsStore != nil {
		_, _, _ = r.threadsStore.RecordSessionRestored(turnCtx, cmd.ChatID, actorUID)
		restoredFromTranscript = true
	}

	// 6. Execute Recall MCP Lifecycle Hooks & Assemble Dynamic Per-Turn Instructions.
	// On recovery, only skip recall/admission hooks if a prior run durably completed
	// hook admission (or already streamed harness frames); a crash between AdmitNextTurn
	// and RunRecallHooks must still run hooks and enforce fail_open: false gates.
	hooksCfg := r.effectiveHooksConfig(turnCtx, cmd.OrgID, profile)
	hookEvent := HookEventBeforeTurn
	if !hadHistory || restoredFromTranscript {
		hookEvent = HookEventSessionStart
	}

	alreadyAdmitted := isRecovery && (cmd.HooksAdmitted || cmd.LastHarnessSeq > 0)
	var memoryContext string
	if alreadyAdmitted {
		memoryContext = cmd.MemoryContext
	} else {
		if hooksCfg != nil && len(hooksCfg.HooksForEvent(hookEvent)) > 0 {
			r.setLivePhase(cmd.ChatID, cmd.ID, "recalling_memory")
			r.publishRunEvent(cmd.ID, RunStreamEvent{
				Event: "phase",
				Data:  map[string]any{"phase": "recalling_memory"},
			})
			memoryContext, err = r.hookRunner.RunRecallHooks(turnCtx, hooksCfg, hookEvent, HookInput{
				OrgID:       cmd.OrgID,
				ThreadID:    cmd.ChatID,
				TurnID:      cmd.ID,
				ProfileSlug: profile.Slug,
				Principal:   principal,
				UserText:    cmd.MemberText,
				Metadata:    cmd.Metadata,
			})
			if err != nil {
				// Fail-closed hook rejected turn admission (or turn was cancelled during hooks).
				settlePreStreamErr(profile, actorUID, err.Error())
				return
			}
		}
		if preStreamCancelled() {
			settlePreStreamCancelled(profile, actorUID)
			return
		}
		if r.store != nil {
			_ = r.store.MarkTurnHooksAdmitted(turnCtx, cmd.ID, memoryContext)
		}
	}

	if preStreamCancelled() {
		settlePreStreamCancelled(profile, actorUID)
		return
	}
	if r.store != nil {
		if stopReq, _ := r.store.IsTurnStopRequested(turnCtx, cmd.ID); stopReq {
			turn.cancelRequested.Store(true)
			settlePreStreamCancelled(profile, actorUID)
			return
		}
	}

	turnInstructions := r.assembleTurnInstructions(turnCtx, cmd, memoryContext)
	protoAttachments := r.buildProtoAttachments(turnCtx, cmd.OrgID, cmd.AttachmentIDs, attachments)
	uploadURL := ""
	if r.cfg.HostedFilesBaseURL != "" {
		uploadURL = strings.TrimRight(r.cfg.HostedFilesBaseURL, "/") + "/" + url.PathEscape(cmd.ID)
	}

	startFrame := &harnesspb.StartTurn{
		TurnId:           cmd.ID,
		MessageId:        cmd.ID,
		UserText:         cmd.MemberText,
		Attachments:      protoAttachments,
		TurnInstructions: turnInstructions,
		ResumeAfterSeq:   cmd.LastHarnessSeq,
		Unattended:       cmd.Unattended,
		UploadUrl:        uploadURL,
		Metadata:         cmd.Metadata,
	}

	// 7. Execute bidirectional RunTurn stream (with automatic reconnect on transient drops).
	outcome, usage := r.runTurnStream(turn, turnNum, isRecovery, client, dialCtx, cfgReq, startFrame)
	if abandonOnShutdown() {
		return
	}

	// 8. If cancelled or failed, cascade cancellation to any active subagents before settling.
	if outcome.Failed || outcome.Interrupted {
		r.CancelSubagentsForChat(r.ctx, cmd.ChatID, "parent_turn_"+outcome.Status)
	}

	// 8b. Revoke ephemeral routine Actor binding BEFORE durable settlement so callers
	// polling command completion immediately observe fail-closed JWT revocation.
	if ephemeralRoutineActor {
		_ = r.store.RevokeActorBinding(r.ctx, actorUID)
		_ = r.subMgr.DeleteActor(r.ctx, r.cfg.Atespace, actorName)
	}

	// 9. Persist durable settlement (thread_events, agent_runs, usage_events, pending_memory, FinishCommand).
	var pendingMem *PendingMemoryRecord
	if !outcome.Failed && !outcome.Interrupted && hooksCfg != nil && len(hooksCfg.HooksForEvent(HookEventAfterTurn)) > 0 {
		profID := ""
		profSlug := ""
		if profile != nil {
			profID = profile.ID
			profSlug = profile.Slug
		}
		pendingMem = &PendingMemoryRecord{
			CommandID:   cmd.ID,
			DocumentID:  "turn:" + cmd.ID,
			Event:       HookEventAfterTurn,
			ProfileID:   profID,
			ProfileSlug: profSlug,
			Input: HookInput{
				OrgID:       cmd.OrgID,
				ThreadID:    cmd.ChatID,
				TurnID:      cmd.ID,
				ProfileSlug: profSlug,
				Principal:   principal,
				UserText:    cmd.MemberText,
				FinalText:   outcome.FinalText,
				Status:      outcome.Status,
				Metadata:    cmd.Metadata,
			},
		}
	}
	if !r.settleTurnWithStart(r.ctx, cmd, profile, actorUID, turnNum, turnStartedAt, outcome, usage, pendingMem) {
		return
	}

	// 9b. Arm idle suspension (executed in defer once activeByChat is cleared) when configured on the harness.
	if !ephemeralRoutineActor && actorName != "" && harness != nil && harness.IdleTimeoutSeconds > 0 {
		idleSuspendActor = actorName
		idleSuspendDelay = time.Duration(harness.IdleTimeoutSeconds) * r.idleUnit
	}

	// 10. Post-commit async actions: durable after_turn retain hooks, title generation, turnEnded callback.
	if pendingMem != nil {
		r.deliverPendingMemoryAsync(*pendingMem)
	}
	if !hadHistory && !outcome.Failed {
		r.spawn(func() {
			r.maybeNameThread(cmd)
		})
	}
	if r.onTurnEnded != nil && binding.Type != "routine" {
		title := ""
		if binding.Title != nil {
			title = *binding.Title
		}
		r.spawn(func() {
			r.onTurnEnded(r.ctx, cmd.OrgID, cmd.UserID, cmd.ChatID, title, outcome.Failed)
		})
	}
}

func (r *Runtime) runTurnStream(
	turn *activeTurn,
	turnNum int,
	isRecovery bool,
	client harnesspb.HarnessServiceClient,
	dialCtx context.Context,
	cfgReq *harnesspb.ConfigureSessionRequest,
	startReq *harnesspb.StartTurn,
) (turnOutcome, usageAccumulator) {
	var (
		usage            usageAccumulator
		lastSeq          = startReq.GetResumeAfterSeq()
		currentText      strings.Builder
		currentThinking  strings.Builder
		thinkingAllowed  = turn.harness == nil || turn.harness.Capabilities.HarnessID == "" || turn.harness.Capabilities.SupportsThinking
		stepIndex        = 0
		maxStep          = 0
		toolNames        = make(map[string]string)
		toolSteps        = make(map[string]int)
		completed        *harnesspb.TurnCompleted
		terminalSeq      uint64
		lastContextLimit int
		lastContextModel string
		streamErr        error
	)
	if turn.cmd != nil && turn.cmd.Usage != nil {
		usage = usageFromCheckpoint(turn.cmd.Usage)
	}
	// Once any durable transcript/control event fails to persist on this stream,
	// freeze last_harness_seq so subsequent frames cannot advance the replay cursor
	// past the unpersisted event.
	cursorFrozen := false
	checkpoint := func(seq uint64) {
		if seq > 0 && cursorFrozen {
			if usage.Known {
				r.recordCheckpoint(turn.ctx, turn.cmd.ID, 0, usage)
			}
			return
		}
		r.recordCheckpoint(turn.ctx, turn.cmd.ID, seq, usage)
	}
	finalStep := func() int {
		if maxStep > 0 {
			return maxStep + 1
		}
		return 0
	}

	openStream := func(resumeSeq uint64) (harnesspb.HarnessService_RunTurnClient, error) {
		if turn.cancelRequested.Load() || turn.ctx.Err() != nil {
			return nil, context.Canceled
		}
		stream, err := client.RunTurn(dialCtx)
		if err != nil {
			return nil, err
		}
		reqCopy := &harnesspb.StartTurn{
			TurnId:           startReq.GetTurnId(),
			MessageId:        startReq.GetMessageId(),
			UserText:         startReq.GetUserText(),
			Attachments:      startReq.GetAttachments(),
			TurnInstructions: startReq.GetTurnInstructions(),
			ResumeAfterSeq:   resumeSeq,
			Unattended:       startReq.GetUnattended(),
			UploadUrl:        startReq.GetUploadUrl(),
			Metadata:         startReq.GetMetadata(),
		}
		// Atomically check cancellation, clear pre-stream flag, bind stream, and send StartTurn
		// under sendMu so a concurrent cancelActiveTurn either aborts pre-stream (preventing
		// StartTurn) or sends CancelTurn strictly after StartTurn.
		turn.sendMu.Lock()
		if turn.cancelRequested.Load() || turn.ctx.Err() != nil {
			turn.sendMu.Unlock()
			_ = stream.CloseSend()
			return nil, context.Canceled
		}
		turn.provisioning.Store(false)
		turn.stream = stream
		if err := stream.Send(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_StartTurn{StartTurn: reqCopy},
		}); err != nil {
			turn.stream = nil
			turn.sendMu.Unlock()
			return nil, err
		}
		turn.sendMu.Unlock()
		return stream, nil
	}

	stream, err := openStream(lastSeq)
	if err != nil {
		if turn.cancelRequested.Load() || turn.ctx.Err() != nil {
			return turnOutcome{
				Status:      "cancelled",
				RunStatus:   "cancelled",
				Interrupted: true,
			}, usage
		}
		return turnOutcome{
			Status: "failed", RunStatus: "failed", Failed: true,
			ErrorMessage: fmt.Sprintf("open RunTurn stream: %v", err),
		}, usage
	}
	if isRecovery {
		r.restorePendingHITL(turn)
	}

	reconnectAttempts := 0
	backoff := r.cfg.StreamReconnectBaseBackoff

	for {
		frame, recvErr := stream.Recv()
		if recvErr != nil {
			if completed != nil {
				break
			}
			if turn.cancelRequested.Load() || turn.ctx.Err() != nil {
				return turnOutcome{
					Status:      "cancelled",
					RunStatus:   "cancelled",
					FinalText:   currentText.String(),
					Reasoning:   currentThinking.String(),
					FinalStep:   finalStep(),
					Interrupted: true,
				}, usage
			}
			// Transient disconnect before TurnCompleted: attempt automatic ResumeStream / RunTurn reconnect.
			if reconnectAttempts < r.cfg.StreamReconnectMaxAttempts {
				reconnectAttempts++
				r.logger.Warn("harness RunTurn stream dropped; reconnecting",
					"chat_id", turn.cmd.ChatID, "turn_id", turn.cmd.ID,
					"attempt", reconnectAttempts, "after_seq", lastSeq, "err", recvErr)

				if !sleepWithContext(turn.ctx, backoff) {
					return turnOutcome{Status: "cancelled", RunStatus: "cancelled", FinalStep: finalStep(), Interrupted: true}, usage
				}
				backoff = min(backoff*2, maxStreamReconnectBackoff)

				// Re-dial Actor & re-configure session if needed.
				if newClient, newCtx, derr := r.subMgr.DialHarness(turn.ctx, r.cfg.Atespace, turn.actorName); derr == nil {
					client = newClient
					dialCtx = r.withTraceMetadata(newCtx, turn.cmd.ID)
				}
				if status.Code(recvErr) == codes.FailedPrecondition {
					_, _ = client.ConfigureSession(dialCtx, cfgReq)
				}
				// Try read-only ResumeStream probe first if turn might already be settled,
				// otherwise re-attach bidirectional RunTurn with resume_after_seq.
				newStream, oerr := openStream(lastSeq)
				if oerr == nil {
					stream = newStream
					continue
				}
				streamErr = oerr
				continue
			}
			streamErr = recvErr
			break
		}

		seq := frame.GetSeq()
		if seq > 0 {
			if seq <= lastSeq {
				continue // exact-once deduplication
			}
			lastSeq = seq
		}

		// Successful non-duplicate receive resets reconnect counters.
		reconnectAttempts = 0
		backoff = r.cfg.StreamReconnectBaseBackoff

		switch ev := frame.GetEvent().(type) {
		case *harnesspb.ServerFrame_PhaseChanged:
			detail := ev.PhaseChanged.GetDetail()
			r.handleSubagentConsumedDetail(turn, detail)
			phase := TurnPhaseString(ev.PhaseChanged.GetPhase())
			if phase != "" {
				r.setLivePhase(turn.cmd.ChatID, turn.cmd.ID, phase)
				r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
					Seq:   seq,
					Event: "phase",
					Data:  map[string]any{"phase": phase, "detail": detail},
				})
			}

		case *harnesspb.ServerFrame_TextDelta:
			delta := ev.TextDelta.GetDelta()
			if delta != "" {
				r.setLivePhase(turn.cmd.ChatID, turn.cmd.ID, "working")
				currentText.WriteString(delta)
				r.appendLiveDelta(turn.cmd.ChatID, turn.cmd.ID, "delta", delta)
				r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
					Seq:   seq,
					Event: "text_delta",
					Data:  map[string]any{"part_id": ev.TextDelta.GetPartId(), "delta": delta},
				})
			}

		case *harnesspb.ServerFrame_ThinkingDelta:
			delta := ev.ThinkingDelta.GetDelta()
			if delta != "" && thinkingAllowed {
				r.setLivePhase(turn.cmd.ChatID, turn.cmd.ID, "working")
				currentThinking.WriteString(delta)
				r.appendLiveDelta(turn.cmd.ChatID, turn.cmd.ID, "thinking_delta", delta)
				r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
					Seq:   seq,
					Event: "thinking_delta",
					Data:  map[string]any{"part_id": ev.ThinkingDelta.GetPartId(), "delta": delta},
				})
			}

		case *harnesspb.ServerFrame_StepCommit:
			stepIndex++
			if stepIndex > maxStep {
				maxStep = stepIndex
			}
			stepID := ev.StepCommit.GetStepId()
			if stepID == "" {
				stepID = fmt.Sprintf("step-%d", stepIndex)
			}
			txt := currentText.String()
			thk := currentThinking.String()
			if txt != "" || thk != "" {
				if err := r.persistStepMessage(turn.ctx, turn.cmd, turnNum, stepIndex, stepID, thk, txt); err != nil {
					r.logger.Warn("failed to persist step_commit event; freezing replay cursor",
						"chat_id", turn.cmd.ChatID, "turn_id", turn.cmd.ID, "seq", seq, "err", err)
					cursorFrozen = true
				} else {
					currentText.Reset()
					currentThinking.Reset()
					r.resetLiveTextBuffers(turn.cmd.ChatID, turn.cmd.ID)
					checkpoint(seq)
				}
			} else {
				checkpoint(seq)
			}

		case *harnesspb.ServerFrame_ToolCallStarted:
			tc := ev.ToolCallStarted
			toolNames[tc.GetCallId()] = tc.GetToolName()
			toolStep := stepIndex
			if toolStep == 0 {
				toolStep = 1
			}
			if toolStep > maxStep {
				maxStep = toolStep
			}
			toolSteps[tc.GetCallId()] = toolStep
			argsJSON := canonicalArgsJSON(tc.GetArgumentsJson())
			persistErr := r.persistToolCallStarted(turn.ctx, turn.cmd, turnNum, toolStep, tc.GetCallId(), tc.GetToolName(), argsJSON)
			if r.streamSink != nil {
				r.streamSink.OnLiveToolStarted(turn.cmd.ChatID, turn.cmd.ID, tc.GetCallId(), tc.GetToolName(), argsJSON, toolExecutorFor(tc.GetToolName()))
			}
			r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
				Seq:   seq,
				Event: "tool_call",
				Data: map[string]any{
					"status":      "started",
					"call_id":     tc.GetCallId(),
					"tool_name":   tc.GetToolName(),
					"server_name": tc.GetServerName(),
					"arguments":   argsJSON,
				},
			})
			if persistErr != nil {
				r.logger.Warn("failed to persist tool_call started event; freezing replay cursor",
					"chat_id", turn.cmd.ChatID, "turn_id", turn.cmd.ID, "call_id", tc.GetCallId(), "seq", seq, "err", persistErr)
				cursorFrozen = true
			} else {
				checkpoint(seq)
			}

		case *harnesspb.ServerFrame_ToolCallCompleted:
			tc := ev.ToolCallCompleted
			name := toolNames[tc.GetCallId()]
			toolStep := toolSteps[tc.GetCallId()]
			if toolStep == 0 {
				toolStep = stepIndex
				if toolStep == 0 {
					toolStep = 1
				}
			}
			persistErr := r.persistToolCallCompleted(turn.ctx, turn.cmd, turnNum, toolStep, tc.GetCallId(), name, tc.GetResultSummary(), tc.GetIsError())
			if r.streamSink != nil {
				r.streamSink.OnLiveToolCompleted(turn.cmd.ChatID, turn.cmd.ID, tc.GetCallId(), name, tc.GetResultSummary(), tc.GetIsError())
			}
			r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
				Seq:   seq,
				Event: "tool_call",
				Data: map[string]any{
					"status":         "completed",
					"call_id":        tc.GetCallId(),
					"tool_name":      name,
					"is_error":       tc.GetIsError(),
					"result_summary": tc.GetResultSummary(),
					"duration_ms":    tc.GetDurationMs(),
				},
			})
			if persistErr != nil {
				r.logger.Warn("failed to persist tool_call completed event; freezing replay cursor",
					"chat_id", turn.cmd.ChatID, "turn_id", turn.cmd.ID, "call_id", tc.GetCallId(), "seq", seq, "err", persistErr)
				cursorFrozen = true
			} else {
				checkpoint(seq)
			}

		case *harnesspb.ServerFrame_ApprovalRequest:
			if r.handleApprovalRequest(turn, ev.ApprovalRequest, turn.cmd.ChatID, "") {
				checkpoint(seq)
			} else {
				cursorFrozen = true
			}

		case *harnesspb.ServerFrame_AskUserRequest:
			if r.handleAskUserRequest(turn, ev.AskUserRequest) {
				checkpoint(seq)
			} else {
				cursorFrozen = true
			}

		case *harnesspb.ServerFrame_SpawnSubagentRequest:
			if r.handleSpawnSubagent(turn, ev.SpawnSubagentRequest) {
				checkpoint(seq)
			} else {
				cursorFrozen = true
			}

		case *harnesspb.ServerFrame_SteerSubagentRequest:
			r.handleHarnessSteerSubagent(turn.ctx, turn, ev.SteerSubagentRequest)

		case *harnesspb.ServerFrame_CancelSubagentRequest:
			r.handleHarnessCancelSubagent(turn.ctx, turn, ev.CancelSubagentRequest)

		case *harnesspb.ServerFrame_ContextOccupancy:
			occ := ev.ContextOccupancy
			sessID := occ.GetSessionId()
			if sessID == "" {
				sessID = turn.actorUID
			}
			if occ.GetContextLimit() > 0 {
				lastContextLimit = int(occ.GetContextLimit())
			}
			if m := strings.TrimSpace(occ.GetModel()); m != "" {
				lastContextModel = m
			}
			_ = r.store.UpdateChatContextOccupancy(
				turn.ctx, turn.cmd.ChatID, sessID,
				int(occ.GetOccupiedTokens()), int(occ.GetContextLimit()), occ.GetModel(),
			)

		case *harnesspb.ServerFrame_UsageReport:
			if usage.addAtSeq(seq, ev.UsageReport) {
				// Persist accumulated usage (with UsageSeq deduplication watermark) WITHOUT
				// advancing last_harness_seq so any pending uncommitted TextDelta/ThinkingDelta
				// frames prior to StepCommit are still replayed cleanly after a crash.
				checkpoint(0)
				r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
					Seq:   seq,
					Event: "usage",
					Data: map[string]any{
						"input_tokens":     ev.UsageReport.GetInputTokens(),
						"output_tokens":    ev.UsageReport.GetOutputTokens(),
						"cached_tokens":    ev.UsageReport.GetCachedTokens(),
						"reasoning_tokens": ev.UsageReport.GetReasoningTokens(),
						"model":            ev.UsageReport.GetModel(),
						"cost_micros":      ev.UsageReport.GetCostMicros(),
					},
				})
			}

		case *harnesspb.ServerFrame_ArtifactEmitted:
			if art := ev.ArtifactEmitted.GetArtifact(); art != nil {
				r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
					Seq:   seq,
					Event: "artifact",
					Data: map[string]any{
						"artifact_id":   art.GetArtifactId(),
						"filename":      art.GetFilename(),
						"content_type":  art.GetContentType(),
						"size_bytes":    art.GetSizeBytes(),
						"attachment_id": art.GetAttachmentId(),
						"download_url":  art.GetDownloadUrl(),
					},
				})
			}

		case *harnesspb.ServerFrame_CompactionCompleted:
			comp := ev.CompactionCompleted
			if comp != nil && comp.GetCompacted() {
				if r.persistAutoCompaction(turn, seq, comp, lastContextLimit, lastContextModel) {
					checkpoint(seq)
				} else {
					cursorFrozen = true
				}
			} else {
				checkpoint(seq)
			}

		case *harnesspb.ServerFrame_TurnCompleted:
			// Defer advancing last_harness_seq past the terminal frame until
			// settleTurnWithStart commits durably so a restart right before
			// settlement replays TurnCompleted cleanly instead of hitting EOF.
			terminalSeq = seq
			completed = ev.TurnCompleted
		}

		if completed != nil {
			break
		}
	}

	if completed == nil {
		if turn.cancelRequested.Load() {
			return turnOutcome{
				Status: "cancelled", RunStatus: "cancelled",
				FinalText: currentText.String(), Reasoning: currentThinking.String(),
				FinalStep:   finalStep(),
				Interrupted: true,
			}, usage
		}
		errMsg := "harness stream closed without TurnCompleted"
		if streamErr != nil {
			errMsg = streamErr.Error()
		}
		return turnOutcome{
			Status: "failed", RunStatus: "failed", Failed: true,
			FinalText: currentText.String(), Reasoning: currentThinking.String(),
			FinalStep:    finalStep(),
			ErrorMessage: errMsg,
		}, usage
	}

	finalText := completed.GetFinalText()
	if finalText == "" {
		finalText = currentText.String()
	}

	out := turnOutcome{
		Status:       "completed",
		RunStatus:    "succeeded",
		FinalText:    finalText,
		Reasoning:    currentThinking.String(),
		FinalStep:    finalStep(),
		ErrorCode:    completed.GetErrorCode(),
		ErrorMessage: completed.GetErrorMessage(),
		TerminalSeq:  terminalSeq,
	}
	switch completed.GetStatus() {
	case harnesspb.TurnStatus_TURN_STATUS_CANCELLED:
		out.Status = "cancelled"
		out.RunStatus = "cancelled"
		out.Interrupted = true
	case harnesspb.TurnStatus_TURN_STATUS_FAILED:
		out.Status = "failed"
		out.RunStatus = "failed"
		out.Failed = true
		if out.ErrorMessage == "" {
			out.ErrorMessage = "turn failed"
		}
	}

	r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
		Seq:   lastSeq + 1,
		Event: "completed",
		Data: map[string]any{
			"status":        out.Status,
			"final_text":    out.FinalText,
			"error_code":    out.ErrorCode,
			"error_message": out.ErrorMessage,
		},
	})
	return out, usage
}

// ============================================================================
// HITL Approvals & AskUser Handlers
// ============================================================================

func canonicalApprovalArgs(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = "{}"
	}
	var parsed any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err == nil {
		if canonical, hash, err := machines.ArgsHash(parsed); err == nil {
			return canonical, hash
		}
	}
	canonical := canonicalArgsJSON(trimmed)
	return canonical, hashArguments(canonical)
}

func (r *Runtime) handleApprovalRequest(
	turn *activeTurn,
	req *harnesspb.ApprovalRequest,
	surfaceChatID string,
	subagentRole string,
) bool {
	if req == nil {
		return true
	}
	approvalID := req.GetApprovalId()
	rawCallID := req.GetCallId()
	if rawCallID == "" {
		rawCallID = approvalID
	}
	if approvalID == "" {
		approvalID = rawCallID
	}
	// Scope durable call_id to the originating turn/command so repeated harness
	// call IDs (e.g. "call_1") across turns or concurrent subagents never collide
	// with earlier settled decisions in thread_events / dispatch_approvals.
	callID := scopedApprovalCallID(turn.cmd, rawCallID)
	if turn.hasPendingApproval(callID) || turn.hasPendingApproval(approvalID) {
		return true
	}
	toolName := req.GetToolName()
	argsJSON, argsHash := canonicalApprovalArgs(req.GetArgumentsJson())

	sendDecision := func(approved bool, reason, modifiedArgs string) {
		_ = turn.sendFrame(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_ApprovalDecision{
				ApprovalDecision: &harnesspb.ApprovalDecision{
					ApprovalId:       approvalID,
					Approved:         approved,
					Reason:           reason,
					ModifiedArgsJson: modifiedArgs,
				},
			},
		})
	}

	persistApprovalReceipt := func(approved bool, reason string) error {
		receiptCallID := callID
		reqEventID := RuntimeEventID("approval-request:" + surfaceChatID + ":" + receiptCallID)
		payload := map[string]any{
			"type":        "approval_request",
			"approval_id": approvalID,
			"call_id":     receiptCallID,
			"name":        toolName,
			"server_name": req.GetServerName(),
			"arguments":   argsJSON,
			"args_hash":   argsHash,
			"reason":      req.GetReason(),
		}
		if turn.cmd != nil && turn.cmd.MachineBinding != nil {
			payload["project_id"] = turn.cmd.MachineBinding.ProjectID
			payload["machine_id"] = turn.cmd.MachineBinding.MachineID
			payload["folder_path"] = turn.cmd.MachineBinding.FolderPath
		}
		if turn.subagentRunID != "" {
			payload["subagent_run_id"] = turn.subagentRunID
			payload["subagent_role"] = subagentRole
		}
		if r.threadsStore != nil {
			if _, _, err := r.threadsStore.AppendEvent(turn.ctx, surfaceChatID, reqEventID, "approval_request", payload); err != nil {
				return err
			}
			var reasonPtr *string
			if trimmed := strings.TrimSpace(reason); trimmed != "" {
				reasonPtr = &trimmed
			}
			if _, _, err := r.threadsStore.SettleApproval(turn.ctx, surfaceChatID, receiptCallID, func(_ bool) threads.ApprovalDecision {
				return threads.ApprovalDecision{
					CallID:   receiptCallID,
					Approved: approved,
					Expired:  false,
					Reason:   reasonPtr,
				}
			}); err != nil {
				return err
			}
		}
		if r.store != nil && turn.cmd != nil {
			orgID := turn.cmd.OrgID
			chatID := surfaceChatID
			runID := turn.cmd.ID
			var actorPtr, subPtr *string
			if turn.actorUID != "" {
				a := turn.actorUID
				actorPtr = &a
			}
			if turn.subagentRunID != "" {
				s := turn.subagentRunID
				subPtr = &s
			}
			if _, err := r.store.CreateDispatchApproval(turn.ctx, DispatchApprovalRow{
				RequestEventID: reqEventID,
				OrgID:          &orgID,
				ChatID:         &chatID,
				RuntimeRunID:   &runID,
				ActorUID:       actorPtr,
				SubagentRunID:  subPtr,
				ToolName:       toolName,
				ArgumentsHash:  argsHash,
				Approved:       approved,
				Reason:         reason,
			}); err != nil {
				return err
			}
			if approved && !r.isServerConsumedApprovalTool(turn.ctx, turn.cmd.OrgID, req.GetServerName(), toolName) {
				_, _ = r.store.ClaimDispatchApproval(turn.ctx, reqEventID)
			}
		}
		return nil
	}

	// 1. Static ExecPolicy forbids take absolute precedence.
	if r.execPolicy != nil {
		if shellCmd := extractShellCommand(argsJSON); shellCmd != "" {
			if dec := r.execPolicy.EvaluateCommand(shellCmd); dec.Kind == machines.DecisionDeny {
				reason := dec.Reason
				if reason == "" {
					reason = "forbidden by exec policy"
				}
				sendDecision(false, reason, "")
				return true
			}
		}
	}

	// 2. Resolve effective approval mode so explicit deny policies cannot be bypassed.
	var policy *threads.EffectiveApprovalPolicy
	if r.threadsStore != nil {
		policy, _ = r.threadsStore.ApprovalPolicyOf(turn.ctx, surfaceChatID)
	}
	mode := strings.ToLower(strings.TrimSpace(EffectiveApprovalMode(policy, toolName)))
	if mode == "never" || mode == "deny" {
		reason := "denied by approval policy"
		if err := persistApprovalReceipt(false, reason); err != nil {
			r.logger.Warn("failed to persist deny approval receipt", "chat_id", surfaceChatID, "tool", toolName, "err", err)
			return false
		}
		sendDecision(false, reason, "")
		return true
	}

	// 3. App read-only auto-allow classifier.
	if r.appClassifier != nil && toolName == "app_call_function" {
		var m map[string]any
		if json.Unmarshal([]byte(argsJSON), &m) == nil {
			appID, _ := m["app_id"].(string)
			fnName, _ := m["function"].(string)
			if appID != "" && fnName != "" {
				if info, err := r.appClassifier(turn.ctx, turn.cmd.OrgID, turn.cmd.UserID, appID, fnName); err == nil && info.ReadOnlyAutoAllow && !info.AlwaysAsk {
					sendDecision(true, "read-only app function auto-approved", "")
					return true
				}
			}
		}
	}

	// 4. Evaluate explicit allow policy or approval judge before interactive HITL fallback.
	switch mode {
	case "full_access", "allow":
		reason := "auto-approved by approval policy"
		if err := persistApprovalReceipt(true, reason); err != nil {
			r.logger.Warn("failed to persist auto-approval receipt; denying fail-closed", "chat_id", surfaceChatID, "tool", toolName, "err", err)
			sendDecision(false, "failed to persist approval receipt", "")
			return true
		}
		sendDecision(true, reason, "")
		return true

	case "approve_for_me":
		var verdict *JudgeVerdict
		var err error
		policyPrompt := r.approvalPolicyPrompt(turn.ctx, turn.cmd.OrgID)
		if r.approvalJudge != nil {
			verdict, err = r.approvalJudge(turn.ctx, toolName, argsJSON, policyPrompt, r.traceparentFor(turn.cmd.ID))
		} else if r.cfg.ApprovalJudgeModel != nil {
			judgeClient := r.gatewayModelHTTPClient(r.cfg.ApprovalJudgeModel.URL, approvalJudgeTimeout, true, gateway.CallerIdentity{
				OrgID:  turn.cmd.OrgID,
				UserID: turn.cmd.UserID,
				Email:  turn.principal.Email,
				Role:   turn.principal.Role,
				Teams:  turn.principal.Teams,
				Roles:  turn.principal.OIDCRoles,
			})
			verdict, err = JudgeToolApproval(turn.ctx, r.cfg.ApprovalJudgeModel, judgeClient, toolName, argsJSON, policyPrompt, r.traceparentFor(turn.cmd.ID))
		}
		if err == nil && verdict != nil && verdict.Approve {
			if err := persistApprovalReceipt(true, verdict.Reason); err != nil {
				r.logger.Warn("failed to persist judge approval receipt; denying fail-closed", "chat_id", surfaceChatID, "tool", toolName, "err", err)
				sendDecision(false, "failed to persist approval receipt", "")
				return true
			}
			sendDecision(true, verdict.Reason, "")
			return true
		}
	}

	// 5. Unattended execution (routines, async subagents, client_credentials runs): never block!
	if turn.cmd.Unattended {
		sendDecision(false, "unattended_execution_requires_human_approval", "")
		return true
	}

	// 6. Interactive HITL pause: register waiter BEFORE persisting/publishing so an immediate
	// ResolveApproval call never races ahead of pending approval registration.
	reqEventID := RuntimeEventID("approval-request:" + surfaceChatID + ":" + callID)
	pending := &pendingApproval{
		approvalID:     approvalID,
		callID:         callID,
		requestEventID: reqEventID,
		toolName:       toolName,
		argsJSON:       argsJSON,
		ch:             make(chan recordedApprovalDecision, 1),
	}
	turn.registerApproval(pending)

	payload := map[string]any{
		"type":        "approval_request",
		"approval_id": approvalID,
		"call_id":     callID,
		"name":        toolName,
		"server_name": req.GetServerName(),
		"arguments":   argsJSON,
		"args_hash":   argsHash,
		"reason":      req.GetReason(),
	}
	if turn.cmd != nil && turn.cmd.MachineBinding != nil {
		payload["project_id"] = turn.cmd.MachineBinding.ProjectID
		payload["machine_id"] = turn.cmd.MachineBinding.MachineID
		payload["folder_path"] = turn.cmd.MachineBinding.FolderPath
	}
	if turn.subagentRunID != "" {
		payload["subagent_run_id"] = turn.subagentRunID
		payload["subagent_role"] = subagentRole
	}
	if r.threadsStore != nil {
		if _, _, err := r.threadsStore.AppendEvent(turn.ctx, surfaceChatID, reqEventID, "approval_request", payload); err != nil {
			turn.unregisterApproval(pending)
			r.logger.Warn("failed to persist approval_request event; deferring replay cursor", "chat_id", surfaceChatID, "call_id", callID, "err", err)
			return false
		}
	}
	orgID := turn.cmd.OrgID
	chatID := surfaceChatID
	runID := turn.cmd.ID
	var actorPtr, subPtr *string
	if turn.actorUID != "" {
		a := turn.actorUID
		actorPtr = &a
	}
	if turn.subagentRunID != "" {
		s := turn.subagentRunID
		subPtr = &s
	}
	if _, err := r.store.CreateDispatchApproval(turn.ctx, DispatchApprovalRow{
		RequestEventID: reqEventID,
		OrgID:          &orgID,
		ChatID:         &chatID,
		RuntimeRunID:   &runID,
		ActorUID:       actorPtr,
		SubagentRunID:  subPtr,
		ToolName:       toolName,
		ArgumentsHash:  argsHash,
		Approved:       false,
		Reason:         req.GetReason(),
	}); err != nil {
		turn.unregisterApproval(pending)
		r.logger.Warn("failed to persist dispatch_approvals row; deferring replay cursor", "chat_id", surfaceChatID, "call_id", callID, "err", err)
		return false
	}

	r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
		Event: "approval_request",
		Data: map[string]any{
			"approval_id": approvalID,
			"call_id":     callID,
			"tool_name":   toolName,
			"arguments":   argsJSON,
		},
	})
	r.setLivePhase(surfaceChatID, turn.cmd.ID, "waiting_approval")

	turn.waitersWG.Add(1)
	go func() {
		defer turn.waitersWG.Done()
		defer turn.unregisterApproval(pending)
		select {
		case dec := <-pending.ch:
			if r.store != nil {
				_, _ = r.store.ResolveDispatchApproval(context.Background(), reqEventID, dec.Approved, nil, dec.Reason)
				if dec.Approved && strings.TrimSpace(dec.ModifiedArgsJSON) != "" {
					_, modHash := canonicalApprovalArgs(dec.ModifiedArgsJSON)
					_ = r.store.UpdateDispatchApprovalArgsHash(context.Background(), reqEventID, modHash)
				}
				if dec.Approved && !r.isServerConsumedApprovalTool(context.Background(), turn.cmd.OrgID, req.GetServerName(), toolName) {
					_, _ = r.store.ClaimDispatchApproval(context.Background(), reqEventID)
				}
				if turn.subagentRunID != "" {
					_ = r.store.UpdateSubagentStatus(context.Background(), turn.subagentRunID, "running")
				}
			}
			r.setLivePhase(surfaceChatID, turn.cmd.ID, "working")
			sendDecision(dec.Approved, dec.Reason, dec.ModifiedArgsJSON)
		case <-turn.ctx.Done():
			sendDecision(false, "turn_cancelled", "")
		}
	}()
	return true
}

func (r *Runtime) handleAskUserRequest(turn *activeTurn, req *harnesspb.AskUserRequest) bool {
	if req == nil {
		return true
	}
	qID := req.GetQuestionId()
	if qID == "" {
		qID = crypto.UUIDv7()
	}
	if turn.cmd.Unattended {
		_ = turn.sendFrame(&harnesspb.ClientFrame{
			Frame: &harnesspb.ClientFrame_AskUserResponse{
				AskUserResponse: &harnesspb.AskUserResponse{
					QuestionId: qID,
					Dismissed:  true,
				},
			},
		})
		return true
	}

	reqID := RuntimeEventID("question:" + turn.cmd.ID + ":" + qID)
	if turn.hasPendingQuestion(qID) || turn.hasPendingQuestion(reqID) {
		return true
	}
	pending := &pendingQuestion{
		questionID: qID,
		requestID:  reqID,
		items:      req.GetQuestions(),
		ch:         make(chan [][]string, 1),
	}
	turn.registerQuestion(pending)

	questions := make([]map[string]any, 0, len(req.GetQuestions()))
	for _, item := range req.GetQuestions() {
		choices := make([]string, 0, len(item.GetOptions()))
		opts := make([]map[string]string, 0, len(item.GetOptions()))
		for _, o := range item.GetOptions() {
			label := o.GetLabel()
			if label != "" {
				choices = append(choices, label)
			}
			opts = append(opts, map[string]string{
				"label":       label,
				"description": o.GetDescription(),
			})
		}
		questions = append(questions, map[string]any{
			"key":          item.GetKey(),
			"header":       item.GetHeader(),
			"question":     item.GetPrompt(),
			"choices":      choices,
			"multiple":     item.GetMultiSelect(),
			"multi_select": item.GetMultiSelect(),
			"options":      opts,
		})
	}
	if r.threadsStore != nil {
		if _, _, err := r.threadsStore.AppendEvent(turn.ctx, turn.cmd.ChatID, reqID, "question_request", map[string]any{
			"type":        "question_request",
			"request_id":  reqID,
			"question_id": qID,
			"questions":   questions,
		}); err != nil {
			turn.unregisterQuestion(pending)
			r.logger.Warn("failed to persist question_request event; deferring replay cursor", "chat_id", turn.cmd.ChatID, "question_id", qID, "err", err)
			return false
		}
	}
	r.setLivePhase(turn.cmd.ChatID, turn.cmd.ID, "waiting_user")

	turn.waitersWG.Add(1)
	go func() {
		defer turn.waitersWG.Done()
		defer turn.unregisterQuestion(pending)
		select {
		case answers := <-pending.ch:
			ansMap := make(map[string]*harnesspb.AnswerList, len(answers))
			for i, vals := range answers {
				key := strconv.Itoa(i)
				if i < len(pending.items) && strings.TrimSpace(pending.items[i].GetKey()) != "" {
					key = pending.items[i].GetKey()
				}
				ansMap[key] = &harnesspb.AnswerList{Values: vals}
			}
			r.setLivePhase(turn.cmd.ChatID, turn.cmd.ID, "working")
			_ = turn.sendFrame(&harnesspb.ClientFrame{
				Frame: &harnesspb.ClientFrame_AskUserResponse{
					AskUserResponse: &harnesspb.AskUserResponse{
						QuestionId: qID,
						Answers:    ansMap,
					},
				},
			})
		case <-turn.ctx.Done():
			_ = turn.sendFrame(&harnesspb.ClientFrame{
				Frame: &harnesspb.ClientFrame_AskUserResponse{
					AskUserResponse: &harnesspb.AskUserResponse{
						QuestionId: qID,
						Dismissed:  true,
					},
				},
			})
		}
	}()
	return true
}

// ============================================================================
// Substrate Actor Provisioning, Recovery, & Session Configuration
// ============================================================================

func (r *Runtime) buildTemplateSpec(harness *HarnessRow, profile *ProfileRow, isSubagent bool) substrate.TemplateSpec {
	fidelity := substrate.SnapshotFidelityVolumes
	disableGolden := false
	switch strings.ToLower(strings.TrimSpace(harness.SnapshotFidelity)) {
	case "memory":
		fidelity = substrate.SnapshotFidelityMemory
	case "disk", "rootfs":
		fidelity = substrate.SnapshotFidelityRootfs
	case "none":
		fidelity = substrate.SnapshotFidelityVolumes
		disableGolden = true
	default:
		fidelity = substrate.SnapshotFidelityVolumes
	}
	if isSubagent {
		fidelity = substrate.SnapshotFidelityVolumes
		disableGolden = true
	}

	env := make(map[string]string, len(harness.DefaultEnv)+3)
	for k, v := range harness.DefaultEnv {
		env[k] = v
	}
	// Mandatory v0.9 subagent/memory containment environment variables.
	if _, ok := env["RLM_MAX_DEPTH"]; !ok && len(env) < substrate.MaxEnvVars {
		env["RLM_MAX_DEPTH"] = "0"
	}
	if _, ok := env["CLAUDE_CODE_DISABLE_BACKGROUND_TASKS"]; !ok && len(env) < substrate.MaxEnvVars {
		env["CLAUDE_CODE_DISABLE_BACKGROUND_TASKS"] = "1"
	}
	if _, ok := env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"]; !ok && len(env) < substrate.MaxEnvVars {
		env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
	}

	var selector map[string]string
	if strings.TrimSpace(harness.WorkerPool) != "" && harness.WorkerPool != DefaultWorkerPool {
		selector = map[string]string{"pool": harness.WorkerPool}
	}

	includeMITM := profile != nil && (profile.EgressProfile.IncludeMITMCert || len(profile.EgressProfile.HTTPSAllowlist) > 0)

	return substrate.TemplateSpec{
		Atespace:               r.cfg.Atespace,
		HarnessName:            harness.Slug,
		Image:                  harness.ImageRef,
		Env:                    env,
		CPUMillicores:          int64(harness.DefaultCPUMillicores),
		MemoryBytes:            harness.DefaultMemoryBytes,
		WorkerSelector:         selector,
		WakeupProbePath:        harness.WakeupProbePath,
		WakeupProbePort:        int32(harness.WakeupProbePort),
		PreferredFidelity:      fidelity,
		DisableGoldenSnapshot:  disableGolden,
		IncludeMITMTrustBundle: includeMITM,
	}
}

func (r *Runtime) buildEgressPolicy(profile *ProfileRow) (*ateapipb.EgressPolicy, error) {
	var extra []*ateapipb.EgressRule
	if profile != nil {
		if len(profile.EgressProfile.HTTPSAllowlist) > 0 {
			extra = append(extra, substrate.NewHTTPSRule(canonicalHostnames(profile.EgressProfile.HTTPSAllowlist)))
		}
		if len(profile.EgressProfile.TLSAllowlist) > 0 {
			extra = append(extra, substrate.NewTLSPassthroughRule(canonicalHostnames(profile.EgressProfile.TLSAllowlist)))
		}
	}
	return substrate.BuildDefaultGuildEgressPolicy(
		r.cfg.Atespace,
		r.cfg.GatewayHost, r.cfg.GatewayPort,
		r.cfg.ServerHost, r.cfg.ServerPort,
		extra,
	)
}

func canonicalHostnames(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
		if h == "" {
			continue
		}
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

func canonicalRoles(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		r := strings.TrimSpace(raw)
		if r == "" {
			continue
		}
		if _, dup := seen[r]; dup {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

func egressPolicyHash(policy *ateapipb.EgressPolicy) string {
	if policy == nil {
		return ""
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(policy)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (r *Runtime) ensureThreadActor(
	ctx context.Context,
	binding *ChatBinding,
	profile *ProfileRow,
	harness *HarnessRow,
	principal PrincipalInfo,
) (actorUID, actorName string, restored bool, err error) {
	atespace := r.cfg.Atespace
	replaced := false
	tmplSpec := r.buildTemplateSpec(harness, profile, false)
	wantTemplateName := tmplSpec.TemplateName()
	egressPolicy, err := r.buildEgressPolicy(profile)
	if err != nil {
		return "", "", false, fmt.Errorf("build egress policy: %w", err)
	}
	wantEgressHash := egressPolicyHash(egressPolicy)
	allowlist, denylist := effectiveMCPToolPolicy(profile.MCPPolicy)

	// 1. Try to reuse active Substrate Actor bound to this Thread, validating that its
	// immutable provisioning configuration (ActorTemplate, profile binding, egress policy,
	// allowlist, denylist) still matches the resolved Harness & Profile.
	if binding.ActiveActorUID != nil && *binding.ActiveActorUID != "" &&
		binding.ActiveActorName != nil && *binding.ActiveActorName != "" {
		existingUID := *binding.ActiveActorUID
		existingName := *binding.ActiveActorName

		info, gerr := r.subMgr.GetActor(ctx, atespace, existingName)
		if gerr == nil && info != nil {
			activeBinding, _ := r.store.GetActiveByUID(ctx, existingUID)
			rolesMatch := true
			if activeBinding != nil && (activeBinding.PrincipalKind != "human" || principal.PrincipalKind != "human") {
				rolesMatch = activeBinding.PrincipalKind == principal.PrincipalKind &&
					activeBinding.Role == principal.Role &&
					slices.Equal(canonicalRoles(activeBinding.OIDCRoles), canonicalRoles(principal.OIDCRoles))
			}
			configMatches := activeBinding != nil &&
				info.TemplateName == wantTemplateName &&
				activeBinding.ProfileID != nil && *activeBinding.ProfileID == profile.ID &&
				activeBinding.EgressPolicyHash == wantEgressHash &&
				slices.Equal(activeBinding.ToolAllowlist, allowlist) &&
				slices.Equal(activeBinding.ToolDenylist, denylist) &&
				rolesMatch
			if configMatches {
				switch info.State {
				case ateapipb.ActorState_ACTOR_STATE_RUNNING:
					return existingUID, existingName, false, nil
				case ateapipb.ActorState_ACTOR_STATE_SUSPENDED:
					if _, rerr := r.subMgr.ResumeActor(ctx, atespace, existingName); rerr == nil {
						return existingUID, existingName, false, nil
					}
				case ateapipb.ActorState_ACTOR_STATE_CRASHED:
					r.logger.Warn("thread actor is crashed; attempting RevertActor + ResumeActor",
						"chat_id", binding.ChatID, "actor", existingName, "crash", info.CrashMessage)
					if revErr := r.subMgr.RevertActor(ctx, atespace, existingName); revErr == nil {
						if _, rerr := r.subMgr.ResumeActor(ctx, atespace, existingName); rerr == nil {
							return existingUID, existingName, false, nil
						}
					}
				}
			} else {
				r.logger.Info("replacing thread actor because provisioning configuration changed",
					"chat_id", binding.ChatID, "actor", existingName,
					"existing_template", info.TemplateName, "want_template", wantTemplateName)
			}
			// Actor could not recover or provisioning config drifted: flush on_session_end
			// before tearing down and replacing the persistent Actor cleanly.
			r.dispatchSessionEnd(ctx, binding, profile, principal, existingUID, "actor_retired")
			_ = r.store.RevokeActorBinding(ctx, existingUID)
			_ = r.subMgr.DeleteActor(ctx, atespace, existingName)
			_ = r.store.ClearChatActor(ctx, binding.ChatID)
			replaced = true
		} else if gerr != nil && !isSubstrateNotFound(gerr) {
			// Transient/non-NotFound Substrate lookup failure (e.g. Unavailable, DeadlineExceeded):
			// preserve the existing persistent Actor binding and credentials intact.
			return "", "", false, fmt.Errorf("lookup existing thread actor %q: %w", existingName, gerr)
		} else {
			// Actor confirmed NotFound upstream: flush on_session_end, revoke stale binding, and provision fresh Actor.
			r.dispatchSessionEnd(ctx, binding, profile, principal, existingUID, "actor_retired")
			_ = r.store.RevokeActorBinding(ctx, existingUID)
			_ = r.store.ClearChatActor(ctx, binding.ChatID)
			replaced = true
		}
	}

	// 2. Ensure Atespace and immutable content-addressed ActorTemplate.
	if err := r.ensureAtespace(ctx); err != nil {
		return "", "", false, err
	}
	tmplName, err := r.subMgr.EnsureActorTemplate(ctx, tmplSpec)
	if err != nil {
		return "", "", false, fmt.Errorf("ensure actor template: %w", err)
	}

	// 3. ProvisionActor: persist actor_bindings inside OnCreated BEFORE egress & ResumeActor!
	var userPtr *string
	if crypto.IsUUID(principal.UserID) {
		u := principal.UserID
		userPtr = &u
	}
	chatIDCopy := binding.ChatID
	profIDCopy := profile.ID

	var createdActorUID string
	var chatBound bool
	handle, err := r.subMgr.ProvisionActor(ctx, substrate.ActorSpec{
		Atespace:     atespace,
		NamePrefix:   substrate.DefaultActorNamePrefix,
		TemplateName: tmplName,
		EgressPolicy: egressPolicy,
		OnCreated: func(cbCtx context.Context, h *substrate.ActorHandle) error {
			if _, cerr := r.store.CreateActorBinding(cbCtx, ActorBindingRow{
				ActorUID:         h.UID,
				Atespace:         h.Atespace,
				ActorName:        h.Name,
				OrgID:            binding.OrgID,
				UserID:           userPtr,
				PrincipalKind:    principal.PrincipalKind,
				Email:            principal.Email,
				Role:             principal.Role,
				OIDCRoles:        principal.OIDCRoles,
				ChatID:           &chatIDCopy,
				ProfileID:        &profIDCopy,
				ToolAllowlist:    allowlist,
				ToolDenylist:     denylist,
				EgressPolicyHash: wantEgressHash,
			}); cerr != nil {
				return cerr
			}
			createdActorUID = h.UID
			if cerr := r.store.BindChatActor(cbCtx, binding.ChatID, profile.ID, h.UID, h.Name); cerr != nil {
				return cerr
			}
			chatBound = true
			return nil
		},
	})
	if err != nil {
		if createdActorUID != "" {
			cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = r.store.RevokeActorBinding(cleanCtx, createdActorUID)
			if chatBound {
				_ = r.store.ClearChatActor(cleanCtx, binding.ChatID)
			}
			cleanCancel()
		}
		return "", "", false, err
	}

	if replaced && r.threadsStore != nil {
		if _, ins, rerr := r.threadsStore.RecordSessionRestored(ctx, binding.ChatID, handle.UID); rerr == nil && ins {
			restored = true
		}
	}
	return handle.UID, handle.Name, restored, nil
}

// ensureRoutineActor reuses the active routine Actor bound to a run Thread when a
// recovered unfinished turn resumes it. If the bound Actor is missing, crashed past
// recovery, or its provisioning configuration drifted, it revokes the stale binding
// and provisions a fresh ephemeral routine Actor for the turn.
func (r *Runtime) ensureRoutineActor(
	ctx context.Context,
	binding *ChatBinding,
	profile *ProfileRow,
	harness *HarnessRow,
	principal PrincipalInfo,
) (actorUID, actorName string, err error) {
	activeBinding, berr := r.store.GetActiveByChat(ctx, binding.ChatID)
	if berr != nil {
		return "", "", fmt.Errorf("load routine actor binding: %w", berr)
	}
	if activeBinding != nil {
		uid, name, ok, rerr := r.recoverEphemeralActor(ctx, binding, profile, harness, principal, activeBinding)
		if rerr != nil {
			return "", "", rerr
		}
		if ok {
			return uid, name, nil
		}
	}
	return r.provisionEphemeralActor(ctx, binding, profile, harness, principal, "routine")
}

// ensureEphemeralRecoveryActor reuses the surviving ephemeral Actor of a recovered
// unattended turn on a non-routine Thread whose Profile differs from the Thread's
// bound Profile. The lookup is scoped to the override Profile, so it never touches
// the Thread's personal Actor. A missing, unrecoverable or drifted Actor is revoked
// and replaced.
func (r *Runtime) ensureEphemeralRecoveryActor(
	ctx context.Context,
	binding *ChatBinding,
	profile *ProfileRow,
	harness *HarnessRow,
	principal PrincipalInfo,
) (actorUID, actorName string, err error) {
	activeBinding, berr := r.store.GetActiveByChatProfile(ctx, binding.ChatID, profile.ID)
	if berr != nil {
		return "", "", fmt.Errorf("load ephemeral actor binding: %w", berr)
	}
	if activeBinding != nil {
		uid, name, ok, rerr := r.recoverEphemeralActor(ctx, binding, profile, harness, principal, activeBinding)
		if rerr != nil {
			return "", "", rerr
		}
		if ok {
			return uid, name, nil
		}
	}
	return r.provisionEphemeralActor(ctx, binding, profile, harness, principal, "routine")
}

// recoverEphemeralActor returns ok=true when activeBinding names a live Actor with
// matching provisioning configuration (resuming or reverting it as needed). An
// unrecoverable or drifted Actor is revoked and deleted and ok=false is returned.
func (r *Runtime) recoverEphemeralActor(
	ctx context.Context,
	binding *ChatBinding,
	profile *ProfileRow,
	harness *HarnessRow,
	principal PrincipalInfo,
	activeBinding *ActorBindingRow,
) (actorUID, actorName string, ok bool, err error) {
	atespace := r.cfg.Atespace
	tmplSpec := r.buildTemplateSpec(harness, profile, false)
	wantTemplateName := tmplSpec.TemplateName()
	egressPolicy, err := r.buildEgressPolicy(profile)
	if err != nil {
		return "", "", false, fmt.Errorf("build egress policy: %w", err)
	}
	wantEgressHash := egressPolicyHash(egressPolicy)
	allowlist, denylist := effectiveMCPToolPolicy(profile.MCPPolicy)

	existingUID := activeBinding.ActorUID
	existingName := activeBinding.ActorName
	info, gerr := r.subMgr.GetActor(ctx, atespace, existingName)
	if gerr != nil && !isSubstrateNotFound(gerr) {
		return "", "", false, fmt.Errorf("lookup existing ephemeral actor %q: %w", existingName, gerr)
	}
	if gerr == nil && info != nil {
		rolesMatch := true
		if activeBinding.PrincipalKind != "human" || principal.PrincipalKind != "human" {
			rolesMatch = activeBinding.PrincipalKind == principal.PrincipalKind &&
				activeBinding.Role == principal.Role &&
				slices.Equal(canonicalRoles(activeBinding.OIDCRoles), canonicalRoles(principal.OIDCRoles))
		}
		configMatches := info.TemplateName == wantTemplateName &&
			activeBinding.ProfileID != nil && *activeBinding.ProfileID == profile.ID &&
			activeBinding.EgressPolicyHash == wantEgressHash &&
			slices.Equal(activeBinding.ToolAllowlist, allowlist) &&
			slices.Equal(activeBinding.ToolDenylist, denylist) &&
			rolesMatch
		if configMatches {
			switch info.State {
			case ateapipb.ActorState_ACTOR_STATE_RUNNING:
				return existingUID, existingName, true, nil
			case ateapipb.ActorState_ACTOR_STATE_SUSPENDED:
				if _, rerr := r.subMgr.ResumeActor(ctx, atespace, existingName); rerr == nil {
					return existingUID, existingName, true, nil
				}
			case ateapipb.ActorState_ACTOR_STATE_CRASHED:
				r.logger.Warn("ephemeral actor is crashed; attempting RevertActor + ResumeActor",
					"chat_id", binding.ChatID, "actor", existingName, "crash", info.CrashMessage)
				if revErr := r.subMgr.RevertActor(ctx, atespace, existingName); revErr == nil {
					if _, rerr := r.subMgr.ResumeActor(ctx, atespace, existingName); rerr == nil {
						return existingUID, existingName, true, nil
					}
				}
			}
		}
	}
	_ = r.store.RevokeActorBinding(ctx, existingUID)
	if gerr == nil && info != nil {
		_ = r.subMgr.DeleteActor(ctx, atespace, existingName)
	}
	return "", "", false, nil
}

// provisionEphemeralActor provisions a single-turn Substrate Actor scoped to binding.ChatID
// without modifying chats.profile_id / active_actor_uid / active_actor_name. The caller MUST
// revoke its actor_bindings row and delete the Actor when the turn settles.
func (r *Runtime) provisionEphemeralActor(
	ctx context.Context,
	binding *ChatBinding,
	profile *ProfileRow,
	harness *HarnessRow,
	principal PrincipalInfo,
	namePrefix string,
) (actorUID, actorName string, err error) {
	atespace := r.cfg.Atespace
	if err := r.ensureAtespace(ctx); err != nil {
		return "", "", err
	}
	tmplSpec := r.buildTemplateSpec(harness, profile, false)
	tmplName, err := r.subMgr.EnsureActorTemplate(ctx, tmplSpec)
	if err != nil {
		return "", "", fmt.Errorf("ensure actor template: %w", err)
	}
	egressPolicy, err := r.buildEgressPolicy(profile)
	if err != nil {
		return "", "", fmt.Errorf("build egress policy: %w", err)
	}
	wantEgressHash := egressPolicyHash(egressPolicy)
	if strings.TrimSpace(namePrefix) == "" {
		namePrefix = substrate.DefaultActorNamePrefix
	}
	var userPtr *string
	if crypto.IsUUID(principal.UserID) {
		u := principal.UserID
		userPtr = &u
	}
	chatIDCopy := binding.ChatID
	profIDCopy := profile.ID
	allowlist, denylist := effectiveMCPToolPolicy(profile.MCPPolicy)
	var createdActorUID string
	handle, err := r.subMgr.ProvisionActor(ctx, substrate.ActorSpec{
		Atespace:     atespace,
		NamePrefix:   namePrefix,
		TemplateName: tmplName,
		EgressPolicy: egressPolicy,
		OnCreated: func(cbCtx context.Context, h *substrate.ActorHandle) error {
			if _, cerr := r.store.CreateActorBinding(cbCtx, ActorBindingRow{
				ActorUID:         h.UID,
				Atespace:         h.Atespace,
				ActorName:        h.Name,
				OrgID:            binding.OrgID,
				UserID:           userPtr,
				PrincipalKind:    principal.PrincipalKind,
				Email:            principal.Email,
				Role:             principal.Role,
				OIDCRoles:        principal.OIDCRoles,
				ChatID:           &chatIDCopy,
				ProfileID:        &profIDCopy,
				ToolAllowlist:    allowlist,
				ToolDenylist:     denylist,
				EgressPolicyHash: wantEgressHash,
			}); cerr != nil {
				return cerr
			}
			createdActorUID = h.UID
			return nil
		},
	})
	if err != nil {
		if createdActorUID != "" {
			cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			_ = r.store.RevokeActorBinding(cleanCtx, createdActorUID)
			cleanCancel()
		}
		return "", "", err
	}
	return handle.UID, handle.Name, nil
}

func (r *Runtime) resolveEffectiveModelRoute(ctx context.Context, orgID string, profile *ProfileRow) (string, error) {
	if profile != nil {
		if mr := strings.TrimSpace(profile.ModelRoute); mr != "" {
			return mr, nil
		}
	}
	if mr := strings.TrimSpace(r.cfg.DefaultModelRoute); mr != "" {
		return mr, nil
	}
	if r.store != nil {
		if mr, err := r.store.ResolveOrgDefaultModelRoute(ctx, orgID); err == nil && strings.TrimSpace(mr) != "" {
			return strings.TrimSpace(mr), nil
		}
	}
	slug := ""
	if profile != nil {
		slug = profile.Slug
	}
	return "", fmt.Errorf("no model route configured for profile %q or organization; configure an enabled model route in Control Center or set model_route on the profile", slug)
}

func (r *Runtime) buildConfigureSessionRequest(
	ctx context.Context,
	orgID, threadID, sessionID string,
	profile *ProfileRow,
	harness *HarnessRow,
	currentDepth int,
) (*harnesspb.ConfigureSessionRequest, error) {
	effectiveModelRoute, err := r.resolveEffectiveModelRoute(ctx, orgID, profile)
	if err != nil {
		return nil, err
	}
	protocol := harnesspb.ModelProtocol_MODEL_PROTOCOL_OPENAI_CHAT
	maxCtx := harness.Capabilities.ContextWindowTokens
	if r.modelLookup != nil && effectiveModelRoute != "" {
		if info, err := r.modelLookup(ctx, orgID, effectiveModelRoute); err == nil && info != nil {
			if info.Protocol != harnesspb.ModelProtocol_MODEL_PROTOCOL_UNSPECIFIED {
				protocol = info.Protocol
			}
			if info.ContextWindow > 0 {
				maxCtx = info.ContextWindow
			}
		}
	}

	effectiveAllowed, effectiveDenied := effectiveMCPToolPolicy(profile.MCPPolicy)
	denyHints := make([]string, 0, len(effectiveDenied))
	for _, d := range effectiveDenied {
		denyHints = append(denyHints, "!"+d)
	}
	// Apply the effective positive tool allowlist AND explicit denials consistently
	// across Guild Gateway and all internal Actor MCP servers.
	serverAllowed := append([]string(nil), effectiveAllowed...)
	serverAllowed = append(serverAllowed, denyHints...)

	profileApprovalRequired := mergeUniqueStrings(profile.MCPPolicy.ApprovalRequiredTools)
	gatewayApprovalRequired := append([]string(nil), profileApprovalRequired...)
	if r.store != nil {
		if alwaysAskTools, err := r.store.ListAlwaysAskIntegrationTools(ctx, orgID); err == nil && len(alwaysAskTools) > 0 {
			gatewayApprovalRequired = mergeUniqueStrings(gatewayApprovalRequired, alwaysAskTools)
		}
	}

	mcpServers := []*harnesspb.McpServerConfig{
		{
			Name:                  "guild-gateway",
			Url:                   r.cfg.GatewayMCPURL,
			Headers:               map[string]string{"Authorization": "actor"},
			ApprovalRequiredTools: gatewayApprovalRequired,
			AllowedTools:          append([]string(nil), serverAllowed...),
		},
	}
	includeHistory := profile.MCPPolicy.IncludeGuildHistoryTools == nil || *profile.MCPPolicy.IncludeGuildHistoryTools
	includeApps := profile.MCPPolicy.IncludeAppTools == nil || *profile.MCPPolicy.IncludeAppTools
	if (includeHistory || includeApps) && r.cfg.GuildToolsMCPURL != "" {
		mcpServers = append(mcpServers, &harnesspb.McpServerConfig{
			Name:                  "guild-tools",
			Url:                   buildGuildToolsMCPURL(r.cfg.GuildToolsMCPURL, includeHistory, includeApps),
			Headers:               map[string]string{"Authorization": "actor"},
			ApprovalRequiredTools: append([]string(nil), profileApprovalRequired...),
			AllowedTools:          append([]string(nil), serverAllowed...),
		})
	}
	includeMachine := profile.MCPPolicy.IncludeMachineTools == nil || *profile.MCPPolicy.IncludeMachineTools
	if includeMachine && r.cfg.MachineToolsMCPURL != "" {
		mcpServers = append(mcpServers, &harnesspb.McpServerConfig{
			Name:                  "guild-machine",
			Url:                   r.cfg.MachineToolsMCPURL,
			Headers:               map[string]string{"Authorization": "actor"},
			ApprovalRequiredTools: append([]string(nil), profileApprovalRequired...),
			AllowedTools:          append([]string(nil), serverAllowed...),
		})
	}
	if includeMachine && r.cfg.MachineWriteToolsMCPURL != "" {
		mcpServers = append(mcpServers, &harnesspb.McpServerConfig{
			Name:                  "guild-machine-write",
			Url:                   r.cfg.MachineWriteToolsMCPURL,
			Headers:               map[string]string{"Authorization": "actor"},
			ApprovalRequiredTools: append([]string(nil), profileApprovalRequired...),
			AllowedTools:          append([]string(nil), serverAllowed...),
		})
	}
	if r.cfg.PersonalMCPURL != "" {
		mcpServers = append(mcpServers, &harnesspb.McpServerConfig{
			Name:                  "guild-personal",
			Url:                   r.cfg.PersonalMCPURL,
			Headers:               map[string]string{"Authorization": "actor"},
			ApprovalRequiredTools: append([]string(nil), profileApprovalRequired...),
			AllowedTools:          append([]string(nil), serverAllowed...),
		})
	}

	subPol := profile.SubagentPolicy.Normalized()
	basePrompt := profile.SystemPrompt
	if !strings.Contains(basePrompt, "{{GUILD_INSTRUCTIONS}}") {
		if strings.TrimSpace(basePrompt) != "" {
			basePrompt += "\n\n{{GUILD_INSTRUCTIONS}}"
		} else {
			basePrompt = "{{GUILD_INSTRUCTIONS}}"
		}
	}

	return &harnesspb.ConfigureSessionRequest{
		SessionId:          sessionID,
		ThreadId:           threadID,
		OrgId:              orgID,
		ProfileSlug:        profile.Slug,
		BaseSystemPrompt:   basePrompt,
		ModelRoute:         effectiveModelRoute,
		GatewayBaseUrl:     r.cfg.GatewayBaseURL,
		ModelProtocol:      protocol,
		MaxContextTokens:   maxCtx,
		McpServers:         mcpServers,
		HostedFilesBaseUrl: r.cfg.HostedFilesBaseURL,
		SubagentPolicy: &harnesspb.SubagentPolicyHint{
			Enabled:         subPol.Enabled && currentDepth < subPol.MaxDepth,
			MaxDepth:        int32(subPol.MaxDepth),
			CurrentDepth:    int32(currentDepth),
			MaxConcurrent:   int32(subPol.MaxConcurrent),
			AllowedProfiles: append([]string(nil), subPol.AllowedProfiles...),
		},
	}, nil
}

// ============================================================================
// Persistence Helpers (thread_events, agent_runs, usage_events, FinishCommand)
// ============================================================================

func (r *Runtime) persistAutoCompaction(turn *activeTurn, seq uint64, comp *harnesspb.CompactionCompleted, lastContextLimit int, lastContextModel string) bool {
	if turn == nil || turn.cmd == nil || comp == nil || !comp.GetCompacted() {
		return true
	}
	before := int(comp.GetTokensBefore())
	after := int(comp.GetTokensAfter())
	evID := RuntimeEventID("compaction:" + turn.cmd.ChatID + ":" + turn.cmd.ID + ":" + strconv.FormatUint(seq, 10))
	evPayload := map[string]any{
		"type":          "compaction",
		"summary":       comp.GetSummary(),
		"session_id":    turn.actorUID,
		"before_tokens": before,
		"after_tokens":  after,
		"auto":          true,
		"reason":        "auto",
	}
	if r.threadsStore != nil {
		if _, _, err := r.threadsStore.AppendEvent(turn.ctx, turn.cmd.ChatID, evID, "compaction", evPayload); err != nil {
			r.logger.Warn("failed to persist auto-compaction event; deferring replay cursor",
				"chat_id", turn.cmd.ChatID, "command_id", turn.cmd.ID, "seq", seq, "err", err)
			return false
		}
	}
	if r.store != nil && after > 0 {
		limit := lastContextLimit
		if limit <= 0 && turn.harness != nil && turn.harness.Capabilities.ContextWindowTokens > 0 {
			limit = int(turn.harness.Capabilities.ContextWindowTokens)
		}
		model := lastContextModel
		if model == "" && turn.profile != nil {
			model = turn.profile.ModelRoute
		}
		if limit > 0 {
			_ = r.store.UpdateChatContextOccupancy(turn.ctx, turn.cmd.ChatID, turn.actorUID, after, limit, model)
		}
	}
	r.publishRunEvent(turn.cmd.ID, RunStreamEvent{
		Seq:   seq,
		Event: "compaction",
		Data: map[string]any{
			"auto":          true,
			"summary":       comp.GetSummary(),
			"before_tokens": before,
			"after_tokens":  after,
		},
	})
	return true
}

func (r *Runtime) persistUserMessage(ctx context.Context, cmd *AdmittedTurn, all []threads.AttachmentRow) {
	if r.threadsStore == nil {
		return
	}
	chips := make([]threads.MessageAttachment, 0, len(cmd.AttachmentIDs))
	if len(cmd.AttachmentIDs) > 0 {
		reqSet := make(map[string]struct{}, len(cmd.AttachmentIDs))
		for _, id := range cmd.AttachmentIDs {
			reqSet[id] = struct{}{}
		}
		for _, a := range all {
			if _, ok := reqSet[a.ID]; ok {
				chips = append(chips, threads.MessageAttachment{
					ID:          a.ID,
					Filename:    a.Filename,
					ContentType: a.ContentType,
					SizeBytes:   a.SizeBytes,
					Modality:    threads.ModalityOf(a.ContentType),
				})
			}
		}
	}
	payload := map[string]any{
		"type":        "user_message",
		"content":     cmd.MemberText,
		"attachments": chips,
	}
	_, _, _ = r.threadsStore.AppendEvent(ctx, cmd.ChatID, cmd.ID, "user_message", payload)
}

func (r *Runtime) persistSteeringMessage(ctx context.Context, chatID, steerID, text string) error {
	if r.threadsStore == nil || chatID == "" || text == "" {
		return nil
	}
	if steerID == "" {
		steerID = crypto.UUIDv7()
	}
	payload := map[string]any{
		"type":        "user_message",
		"content":     text,
		"attachments": []threads.MessageAttachment{},
	}
	_, _, err := r.threadsStore.AppendEvent(ctx, chatID, steerID, "user_message", payload)
	return err
}

func (r *Runtime) appendEventWithRetry(ctx context.Context, chatID, eventID, eventType string, payload any) error {
	if r.threadsStore == nil {
		return nil
	}
	const maxAttempts = 3
	backoff := 25 * time.Millisecond
	var err error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		_, _, err = r.threadsStore.AppendEvent(ctx, chatID, eventID, eventType, payload)
		if err == nil {
			return nil
		}
		if attempt < maxAttempts && isRetryableSettlementError(err) {
			if !sleepWithContext(ctx, backoff) {
				return err
			}
			backoff *= 3
			continue
		}
		return err
	}
	return err
}

func (r *Runtime) persistStepMessage(ctx context.Context, cmd *AdmittedTurn, turnNum, stepNum int, stepID, thinking, text string) error {
	if r.threadsStore == nil || (thinking == "" && text == "") {
		return nil
	}
	if stepNum <= 0 {
		stepNum = 1
	}
	blocks := make([]map[string]any, 0, 2)
	if thinking != "" {
		blocks = append(blocks, map[string]any{"type": "reasoning", "text": thinking})
	}
	if text != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	evID := RuntimeEventID("step:" + cmd.ID + ":" + stepID)
	return r.appendEventWithRetry(ctx, cmd.ChatID, evID, "assistant_message", map[string]any{
		"type":   "assistant_message",
		"turn":   turnNum,
		"step":   stepNum,
		"blocks": blocks,
		"usage":  map[string]any{"tokens_in": 0, "tokens_out": 0, "cost_usd": 0},
		"model":  "",
	})
}

func (r *Runtime) persistToolCallStarted(ctx context.Context, cmd *AdmittedTurn, turnNum, stepNum int, callID, name, argsJSON string) error {
	if r.threadsStore == nil || callID == "" {
		return nil
	}
	if stepNum <= 0 {
		stepNum = 1
	}
	evID := RuntimeEventID("tool_call:" + cmd.ID + ":" + callID)
	return r.appendEventWithRetry(ctx, cmd.ChatID, evID, "assistant_message", map[string]any{
		"type": "assistant_message",
		"turn": turnNum,
		"step": stepNum,
		"blocks": []map[string]any{{
			"type":      "tool_call",
			"id":        callID,
			"name":      name,
			"arguments": argsJSON,
		}},
		"usage": map[string]any{"tokens_in": 0, "tokens_out": 0, "cost_usd": 0},
		"model": "",
	})
}

func (r *Runtime) persistToolCallCompleted(ctx context.Context, cmd *AdmittedTurn, turnNum, stepNum int, callID, name, content string, isError bool) error {
	if r.threadsStore == nil || callID == "" {
		return nil
	}
	if stepNum <= 0 {
		stepNum = 1
	}
	evID := RuntimeEventID("tool_result:" + cmd.ID + ":" + callID)
	return r.appendEventWithRetry(ctx, cmd.ChatID, evID, "tool_result", map[string]any{
		"type":     "tool_result",
		"turn":     turnNum,
		"step":     stepNum,
		"call_id":  callID,
		"name":     name,
		"content":  content,
		"is_error": isError,
	})
}

func (r *Runtime) projectAgentRun(ctx context.Context, cmd *AdmittedTurn, profileID, actorUID string, subagentRunID *string, outcome *turnOutcome) error {
	return db.WithTx(ctx, r.store.Pool(), func(tx pgx.Tx) error {
		return r.projectAgentRunTx(ctx, tx, cmd, profileID, actorUID, subagentRunID, outcome, 0)
	})
}

func (r *Runtime) projectAgentRunTx(
	ctx context.Context,
	tx pgx.Tx,
	cmd *AdmittedTurn,
	profileID, actorUID string,
	subagentRunID *string,
	outcome *turnOutcome,
	tokens int64,
) error {
	if !crypto.IsUUID(cmd.ID) || !crypto.IsUUID(cmd.OrgID) || !crypto.IsUUID(cmd.ChatID) {
		return nil
	}
	trigger := "message"
	if cmd.Kind == "headless_run" {
		trigger = "manual"
	} else if cmd.SubagentRunID != nil && *cmd.SubagentRunID != "" {
		trigger = "delegation"
	} else if cmd.Unattended {
		trigger = "routine"
	}
	var userPtr, profPtr, actorPtr, agentPtr, threadPtr *string
	if crypto.IsUUID(cmd.UserID) {
		u := cmd.UserID
		userPtr = &u
	}
	if crypto.IsUUID(profileID) {
		p := profileID
		profPtr = &p
	}
	if actorUID != "" {
		a := actorUID
		actorPtr = &a
	}
	var atThreadID, atAgentID string
	if qerr := tx.QueryRow(ctx,
		`SELECT id::text, agent_id::text FROM agent_threads WHERE chat_id = $1::uuid LIMIT 1`,
		cmd.ChatID,
	).Scan(&atThreadID, &atAgentID); qerr == nil {
		if crypto.IsUUID(atThreadID) {
			threadPtr = &atThreadID
		}
		if !cmd.Unattended && crypto.IsUUID(atAgentID) {
			agentPtr = &atAgentID
		}
	}
	startedAt := cmd.CreatedAt
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}

	if outcome == nil {
		_, err := tx.Exec(ctx, `
			INSERT INTO agent_runs (id, org_id, chat_id, agent_id, thread_id, user_id, profile_id, actor_uid, subagent_run_id, trigger, status, started_at)
			VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7::uuid, $8, $9::uuid, $10, 'running', $11)
			ON CONFLICT (id) DO NOTHING
		`, cmd.ID, cmd.OrgID, cmd.ChatID, agentPtr, threadPtr, userPtr, profPtr, actorPtr, subagentRunID, trigger, startedAt)
		return err
	}

	var summaryPtr, errPtr *string
	if strings.TrimSpace(outcome.FinalText) != "" {
		s := truncateRunes(strings.TrimSpace(outcome.FinalText), 500)
		summaryPtr = &s
	}
	if outcome.Failed && outcome.ErrorMessage != "" {
		e := outcome.ErrorMessage
		errPtr = &e
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO agent_runs (id, org_id, chat_id, agent_id, thread_id, user_id, profile_id, actor_uid, subagent_run_id, trigger, status, started_at, finished_at, summary, error_message, tokens)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7::uuid, $8, $9::uuid, $10, $11, $12, now(), $13, $14, $15)
		ON CONFLICT (id) DO UPDATE SET
			agent_id = COALESCE(agent_runs.agent_id, EXCLUDED.agent_id),
			thread_id = COALESCE(agent_runs.thread_id, EXCLUDED.thread_id),
			profile_id = COALESCE(agent_runs.profile_id, EXCLUDED.profile_id),
			actor_uid = COALESCE(agent_runs.actor_uid, EXCLUDED.actor_uid),
			status = EXCLUDED.status,
			finished_at = COALESCE(agent_runs.finished_at, EXCLUDED.finished_at),
			summary = COALESCE(EXCLUDED.summary, agent_runs.summary),
			error_message = COALESCE(EXCLUDED.error_message, agent_runs.error_message),
			tokens = CASE WHEN EXCLUDED.tokens > 0 THEN EXCLUDED.tokens ELSE agent_runs.tokens END
		WHERE agent_runs.status IN ('queued', 'running')
	`, cmd.ID, cmd.OrgID, cmd.ChatID, agentPtr, threadPtr, userPtr, profPtr, actorPtr, subagentRunID, trigger,
		outcome.RunStatus, startedAt, summaryPtr, errPtr, tokens)
	return err
}

func (r *Runtime) settleTurn(
	ctx context.Context,
	cmd *AdmittedTurn,
	profile *ProfileRow,
	actorUID string,
	turnNum int,
	outcome turnOutcome,
	usage usageAccumulator,
) {
	startedAt := cmd.CreatedAt
	if startedAt.IsZero() {
		startedAt = time.Now().UTC()
	}
	r.settleTurnWithStart(ctx, cmd, profile, actorUID, turnNum, startedAt, outcome, usage, nil)
}

func (r *Runtime) settleTurnWithStart(
	ctx context.Context,
	cmd *AdmittedTurn,
	profile *ProfileRow,
	actorUID string,
	turnNum int,
	turnStartedAt time.Time,
	outcome turnOutcome,
	usage usageAccumulator,
	pendingMemory *PendingMemoryRecord,
) bool {
	resultEventID := RuntimeEventID("result:" + cmd.ID)
	if turnNum <= 0 {
		if cmd.TurnNum > 0 {
			turnNum = cmd.TurnNum
		} else {
			turnNum = r.nextTurnNumber(ctx, cmd.ChatID)
		}
	}
	profileID := ""
	if profile != nil {
		profileID = profile.ID
	}

	var stagedFiles []threads.AttachmentRow
	if r.threadsStore != nil {
		stagedFiles, _ = r.threadsStore.HostedFilesForCommand(ctx, cmd.ChatID, cmd.ID)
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

	chatID := cmd.ChatID
	userID := cmd.UserID
	var runIDPtr *string
	if crypto.IsUUID(cmd.ID) {
		rid := cmd.ID
		runIDPtr = &rid
	}
	var inTok, outTok, reasTok, cacheTok *int64
	if usage.Known {
		in, out, reas, cache := usage.InputTokens, usage.OutputTokens, usage.ReasoningTokens, usage.CachedTokens
		inTok, outTok, reasTok, cacheTok = &in, &out, &reas, &cache
	}
	usageIn := threads.UsageEventInput{
		OrgID:           cmd.OrgID,
		UserID:          &userID,
		ChatID:          &chatID,
		RunID:           runIDPtr,
		ExecutionKey:    "substrate:" + cmd.ID,
		Model:           usage.Model,
		InputTokens:     inTok,
		OutputTokens:    outTok,
		ReasoningTokens: reasTok,
		CachedTokens:    cacheTok,
		TokenKnown:      usage.Known,
	}

	runSettleTx := func() error {
		return db.WithTx(ctx, r.store.Pool(), func(tx pgx.Tx) error {
			// Acquire the chat row lock first when finishing a command to match the lock order
			// of AdmitNextTurn and threads.FinishCommandTx and avoid lock-upgrade deadlocks.
			if r.threadsStore != nil && crypto.IsUUID(cmd.ChatID) {
				if _, err := tx.Exec(ctx, `SELECT id FROM chats WHERE id = $1::uuid FOR UPDATE`, cmd.ChatID); err != nil {
					return err
				}
			}
			if outcome.FinalText != "" || len(outputChips) > 0 || !outcome.Failed {
				blocks := make([]map[string]any, 0, 2)
				if outcome.Reasoning != "" {
					blocks = append(blocks, map[string]any{"type": "reasoning", "text": outcome.Reasoning})
				}
				if outcome.FinalText != "" {
					blocks = append(blocks, map[string]any{"type": "text", "text": outcome.FinalText})
				}
				usageMap := map[string]any{}
				if usage.Known {
					usageMap["tokens_in"] = usage.InputTokens
					usageMap["tokens_out"] = usage.OutputTokens
				}
				ev := map[string]any{
					"type":   "assistant_message",
					"turn":   turnNum,
					"step":   outcome.FinalStep,
					"blocks": blocks,
					"usage":  usageMap,
					"model":  usage.Model,
				}
				if outcome.Interrupted {
					ev["interrupted"] = true
				}
				if outcome.ErrorMessage != "" {
					ev["error"] = outcome.ErrorMessage
				}
				if len(outputChips) > 0 {
					ev["attachments"] = outputChips
				}
				evBytes, _ := json.Marshal(ev)
				if _, _, err := threads.AppendEventTx(ctx, tx, cmd.ChatID, resultEventID, "assistant_message", evBytes); err != nil {
					return err
				}
				if len(outputIDs) > 0 {
					if err := threads.PublishHostedFilesTx(ctx, tx, cmd.ChatID, cmd.ID, resultEventID, outputIDs); err != nil {
						return err
					}
				}
			} else {
				errEv, _ := json.Marshal(map[string]any{
					"type":    "turn_error",
					"message": outcome.ErrorMessage,
				})
				if _, _, err := threads.AppendEventTx(ctx, tx, cmd.ChatID, resultEventID, "turn_error", errEv); err != nil {
					return err
				}
			}

			if err := r.projectAgentRunTx(ctx, tx, cmd, profileID, actorUID, cmd.SubagentRunID, &outcome, usage.totalTokens()); err != nil {
				return err
			}
			// Advance last_harness_seq to the terminal frame atomically inside the
			// settlement transaction so crash recovery before settlement always replays it.
			if outcome.TerminalSeq > 0 && crypto.IsUUID(cmd.ID) {
				if _, err := tx.Exec(ctx, `
					UPDATE turn_commands
					SET last_harness_seq = GREATEST(last_harness_seq, $2)
					WHERE id = $1::uuid
				`, cmd.ID, int64(outcome.TerminalSeq)); err != nil {
					return err
				}
			}
			// Skip inserting a duplicate turn-level usage_events row when Guild Gateway
			// already recorded authoritative per-request usage for this turn.
			// Acquire the same per-chat advisory lock used by gateway.Store.RecordLLMUsageForChat
			// so concurrent commits cannot leave both a fallback row and a gateway row.
			if crypto.IsUUID(cmd.ChatID) {
				if _, err := tx.Exec(ctx,
					`SELECT pg_advisory_xact_lock(hashtextextended('usage_reconcile:' || $1, 0))`,
					cmd.ChatID,
				); err != nil {
					return err
				}
			}
			var gatewayUsageCount int
			if runIDPtr != nil {
				_ = tx.QueryRow(ctx, `
					SELECT COUNT(*)
					FROM usage_events
					WHERE org_id = $1::uuid
					  AND source = 'gateway'
					  AND (
					    run_id = $2::uuid
					    OR (run_id IS NULL AND chat_id = $3::uuid AND created_at >= $4)
					  )
				`, cmd.OrgID, *runIDPtr, cmd.ChatID, turnStartedAt).Scan(&gatewayUsageCount)
			} else {
				_ = tx.QueryRow(ctx, `
					SELECT COUNT(*)
					FROM usage_events
					WHERE org_id = $1::uuid
					  AND source = 'gateway'
					  AND chat_id = $2::uuid
					  AND created_at >= $3
				`, cmd.OrgID, cmd.ChatID, turnStartedAt).Scan(&gatewayUsageCount)
			}
			if gatewayUsageCount == 0 {
				if _, err := threads.RecordUsageEventTx(ctx, tx, usageIn); err != nil {
					return err
				}
			}
			// Persist durable pending_memory atomically BEFORE marking the command completed so
			// crashes or transient retain-hook outages never drop completed-turn memory retention.
			if pendingMemory != nil && crypto.IsUUID(cmd.ID) {
				pmBytes, merr := json.Marshal(pendingMemory)
				if merr != nil {
					return fmt.Errorf("marshal pending_memory: %w", merr)
				}
				if _, err := tx.Exec(ctx, `
					UPDATE turn_commands
					SET payload = COALESCE(payload, '{}'::jsonb) || jsonb_build_object('pending_memory', $2::jsonb)
					WHERE id = $1::uuid
				`, cmd.ID, string(pmBytes)); err != nil {
					return err
				}
			}
			// Finish the command atomically inside the settlement transaction so a failed
			// settlement never marks turn_commands terminal and loses the response.
			if r.threadsStore != nil {
				if _, err := threads.FinishCommandTx(ctx, tx, cmd.ChatID, cmd.OrgID, cmd.UserID, cmd.ID, cmd.InvocationID, outcome.Status); err != nil {
					return err
				}
			}
			return nil
		})
	}

	const maxSettleAttempts = 3
	var err error
	backoff := 50 * time.Millisecond
	for attempt := 1; attempt <= maxSettleAttempts; attempt++ {
		err = runSettleTx()
		if err == nil {
			break
		}
		if attempt < maxSettleAttempts && isRetryableSettlementError(err) {
			r.logger.Warn("retrying transient settle turn transaction error",
				"chat_id", cmd.ChatID, "command_id", cmd.ID, "attempt", attempt, "err", err)
			if !sleepWithContext(ctx, backoff) {
				break
			}
			backoff *= 3
			continue
		}
		break
	}
	if err != nil {
		// Leave turn_commands running (unfinished) and last_harness_seq before the terminal
		// frame so recovery can replay the harness terminal frame and settle durably.
		r.logger.Error("settle turn transaction failed; leaving command recoverable",
			"chat_id", cmd.ChatID, "command_id", cmd.ID, "err", err)
		r.clearLiveBuffers(cmd.ChatID)
		return false
	}

	r.clearLiveBuffers(cmd.ChatID)
	if r.streamSink != nil {
		r.streamSink.OnLiveDone(cmd.ChatID, cmd.ID, resultEventID)
	}
	if r.emitter != nil && r.emitter.Enabled() {
		trigger := "message"
		if cmd.Kind == "headless_run" {
			trigger = "manual"
		} else if cmd.SubagentRunID != nil && *cmd.SubagentRunID != "" {
			trigger = "delegation"
		} else if cmd.Unattended {
			trigger = "routine"
		}
		agentName := ""
		if profile != nil {
			agentName = profile.Label
			if agentName == "" {
				agentName = profile.Slug
			}
		}
		startedAt := cmd.CreatedAt
		if startedAt.IsZero() {
			startedAt = time.Now().UTC()
		}
		r.emitter.RecordSpan(telemetry.SpanInput{
			TraceID:    cmd.ID,
			SpanID:     cmd.ID,
			Name:       "invoke_agent",
			OrgID:      cmd.OrgID,
			UserID:     cmd.UserID,
			AgentID:    profileID,
			AgentName:  agentName,
			SessionID:  actorUID,
			ThreadID:   cmd.ChatID,
			Trigger:    trigger,
			Status:     outcome.RunStatus,
			Failed:     outcome.Failed,
			Input:      cmd.MemberText,
			Output:     outcome.FinalText,
			StartedAt:  startedAt,
			FinishedAt: time.Now().UTC(),
		})
	}
	return true
}

// ============================================================================
// Small Utility Helpers
// ============================================================================

func scopedApprovalCallID(cmd *AdmittedTurn, rawCallID string) string {
	if cmd != nil && cmd.ID != "" && rawCallID != "" &&
		!strings.HasPrefix(rawCallID, "runtime:") &&
		!strings.HasPrefix(rawCallID, "kagent:") {
		return "runtime:" + cmd.ID + ":" + rawCallID
	}
	return rawCallID
}

func buildGuildToolsMCPURL(baseURL string, includeHistory, includeApps bool) string {
	if includeHistory && includeApps {
		return baseURL
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return baseURL
	}
	q := u.Query()
	if !includeHistory {
		q.Set("history", "0")
	}
	if !includeApps {
		q.Set("apps", "0")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (r *Runtime) resolveProfileForSubmit(ctx context.Context, orgID, chatID, profileSlugOverride string, unattended bool) (*ProfileRow, error) {
	if slug := strings.TrimSpace(profileSlugOverride); slug != "" {
		if p, err := r.store.GetProfileBySlug(ctx, orgID, slug); err == nil && p != nil {
			return p, nil
		}
	}
	if unattended {
		if p, err := r.store.GetDefaultRoutineProfile(ctx, orgID); err == nil && p != nil {
			return p, nil
		}
	}
	binding, err := r.store.GetChatBinding(ctx, chatID)
	if err == nil && binding != nil && binding.ProfileID != nil && *binding.ProfileID != "" {
		if p, err := r.store.GetProfileByID(ctx, *binding.ProfileID); err == nil && p != nil {
			return p, nil
		}
	}
	if unattended {
		return r.store.GetDefaultRoutineProfile(ctx, orgID)
	}
	return r.store.GetDefaultThreadProfile(ctx, orgID)
}

func (r *Runtime) resolveProfileForChat(ctx context.Context, binding *ChatBinding) (*ProfileRow, error) {
	if binding.ProfileID != nil && *binding.ProfileID != "" {
		if p, err := r.store.GetProfileByID(ctx, *binding.ProfileID); err == nil && p != nil {
			return p, nil
		}
	}
	return r.store.GetDefaultThreadProfile(ctx, binding.OrgID)
}

func (r *Runtime) resolveProfileForTurn(ctx context.Context, cmd *AdmittedTurn, binding *ChatBinding) (*ProfileRow, error) {
	if cmd.ProfileID != nil && *cmd.ProfileID != "" {
		if p, err := r.store.GetProfileByID(ctx, *cmd.ProfileID); err == nil && p != nil {
			return p, nil
		}
	}
	return r.resolveProfileForChat(ctx, binding)
}

func (r *Runtime) resolvePrincipalForSubmit(ctx context.Context, orgID, userID string) PrincipalInfo {
	if u := auth.UserFromContext(ctx); u != nil && u.OrgID == orgID && u.ID == userID {
		p := PrincipalInfo{
			OrgID:         u.OrgID,
			UserID:        u.ID,
			PrincipalKind: "human",
			Email:         u.Email,
			Role:          u.Role,
			OIDCRoles:     u.OIDCRoles,
		}
		if p.OIDCRoles == nil && r.store != nil {
			if dbP, err := r.store.ResolvePrincipal(ctx, orgID, userID); err == nil && dbP != nil {
				p.OIDCRoles = dbP.OIDCRoles
			}
		}
		return p
	}
	if r.principalFn != nil {
		if p, err := r.principalFn(ctx, orgID, userID); err == nil && p != nil {
			return *p
		}
	}
	if r.store != nil {
		if p, err := r.store.ResolvePrincipal(ctx, orgID, userID); err == nil && p != nil {
			return *p
		}
	}
	return PrincipalInfo{
		OrgID:         orgID,
		UserID:        userID,
		PrincipalKind: "human",
		Role:          "member",
	}
}

func (r *Runtime) resolvePrincipalForTurn(ctx context.Context, cmd *AdmittedTurn) PrincipalInfo {
	var p *PrincipalInfo
	if r.principalFn != nil {
		p, _ = r.principalFn(ctx, cmd.OrgID, cmd.UserID)
	}
	if p == nil {
		p, _ = r.store.ResolvePrincipal(ctx, cmd.OrgID, cmd.UserID)
	}
	if p == nil {
		p = &PrincipalInfo{
			OrgID:         cmd.OrgID,
			UserID:        cmd.UserID,
			PrincipalKind: "human",
			Role:          "member",
		}
	}
	if cmd.PrincipalKind != "" {
		p.PrincipalKind = cmd.PrincipalKind
	}
	if cmd.PrincipalRole != "" {
		p.Role = cmd.PrincipalRole
	}
	if cmd.PrincipalEmail != "" {
		p.Email = cmd.PrincipalEmail
	}
	if cmd.PrincipalKind != "" && cmd.PrincipalKind != "human" {
		p.OIDCRoles = append([]string(nil), cmd.OIDCRoles...)
	} else if len(cmd.OIDCRoles) > 0 {
		p.OIDCRoles = append([]string(nil), cmd.OIDCRoles...)
	}
	if p.CanonicalID == "" {
		p.CanonicalID = fmt.Sprintf("%s|%s|%s", p.PrincipalKind, p.OrgID, p.UserID)
	}
	return *p
}

func (r *Runtime) effectiveHooksConfig(ctx context.Context, orgID string, profile *ProfileRow) *HooksConfig {
	// Profile hooks_config: non-nil overrides org default (including empty [] to disable all hooks).
	if profile != nil && profile.HooksConfig != nil {
		return profile.HooksConfig
	}
	if r.orgStore != nil {
		if kv, ok := r.orgStore.(orgKVReader); ok {
			if raw, found, err := kv.GetKV(ctx, orgID, DefaultHooksKVKey); err == nil && found && strings.TrimSpace(raw) != "" {
				var hc HooksConfig
				if json.Unmarshal([]byte(raw), &hc) == nil {
					return &hc
				}
			}
		}
	}
	return nil
}

func (r *Runtime) assembleTurnInstructions(ctx context.Context, cmd *AdmittedTurn, memoryContext string) string {
	var parts []string
	if r.assembler != nil {
		if assembled, err := r.assembler.AssembleTurnInstructions(ctx, TurnInstructionInput{
			OrgID:          cmd.OrgID,
			UserID:         cmd.UserID,
			ChatID:         cmd.ChatID,
			CommandID:      cmd.ID,
			UserText:       cmd.MemberText,
			ProjectContext: cmd.ProjectContext,
			Unattended:     cmd.Unattended,
		}); err == nil && strings.TrimSpace(assembled) != "" {
			parts = append(parts, strings.TrimSpace(assembled))
		}
	}
	if strings.TrimSpace(memoryContext) != "" {
		parts = append(parts, strings.TrimSpace(memoryContext))
	}
	return strings.Join(parts, "\n\n")
}

func (r *Runtime) buildProtoAttachments(
	ctx context.Context,
	orgID string,
	requestedIDs []string,
	all []threads.AttachmentRow,
) []*harnesspb.Attachment {
	if len(requestedIDs) == 0 {
		return nil
	}
	reqSet := make(map[string]struct{}, len(requestedIDs))
	for _, id := range requestedIDs {
		reqSet[id] = struct{}{}
	}
	out := make([]*harnesspb.Attachment, 0, len(requestedIDs))
	for _, row := range all {
		if _, ok := reqSet[row.ID]; !ok {
			continue
		}
		pbMod := harnesspb.AttachmentModality_ATTACHMENT_MODALITY_BINARY
		switch threads.ModalityOf(row.ContentType) {
		case "image":
			pbMod = harnesspb.AttachmentModality_ATTACHMENT_MODALITY_IMAGE
		case "audio":
			pbMod = harnesspb.AttachmentModality_ATTACHMENT_MODALITY_AUDIO
		default:
			if strings.EqualFold(row.ContentType, "application/pdf") {
				pbMod = harnesspb.AttachmentModality_ATTACHMENT_MODALITY_PDF
			} else if threads.IsTextual(row.ContentType, row.Filename) {
				pbMod = harnesspb.AttachmentModality_ATTACHMENT_MODALITY_TEXT
			}
		}
		att := &harnesspb.Attachment{
			AttachmentId: row.ID,
			Filename:     row.Filename,
			ContentType:  row.ContentType,
			SizeBytes:    row.SizeBytes,
			Modality:     pbMod,
		}
		if r.cfg.HostedFilesBaseURL != "" {
			att.DownloadUrl = strings.TrimRight(r.cfg.HostedFilesBaseURL, "/") + "/" + url.PathEscape(row.ID)
		}
		if r.objects != nil && row.SizeBytes > 0 && row.SizeBytes <= inlineAttachmentMaxBytes {
			key := threads.AttachmentObjectKey(orgID, row.ID, row.Filename)
			if data, err := r.objects.Get(ctx, key); err == nil && len(data) > 0 {
				if pbMod == harnesspb.AttachmentModality_ATTACHMENT_MODALITY_TEXT {
					att.TextExcerpt = truncateRunes(string(data), inlineTextExcerptMaxRunes)
				} else {
					att.InlineData = data
				}
			}
		}
		out = append(out, att)
	}
	return out
}

func (r *Runtime) nextTurnNumber(ctx context.Context, chatID string) int {
	if r.threadsStore == nil {
		return 1
	}
	latest, err := r.threadsStore.LatestTurn(ctx, chatID)
	if err != nil || latest < 0 {
		return 1
	}
	return latest + 1
}

func (r *Runtime) recordSeq(ctx context.Context, commandID string, seq uint64) {
	if seq == 0 || !crypto.IsUUID(commandID) {
		return
	}
	_ = r.store.UpdateLastHarnessSeq(ctx, commandID, seq)
}

func (r *Runtime) recordCheckpoint(ctx context.Context, commandID string, seq uint64, usage usageAccumulator) {
	if !crypto.IsUUID(commandID) || (seq == 0 && !usage.Known) {
		return
	}
	_ = r.store.UpdateTurnCheckpoint(ctx, commandID, seq, usage.toCheckpoint())
}

func isSubstrateNotFound(err error) bool {
	if err == nil {
		return false
	}
	if st, ok := status.FromError(err); ok && st.Code() == codes.NotFound {
		return true
	}
	var grpcErr interface{ GRPCStatus() *status.Status }
	if errors.As(err, &grpcErr) && grpcErr.GRPCStatus().Code() == codes.NotFound {
		return true
	}
	return false
}

func isRetryableSettlementError(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "40001", // serialization_failure
			"40P01", // deadlock_detected
			"53300", // too_many_connections
			"55P03", // lock_not_available
			"57P01", // admin_shutdown
			"57P02", // crash_shutdown
			"57P03", // cannot_connect_now
			"08000", // connection_exception
			"08003", // connection_does_not_exist
			"08006": // connection_failure
			return true
		}
	}
	return errors.Is(err, context.DeadlineExceeded)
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

func (r *Runtime) withTraceMetadata(ctx context.Context, runID string) context.Context {
	var pairs []string
	if tp := r.traceparentFor(runID); tp != "" {
		pairs = append(pairs, "traceparent", tp)
	}
	if trimmed := strings.TrimSpace(runID); trimmed != "" {
		pairs = append(pairs, "x-guild-run-id", trimmed)
	}
	if len(pairs) == 0 {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, pairs...)
}

func (r *Runtime) maybeNameThread(cmd *AdmittedTurn) {
	if r.threadsStore == nil {
		return
	}
	first, err := r.threadsStore.FirstMessageForTitle(r.ctx, cmd.OrgID, cmd.ChatID)
	if err != nil || first == "" {
		return
	}
	var titleClient *http.Client = r.cfg.HTTPClient
	if r.cfg.TitleModel != nil && strings.TrimSpace(r.cfg.TitleModel.URL) != "" {
		principal := r.resolvePrincipalForTurn(r.ctx, cmd)
		titleClient = r.gatewayModelHTTPClient(r.cfg.TitleModel.URL, 12*time.Second, false, gateway.CallerIdentity{
			OrgID:  cmd.OrgID,
			UserID: cmd.UserID,
			Email:  principal.Email,
			Role:   principal.Role,
			Teams:  principal.Teams,
			Roles:  principal.OIDCRoles,
		})
	}
	title, err := GenerateThreadTitle(r.ctx, first, r.cfg.TitleModel, titleClient)
	if err != nil || title == "" {
		title = DeriveTitleFromMessage(first)
	}
	if title != "" {
		_, _ = r.threadsStore.SetGeneratedTitle(r.ctx, cmd.OrgID, cmd.ChatID, title)
	}
}

func (r *Runtime) gatewayModelHTTPClient(targetURL string, timeout time.Duration, disallowRedirects bool, caller gateway.CallerIdentity) *http.Client {
	return NewGatewayAuthHTTPClient(
		r.cfg.HTTPClient,
		targetURL,
		timeout,
		disallowRedirects,
		r.cfg.GatewayInternalKey,
		[]string{r.cfg.GatewayInternalURL, r.cfg.GatewayBaseURL},
		caller,
	)
}

func (r *Runtime) isServerConsumedApprovalTool(ctx context.Context, orgID, serverName, toolName string) bool {
	if isGuildSingleUseApprovalTool(toolName) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(serverName), "guild-gateway") {
		return true
	}
	if r.store == nil || !crypto.IsUUID(orgID) || strings.TrimSpace(toolName) == "" {
		return false
	}
	alwaysAsk, err := r.store.ListAlwaysAskIntegrationTools(ctx, orgID)
	if err != nil {
		return false
	}
	clean := strings.TrimSpace(toolName)
	for _, t := range alwaysAsk {
		if t == clean || "guild-gateway__"+t == clean || "guild-gateway."+t == clean {
			return true
		}
	}
	return false
}

func mergeUniqueStrings(lists ...[]string) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, list := range lists {
		for _, raw := range list {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			if _, dup := seen[s]; dup {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func toolExecutorFor(name string) string {
	switch name {
	case "read_file", "execute", "edit_file", "write_file", "project_read", "project_write", "project_edit", "project_exec":
		return "client"
	default:
		return "server"
	}
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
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
