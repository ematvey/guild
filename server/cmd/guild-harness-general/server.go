package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"guild.dev/server/pkg/harnesspb"
)

const (
	defaultHarnessID          = "general"
	defaultContextWindow      = int32(128000)
	guildInstructionsToken    = "{{GUILD_INSTRUCTIONS}}"
	maxAgenticSteps                = 32
	maxToolResultSummaryBytes      = 16 * 1024
	maxAttachmentFetchBytes        = 8 * 1024 * 1024
	maxTextAttachmentBytes         = 128 * 1024
	defaultMaxCompletedTurnsInMem  = 16
)

// ServerConfig configures a HarnessServer instance.
type ServerConfig struct {
	HarnessID            string
	Version              string
	DataDir              string
	WorkspaceDir         string
	DisableSandboxTools  bool
	DefaultContextWindow int32
	// DeferToolsThreshold controls automatic deferred MCP tool loading.
	// Zero defaults to defaultDeferToolsThreshold (24); negative values disable deferral.
	DeferToolsThreshold int
	// MaxCompletedTurnsInMemory bounds how many completed turns stay cached in memory
	// after their journal is persisted to disk. Zero defaults to defaultMaxCompletedTurnsInMem (16).
	MaxCompletedTurnsInMemory int
	AuthHeader                string
	Logger                    *slog.Logger
}

// HarnessServer implements guild.harness.v1.HarnessService natively with zero kagent dependencies.
type HarnessServer struct {
	harnesspb.UnimplementedHarnessServiceServer

	harnessID                 string
	version                   string
	workspaceDir              string
	disableSandboxTools       bool
	defaultContextWindow      int32
	maxCompletedTurnsInMemory int
	authHeader                string
	store                     *SessionStore
	llm                       *LLMClient
	mcp                       *MCPBridge
	httpClient                *http.Client
	logger                    *slog.Logger

	mu               sync.RWMutex
	configured       bool
	session          *PersistedSession
	activatedTools   map[string]bool
	turns            map[string]*turnExecution
	completedTurnSeq uint64

	turnMu sync.Mutex
	bgWG   sync.WaitGroup
}

// NewHarnessServer constructs a HarnessServer ready to register on a gRPC h2c server.
func NewHarnessServer(cfg ServerConfig) *HarnessServer {
	if strings.TrimSpace(cfg.HarnessID) == "" {
		cfg.HarnessID = defaultHarnessID
	}
	if strings.TrimSpace(cfg.Version) == "" {
		cfg.Version = Version
	}
	if cfg.DefaultContextWindow <= 0 {
		cfg.DefaultContextWindow = defaultContextWindow
	}
	deferThreshold := cfg.DeferToolsThreshold
	if deferThreshold == 0 {
		deferThreshold = defaultDeferToolsThreshold
	}
	maxCompletedInMem := cfg.MaxCompletedTurnsInMemory
	if maxCompletedInMem <= 0 {
		maxCompletedInMem = defaultMaxCompletedTurnsInMem
	}
	if strings.TrimSpace(cfg.AuthHeader) == "" {
		cfg.AuthHeader = "placeholder"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	workspaceDir := strings.TrimSpace(cfg.WorkspaceDir)
	if workspaceDir == "" {
		if strings.TrimSpace(cfg.DataDir) != "" {
			workspaceDir = filepath.Join(strings.TrimSpace(cfg.DataDir), "workspace")
		} else {
			workspaceDir = filepath.Join(os.TempDir(), "guild-harness-workspace")
		}
	}
	if abs, err := filepath.Abs(workspaceDir); err == nil {
		workspaceDir = abs
	}
	if !cfg.DisableSandboxTools {
		if err := ensureWritableWorkspaceDir(workspaceDir); err != nil {
			cfg.Logger.Warn("failed to initialize writable workspace directory", "dir", workspaceDir, "err", err)
		}
	}
	return &HarnessServer{
		harnessID:                 cfg.HarnessID,
		version:                   cfg.Version,
		workspaceDir:              workspaceDir,
		disableSandboxTools:       cfg.DisableSandboxTools,
		defaultContextWindow:      cfg.DefaultContextWindow,
		maxCompletedTurnsInMemory: maxCompletedInMem,
		authHeader:                cfg.AuthHeader,
		store:                NewSessionStore(cfg.DataDir),
		llm:                  NewLLMClient(cfg.AuthHeader),
		mcp:                  NewMCPBridge(cfg.AuthHeader, deferThreshold, cfg.Logger),
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		logger:         cfg.Logger,
		activatedTools: make(map[string]bool),
		turns:          make(map[string]*turnExecution),
	}
}

func ensureWritableWorkspaceDir(workspaceDir string) error {
	if err := os.MkdirAll(workspaceDir, 0o750); err != nil {
		return err
	}
	if isDirWritable(workspaceDir) {
		return nil
	}
	// Self-heal an empty non-writable directory (e.g. a root-owned 0755 /data/workspace
	// pre-created by an older container WORKDIR inside a 0777 DurableDir /data mount).
	// os.Remove only removes empty directories, so existing user files are never deleted.
	if err := os.Remove(workspaceDir); err != nil {
		return fmt.Errorf("workspace dir %q is not writable and could not be recreated: %w", workspaceDir, err)
	}
	if err := os.MkdirAll(workspaceDir, 0o750); err != nil {
		return fmt.Errorf("recreate workspace dir %q: %w", workspaceDir, err)
	}
	if !isDirWritable(workspaceDir) {
		return fmt.Errorf("workspace dir %q is still not writable after recreation", workspaceDir)
	}
	return nil
}

func isDirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".guild-write-check-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

// HarnessID returns the stable harness identifier advertised in /readyz and GetCapabilities.
func (s *HarnessServer) HarnessID() string {
	return s.harnessID
}

// IsConfigured reports whether ConfigureSession has completed for this server instance.
func (s *HarnessServer) IsConfigured() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.configured
}

// Shutdown cancels any active turns and waits briefly for background goroutines to settle.
func (s *HarnessServer) Shutdown(timeout time.Duration) {
	s.mu.RLock()
	for _, t := range s.turns {
		t.requestCancel("harness shutting down")
	}
	s.mu.RUnlock()

	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

func (s *HarnessServer) capabilitiesLocked() *harnesspb.CapabilitiesResponse {
	ctxWindow := s.defaultContextWindow
	if s.session != nil && s.session.MaxContextTokens > 0 {
		ctxWindow = s.session.MaxContextTokens
	}
	return &harnesspb.CapabilitiesResponse{
		HarnessId:           s.harnessID,
		HarnessVersion:      s.version,
		SupportsThinking:    true,
		SupportsCompaction:  true,
		CompactionCommand:   "/compact",
		SupportsSteering:    true,
		SupportsApprovals:   true,
		SupportsAskUser:     true,
		SupportsSubagents:   true,
		ContextWindowTokens: ctxWindow,
		SupportedProtocols:  []string{"openai_chat"},
	}
}

// GetCapabilities implements HarnessService.GetCapabilities.
func (s *HarnessServer) GetCapabilities(_ context.Context, _ *harnesspb.GetCapabilitiesRequest) (*harnesspb.CapabilitiesResponse, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.capabilitiesLocked(), nil
}

// ConfigureSession implements HarnessService.ConfigureSession idempotently while preserving /data history.
func (s *HarnessServer) ConfigureSession(ctx context.Context, req *harnesspb.ConfigureSessionRequest) (*harnesspb.ConfigureSessionResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is required")
	}

	next := persistedFromConfig(req)
	var resumed bool

	s.mu.Lock()
	var existing *PersistedSession
	if s.session != nil && (next.SessionID == "" || s.session.SessionID == next.SessionID) {
		existing = s.session
	} else {
		disk, err := s.store.LoadSession()
		if err != nil {
			s.logger.Warn("failed to load persisted session.json", "err", err)
		} else if disk != nil && (next.SessionID == "" || disk.SessionID == "" || disk.SessionID == next.SessionID) {
			existing = disk
		}
	}

	if existing != nil {
		if next.SessionID == "" {
			next.SessionID = existing.SessionID
		}
		if len(existing.Messages) > 0 {
			next.Messages = make([]ChatMessage, len(existing.Messages))
			copy(next.Messages, existing.Messages)
		}
		if len(existing.ActivatedTools) > 0 {
			next.ActivatedTools = append([]string(nil), existing.ActivatedTools...)
		}
		next.LastOccupiedTokens = existing.LastOccupiedTokens
		next.CompactionCount = existing.CompactionCount
		resumed = len(existing.Messages) > 0 || existing.CompactionCount > 0
	}

	if err := s.store.SaveSession(next); err != nil {
		s.mu.Unlock()
		return nil, status.Errorf(codes.Internal, "persist session config: %v", err)
	}

	s.session = next
	s.activatedTools = make(map[string]bool, len(next.ActivatedTools))
	for _, name := range next.ActivatedTools {
		if name != "" {
			s.activatedTools[name] = true
		}
	}
	s.configured = true
	caps := s.capabilitiesLocked()
	s.mu.Unlock()

	s.mcp.Configure(ctx, req.GetMcpServers())

	return &harnesspb.ConfigureSessionResponse{
		Ok:                   true,
		ResumedExistingState: resumed,
		Capabilities:         caps,
	}, nil
}

// RunTurn implements HarnessService.RunTurn over a bidirectional gRPC stream.
func (s *HarnessServer) RunTurn(stream grpc.BidiStreamingServer[harnesspb.ClientFrame, harnesspb.ServerFrame]) error {
	first, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return status.Error(codes.InvalidArgument, "missing opening ClientFrame")
		}
		return err
	}

	if !s.IsConfigured() {
		return status.Error(codes.FailedPrecondition, "session_not_configured")
	}

	traceHeaders := extractTraceHeaders(stream.Context())

	var (
		turn           *turnExecution
		resumeAfterSeq uint64
		replayedDisk   []*harnesspb.ServerFrame
	)

	switch f := first.GetFrame().(type) {
	case *harnesspb.ClientFrame_StartTurn:
		st := f.StartTurn
		turnID := strings.TrimSpace(st.GetTurnId())
		if turnID == "" {
			turnID = "turn-" + uuid.NewString()
		}
		resumeAfterSeq = st.GetResumeAfterSeq()
		if traceHeaders["X-Guild-Run-Id"] == "" && turnID != "" {
			if traceHeaders == nil {
				traceHeaders = make(map[string]string, 1)
			}
			traceHeaders["X-Guild-Run-Id"] = turnID
		}
		var startErr error
		turn, replayedDisk, startErr = s.getOrStartTurn(turnID, resumeAfterSeq, func(t *turnExecution) {
			s.executeTurn(t, st, traceHeaders)
		})
		if startErr != nil {
			return startErr
		}

	case *harnesspb.ClientFrame_CompactSession:
		cs := f.CompactSession
		turnID := strings.TrimSpace(cs.GetTurnId())
		if turnID == "" {
			turnID = "compact-" + uuid.NewString()
		}
		resumeAfterSeq = cs.GetResumeAfterSeq()
		if traceHeaders["X-Guild-Run-Id"] == "" && turnID != "" {
			if traceHeaders == nil {
				traceHeaders = make(map[string]string, 1)
			}
			traceHeaders["X-Guild-Run-Id"] = turnID
		}
		var startErr error
		turn, replayedDisk, startErr = s.getOrStartTurn(turnID, resumeAfterSeq, func(t *turnExecution) {
			s.executeCompaction(t, cs, traceHeaders)
		})
		if startErr != nil {
			return startErr
		}

	default:
		return status.Error(codes.InvalidArgument, "first ClientFrame must be StartTurn or CompactSession")
	}

	if replayedDisk != nil {
		for _, frame := range replayedDisk {
			if frame.GetSeq() > resumeAfterSeq {
				if err := stream.Send(frame); err != nil {
					return err
				}
			}
		}
		return nil
	}

	// Read subsequent control frames concurrently. Transport EOF or disconnect
	// intentionally does NOT cancel the turn (Spec §5.2).
	streamDone := make(chan struct{})
	defer close(streamDone)
	go func() {
		for {
			select {
			case <-streamDone:
				return
			default:
			}
			frame, rerr := stream.Recv()
			if rerr != nil {
				return
			}
			turn.handleClientFrame(frame)
		}
	}()

	return turn.streamFrames(stream.Context(), resumeAfterSeq, stream.Send)
}

// ResumeStream implements HarnessService.ResumeStream for read-only exact-once frame replay.
func (s *HarnessServer) ResumeStream(req *harnesspb.ResumeStreamRequest, stream grpc.ServerStreamingServer[harnesspb.ServerFrame]) error {
	turnID := strings.TrimSpace(req.GetTurnId())
	if turnID == "" {
		return status.Error(codes.InvalidArgument, "turn_id is required")
	}

	s.mu.RLock()
	turn, ok := s.turns[turnID]
	s.mu.RUnlock()
	if ok {
		return turn.streamFrames(stream.Context(), req.GetAfterSeq(), stream.Send)
	}

	frames, err := s.store.LoadTurnJournal(turnID)
	if err != nil {
		return status.Errorf(codes.Internal, "load turn journal: %v", err)
	}
	if len(frames) == 0 || !hasTerminalTurnFrame(frames) {
		s.mu.Lock()
		running, rerr := s.store.HasTurnRunningCheckpoint(turnID)
		if rerr == nil && (running || len(frames) > 0) {
			frames = s.finalizeInterruptedTurnLocked(turnID, req.GetAfterSeq())
		}
		s.mu.Unlock()
	}
	if len(frames) == 0 {
		return status.Errorf(codes.NotFound, "turn %q not found", turnID)
	}
	for _, frame := range frames {
		if frame.GetSeq() > req.GetAfterSeq() {
			if err := stream.Send(frame); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasTerminalTurnFrame(frames []*harnesspb.ServerFrame) bool {
	for _, f := range frames {
		if f != nil && f.GetTurnCompleted() != nil {
			return true
		}
	}
	return false
}

func (s *HarnessServer) repairDanglingToolCallsLocked() {
	if s.session == nil || len(s.session.Messages) == 0 {
		return
	}
	var repaired []ChatMessage
	changed := false
	msgs := s.session.Messages
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		repaired = append(repaired, m)
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		answered := make(map[string]bool, len(m.ToolCalls))
		j := i + 1
		for j < len(msgs) && msgs[j].Role == "tool" {
			answered[msgs[j].ToolCallID] = true
			repaired = append(repaired, msgs[j])
			j++
		}
		for _, tc := range m.ToolCalls {
			if answered[tc.ID] {
				continue
			}
			changed = true
			repaired = append(repaired, ChatMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Text:       `{"interrupted":true,"error":"Tool execution interrupted by harness restart"}`,
			})
		}
		i = j - 1
	}
	if changed {
		s.session.Messages = repaired
		if s.store != nil {
			_ = s.store.SaveSession(s.session)
		}
	}
}

func (s *HarnessServer) finalizeInterruptedTurnLocked(turnID string, resumeAfterSeq uint64) []*harnesspb.ServerFrame {
	s.repairDanglingToolCallsLocked()
	seq := uint64(1)
	if resumeAfterSeq >= seq {
		seq = resumeAfterSeq + 1
	}
	frames := []*harnesspb.ServerFrame{
		{
			Seq:       seq,
			TurnId:    turnID,
			EmittedAt: timestamppb.Now(),
			Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
					ErrorCode:    "turn_interrupted_by_restart",
					ErrorMessage: "harness restarted mid-turn; side-effecting execution was not replayed",
				},
			},
		},
	}
	if s.store != nil {
		_ = s.store.SaveTurnJournal(turnID, frames)
	}
	return frames
}

func (s *HarnessServer) getOrStartTurn(turnID string, resumeAfterSeq uint64, runner func(*turnExecution)) (*turnExecution, []*harnesspb.ServerFrame, error) {
	s.mu.Lock()
	if existing, ok := s.turns[turnID]; ok {
		s.mu.Unlock()
		return existing, nil, nil
	}
	if s.store != nil {
		// Check disk journal for already-settled turn before starting a duplicate execution.
		frames, err := s.store.LoadTurnJournal(turnID)
		if err != nil {
			s.mu.Unlock()
			return nil, nil, status.Errorf(codes.Internal, "load turn journal: %v", err)
		}
		if len(frames) > 0 {
			if hasTerminalTurnFrame(frames) {
				s.mu.Unlock()
				return nil, frames, nil
			}
			interrupted := s.finalizeInterruptedTurnLocked(turnID, resumeAfterSeq)
			s.mu.Unlock()
			return nil, interrupted, nil
		}
		// Check for an unresolved on-disk running checkpoint left by a prior harness crash/restart.
		// Never re-execute side-effecting prompts/tools on reconnect after crash.
		running, err := s.store.HasTurnRunningCheckpoint(turnID)
		if err != nil {
			s.mu.Unlock()
			return nil, nil, status.Errorf(codes.Internal, "check turn running checkpoint: %v", err)
		}
		if running {
			interrupted := s.finalizeInterruptedTurnLocked(turnID, resumeAfterSeq)
			s.mu.Unlock()
			return nil, interrupted, nil
		}
		if err := s.store.SaveTurnRunningCheckpoint(turnID); err != nil {
			s.mu.Unlock()
			return nil, nil, status.Errorf(codes.Internal, "persist turn running checkpoint: %v", err)
		}
	}
	t := newTurnExecution(turnID)
	s.turns[turnID] = t
	s.bgWG.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.bgWG.Done()
		runner(t)
	}()
	return t, nil, nil
}

// ============================================================================
// Turn Execution State Machine
// ============================================================================

type turnExecution struct {
	turnID    string
	uploadURL string

	mu          sync.Mutex
	frames      []*harnesspb.ServerFrame
	nextSeq     uint64
	done        bool
	finishedAt  time.Time
	finishedSeq uint64
	notify      chan struct{}

	cancelMu     sync.Mutex
	cancelFn     context.CancelFunc
	cancelReason string
	cancelled    atomic.Bool

	ctrlMu            sync.Mutex
	pendingApprovals  map[string]chan *harnesspb.ApprovalDecision
	resolvedApprovals map[string]*harnesspb.ApprovalDecision
	pendingQuestions  map[string]chan *harnesspb.AskUserResponse
	resolvedQuestions map[string]*harnesspb.AskUserResponse
	pendingSpawns     map[string]chan *harnesspb.SubagentSpawned
	resolvedSpawns    map[string]*harnesspb.SubagentSpawned
	syncSubagents     map[string]chan *harnesspb.SubagentUpdate
	terminalUpdates   map[string]*harnesspb.SubagentUpdate
	activeSubagents   map[string]string // subagent_run_id -> role
	syncTracked       map[string]bool   // subagent_run_ids waited synchronously
	seenSteerIDs      map[string]bool
	steerQueue        []*harnesspb.SteerTurn
	asyncUpdates      []*harnesspb.SubagentUpdate
}

func newTurnExecution(turnID string) *turnExecution {
	return &turnExecution{
		turnID:            turnID,
		notify:            make(chan struct{}),
		pendingApprovals:  make(map[string]chan *harnesspb.ApprovalDecision),
		resolvedApprovals: make(map[string]*harnesspb.ApprovalDecision),
		pendingQuestions:  make(map[string]chan *harnesspb.AskUserResponse),
		resolvedQuestions: make(map[string]*harnesspb.AskUserResponse),
		pendingSpawns:     make(map[string]chan *harnesspb.SubagentSpawned),
		resolvedSpawns:    make(map[string]*harnesspb.SubagentSpawned),
		syncSubagents:     make(map[string]chan *harnesspb.SubagentUpdate),
		terminalUpdates:   make(map[string]*harnesspb.SubagentUpdate),
		activeSubagents:   make(map[string]string),
		syncTracked:       make(map[string]bool),
		seenSteerIDs:      make(map[string]bool),
	}
}

func (t *turnExecution) setCancelFunc(fn context.CancelFunc) {
	t.cancelMu.Lock()
	t.cancelFn = fn
	already := t.cancelled.Load()
	t.cancelMu.Unlock()
	if already && fn != nil {
		fn()
	}
}

func (t *turnExecution) requestCancel(reason string) {
	t.cancelMu.Lock()
	if strings.TrimSpace(reason) != "" && t.cancelReason == "" {
		t.cancelReason = strings.TrimSpace(reason)
	}
	t.cancelled.Store(true)
	fn := t.cancelFn
	t.cancelMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (t *turnExecution) getCancelReason() string {
	t.cancelMu.Lock()
	defer t.cancelMu.Unlock()
	if t.cancelReason != "" {
		return t.cancelReason
	}
	return "cancelled"
}

func (t *turnExecution) emit(frame *harnesspb.ServerFrame) uint64 {
	t.mu.Lock()
	t.nextSeq++
	seq := t.nextSeq
	frame.Seq = seq
	frame.TurnId = t.turnID
	frame.EmittedAt = timestamppb.Now()
	t.frames = append(t.frames, frame)
	close(t.notify)
	t.notify = make(chan struct{})
	t.mu.Unlock()
	return seq
}

func (t *turnExecution) finish(store *SessionStore) error {
	t.mu.Lock()
	t.done = true
	t.finishedAt = time.Now().UTC()
	snapshot := make([]*harnesspb.ServerFrame, len(t.frames))
	copy(snapshot, t.frames)
	close(t.notify)
	t.notify = make(chan struct{})
	t.mu.Unlock()

	if store != nil {
		return store.SaveTurnJournal(t.turnID, snapshot)
	}
	return nil
}

func (s *HarnessServer) finishTurn(t *turnExecution) {
	if err := t.finish(s.store); err != nil {
		s.logger.Warn("failed to persist turn journal; retaining turn in memory", "turn_id", t.turnID, "err", err)
		return
	}
	s.mu.Lock()
	s.completedTurnSeq++
	seq := s.completedTurnSeq
	t.mu.Lock()
	t.finishedSeq = seq
	t.mu.Unlock()
	s.pruneCompletedTurnsLocked()
	s.mu.Unlock()
}

func (s *HarnessServer) pruneCompletedTurnsLocked() {
	if s.maxCompletedTurnsInMemory <= 0 {
		return
	}
	type completedEntry struct {
		turnID      string
		finishedSeq uint64
	}
	var completed []completedEntry
	for id, t := range s.turns {
		t.mu.Lock()
		done := t.done
		seq := t.finishedSeq
		t.mu.Unlock()
		if done && seq > 0 {
			completed = append(completed, completedEntry{turnID: id, finishedSeq: seq})
		}
	}
	if len(completed) <= s.maxCompletedTurnsInMemory {
		return
	}
	sort.Slice(completed, func(i, j int) bool {
		return completed[i].finishedSeq < completed[j].finishedSeq
	})
	excess := len(completed) - s.maxCompletedTurnsInMemory
	for i := 0; i < excess; i++ {
		delete(s.turns, completed[i].turnID)
	}
}

func (t *turnExecution) streamFrames(ctx context.Context, afterSeq uint64, send func(*harnesspb.ServerFrame) error) error {
	cursor := afterSeq
	for {
		t.mu.Lock()
		var batch []*harnesspb.ServerFrame
		if int(cursor) < len(t.frames) {
			batch = make([]*harnesspb.ServerFrame, len(t.frames)-int(cursor))
			copy(batch, t.frames[int(cursor):])
		}
		done := t.done
		notify := t.notify
		t.mu.Unlock()

		for _, frame := range batch {
			if err := send(frame); err != nil {
				return err
			}
			cursor = frame.GetSeq()
		}
		if done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-notify:
		}
	}
}

func (t *turnExecution) handleClientFrame(frame *harnesspb.ClientFrame) {
	if frame == nil {
		return
	}
	switch f := frame.GetFrame().(type) {
	case *harnesspb.ClientFrame_CancelTurn:
		t.requestCancel(f.CancelTurn.GetReason())

	case *harnesspb.ClientFrame_SteerTurn:
		st := f.SteerTurn
		if st == nil {
			return
		}
		t.ctrlMu.Lock()
		if st.GetSteerId() != "" {
			if t.seenSteerIDs[st.GetSteerId()] {
				t.ctrlMu.Unlock()
				return
			}
			t.seenSteerIDs[st.GetSteerId()] = true
		}
		t.steerQueue = append(t.steerQueue, st)
		t.ctrlMu.Unlock()

	case *harnesspb.ClientFrame_ApprovalDecision:
		dec := f.ApprovalDecision
		if dec == nil || dec.GetApprovalId() == "" {
			return
		}
		t.ctrlMu.Lock()
		t.resolvedApprovals[dec.GetApprovalId()] = dec
		if ch, ok := t.pendingApprovals[dec.GetApprovalId()]; ok {
			delete(t.pendingApprovals, dec.GetApprovalId())
			ch <- dec
			close(ch)
		}
		t.ctrlMu.Unlock()

	case *harnesspb.ClientFrame_AskUserResponse:
		resp := f.AskUserResponse
		if resp == nil || resp.GetQuestionId() == "" {
			return
		}
		t.ctrlMu.Lock()
		t.resolvedQuestions[resp.GetQuestionId()] = resp
		if ch, ok := t.pendingQuestions[resp.GetQuestionId()]; ok {
			delete(t.pendingQuestions, resp.GetQuestionId())
			ch <- resp
			close(ch)
		}
		t.ctrlMu.Unlock()

	case *harnesspb.ClientFrame_SubagentSpawned:
		sp := f.SubagentSpawned
		if sp == nil || sp.GetRequestId() == "" {
			return
		}
		t.ctrlMu.Lock()
		t.resolvedSpawns[sp.GetRequestId()] = sp
		if ch, ok := t.pendingSpawns[sp.GetRequestId()]; ok {
			delete(t.pendingSpawns, sp.GetRequestId())
			ch <- sp
			close(ch)
		}
		t.ctrlMu.Unlock()

	case *harnesspb.ClientFrame_SubagentUpdate:
		upd := f.SubagentUpdate
		if upd == nil || upd.GetSubagentRunId() == "" {
			return
		}
		runID := upd.GetSubagentRunId()
		t.ctrlMu.Lock()
		if upd.GetTerminal() {
			if _, alreadyTerminal := t.terminalUpdates[runID]; alreadyTerminal {
				t.ctrlMu.Unlock()
				return
			}
			delete(t.activeSubagents, runID)
			t.terminalUpdates[runID] = upd
			if ch, ok := t.syncSubagents[runID]; ok {
				delete(t.syncSubagents, runID)
				ch <- upd
				close(ch)
				t.ctrlMu.Unlock()
				return
			}
		}
		if !t.syncTracked[runID] {
			t.asyncUpdates = append(t.asyncUpdates, upd)
		}
		t.ctrlMu.Unlock()
	}
}

func (t *turnExecution) registerApprovalWaiter(approvalID string) <-chan *harnesspb.ApprovalDecision {
	ch := make(chan *harnesspb.ApprovalDecision, 1)
	t.ctrlMu.Lock()
	if existing, ok := t.resolvedApprovals[approvalID]; ok {
		ch <- existing
		close(ch)
	} else {
		t.pendingApprovals[approvalID] = ch
	}
	t.ctrlMu.Unlock()
	return ch
}

func (t *turnExecution) registerQuestionWaiter(questionID string) <-chan *harnesspb.AskUserResponse {
	ch := make(chan *harnesspb.AskUserResponse, 1)
	t.ctrlMu.Lock()
	if existing, ok := t.resolvedQuestions[questionID]; ok {
		ch <- existing
		close(ch)
	} else {
		t.pendingQuestions[questionID] = ch
	}
	t.ctrlMu.Unlock()
	return ch
}

func (t *turnExecution) registerSpawnWaiter(requestID string) <-chan *harnesspb.SubagentSpawned {
	ch := make(chan *harnesspb.SubagentSpawned, 1)
	t.ctrlMu.Lock()
	if existing, ok := t.resolvedSpawns[requestID]; ok {
		ch <- existing
		close(ch)
	} else {
		t.pendingSpawns[requestID] = ch
	}
	t.ctrlMu.Unlock()
	return ch
}

func (t *turnExecution) registerSyncSubagent(runID, role string) <-chan *harnesspb.SubagentUpdate {
	ch := make(chan *harnesspb.SubagentUpdate, 1)
	t.ctrlMu.Lock()
	t.syncTracked[runID] = true
	if existing, ok := t.terminalUpdates[runID]; ok {
		ch <- existing
		close(ch)
	} else {
		t.activeSubagents[runID] = role
		t.syncSubagents[runID] = ch
	}
	t.ctrlMu.Unlock()
	return ch
}

func (t *turnExecution) registerAsyncSubagent(runID, role string) {
	t.ctrlMu.Lock()
	if _, alreadyDone := t.terminalUpdates[runID]; !alreadyDone {
		t.activeSubagents[runID] = role
	}
	t.ctrlMu.Unlock()
}

func (t *turnExecution) drainPendingInjections() ([]*harnesspb.SteerTurn, []*harnesspb.SubagentUpdate) {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	var steers []*harnesspb.SteerTurn
	if len(t.steerQueue) > 0 {
		steers = t.steerQueue
		t.steerQueue = nil
	}
	var updates []*harnesspb.SubagentUpdate
	if len(t.asyncUpdates) > 0 {
		updates = t.asyncUpdates
		t.asyncUpdates = nil
	}
	return steers, updates
}

func (t *turnExecution) pendingInjectionReason() string {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	if len(t.steerQueue) > 0 {
		return "after_steer"
	}
	if len(t.asyncUpdates) > 0 {
		return "checkpoint"
	}
	return ""
}

func (t *turnExecution) hasPendingInjections() bool {
	return t.pendingInjectionReason() != ""
}

func (t *turnExecution) drainActiveSubagents() []string {
	t.ctrlMu.Lock()
	defer t.ctrlMu.Unlock()
	ids := make([]string, 0, len(t.activeSubagents))
	for id := range t.activeSubagents {
		ids = append(ids, id)
	}
	t.activeSubagents = make(map[string]string)
	return ids
}

func (t *turnExecution) removeActiveSubagent(runID string) {
	t.ctrlMu.Lock()
	delete(t.activeSubagents, runID)
	t.ctrlMu.Unlock()
}

// ============================================================================
// Turn Execution & Compaction Loops
// ============================================================================

func (s *HarnessServer) snapshotSession() *PersistedSession {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.session == nil {
		return nil
	}
	cp := *s.session
	if len(s.session.Messages) > 0 {
		cp.Messages = make([]ChatMessage, len(s.session.Messages))
		copy(cp.Messages, s.session.Messages)
	}
	if len(s.session.ActivatedTools) > 0 {
		cp.ActivatedTools = append([]string(nil), s.session.ActivatedTools...)
	}
	if s.session.SubagentPolicy != nil {
		sp := *s.session.SubagentPolicy
		sp.AllowedProfiles = append([]string(nil), s.session.SubagentPolicy.AllowedProfiles...)
		cp.SubagentPolicy = &sp
	}
	return &cp
}

func (s *HarnessServer) commitHistory(messages []ChatMessage, lastOccupied int32, incCompaction bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session == nil {
		return nil
	}
	candidate := *s.session
	candidate.Messages = pruneHistoryImages(messages, maxTotalHistoryImageBytes)
	candidate.ActivatedTools = sortedMapKeys(s.activatedTools)
	if lastOccupied >= 0 {
		candidate.LastOccupiedTokens = lastOccupied
	}
	if incCompaction {
		candidate.CompactionCount++
	}
	if s.store != nil {
		if err := s.store.SaveSession(&candidate); err != nil {
			s.logger.Warn("failed to persist session.json", "err", err)
			return err
		}
	}
	*s.session = candidate
	return nil
}

func (s *HarnessServer) activateTools(names ...string) {
	if len(names) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activatedTools == nil {
		s.activatedTools = make(map[string]bool, len(names))
	}
	changed := false
	for _, name := range names {
		if name == "" {
			continue
		}
		if !s.activatedTools[name] {
			s.activatedTools[name] = true
			changed = true
		}
	}
	if changed && s.session != nil {
		s.session.ActivatedTools = sortedMapKeys(s.activatedTools)
	}
}

func (s *HarnessServer) snapshotActivatedTools() map[string]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.activatedTools) == 0 {
		return nil
	}
	cp := make(map[string]bool, len(s.activatedTools))
	for k, v := range s.activatedTools {
		if v {
			cp[k] = true
		}
	}
	return cp
}

func sortedMapKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func (s *HarnessServer) executeTurn(turn *turnExecution, start *harnesspb.StartTurn, traceHeaders map[string]string) {
	defer s.finishTurn(turn)

	turnCtx, cancel := context.WithCancel(context.Background())
	turn.setCancelFunc(cancel)
	defer cancel()

	s.turnMu.Lock()
	defer s.turnMu.Unlock()

	sess := s.snapshotSession()
	if sess == nil {
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
				ErrorCode:    "session_not_configured",
				ErrorMessage: "session is not configured",
			},
		}})
		return
	}

	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
		PhaseChanged: &harnesspb.PhaseChanged{
			Phase:  harnesspb.TurnPhase_TURN_PHASE_STARTING,
			Detail: "Preparing turn",
		},
	}})

	contextLimit := sess.MaxContextTokens
	if contextLimit <= 0 {
		contextLimit = s.defaultContextWindow
	}

	s.mcp.EnsureDiscovered(turnCtx, traceHeaders)
	turn.uploadURL = strings.TrimSpace(start.GetUploadUrl())
	uploadEnabled := turn.uploadURL != ""
	systemPrompt := renderSystemPrompt(sess.BaseSystemPrompt, start.GetTurnInstructions())
	if hint := s.sandboxPromptHint(uploadEnabled); hint != "" {
		systemPrompt = appendSystemPromptSection(systemPrompt, hint)
	}
	if catalog := s.mcp.DeferredCatalogPrompt(); catalog != "" {
		systemPrompt = appendSystemPromptSection(systemPrompt, catalog)
	}
	subagentsEnabled := isSubagentEnabled(sess.SubagentPolicy)

	history := append([]ChatMessage(nil), sess.Messages...)
	userMsg := s.buildUserMessage(turnCtx, start.GetUserText(), start.GetAttachments(), traceHeaders)
	history = append(history, userMsg)

	lastOccupied := sess.LastOccupiedTokens

	emitCancel := func() {
		reason := turn.getCancelReason()
		for _, subID := range turn.drainActiveSubagents() {
			turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_CancelSubagentRequest{
				CancelSubagentRequest: &harnesspb.CancelSubagentRequest{
					SubagentRunId: subID,
					Reason:        reason,
				},
			}})
		}
		s.commitHistory(history, lastOccupied, false)
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status:       harnesspb.TurnStatus_TURN_STATUS_CANCELLED,
				ErrorMessage: reason,
			},
		}})
	}

	for step := 0; step < maxAgenticSteps; step++ {
		if turn.cancelled.Load() || turnCtx.Err() != nil {
			emitCancel()
			return
		}

		// Inject any steering messages or async subagent updates queued before this step.
		steers, asyncUpdates := turn.drainPendingInjections()
		for _, st := range steers {
			steerMsg := s.buildUserMessage(turnCtx, st.GetText(), st.GetAttachments(), traceHeaders)
			history = append(history, steerMsg)
		}
		if len(asyncUpdates) > 0 {
			consumedIDs := make([]string, 0, len(asyncUpdates))
			for _, upd := range asyncUpdates {
				history = append(history, formatAsyncSubagentMessage(upd))
				if id := strings.TrimSpace(upd.GetSubagentRunId()); id != "" {
					consumedIDs = append(consumedIDs, id)
				}
			}
			// Persist injected async subagent results to session.json BEFORE acknowledging
			// consumption so a harness restart cannot lose results after Runtime marks delivered_at.
			if err := s.commitHistory(history, -1, false); err != nil {
				s.logger.Warn("skipping subagent_consumed ack because session.json persistence failed",
					"turn_id", turn.turnID, "err", err)
			} else if len(consumedIDs) > 0 {
				turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
					PhaseChanged: &harnesspb.PhaseChanged{
						Phase:  harnesspb.TurnPhase_TURN_PHASE_WORKING,
						Detail: "subagent_consumed:" + strings.Join(consumedIDs, ","),
					},
				}})
			}
		}

		// Proactive auto-compaction before calling the model when context occupancy
		// approaches contextLimit (guarded per step so it never loops).
		autoCompactedThisStep := false
		overflowRetriedThisStep := false
		if contextLimit > 0 && len(history) > 2 {
			reserve := autoCompactionReserveTokens(contextLimit)
			threshold := contextLimit - reserve
			currentTokens := estimateHistoryTokens(history) + estimateTextTokens(systemPrompt)
			if lastOccupied > currentTokens {
				currentTokens = lastOccupied
			}
			if currentTokens >= threshold {
				autoCompactedThisStep = true
				if newHist, newOcc, ok := s.runInTurnCompaction(turnCtx, turn, sess, history, currentTokens, contextLimit, false, traceHeaders); ok {
					history = newHist
					lastOccupied = newOcc
				}
			}
		}

		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
			PhaseChanged: &harnesspb.PhaseChanged{
				Phase:  harnesspb.TurnPhase_TURN_PHASE_WORKING,
				Detail: "Generating response",
			},
		}})

		partID := fmt.Sprintf("step-%d", step+1)
		var streamedText, streamedThinking bool
		tools := s.buildToolDefs(subagentsEnabled, uploadEnabled)

		var resp *LLMResponse
		var err error
		for {
			history = pruneHistoryImages(history, maxTotalHistoryImageBytes)
			reqMsgs := make([]ChatMessage, 0, len(history)+1)
			if strings.TrimSpace(systemPrompt) != "" {
				reqMsgs = append(reqMsgs, ChatMessage{Role: "system", Text: systemPrompt})
			}
			reqMsgs = append(reqMsgs, history...)

			streamedText = false
			streamedThinking = false
			resp, err = s.llm.StreamChatCompletion(
				turnCtx,
				sess.GatewayBaseURL,
				sess.ModelRoute,
				reqMsgs,
				tools,
				traceHeaders,
				LLMStreamCallbacks{
					OnThinkingDelta: func(delta string) {
						streamedThinking = true
						turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ThinkingDelta{
							ThinkingDelta: &harnesspb.ThinkingDelta{
								PartId: partID,
								Delta:  delta,
							},
						}})
					},
					OnTextDelta: func(delta string) {
						streamedText = true
						turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TextDelta{
							TextDelta: &harnesspb.TextDelta{
								PartId: partID,
								Delta:  delta,
							},
						}})
					},
				},
			)
			if err != nil && !turn.cancelled.Load() && turnCtx.Err() == nil && isContextOverflowError(err) && !overflowRetriedThisStep {
				overflowRetriedThisStep = true
				beforeTok := lastOccupied
				if est := estimateHistoryTokens(history) + estimateTextTokens(systemPrompt); est > beforeTok {
					beforeTok = est
				}
				if contextLimit > beforeTok {
					beforeTok = contextLimit
				}
				if newHist, newOcc, ok := s.runInTurnCompaction(turnCtx, turn, sess, history, beforeTok, contextLimit, true, traceHeaders); ok {
					history = newHist
					lastOccupied = newOcc
					continue
				}
			}
			break
		}
		_ = autoCompactedThisStep
		if err != nil {
			if turn.cancelled.Load() || errors.Is(turnCtx.Err(), context.Canceled) {
				emitCancel()
				return
			}
			errCode := "model_error"
			var llmErr *LLMError
			if errors.As(err, &llmErr) && llmErr.Code != "" {
				errCode = llmErr.Code
			}
			s.commitHistory(history, lastOccupied, false)
			turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
					ErrorCode:    errCode,
					ErrorMessage: err.Error(),
				},
			}})
			return
		}

		modelName := resp.Model
		if modelName == "" {
			modelName = sess.ModelRoute
		}
		if resp.Usage != nil {
			turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_UsageReport{
				UsageReport: &harnesspb.UsageReport{
					InputTokens:     resp.Usage.PromptTokens,
					OutputTokens:    resp.Usage.CompletionTokens,
					CachedTokens:    resp.Usage.CachedTokens,
					ReasoningTokens: resp.Usage.ReasoningTokens,
					Model:           modelName,
				},
			}})
			lastOccupied = int32(resp.Usage.PromptTokens + resp.Usage.CompletionTokens)
			turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ContextOccupancy{
				ContextOccupancy: &harnesspb.ContextOccupancy{
					SessionId:      sess.SessionID,
					OccupiedTokens: lastOccupied,
					ContextLimit:   contextLimit,
					Model:          modelName,
				},
			}})
		}

		if isTruncatedFinishReason(resp.FinishReason) {
			if resp.Text != "" {
				history = append(history, ChatMessage{
					Role: "assistant",
					Text: resp.Text,
				})
			}
			_ = s.commitHistory(history, lastOccupied, false)
			turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
					FinalText:    resp.Text,
					ErrorCode:    "output_truncated",
					ErrorMessage: "model response reached maximum output token limit (truncated)",
				},
			}})
			return
		}

		history = append(history, ChatMessage{
			Role:      "assistant",
			Text:      resp.Text,
			ToolCalls: resp.ToolCalls,
		})

		if len(resp.ToolCalls) == 0 {
			// If a steering directive or async subagent update arrived during streaming,
			// commit the step and run another LLM round so the model addresses it.
			if reason := turn.pendingInjectionReason(); reason != "" {
				if streamedText || streamedThinking {
					turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_StepCommit{
						StepCommit: &harnesspb.StepCommit{
							StepId: partID,
							Reason: reason,
						},
					}})
				}
				continue
			}
			if err := s.commitHistory(history, lastOccupied, false); err != nil {
				turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
					TurnCompleted: &harnesspb.TurnCompleted{
						Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
						FinalText:    resp.Text,
						ErrorCode:    "session_persist_failed",
						ErrorMessage: fmt.Sprintf("persist session history: %v", err),
					},
				}})
				return
			}
			turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
					FinalText: resp.Text,
				},
			}})
			return
		}

		// Separate pre-tool commentary / thinking from subsequent tool execution and final reply.
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_StepCommit{
			StepCommit: &harnesspb.StepCommit{
				StepId: partID,
				Reason: "before_tools",
			},
		}})

		var stepImages []MCPToolImage
		for i, tc := range resp.ToolCalls {
			if turn.cancelled.Load() || turnCtx.Err() != nil {
				history = appendCancelledToolResults(history, resp.ToolCalls[i:])
				emitCancel()
				return
			}
			toolContent, toolImages, cancelled := s.executeToolCallWithImages(turnCtx, turn, start.GetUnattended(), subagentsEnabled, tc, traceHeaders)
			if cancelled {
				history = appendCancelledToolResults(history, resp.ToolCalls[i:])
				emitCancel()
				return
			}
			history = append(history, ChatMessage{
				Role:       "tool",
				ToolCallID: tc.ID,
				Name:       tc.Function.Name,
				Text:       boundToolResultForHistory(toolContent),
			})
			for _, img := range toolImages {
				if len(stepImages) >= maxMCPToolImages {
					break
				}
				stepImages = append(stepImages, img)
			}
		}
		if len(stepImages) > 0 {
			history = append(history, buildMCPToolImagesMessage(stepImages))
		}

		_ = s.commitHistory(history, lastOccupied, false)
	}

	s.commitHistory(history, lastOccupied, false)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
		TurnCompleted: &harnesspb.TurnCompleted{
			Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
			ErrorCode:    "max_steps_exceeded",
			ErrorMessage: fmt.Sprintf("turn exceeded maximum of %d tool steps", maxAgenticSteps),
		},
	}})
}

func appendCancelledToolResults(history []ChatMessage, remaining []LLMToolCall) []ChatMessage {
	if len(remaining) == 0 {
		return history
	}
	payload, _ := json.Marshal(map[string]any{
		"cancelled": true,
		"error":     "Tool execution cancelled by user",
	})
	text := string(payload)
	for _, tc := range remaining {
		history = append(history, ChatMessage{
			Role:       "tool",
			ToolCallID: tc.ID,
			Name:       tc.Function.Name,
			Text:       text,
		})
	}
	return history
}

func (s *HarnessServer) executeCompaction(turn *turnExecution, req *harnesspb.CompactSession, traceHeaders map[string]string) {
	defer s.finishTurn(turn)

	turnCtx, cancel := context.WithCancel(context.Background())
	turn.setCancelFunc(cancel)
	defer cancel()

	s.turnMu.Lock()
	defer s.turnMu.Unlock()

	sess := s.snapshotSession()
	if sess == nil {
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_CompactionCompleted{
			CompactionCompleted: &harnesspb.CompactionCompleted{
				Compacted: false,
				Reason:    "session_not_configured",
			},
		}})
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
				ErrorCode:    "session_not_configured",
				ErrorMessage: "session is not configured",
			},
		}})
		return
	}

	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
		PhaseChanged: &harnesspb.PhaseChanged{
			Phase:  harnesspb.TurnPhase_TURN_PHASE_COMPACTING,
			Detail: "Compacting conversation context",
		},
	}})

	if len(sess.Messages) == 0 {
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_CompactionCompleted{
			CompactionCompleted: &harnesspb.CompactionCompleted{
				Compacted: false,
				Reason:    "no conversation history to compact",
			},
		}})
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status: harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
			},
		}})
		return
	}

	tokensBefore := sess.LastOccupiedTokens
	if tokensBefore <= 0 {
		tokensBefore = estimateHistoryTokens(sess.Messages)
	}
	contextLimit := sess.MaxContextTokens
	if contextLimit <= 0 {
		contextLimit = s.defaultContextWindow
	}

	res, err := s.compactHistory(turnCtx, turn, sess, sess.Messages, tokensBefore, contextLimit, req.GetInstructions(), false, false, traceHeaders)
	if err != nil {
		if turn.cancelled.Load() || errors.Is(turnCtx.Err(), context.Canceled) {
			turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
				TurnCompleted: &harnesspb.TurnCompleted{
					Status:       harnesspb.TurnStatus_TURN_STATUS_CANCELLED,
					ErrorMessage: turn.getCancelReason(),
				},
			}})
			return
		}
		errCode := "compaction_error"
		if errors.Is(err, errEmptyCompactionSummary) {
			errCode = "compaction_empty_summary"
		} else if errors.Is(err, errTruncatedCompactionSummary) {
			errCode = "compaction_summary_truncated"
		}
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_CompactionCompleted{
			CompactionCompleted: &harnesspb.CompactionCompleted{
				Compacted: false,
				Reason:    err.Error(),
			},
		}})
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
				ErrorCode:    errCode,
				ErrorMessage: err.Error(),
			},
		}})
		return
	}

	if err := s.commitHistory(res.CompactedHistory, res.TokensAfter, true); err != nil {
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_CompactionCompleted{
			CompactionCompleted: &harnesspb.CompactionCompleted{
				Compacted: false,
				Reason:    fmt.Sprintf("persist compacted session: %v", err),
			},
		}})
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
			TurnCompleted: &harnesspb.TurnCompleted{
				Status:       harnesspb.TurnStatus_TURN_STATUS_FAILED,
				ErrorCode:    "session_persist_failed",
				ErrorMessage: fmt.Sprintf("persist compacted session: %v", err),
			},
		}})
		return
	}

	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ContextOccupancy{
		ContextOccupancy: &harnesspb.ContextOccupancy{
			SessionId:      sess.SessionID,
			OccupiedTokens: res.TokensAfter,
			ContextLimit:   contextLimit,
			Model:          res.ModelName,
		},
	}})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_CompactionCompleted{
		CompactionCompleted: &harnesspb.CompactionCompleted{
			Compacted:    true,
			Summary:      res.Summary,
			TokensBefore: res.TokensBefore,
			TokensAfter:  res.TokensAfter,
		},
	}})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_TurnCompleted{
		TurnCompleted: &harnesspb.TurnCompleted{
			Status:    harnesspb.TurnStatus_TURN_STATUS_COMPLETED,
			FinalText: res.Summary,
		},
	}})
}

// ============================================================================
// Tool Execution (Built-in Control Tools + MCP Tools)
// ============================================================================

func (s *HarnessServer) buildToolDefs(subagentsEnabled, uploadEnabled bool) []OpenAIToolDef {
	activated := s.snapshotActivatedTools()
	mcpDefs := s.mcp.ActiveToolDefs(activated)
	deferralActive := s.mcp.DeferralActive()
	extra := 1
	if !s.disableSandboxTools {
		extra += 6
		if uploadEnabled {
			extra++
		}
	}
	if subagentsEnabled {
		extra += 3
	}
	if deferralActive {
		extra++
	}
	defs := make([]OpenAIToolDef, 0, len(mcpDefs)+extra)
	defs = append(defs, mcpDefs...)
	if !s.disableSandboxTools {
		defs = append(defs, sandboxToolDefs()...)
		if uploadEnabled {
			defs = append(defs, uploadFileToolDef())
		}
	}
	if deferralActive {
		defs = append(defs, searchToolsToolDef())
	}
	defs = append(defs, askUserToolDef())
	if subagentsEnabled {
		defs = append(defs, spawnSubagentToolDef(), steerSubagentToolDef(), cancelSubagentToolDef())
	}
	return defs
}

func (s *HarnessServer) executeToolCall(
	ctx context.Context,
	turn *turnExecution,
	unattended bool,
	subagentsEnabled bool,
	tc LLMToolCall,
	traceHeaders map[string]string,
) (result string, cancelled bool) {
	result, _, cancelled = s.executeToolCallWithImages(ctx, turn, unattended, subagentsEnabled, tc, traceHeaders)
	return result, cancelled
}

func (s *HarnessServer) executeToolCallWithImages(
	ctx context.Context,
	turn *turnExecution,
	unattended bool,
	subagentsEnabled bool,
	tc LLMToolCall,
	traceHeaders map[string]string,
) (result string, images []MCPToolImage, cancelled bool) {
	switch tc.Function.Name {
	case "search_tools":
		return s.handleSearchToolsTool(ctx, turn, tc, traceHeaders), nil, false
	case "bash":
		if s.disableSandboxTools {
			return emitSimpleToolError(turn, tc, "harness", "sandbox tools are disabled for this harness"), nil, false
		}
		res, c := s.handleBashTool(ctx, turn, tc)
		return res, nil, c
	case "read_file":
		if s.disableSandboxTools {
			return emitSimpleToolError(turn, tc, "harness", "sandbox tools are disabled for this harness"), nil, false
		}
		return s.handleReadFileTool(turn, tc), nil, false
	case "write_file":
		if s.disableSandboxTools {
			return emitSimpleToolError(turn, tc, "harness", "sandbox tools are disabled for this harness"), nil, false
		}
		return s.handleWriteFileTool(turn, tc), nil, false
	case "edit_file":
		if s.disableSandboxTools {
			return emitSimpleToolError(turn, tc, "harness", "sandbox tools are disabled for this harness"), nil, false
		}
		return s.handleEditFileTool(turn, tc), nil, false
	case "list_files":
		if s.disableSandboxTools {
			return emitSimpleToolError(turn, tc, "harness", "sandbox tools are disabled for this harness"), nil, false
		}
		return s.handleListFilesTool(turn, tc), nil, false
	case "search_files":
		if s.disableSandboxTools {
			return emitSimpleToolError(turn, tc, "harness", "sandbox tools are disabled for this harness"), nil, false
		}
		res, c := s.handleSearchFilesTool(ctx, turn, tc)
		return res, nil, c
	case "upload_file":
		if s.disableSandboxTools {
			return emitSimpleToolError(turn, tc, "harness", "sandbox tools are disabled for this harness"), nil, false
		}
		return s.handleUploadFileTool(ctx, turn, tc, traceHeaders), nil, false
	case "ask_user":
		res, c := s.handleAskUserTool(ctx, turn, unattended, tc)
		return res, nil, c
	case "spawn_subagent":
		if !subagentsEnabled {
			return emitSimpleToolError(turn, tc, "harness", "subagents are not enabled for this session"), nil, false
		}
		res, c := s.handleSpawnSubagentTool(ctx, turn, tc)
		return res, nil, c
	case "steer_subagent":
		if !subagentsEnabled {
			return emitSimpleToolError(turn, tc, "harness", "subagents are not enabled for this session"), nil, false
		}
		return s.handleSteerSubagentTool(turn, tc), nil, false
	case "cancel_subagent":
		if !subagentsEnabled {
			return emitSimpleToolError(turn, tc, "harness", "subagents are not enabled for this session"), nil, false
		}
		return s.handleCancelSubagentTool(turn, tc), nil, false
	default:
		return s.handleMCPTool(ctx, turn, unattended, tc, traceHeaders)
	}
}

func emitSimpleToolError(turn *turnExecution, tc LLMToolCall, serverName, msg string) string {
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      tc.Function.Name,
			ServerName:    serverName,
			ArgumentsJson: canonicalizeJSON(tc.Function.Arguments),
		},
	}})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       true,
			ResultSummary: msg,
		},
	}})
	payload, _ := json.Marshal(map[string]any{"error": msg})
	return string(payload)
}

func (s *HarnessServer) handleSearchToolsTool(ctx context.Context, turn *turnExecution, tc LLMToolCall, traceHeaders map[string]string) string {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "search_tools",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	startTime := time.Now()
	s.mcp.EnsureDiscovered(ctx, traceHeaders)

	var parsed struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		msg := fmt.Sprintf("invalid search_tools arguments: %v", err)
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
			ToolCallCompleted: &harnesspb.ToolCallCompleted{
				CallId:        tc.ID,
				IsError:       true,
				ResultSummary: msg,
				DurationMs:    time.Since(startTime).Milliseconds(),
			},
		}})
		payload, _ := json.Marshal(map[string]any{"error": msg})
		return string(payload)
	}

	type loadedToolItem struct {
		Name        string `json:"name"`
		Server      string `json:"server,omitempty"`
		Description string `json:"description,omitempty"`
	}

	matches, totalMatches := s.mcp.SearchDeferredTools(parsed.Query, parsed.Limit)
	names := make([]string, 0, len(matches))
	items := make([]loadedToolItem, 0, len(matches))
	for _, r := range matches {
		names = append(names, r.ExposedName)
		items = append(items, loadedToolItem{
			Name:        r.ExposedName,
			Server:      r.ServerName,
			Description: truncateOneLine(r.Def.Function.Description, 160),
		})
	}
	s.activateTools(names...)

	var note string
	switch {
	case !s.mcp.DeferralActive():
		note = "All MCP tools are already eagerly loaded."
	case len(items) == 0:
		note = "No matching deferred tools found. Try different keywords or '*' to list available tools."
	case totalMatches > len(items):
		note = fmt.Sprintf("Loaded top %d of %d matching tools; their schemas are available in the next step. Refine your query or increase limit (max %d) to see more.", len(items), totalMatches, maxSearchToolsLimit)
	default:
		note = fmt.Sprintf("Loaded %d matching tool(s); their schemas are available in the next step.", len(items))
	}

	payload, _ := json.Marshal(map[string]any{
		"query":         strings.TrimSpace(parsed.Query),
		"loaded_count":  len(items),
		"total_matches": totalMatches,
		"tools":         items,
		"note":          note,
	})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       false,
			ResultSummary: truncateSummary(string(payload)),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	return string(payload)
}

func (s *HarnessServer) handleMCPTool(
	ctx context.Context,
	turn *turnExecution,
	unattended bool,
	tc LLMToolCall,
	traceHeaders map[string]string,
) (string, []MCPToolImage, bool) {
	route, ok := s.mcp.Lookup(tc.Function.Name)
	if !ok {
		return emitSimpleToolError(turn, tc, "mcp", fmt.Sprintf("unknown tool %q", tc.Function.Name)), nil, false
	}
	if !route.Eager && s.mcp.DeferralActive() {
		s.activateTools(route.ExposedName)
	}

	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      route.RawToolName,
			ServerName:    route.ServerName,
			ArgumentsJson: argsJSON,
		},
	}})

	startTime := time.Now()
	effectiveArgs := argsJSON

	if route.RequiresApproval {
		// Always delegate approval evaluation to Runtime so unattended runs
		// (routines, async subagents, headless runs) honor full_access and
		// approve_for_me judge policies before Runtime auto-denies calls that
		// genuinely require human confirmation.
		approvalID := "apr-" + uuid.NewString()
		waitCh := turn.registerApprovalWaiter(approvalID)
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
			PhaseChanged: &harnesspb.PhaseChanged{
				Phase:  harnesspb.TurnPhase_TURN_PHASE_WAITING_APPROVAL,
				Detail: "Waiting for approval: " + route.RawToolName,
			},
		}})
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ApprovalRequest{
			ApprovalRequest: &harnesspb.ApprovalRequest{
				ApprovalId:    approvalID,
				CallId:        tc.ID,
				ToolName:      route.RawToolName,
				ServerName:    route.ServerName,
				ArgumentsJson: argsJSON,
				Reason:        "approval_required",
			},
		}})

		var decision *harnesspb.ApprovalDecision
		select {
		case dec := <-waitCh:
			decision = dec
		case <-ctx.Done():
			return "", nil, true
		}

		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
			PhaseChanged: &harnesspb.PhaseChanged{
				Phase:  harnesspb.TurnPhase_TURN_PHASE_WORKING,
				Detail: "Resuming tool execution",
			},
		}})

		if decision == nil || !decision.GetApproved() {
			reason := "denied by approver"
			if decision != nil && strings.TrimSpace(decision.GetReason()) != "" {
				reason = strings.TrimSpace(decision.GetReason())
			}
			summary := "Tool execution denied: " + reason
			turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
				ToolCallCompleted: &harnesspb.ToolCallCompleted{
					CallId:        tc.ID,
					IsError:       true,
					ResultSummary: summary,
					DurationMs:    time.Since(startTime).Milliseconds(),
				},
			}})
			payload, _ := json.Marshal(map[string]any{"error": "approval_denied", "reason": reason})
			return string(payload), nil, false
		}

		if mod := strings.TrimSpace(decision.GetModifiedArgsJson()); mod != "" {
			effectiveArgs = mod
		}
	}

	content, images, isErr, callErr := s.mcp.CallTool(ctx, route, effectiveArgs, traceHeaders)
	if callErr != nil && (turn.cancelled.Load() || errors.Is(ctx.Err(), context.Canceled)) {
		return "", nil, true
	}

	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       isErr,
			ResultSummary: truncateSummary(content),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	return content, images, false
}

func (s *HarnessServer) handleAskUserTool(
	ctx context.Context,
	turn *turnExecution,
	unattended bool,
	tc LLMToolCall,
) (string, bool) {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "ask_user",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	startTime := time.Now()

	if unattended {
		msg := "ask_user is unavailable in unattended mode"
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
			ToolCallCompleted: &harnesspb.ToolCallCompleted{
				CallId:        tc.ID,
				IsError:       true,
				ResultSummary: msg,
				DurationMs:    time.Since(startTime).Milliseconds(),
			},
		}})
		payload, _ := json.Marshal(map[string]any{"error": msg})
		return string(payload), false
	}

	questions, err := parseAskUserQuestions(argsJSON)
	if err != nil {
		msg := fmt.Sprintf("invalid ask_user arguments: %v", err)
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
			ToolCallCompleted: &harnesspb.ToolCallCompleted{
				CallId:        tc.ID,
				IsError:       true,
				ResultSummary: msg,
				DurationMs:    time.Since(startTime).Milliseconds(),
			},
		}})
		payload, _ := json.Marshal(map[string]any{"error": msg})
		return string(payload), false
	}

	questionID := "q-" + uuid.NewString()
	waitCh := turn.registerQuestionWaiter(questionID)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
		PhaseChanged: &harnesspb.PhaseChanged{
			Phase:  harnesspb.TurnPhase_TURN_PHASE_WAITING_USER,
			Detail: "Waiting for user response",
		},
	}})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_AskUserRequest{
		AskUserRequest: &harnesspb.AskUserRequest{
			QuestionId: questionID,
			Questions:  questions,
		},
	}})

	var resp *harnesspb.AskUserResponse
	select {
	case r := <-waitCh:
		resp = r
	case <-ctx.Done():
		return "", true
	}

	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
		PhaseChanged: &harnesspb.PhaseChanged{
			Phase:  harnesspb.TurnPhase_TURN_PHASE_WORKING,
			Detail: "Received user response",
		},
	}})

	if resp == nil || resp.GetDismissed() {
		payload, _ := json.Marshal(map[string]any{
			"question_id": questionID,
			"dismissed":   true,
		})
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
			ToolCallCompleted: &harnesspb.ToolCallCompleted{
				CallId:        tc.ID,
				IsError:       true,
				ResultSummary: "User dismissed the question prompt",
				DurationMs:    time.Since(startTime).Milliseconds(),
			},
		}})
		return string(payload), false
	}

	answers := make(map[string][]string, len(resp.GetAnswers()))
	for k, al := range resp.GetAnswers() {
		answers[k] = append([]string(nil), al.GetValues()...)
	}
	payload, _ := json.Marshal(map[string]any{
		"question_id": questionID,
		"dismissed":   false,
		"answers":     answers,
	})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       false,
			ResultSummary: truncateSummary(string(payload)),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	return string(payload), false
}

func (s *HarnessServer) handleSpawnSubagentTool(
	ctx context.Context,
	turn *turnExecution,
	tc LLMToolCall,
) (string, bool) {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "spawn_subagent",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	startTime := time.Now()

	var parsed struct {
		Role            string   `json:"role"`
		Prompt          string   `json:"prompt"`
		Mode            string   `json:"mode"`
		Profile         string   `json:"profile"`
		ProfileOverride string   `json:"profile_override"`
		ModelRoute      string   `json:"model_route"`
		ModelOverride   string   `json:"model_override"`
		ToolAllowlist   []string `json:"tool_allowlist"`
		TimeoutSeconds  int32    `json:"timeout_seconds"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		msg := fmt.Sprintf("invalid spawn_subagent arguments: %v", err)
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
			ToolCallCompleted: &harnesspb.ToolCallCompleted{
				CallId:        tc.ID,
				IsError:       true,
				ResultSummary: msg,
				DurationMs:    time.Since(startTime).Milliseconds(),
			},
		}})
		payload, _ := json.Marshal(map[string]any{"error": msg})
		return string(payload), false
	}

	role := strings.TrimSpace(parsed.Role)
	if role == "" {
		role = "Subagent"
	}
	profile := strings.TrimSpace(parsed.Profile)
	if profile == "" {
		profile = strings.TrimSpace(parsed.ProfileOverride)
	}
	modelOverride := strings.TrimSpace(parsed.ModelRoute)
	if modelOverride == "" {
		modelOverride = strings.TrimSpace(parsed.ModelOverride)
	}
	mode := harnesspb.SubagentMode_SUBAGENT_MODE_SYNC
	if strings.EqualFold(strings.TrimSpace(parsed.Mode), "async") {
		mode = harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC
	}

	requestID := "subreq-" + uuid.NewString()
	spawnCh := turn.registerSpawnWaiter(requestID)

	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
		PhaseChanged: &harnesspb.PhaseChanged{
			Phase:  harnesspb.TurnPhase_TURN_PHASE_WAITING_SUBAGENTS,
			Detail: "Spawning subagent: " + role,
		},
	}})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_SpawnSubagentRequest{
		SpawnSubagentRequest: &harnesspb.SpawnSubagentRequest{
			RequestId:       requestID,
			Role:            role,
			Prompt:          parsed.Prompt,
			Mode:            mode,
			ProfileOverride: profile,
			ModelOverride:   modelOverride,
			ToolAllowlist:   parsed.ToolAllowlist,
			TimeoutSeconds:  parsed.TimeoutSeconds,
		},
	}})

	var spawned *harnesspb.SubagentSpawned
	select {
	case sp := <-spawnCh:
		spawned = sp
	case <-ctx.Done():
		return "", true
	}

	if spawned == nil || !spawned.GetAccepted() {
		errMsg := "subagent spawn rejected"
		if spawned != nil && strings.TrimSpace(spawned.GetErrorMessage()) != "" {
			errMsg = strings.TrimSpace(spawned.GetErrorMessage())
		}
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
			PhaseChanged: &harnesspb.PhaseChanged{
				Phase: harnesspb.TurnPhase_TURN_PHASE_WORKING,
			},
		}})
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
			ToolCallCompleted: &harnesspb.ToolCallCompleted{
				CallId:        tc.ID,
				IsError:       true,
				ResultSummary: errMsg,
				DurationMs:    time.Since(startTime).Milliseconds(),
			},
		}})
		payload, _ := json.Marshal(map[string]any{
			"accepted": false,
			"error":    errMsg,
		})
		return string(payload), false
	}

	runID := spawned.GetSubagentRunId()

	if mode == harnesspb.SubagentMode_SUBAGENT_MODE_ASYNC {
		turn.registerAsyncSubagent(runID, role)
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
			PhaseChanged: &harnesspb.PhaseChanged{
				Phase:  harnesspb.TurnPhase_TURN_PHASE_WORKING,
				Detail: "Async subagent launched",
			},
		}})
		payload, _ := json.Marshal(map[string]any{
			"accepted":        true,
			"mode":            "async",
			"subagent_run_id": runID,
			"child_chat_id":   spawned.GetChildChatId(),
			"role":            role,
		})
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
			ToolCallCompleted: &harnesspb.ToolCallCompleted{
				CallId:        tc.ID,
				IsError:       false,
				ResultSummary: string(payload),
				DurationMs:    time.Since(startTime).Milliseconds(),
			},
		}})
		return string(payload), false
	}

	// Sync mode: block until terminal SubagentUpdate arrives for runID.
	updateCh := turn.registerSyncSubagent(runID, role)
	var upd *harnesspb.SubagentUpdate
	select {
	case u := <-updateCh:
		upd = u
	case <-ctx.Done():
		return "", true
	}

	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_PhaseChanged{
		PhaseChanged: &harnesspb.PhaseChanged{
			Phase:  harnesspb.TurnPhase_TURN_PHASE_WORKING,
			Detail: "Subagent finished",
		},
	}})

	isErr := upd.GetStatus() == harnesspb.SubagentStatus_SUBAGENT_STATUS_FAILED ||
		upd.GetStatus() == harnesspb.SubagentStatus_SUBAGENT_STATUS_CANCELLED ||
		upd.GetStatus() == harnesspb.SubagentStatus_SUBAGENT_STATUS_TIMED_OUT

	resObj := map[string]any{
		"accepted":        true,
		"mode":            "sync",
		"subagent_run_id": runID,
		"child_chat_id":   spawned.GetChildChatId(),
		"role":            role,
		"status":          upd.GetStatus().String(),
		"summary":         upd.GetSummary(),
		"final_output":    upd.GetFinalOutput(),
	}
	if upd.GetErrorMessage() != "" {
		resObj["error_message"] = upd.GetErrorMessage()
	}
	payload, _ := json.Marshal(resObj)

	summaryText := upd.GetFinalOutput()
	if summaryText == "" {
		summaryText = upd.GetSummary()
	}
	if summaryText == "" && upd.GetErrorMessage() != "" {
		summaryText = upd.GetErrorMessage()
	}
	if summaryText == "" {
		summaryText = string(payload)
	}
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       isErr,
			ResultSummary: truncateSummary(summaryText),
			Artifacts:     upd.GetArtifacts(),
			DurationMs:    time.Since(startTime).Milliseconds(),
		},
	}})
	return string(payload), false
}

func (s *HarnessServer) handleSteerSubagentTool(turn *turnExecution, tc LLMToolCall) string {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "steer_subagent",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	var parsed struct {
		SubagentRunID string `json:"subagent_run_id"`
		Text          string `json:"text"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil || strings.TrimSpace(parsed.SubagentRunID) == "" {
		msg := "steer_subagent requires subagent_run_id and text"
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
			ToolCallCompleted: &harnesspb.ToolCallCompleted{
				CallId:        tc.ID,
				IsError:       true,
				ResultSummary: msg,
			},
		}})
		payload, _ := json.Marshal(map[string]any{"error": msg})
		return string(payload)
	}
	steerID := "substeer-" + uuid.NewString()
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_SteerSubagentRequest{
		SteerSubagentRequest: &harnesspb.SteerSubagentRequest{
			SubagentRunId: parsed.SubagentRunID,
			SteerId:       steerID,
			Text:          parsed.Text,
		},
	}})
	payload, _ := json.Marshal(map[string]any{
		"ok":              true,
		"subagent_run_id": parsed.SubagentRunID,
		"steer_id":        steerID,
	})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       false,
			ResultSummary: string(payload),
		},
	}})
	return string(payload)
}

func (s *HarnessServer) handleCancelSubagentTool(turn *turnExecution, tc LLMToolCall) string {
	argsJSON := canonicalizeJSON(tc.Function.Arguments)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallStarted{
		ToolCallStarted: &harnesspb.ToolCallStarted{
			CallId:        tc.ID,
			ToolName:      "cancel_subagent",
			ServerName:    "harness",
			ArgumentsJson: argsJSON,
		},
	}})
	var parsed struct {
		SubagentRunID string `json:"subagent_run_id"`
		Reason        string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil || strings.TrimSpace(parsed.SubagentRunID) == "" {
		msg := "cancel_subagent requires subagent_run_id"
		turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
			ToolCallCompleted: &harnesspb.ToolCallCompleted{
				CallId:        tc.ID,
				IsError:       true,
				ResultSummary: msg,
			},
		}})
		payload, _ := json.Marshal(map[string]any{"error": msg})
		return string(payload)
	}
	turn.removeActiveSubagent(parsed.SubagentRunID)
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_CancelSubagentRequest{
		CancelSubagentRequest: &harnesspb.CancelSubagentRequest{
			SubagentRunId: parsed.SubagentRunID,
			Reason:        parsed.Reason,
		},
	}})
	payload, _ := json.Marshal(map[string]any{
		"ok":              true,
		"subagent_run_id": parsed.SubagentRunID,
	})
	turn.emit(&harnesspb.ServerFrame{Event: &harnesspb.ServerFrame_ToolCallCompleted{
		ToolCallCompleted: &harnesspb.ToolCallCompleted{
			CallId:        tc.ID,
			IsError:       false,
			ResultSummary: string(payload),
		},
	}})
	return string(payload)
}

// ============================================================================
// Built-in Tool Definitions & Helpers
// ============================================================================

func searchToolsToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "search_tools",
			Description: "Search deferred MCP tools by keyword (e.g. integration name or action) and load matching tool schemas for calling in the next step.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"query": {
						"type": "string",
						"description": "Search keywords (e.g. 'grafana', 'github issue', 'stripe'), or '*' to list available deferred tools."
					},
					"limit": {
						"type": "integer",
						"description": "Maximum number of matching tools to load (default 10, max 25).",
						"minimum": 1,
						"maximum": 25
					}
				},
				"required": ["query"]
			}`),
		},
	}
}

func askUserToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "ask_user",
			Description: "Ask the user one or more structured questions and wait for their response.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"questions": {
						"type": "array",
						"description": "List of questions to present to the user.",
						"items": {
							"type": "object",
							"properties": {
								"key": {"type": "string", "description": "Unique key returned in the answers map."},
								"header": {"type": "string", "description": "Short section header."},
								"prompt": {"type": "string", "description": "Question prompt text."},
								"multi_select": {"type": "boolean"},
								"options": {
									"type": "array",
									"items": {
										"type": "object",
										"properties": {
											"label": {"type": "string"},
											"description": {"type": "string"}
										},
										"required": ["label"]
									}
								}
							},
							"required": ["key", "prompt"]
						}
					}
				},
				"required": ["questions"]
			}`),
		},
	}
}

func spawnSubagentToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "spawn_subagent",
			Description: "Delegate a task to a Guild-orchestrated child subagent.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"role": {"type": "string", "description": "Short descriptive role for the subagent."},
					"prompt": {"type": "string", "description": "Task instructions for the child subagent."},
					"mode": {"type": "string", "enum": ["sync", "async"], "description": "sync waits for final result; async returns handle immediately."},
					"profile": {"type": "string", "description": "Optional profile slug override."},
					"model_route": {"type": "string", "description": "Optional model route override."},
					"tool_allowlist": {"type": "array", "items": {"type": "string"}},
					"timeout_seconds": {"type": "integer"}
				},
				"required": ["role", "prompt"]
			}`),
		},
	}
}

func steerSubagentToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "steer_subagent",
			Description: "Send a steering directive to a running child subagent.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"subagent_run_id": {"type": "string"},
					"text": {"type": "string"}
				},
				"required": ["subagent_run_id", "text"]
			}`),
		},
	}
}

func cancelSubagentToolDef() OpenAIToolDef {
	return OpenAIToolDef{
		Type: "function",
		Function: OpenAIFunctionDef{
			Name:        "cancel_subagent",
			Description: "Cancel a running child subagent.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"subagent_run_id": {"type": "string"},
					"reason": {"type": "string"}
				},
				"required": ["subagent_run_id"]
			}`),
		},
	}
}

func parseAskUserQuestions(argsJSON string) ([]*harnesspb.QuestionItem, error) {
	var raw struct {
		Questions []struct {
			Key         string `json:"key"`
			Header      string `json:"header"`
			Prompt      string `json:"prompt"`
			MultiSelect bool   `json:"multi_select"`
			Options     []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
		Question string `json:"question"`
		Prompt   string `json:"prompt"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &raw); err != nil {
		return nil, err
	}
	if len(raw.Questions) == 0 {
		prompt := strings.TrimSpace(raw.Question)
		if prompt == "" {
			prompt = strings.TrimSpace(raw.Prompt)
		}
		if prompt == "" {
			return nil, errors.New("questions array is required")
		}
		return []*harnesspb.QuestionItem{{
			Key:    "q1",
			Prompt: prompt,
		}}, nil
	}
	items := make([]*harnesspb.QuestionItem, 0, len(raw.Questions))
	for i, q := range raw.Questions {
		key := strings.TrimSpace(q.Key)
		if key == "" {
			key = fmt.Sprintf("q%d", i+1)
		}
		item := &harnesspb.QuestionItem{
			Key:         key,
			Header:      q.Header,
			Prompt:      q.Prompt,
			MultiSelect: q.MultiSelect,
		}
		for _, opt := range q.Options {
			item.Options = append(item.Options, &harnesspb.QuestionOption{
				Label:       opt.Label,
				Description: opt.Description,
			})
		}
		items = append(items, item)
	}
	return items, nil
}

func renderSystemPrompt(basePrompt, turnInstructions string) string {
	instr := strings.TrimSpace(turnInstructions)
	if strings.Contains(basePrompt, guildInstructionsToken) {
		replaced := strings.ReplaceAll(basePrompt, guildInstructionsToken, instr)
		if instr == "" {
			for strings.Contains(replaced, "\n\n\n") {
				replaced = strings.ReplaceAll(replaced, "\n\n\n", "\n\n")
			}
			replaced = strings.TrimSpace(replaced)
		}
		return replaced
	}
	if instr == "" {
		return basePrompt
	}
	if strings.TrimSpace(basePrompt) == "" {
		return instr
	}
	return strings.TrimRight(basePrompt, "\n") + "\n\n" + instr
}

func appendSystemPromptSection(base, section string) string {
	if strings.TrimSpace(section) == "" {
		return base
	}
	if strings.TrimSpace(base) == "" {
		return section
	}
	return strings.TrimRight(base, "\n") + "\n\n" + section
}

func isSubagentEnabled(pol *PersistedSubagentPolicy) bool {
	if pol == nil || !pol.Enabled {
		return false
	}
	if pol.MaxDepth > 0 && pol.CurrentDepth >= pol.MaxDepth {
		return false
	}
	return true
}

func (s *HarnessServer) buildUserMessage(
	ctx context.Context,
	userText string,
	attachments []*harnesspb.Attachment,
	traceHeaders map[string]string,
) ChatMessage {
	if len(attachments) == 0 {
		return ChatMessage{Role: "user", Text: userText}
	}

	var textSections []string
	if strings.TrimSpace(userText) != "" {
		textSections = append(textSections, userText)
	}
	var imageParts []ContentPart

	for _, att := range attachments {
		if att == nil {
			continue
		}
		name := strings.TrimSpace(att.GetFilename())
		if name == "" {
			name = att.GetAttachmentId()
		}
		ct := strings.TrimSpace(att.GetContentType())
		isImage := att.GetModality() == harnesspb.AttachmentModality_ATTACHMENT_MODALITY_IMAGE ||
			strings.HasPrefix(strings.ToLower(ct), "image/")

		if isImage {
			data := att.GetInlineData()
			if len(data) == 0 && strings.TrimSpace(att.GetDownloadUrl()) != "" {
				if fetched, err := s.fetchHostedAttachment(ctx, att.GetDownloadUrl(), traceHeaders); err == nil {
					data = fetched
				}
			}
			if len(data) > 0 {
				if ct == "" {
					ct = "image/png"
				}
				dataURL := fmt.Sprintf("data:%s;base64,%s", ct, base64.StdEncoding.EncodeToString(data))
				imageParts = append(imageParts, ContentPart{
					Type:     "image_url",
					ImageURL: &ImageURLPart{URL: dataURL},
				})
				continue
			}
		}

		if excerpt := strings.TrimSpace(att.GetTextExcerpt()); excerpt != "" {
			textSections = append(textSections, fmt.Sprintf("[Attachment: %s]\n%s", name, excerpt))
			continue
		}

		isText := att.GetModality() == harnesspb.AttachmentModality_ATTACHMENT_MODALITY_TEXT ||
			strings.HasPrefix(strings.ToLower(ct), "text/") ||
			strings.Contains(strings.ToLower(ct), "json") ||
			strings.Contains(strings.ToLower(ct), "xml")

		data := att.GetInlineData()
		if len(data) == 0 && strings.TrimSpace(att.GetDownloadUrl()) != "" && isText {
			if fetched, err := s.fetchHostedAttachment(ctx, att.GetDownloadUrl(), traceHeaders); err == nil {
				data = fetched
			}
		}
		if len(data) > 0 && (isText || utf8.Valid(data)) {
			if len(data) > maxTextAttachmentBytes {
				data = data[:maxTextAttachmentBytes]
			}
			textSections = append(textSections, fmt.Sprintf("[Attachment: %s]\n%s", name, string(data)))
			continue
		}

		if att.GetDownloadUrl() != "" {
			textSections = append(textSections, fmt.Sprintf("[Attachment: %s (%s, %d bytes, url: %s)]", name, ct, att.GetSizeBytes(), att.GetDownloadUrl()))
		} else {
			textSections = append(textSections, fmt.Sprintf("[Attachment: %s (%s, %d bytes)]", name, ct, att.GetSizeBytes()))
		}
	}

	combinedText := strings.Join(textSections, "\n\n")
	if len(imageParts) == 0 {
		return ChatMessage{Role: "user", Text: combinedText}
	}
	parts := make([]ContentPart, 0, len(imageParts)+1)
	if combinedText != "" {
		parts = append(parts, ContentPart{Type: "text", Text: combinedText})
	}
	parts = append(parts, imageParts...)
	return ChatMessage{Role: "user", Parts: parts}
}

func (s *HarnessServer) fetchHostedAttachment(ctx context.Context, rawURL string, traceHeaders map[string]string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if s.authHeader != "" {
		req.Header.Set("Authorization", s.authHeader)
	}
	for k, v := range traceHeaders {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("hosted attachment HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxAttachmentFetchBytes))
}

func formatAsyncSubagentMessage(upd *harnesspb.SubagentUpdate) ChatMessage {
	var b strings.Builder
	fmt.Fprintf(&b, "[Subagent Update: role=%q run_id=%q status=%s terminal=%t]",
		upd.GetRole(), upd.GetSubagentRunId(), upd.GetStatus().String(), upd.GetTerminal())
	if s := strings.TrimSpace(upd.GetSummary()); s != "" {
		fmt.Fprintf(&b, "\nSummary: %s", s)
	}
	if out := strings.TrimSpace(upd.GetFinalOutput()); out != "" {
		fmt.Fprintf(&b, "\nOutput:\n%s", out)
	}
	if errMsg := strings.TrimSpace(upd.GetErrorMessage()); errMsg != "" {
		fmt.Fprintf(&b, "\nError: %s", errMsg)
	}
	return ChatMessage{Role: "user", Text: b.String()}
}

func extractTraceHeaders(ctx context.Context) map[string]string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return nil
	}
	out := make(map[string]string, 3)
	if vals := md.Get("traceparent"); len(vals) > 0 && vals[0] != "" {
		out["traceparent"] = vals[0]
	}
	if vals := md.Get("tracestate"); len(vals) > 0 && vals[0] != "" {
		out["tracestate"] = vals[0]
	}
	if vals := md.Get("x-guild-run-id"); len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
		out["X-Guild-Run-Id"] = strings.TrimSpace(vals[0])
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func canonicalizeJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return trimmed
	}
	canon, err := json.Marshal(v)
	if err != nil {
		return trimmed
	}
	return string(canon)
}

func truncateSummary(s string) string {
	if len(s) <= maxToolResultSummaryBytes {
		return s
	}
	return s[:maxToolResultSummaryBytes] + "...(truncated)"
}

func truncateOneLine(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		return collapsed
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}
