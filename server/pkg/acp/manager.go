package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// RunOptions configures one interactive ACP prompt turn managed by SessionManager.
type RunOptions struct {
	ChatID          string
	Harness         string
	WorkingDir      string
	ResumeSessionID string
	Model           string
	Mode            string
	ThoughtLevel    string
	Prompt          string
	FallbackPrompt  string
	Attachments     []ContentBlock
	MCPServers      []MCPServerConfig
	Timeout         time.Duration
}

// RunResult is the settled output of one ACP prompt turn.
type RunResult struct {
	SessionID       string         `json:"session_id"`
	Text            string         `json:"text"`
	FinalPromptText string         `json:"final_prompt_text,omitempty"`
	Thinking        string         `json:"thinking,omitempty"`
	Model           string         `json:"model,omitempty"`
	StopReason      string         `json:"stop_reason,omitempty"`
	Interrupted     bool           `json:"interrupted,omitempty"`
	Usage           Usage          `json:"usage,omitempty"`
	Options         SessionOptions `json:"options,omitempty"`
}

// CommandFactory resolves a harness name into an executable CommandSpec.
// Defaults to ResolveAgentCommand; tests override this to spawn a fake ACP agent.
type CommandFactory func(harness string) (CommandSpec, error)

const (
	defaultIdleSessionTTL  = 5 * time.Minute
	defaultMCPRefreshAge   = 2 * time.Hour
)

type managedSession struct {
	mu              sync.Mutex
	chatID          string
	harness         string
	cwd             string
	client          *Client
	sessionID       string
	options         SessionOptions
	lastUsed        time.Time
	inFlight        bool
	running         bool
	cancelPrompt    context.CancelFunc
	steerQueue      []string
	steerMu         sync.Mutex
	tempAgentDir    string
	mcpTopologyHash string
	mcpInstalledAt  time.Time
}

// ErrNoActiveRun is returned by Steer when no ACP run is currently accepting
// live steering for the requested chat (e.g. the run already closed its
// acceptance window before emitting completion).
var ErrNoActiveRun = errors.New("acp: no active run to steer")

func mcpServersTopologyKey(servers []MCPServerConfig) string {
	if len(servers) == 0 {
		return ""
	}
	var b strings.Builder
	for _, s := range servers {
		b.WriteString(s.Name)
		b.WriteByte('|')
		b.WriteString(s.Type)
		b.WriteByte('|')
		b.WriteString(s.URL)
		b.WriteByte('|')
		b.WriteString(s.Command)
		b.WriteByte('|')
		b.WriteString(strings.Join(s.Args, ","))
		for _, h := range s.Headers {
			b.WriteByte('|')
			b.WriteString(h.Name)
			b.WriteByte('=')
			b.WriteString(h.Value)
		}
		b.WriteByte(';')
	}
	return b.String()
}

// SessionManager manages live, reusable ACP sessions keyed by chatID.
type SessionManager struct {
	factory CommandFactory
	idleTTL time.Duration

	mu            sync.Mutex
	sessions      map[string]*managedSession
	starting      map[string]int
	pendingSteers map[string][]string
	stopReaper    chan struct{}
	stopOnce      sync.Once
}

// NewSessionManager creates a SessionManager. If factory is nil, ResolveAgentCommand is used.
func NewSessionManager(factory CommandFactory) *SessionManager {
	if factory == nil {
		factory = ResolveAgentCommand
	}
	m := &SessionManager{
		factory:       factory,
		idleTTL:       defaultIdleSessionTTL,
		sessions:      make(map[string]*managedSession),
		starting:      make(map[string]int),
		pendingSteers: make(map[string][]string),
		stopReaper:    make(chan struct{}),
	}
	go m.reapIdleLoop()
	return m
}

func (m *SessionManager) reapIdleLoop() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopReaper:
			return
		case <-ticker.C:
			m.evictIdleSessions()
		}
	}
}

func (m *SessionManager) evictIdleSessions() {
	ttl := m.idleTTL
	if ttl <= 0 {
		return
	}
	cutoff := time.Now().Add(-ttl)
	var stale []*managedSession
	m.mu.Lock()
	for id, s := range m.sessions {
		if s.mu.TryLock() {
			idle := !s.inFlight && !s.lastUsed.IsZero() && s.lastUsed.Before(cutoff)
			s.mu.Unlock()
			if idle {
				delete(m.sessions, id)
				stale = append(stale, s)
			}
		}
	}
	m.mu.Unlock()
	for _, s := range stale {
		if s.client != nil {
			_ = s.client.Close()
		}
		if s.tempAgentDir != "" {
			_ = os.RemoveAll(s.tempAgentDir)
		}
	}
}

// Run executes an interactive ACP prompt turn for opts.ChatID.
// It reuses a live session if compatible, otherwise spawns an ACP agent and runs
// initialize -> (session/load or session/new) -> session/set_config_option -> session/prompt.
// If Steer is called while a prompt is running, it cancels the current prompt and
// immediately sends the steering prompt on the same live ACP session.
func (m *SessionManager) Run(
	ctx context.Context,
	opts RunOptions,
	onEvent EventHandler,
	onPermission PermissionHandler,
) (RunResult, error) {
	if strings.TrimSpace(opts.ChatID) == "" {
		return RunResult{}, fmt.Errorf("acp: chat_id is required")
	}
	cwd := strings.TrimSpace(opts.WorkingDir)
	if cwd == "" {
		cwd, _ = os.UserHomeDir()
	}

	m.mu.Lock()
	m.starting[opts.ChatID]++
	m.mu.Unlock()
	startingActive := true
	releaseStarting := func(discardPending bool) {
		if !startingActive {
			return
		}
		startingActive = false
		m.mu.Lock()
		if n := m.starting[opts.ChatID]; n <= 1 {
			delete(m.starting, opts.ChatID)
			if discardPending {
				delete(m.pendingSteers, opts.ChatID)
			}
		} else {
			m.starting[opts.ChatID] = n - 1
		}
		m.mu.Unlock()
	}
	defer func() { releaseStarting(true) }()

	sess, resumed, err := m.acquireSession(ctx, opts, cwd)
	if err != nil {
		return RunResult{}, err
	}

	sess.mu.Lock()
	sess.inFlight = true
	sess.lastUsed = time.Now()
	// Atomically hand off from starting -> sess.running under m.mu + sess.steerMu
	// so live steers arriving during startup are never lost or stranded.
	m.mu.Lock()
	sess.steerMu.Lock()
	sess.running = true
	if buffered := m.pendingSteers[opts.ChatID]; len(buffered) > 0 {
		sess.steerQueue = append(sess.steerQueue, buffered...)
		delete(m.pendingSteers, opts.ChatID)
	}
	if startingActive {
		startingActive = false
		if n := m.starting[opts.ChatID]; n <= 1 {
			delete(m.starting, opts.ChatID)
		} else {
			m.starting[opts.ChatID] = n - 1
		}
	}
	sess.steerMu.Unlock()
	m.mu.Unlock()
	defer func() {
		sess.steerMu.Lock()
		sess.running = false
		sess.steerMu.Unlock()
		sess.inFlight = false
		sess.lastUsed = time.Now()
		sess.mu.Unlock()
	}()

	// Re-apply requested model/mode/thought_level on BOTH fresh and resumed sessions
	// so model selection is never dropped on resume, and surface errors for advertised options.
	if err := m.applyOptions(ctx, sess, opts.Model, opts.Mode, opts.ThoughtLevel); err != nil {
		return RunResult{}, err
	}

	if onEvent != nil {
		optsCopy := sess.options
		onEvent(Event{
			Kind:      EventSessionReady,
			SessionID: sess.sessionID,
			Options:   &optsCopy,
		})
	}

	var (
		textBuf        strings.Builder
		thinkingBuf    strings.Builder
		lastPromptText string
		totalUsage     Usage
		stopReason     string
		interrupted    bool
	)

	currentPrompt := opts.Prompt
	if opts.ResumeSessionID != "" && !resumed && strings.TrimSpace(opts.FallbackPrompt) != "" {
		currentPrompt = opts.FallbackPrompt
	}
	pendingAttachments := opts.Attachments
	for {
		var promptTextBuf strings.Builder
		var promptUsage Usage
		promptCtx := ctx
		var cancel context.CancelFunc
		if opts.Timeout > 0 {
			promptCtx, cancel = context.WithTimeout(ctx, opts.Timeout)
		} else {
			promptCtx, cancel = context.WithCancel(ctx)
		}
		sess.steerMu.Lock()
		sess.cancelPrompt = cancel
		sess.steerMu.Unlock()

		blocks := []ContentBlock{{Type: "text", Text: currentPrompt}}
		if len(pendingAttachments) > 0 {
			blocks = append(blocks, pendingAttachments...)
			pendingAttachments = nil
		}
		res, promptErr := sess.client.PromptBlocks(promptCtx, sess.sessionID, blocks, func(ev Event) {
			switch ev.Kind {
			case EventDelta:
				textBuf.WriteString(ev.Text)
				promptTextBuf.WriteString(ev.Text)
			case EventThinkingDelta:
				thinkingBuf.WriteString(ev.Thinking)
			case EventUsage:
				if ev.Usage != nil {
					if ev.Usage.InputTokens > 0 {
						promptUsage.InputTokens = ev.Usage.InputTokens
					}
					if ev.Usage.OutputTokens > 0 {
						promptUsage.OutputTokens = ev.Usage.OutputTokens
					}
					if ev.Usage.CachedReadTokens > 0 {
						promptUsage.CachedReadTokens = ev.Usage.CachedReadTokens
					}
					if ev.Usage.CostUSD > 0 {
						promptUsage.CostUSD = ev.Usage.CostUSD
					}
				}
			case EventOptionsUpdate:
				if ev.Options != nil {
					if ev.Options.Model != "" {
						sess.options.Model = ev.Options.Model
					}
					if ev.Options.Mode != "" {
						sess.options.Mode = ev.Options.Mode
					}
					if ev.Options.ThoughtLevel != "" {
						sess.options.ThoughtLevel = ev.Options.ThoughtLevel
					}
					if len(ev.Options.ConfigOptions) > 0 {
						sess.options.ConfigOptions = ev.Options.ConfigOptions
					}
				}
			}
			if onEvent != nil {
				onEvent(ev)
			}
		}, onPermission)
		promptCancelled := promptCtx.Err() != nil
		cancel()
		sess.steerMu.Lock()
		sess.cancelPrompt = nil
		sess.steerMu.Unlock()

		if res.Usage != nil {
			if res.Usage.InputTokens > 0 {
				promptUsage.InputTokens = res.Usage.InputTokens
			}
			if res.Usage.OutputTokens > 0 {
				promptUsage.OutputTokens = res.Usage.OutputTokens
			}
			if res.Usage.CachedReadTokens > 0 {
				promptUsage.CachedReadTokens = res.Usage.CachedReadTokens
			}
			if res.Usage.CostUSD > 0 {
				promptUsage.CostUSD = res.Usage.CostUSD
			}
		}
		if t := strings.TrimSpace(promptTextBuf.String()); t != "" {
			lastPromptText = t
		}
		totalUsage.InputTokens += promptUsage.InputTokens
		totalUsage.OutputTokens += promptUsage.OutputTokens
		totalUsage.CachedReadTokens += promptUsage.CachedReadTokens
		totalUsage.CostUSD += promptUsage.CostUSD
		if res.StopReason != "" {
			stopReason = res.StopReason
		}

		// Atomically pop any steer that arrived while prompting, or close the
		// live-steer acceptance window so subsequent Steer calls return ErrNoActiveRun
		// and route back through the durable steering queue.
		sess.steerMu.Lock()
		if len(sess.steerQueue) > 0 && ctx.Err() == nil && sess.client.Alive() {
			nextSteer := sess.steerQueue[0]
			sess.steerQueue = sess.steerQueue[1:]
			sess.steerMu.Unlock()
			currentPrompt = nextSteer
			continue
		}
		sess.running = false
		sess.steerMu.Unlock()

		if promptErr != nil {
			if ctx.Err() != nil || promptCancelled || strings.EqualFold(stopReason, "cancelled") {
				interrupted = true
				if stopReason == "" {
					stopReason = "cancelled"
				}
				break
			}
			if !sess.client.Alive() {
				m.dropSession(opts.ChatID, sess)
			}
			return RunResult{
				SessionID:       sess.sessionID,
				Text:            strings.TrimSpace(textBuf.String()),
				FinalPromptText: lastPromptText,
				Thinking:        strings.TrimSpace(thinkingBuf.String()),
				Model:           firstNonEmpty(sess.options.Model, opts.Model),
				StopReason:      stopReason,
				Interrupted:     interrupted,
				Usage:           totalUsage,
				Options:         sess.options,
			}, promptErr
		}
		if strings.EqualFold(stopReason, "cancelled") {
			interrupted = true
		}
		break
	}

	return RunResult{
		SessionID:       sess.sessionID,
		Text:            strings.TrimSpace(textBuf.String()),
		FinalPromptText: lastPromptText,
		Thinking:        strings.TrimSpace(thinkingBuf.String()),
		Model:           firstNonEmpty(sess.options.Model, opts.Model),
		StopReason:      stopReason,
		Interrupted:     interrupted,
		Usage:           totalUsage,
		Options:         sess.options,
	}, nil
}

// Cancel sends session/cancel to the active ACP session for chatID.
func (m *SessionManager) Cancel(chatID string) error {
	m.mu.Lock()
	sess := m.sessions[chatID]
	delete(m.pendingSteers, chatID)
	m.mu.Unlock()
	if sess == nil {
		return nil
	}
	if sess.client != nil && sess.sessionID != "" {
		_ = sess.client.Cancel(sess.sessionID)
	}
	sess.steerMu.Lock()
	cancelFn := sess.cancelPrompt
	sess.steerMu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
	return nil
}

// Steer queues a steering message on chatID's active ACP session and cancels
// the in-flight prompt so the session immediately resumes with the steer text.
// If ACP session initialization is still underway for an active Run, the steer
// is buffered and attached atomically when the session enters its prompt loop.
// Returns ErrNoActiveRun if no run is currently accepting live steers.
func (m *SessionManager) Steer(chatID, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	m.mu.Lock()
	sess := m.sessions[chatID]
	if sess != nil {
		sess.steerMu.Lock()
		if sess.running {
			sess.steerQueue = append(sess.steerQueue, text)
			sess.steerMu.Unlock()
			m.mu.Unlock()
			if sess.client != nil && sess.sessionID != "" {
				_ = sess.client.Cancel(sess.sessionID)
			}
			return nil
		}
		sess.steerMu.Unlock()
	}
	if m.starting[chatID] > 0 {
		m.pendingSteers[chatID] = append(m.pendingSteers[chatID], text)
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()
	return ErrNoActiveRun
}

// SetOption updates a config option (model, mode, thought_level) on a live session.
func (m *SessionManager) SetOption(ctx context.Context, chatID, configID, value string) (SessionOptions, error) {
	m.mu.Lock()
	sess := m.sessions[chatID]
	m.mu.Unlock()
	if sess == nil || sess.client == nil || !sess.client.Alive() {
		return SessionOptions{}, fmt.Errorf("no active ACP session for chat %s", chatID)
	}
	cos, err := sess.client.SetConfigOption(ctx, sess.sessionID, configID, value)
	if err != nil {
		return sess.options, err
	}
	if len(cos) > 0 {
		sess.options = SessionOptionsFromResult(SessionNewResult{ConfigOptions: cos})
	}
	return sess.options, nil
}

// CloseAll terminates all managed ACP subprocesses cleanly.
func (m *SessionManager) CloseAll() {
	m.stopOnce.Do(func() {
		if m.stopReaper != nil {
			close(m.stopReaper)
		}
	})
	m.mu.Lock()
	all := make([]*managedSession, 0, len(m.sessions))
	for id, s := range m.sessions {
		all = append(all, s)
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	for _, s := range all {
		if s.client != nil {
			_ = s.client.Close()
		}
		if s.tempAgentDir != "" {
			_ = os.RemoveAll(s.tempAgentDir)
		}
	}
}

// SessionPID returns the OS PID of the active ACP subprocess for chatID, or 0 if none.
func (m *SessionManager) SessionPID(chatID string) int {
	m.mu.Lock()
	sess := m.sessions[chatID]
	m.mu.Unlock()
	if sess == nil || sess.client == nil || !sess.client.Alive() {
		return 0
	}
	return sess.client.PID()
}

func (s *managedSession) popSteer() (string, bool) {
	s.steerMu.Lock()
	defer s.steerMu.Unlock()
	if len(s.steerQueue) == 0 {
		return "", false
	}
	next := s.steerQueue[0]
	s.steerQueue = s.steerQueue[1:]
	return next, true
}

func (m *SessionManager) acquireSession(ctx context.Context, opts RunOptions, cwd string) (*managedSession, bool, error) {
	wantMCPTopology := mcpServersTopologyKey(opts.MCPServers)
	var fallbackResumeID string

	m.mu.Lock()
	existing := m.sessions[opts.ChatID]
	if existing != nil && existing.client != nil && existing.client.Alive() &&
		strings.EqualFold(existing.harness, opts.Harness) &&
		(opts.ResumeSessionID == "" || existing.sessionID == opts.ResumeSessionID) {
		mcpStale := len(opts.MCPServers) > 0 && (existing.mcpTopologyHash != wantMCPTopology ||
			(!existing.mcpInstalledAt.IsZero() && time.Since(existing.mcpInstalledAt) >= defaultMCPRefreshAge))
		if !mcpStale {
			m.mu.Unlock()
			return existing, true, nil
		}
		fallbackResumeID = existing.sessionID
	}
	if existing != nil {
		delete(m.sessions, opts.ChatID)
	}
	m.mu.Unlock()
	if existing != nil {
		if existing.client != nil {
			_ = existing.client.Close()
		}
		if existing.tempAgentDir != "" {
			_ = os.RemoveAll(existing.tempAgentDir)
		}
	}

	spec, err := m.factory(opts.Harness)
	if err != nil {
		return nil, false, err
	}
	var tempAgentDir string
	if strings.EqualFold(strings.TrimSpace(opts.Harness), "pi") && len(opts.MCPServers) > 0 {
		if dir, prepErr := preparePiMCPAgentDir(opts.MCPServers); prepErr == nil && dir != "" {
			tempAgentDir = dir
			spec.Env = append(append([]string(nil), spec.Env...), "PI_CODING_AGENT_DIR="+dir)
		}
	}
	client, err := Start(ctx, spec, cwd)
	if err != nil {
		if tempAgentDir != "" {
			_ = os.RemoveAll(tempAgentDir)
		}
		return nil, false, err
	}
	initRes, err := client.Initialize(ctx)
	if err != nil {
		_ = client.Close()
		if tempAgentDir != "" {
			_ = os.RemoveAll(tempAgentDir)
		}
		return nil, false, fmt.Errorf("acp initialize (%s): %w", opts.Harness, err)
	}

	var sessionID string
	var sessionOpts SessionOptions
	resumed := false
	effectiveResumeID := strings.TrimSpace(opts.ResumeSessionID)
	if effectiveResumeID == "" {
		effectiveResumeID = fallbackResumeID
	}
	if effectiveResumeID != "" && initRes.AgentCapabilities.LoadSession {
		loadedOpts, loadErr := client.LoadSession(ctx, effectiveResumeID, cwd, opts.MCPServers)
		if loadErr == nil {
			sessionID = effectiveResumeID
			sessionOpts = loadedOpts
			resumed = true
		}
	}
	if sessionID == "" {
		newID, newOpts, newErr := client.NewSession(ctx, cwd, opts.MCPServers)
		if newErr != nil {
			_ = client.Close()
			if tempAgentDir != "" {
				_ = os.RemoveAll(tempAgentDir)
			}
			return nil, false, fmt.Errorf("acp session/new (%s): %w", opts.Harness, newErr)
		}
		sessionID = newID
		sessionOpts = newOpts
	}

	// Query session/options if advertised and not yet populated.
	if len(sessionOpts.ConfigOptions) == 0 {
		if queried, qErr := client.GetSessionOptions(ctx, sessionID); qErr == nil {
			if queried.Model != "" {
				sessionOpts.Model = queried.Model
			}
			if queried.Mode != "" {
				sessionOpts.Mode = queried.Mode
			}
			if queried.ThoughtLevel != "" {
				sessionOpts.ThoughtLevel = queried.ThoughtLevel
			}
			if len(queried.ConfigOptions) > 0 {
				sessionOpts.ConfigOptions = queried.ConfigOptions
			}
		}
	}

	now := time.Now()
	sess := &managedSession{
		chatID:          opts.ChatID,
		harness:         opts.Harness,
		cwd:             cwd,
		client:          client,
		tempAgentDir:    tempAgentDir,
		sessionID:       sessionID,
		options:         sessionOpts,
		lastUsed:        now,
		mcpTopologyHash: wantMCPTopology,
		mcpInstalledAt:  now,
	}
	m.mu.Lock()
	m.sessions[opts.ChatID] = sess
	if buffered := m.pendingSteers[opts.ChatID]; len(buffered) > 0 {
		delete(m.pendingSteers, opts.ChatID)
		sess.steerMu.Lock()
		sess.steerQueue = append(sess.steerQueue, buffered...)
		sess.steerMu.Unlock()
	}
	m.mu.Unlock()
	return sess, resumed, nil
}

func resolveConfigOptionID(opts SessionOptions, fallbackID string, aliases ...string) (string, bool) {
	for _, co := range opts.ConfigOptions {
		for _, alias := range aliases {
			if strings.EqualFold(strings.TrimSpace(co.Category), alias) || strings.EqualFold(strings.TrimSpace(co.ID), alias) {
				if id := strings.TrimSpace(co.ID); id != "" {
					return id, true
				}
			}
		}
	}
	return fallbackID, false
}

func (m *SessionManager) applyOptions(ctx context.Context, sess *managedSession, model, mode, thoughtLevel string) error {
	applyOne := func(configID string, advertised bool, value string, current *string) error {
		value = strings.TrimSpace(value)
		if value == "" || strings.EqualFold(*current, value) {
			return nil
		}
		cos, err := sess.client.SetConfigOption(ctx, sess.sessionID, configID, value)
		if err != nil {
			if advertised {
				return fmt.Errorf("acp set %s=%q: %w", configID, value, err)
			}
			return nil
		}
		if len(cos) > 0 {
			sess.options = SessionOptionsFromResult(SessionNewResult{ConfigOptions: cos})
		}
		*current = value
		return nil
	}
	modelID, modelAdv := resolveConfigOptionID(sess.options, "model", "model")
	if err := applyOne(modelID, modelAdv, model, &sess.options.Model); err != nil {
		return err
	}
	modeID, modeAdv := resolveConfigOptionID(sess.options, "mode", "mode")
	if err := applyOne(modeID, modeAdv, mode, &sess.options.Mode); err != nil {
		return err
	}
	thoughtLevel = strings.TrimSpace(thoughtLevel)
	if thoughtLevel == "" && isAgyHarness(sess.harness) {
		if def, ok := defaultAgyThoughtLevel(sess.options); ok {
			thoughtLevel = def
		}
	}
	thoughtID, thoughtAdv := resolveConfigOptionID(sess.options, "thought_level", "thought_level", "reasoning_effort")
	if err := applyOne(thoughtID, thoughtAdv, thoughtLevel, &sess.options.ThoughtLevel); err != nil {
		return err
	}
	return nil
}

func isAgyHarness(harness string) bool {
	switch strings.ToLower(strings.TrimSpace(harness)) {
	case "agy", "antigravity":
		return true
	default:
		return false
	}
}

func defaultAgyThoughtLevel(opts SessionOptions) (string, bool) {
	cur := strings.ToLower(strings.TrimSpace(opts.ThoughtLevel))
	if cur != "high" && cur != "xhigh" {
		return "", false
	}
	for _, co := range opts.ConfigOptions {
		if co.Category != "thought_level" && co.ID != "thought_level" && co.ID != "reasoning_effort" {
			continue
		}
		for _, opt := range co.Options {
			if strings.EqualFold(strings.TrimSpace(opt.Value), "medium") {
				return opt.Value, true
			}
		}
	}
	return "", false
}

func (m *SessionManager) dropSession(chatID string, target *managedSession) {
	m.mu.Lock()
	if m.sessions[chatID] == target {
		delete(m.sessions, chatID)
	}
	m.mu.Unlock()
	if target != nil {
		if target.client != nil {
			_ = target.client.Close()
		}
		if target.tempAgentDir != "" {
			_ = os.RemoveAll(target.tempAgentDir)
		}
	}
}

// preparePiMCPAgentDir creates an isolated PI_CODING_AGENT_DIR that symlinks the
// user's existing ~/.pi/agent entries (models.json, settings.json, auth.json, etc.)
// while writing a session-scoped mcp.json containing the ACP-provided MCPServers
// with direct tool exposure (working around pi-acp ignoring ACP mcpServers).
func preparePiMCPAgentDir(servers []MCPServerConfig) (string, error) {
	baseDir := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR"))
	if baseDir == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", fmt.Errorf("resolve home dir: %w", err)
		}
		baseDir = filepath.Join(home, ".pi", "agent")
	}
	tmpDir, err := os.MkdirTemp("", "guild-pi-agent-*")
	if err != nil {
		return "", err
	}
	if entries, err := os.ReadDir(baseDir); err == nil {
		for _, e := range entries {
			if e.Name() == "mcp.json" {
				continue
			}
			_ = os.Symlink(filepath.Join(baseDir, e.Name()), filepath.Join(tmpDir, e.Name()))
		}
	}
	mcpServers := make(map[string]map[string]any, len(servers))
	for i, s := range servers {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			name = fmt.Sprintf("guild-%d", i)
		}
		entry := map[string]any{
			"exposure": "direct",
		}
		if strings.TrimSpace(s.URL) != "" {
			entry["url"] = strings.TrimSpace(s.URL)
			if len(s.Headers) > 0 {
				hdrs := make(map[string]string, len(s.Headers))
				for _, h := range s.Headers {
					if strings.TrimSpace(h.Name) != "" {
						hdrs[h.Name] = h.Value
					}
				}
				entry["headers"] = hdrs
			}
		} else if strings.TrimSpace(s.Command) != "" {
			entry["command"] = strings.TrimSpace(s.Command)
			if len(s.Args) > 0 {
				entry["args"] = s.Args
			}
			if len(s.Env) > 0 {
				entry["env"] = s.Env
			}
		} else {
			continue
		}
		mcpServers[name] = entry
	}
	payload, err := json.MarshalIndent(map[string]any{"mcpServers": mcpServers}, "", "  ")
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "mcp.json"), payload, 0o600); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}
	return tmpDir, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
