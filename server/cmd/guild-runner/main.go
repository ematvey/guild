// guild-runner is the headless Team Compute Machine daemon for Guild.
// It runs on shared Linux/GPU boxes, probes hardware (GPU VRAM/util, disk) and
// external CLI harness health (agy, claude, codex, pi), pushes periodic
// telemetry to guild-server (which triggers edge-based channel alerts when auth
// expires or quota runs out), and supervises persistent external harness
// sessions in flexible working directories.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"guild.dev/server/pkg/acp"
	"guild.dev/server/pkg/crypto"
	"guild.dev/server/pkg/machines"
)

type runnerConfig struct {
	ServerURL      string
	MachineID      string
	MachineLabel   string
	Token          string
	DefaultWorkdir string
	WorktreeRoots  []string
	PollInterval   time.Duration
	EnabledHarness []string
	DiskMounts     []string
	HTTPListenAddr string
}

// HarnessSupervisor supervises persistent external ACP harness sessions
// keyed by Guild chat_id, delegating conversation persistence to the external
// harness's own ACP session resume mechanism.
type HarnessSupervisor struct {
	mu             sync.Mutex
	mgr            *acp.SessionManager
	defaultWorkdir string
	activeRuns     int
	runs           map[string]*machines.ActiveRunProbe
}

func NewHarnessSupervisor(defaultWorkdir string) *HarnessSupervisor {
	return NewHarnessSupervisorWithFactory(defaultWorkdir, nil)
}

func NewHarnessSupervisorWithFactory(defaultWorkdir string, factory acp.CommandFactory) *HarnessSupervisor {
	return &HarnessSupervisor{
		mgr:            acp.NewSessionManager(factory),
		defaultWorkdir: defaultWorkdir,
		runs:           make(map[string]*machines.ActiveRunProbe),
	}
}

func (s *HarnessSupervisor) ActiveRuns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeRuns
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return true
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// ActiveRunDetails returns a snapshot of all currently active external harness
// runs with OS-level process liveness checked via kill(pid, 0) when PID > 0.
func (s *HarnessSupervisor) ActiveRunDetails() []machines.ActiveRunProbe {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.runs) == 0 {
		return nil
	}
	out := make([]machines.ActiveRunProbe, 0, len(s.runs))
	for _, p := range s.runs {
		probe := *p
		if probe.PID == 0 && s.mgr != nil && probe.ChatID != "" {
			probe.PID = s.mgr.SessionPID(probe.ChatID)
			p.PID = probe.PID
		}
		if probe.PID > 0 {
			probe.Alive = processAlive(probe.PID)
		}
		out = append(out, probe)
	}
	return out
}

func (s *HarnessSupervisor) touchRun(runID string, pid int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.runs[runID]; ok {
		p.LastEventAt = time.Now().UTC()
		if pid > 0 {
			p.PID = pid
		}
	}
}

// RunRequest invokes or resumes an external ACP harness session for chat_id.
type RunRequest struct {
	ChatID            string                `json:"chat_id"`
	Harness           string                `json:"harness"`
	Model             string                `json:"model,omitempty"`
	Mode              string                `json:"mode,omitempty"`
	ThoughtLevel      string                `json:"thought_level,omitempty"`
	ResumeSessionID   string                `json:"resume_session_id,omitempty"`
	StreamID          string                `json:"stream_id,omitempty"`
	Prompt            string                `json:"prompt"`
	FallbackPrompt    string                `json:"fallback_prompt,omitempty"`
	Attachments       []acp.ContentBlock    `json:"attachments,omitempty"`
	WorkingDir        string                `json:"working_dir,omitempty"`
	MCPServers        []acp.MCPServerConfig `json:"mcp_servers,omitempty"`
	TimeoutMs         int                   `json:"timeout_ms,omitempty"`
	MaxConcurrentRuns int                   `json:"max_concurrent_runs,omitempty"`
	Isolated          bool                  `json:"-"`
	WorktreeBase      string                `json:"worktree_base,omitempty"`
}

// RunResponse carries the external harness output and session identifier.
type RunResponse struct {
	SessionID   string             `json:"session_id"`
	Text        string             `json:"text"`
	Thinking    string             `json:"thinking,omitempty"`
	Model       string             `json:"model,omitempty"`
	StopReason  string             `json:"stop_reason,omitempty"`
	Interrupted bool               `json:"interrupted,omitempty"`
	Usage       acp.Usage          `json:"usage,omitempty"`
	Options     acp.SessionOptions `json:"options,omitempty"`
	Error       string             `json:"error,omitempty"`
}

// RunStream executes an interactive ACP prompt turn, streaming events to onEvent
// and forwarding permission requests to onPerm (never auto-approving).
func (s *HarnessSupervisor) RunStream(
	ctx context.Context,
	req RunRequest,
	onEvent acp.EventHandler,
	onPerm acp.PermissionHandler,
) (acp.RunResult, error) {
	harness := strings.ToLower(strings.TrimSpace(req.Harness))
	if harness == "" {
		return acp.RunResult{}, fmt.Errorf("harness is required")
	}
	if strings.TrimSpace(req.ChatID) == "" {
		return acp.RunResult{}, fmt.Errorf("chat_id is required")
	}
	workdir := strings.TrimSpace(req.WorkingDir)
	if workdir == "" {
		workdir = s.defaultWorkdir
	}
	if workdir == "" {
		workdir, _ = os.Getwd()
	}

	if req.Isolated {
		if strings.TrimSpace(req.WorkingDir) != "" && req.WorkingDir != s.defaultWorkdir {
			return acp.RunResult{}, errors.New("isolated checkout requires the configured runner repository")
		}
		checkout, err := prepareWorkerCheckout(ctx, s.defaultWorkdir, req.ChatID, req.WorktreeBase)
		if err != nil {
			return acp.RunResult{}, err
		}
		workdir = checkout
	}

	runID := strings.TrimSpace(req.StreamID)
	if runID == "" {
		runID = strings.TrimSpace(req.ChatID)
	}
	now := time.Now().UTC()

	s.mu.Lock()
	if req.MaxConcurrentRuns > 0 && s.activeRuns >= req.MaxConcurrentRuns {
		cur := s.activeRuns
		s.mu.Unlock()
		return acp.RunResult{}, fmt.Errorf("executor at maximum concurrent run capacity (%d/%d active runs)", cur, req.MaxConcurrentRuns)
	}
	s.activeRuns++
	if s.runs == nil {
		s.runs = make(map[string]*machines.ActiveRunProbe)
	}
	s.runs[runID] = &machines.ActiveRunProbe{
		RunID:       runID,
		ChatID:      strings.TrimSpace(req.ChatID),
		Harness:     harness,
		Alive:       true,
		StartedAt:   now,
		LastEventAt: now,
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.activeRuns--
		delete(s.runs, runID)
		s.mu.Unlock()
	}()

	var timeout time.Duration
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
	}

	wrappedOnEvent := func(ev acp.Event) {
		var pid int
		if s.mgr != nil {
			pid = s.mgr.SessionPID(req.ChatID)
		}
		s.touchRun(runID, pid)
		if onEvent != nil {
			onEvent(ev)
		}
	}

	return s.mgr.Run(ctx, acp.RunOptions{
		ChatID:          req.ChatID,
		Harness:         harness,
		WorkingDir:      workdir,
		ResumeSessionID: strings.TrimSpace(req.ResumeSessionID),
		Model:           strings.TrimSpace(req.Model),
		Mode:            strings.TrimSpace(req.Mode),
		ThoughtLevel:    strings.TrimSpace(req.ThoughtLevel),
		Prompt:          req.Prompt,
		FallbackPrompt:  req.FallbackPrompt,
		Attachments:     req.Attachments,
		MCPServers:      req.MCPServers,
		Timeout:         timeout,
	}, wrappedOnEvent, onPerm)
}

// Run executes a synchronous ACP turn without interactive permission approval
// (any permission request is denied).
func (s *HarnessSupervisor) Run(ctx context.Context, req RunRequest) (RunResponse, error) {
	res, err := s.RunStream(ctx, req, nil, nil)
	out := RunResponse{
		SessionID:   res.SessionID,
		Text:        res.Text,
		Thinking:    res.Thinking,
		Model:       res.Model,
		StopReason:  res.StopReason,
		Interrupted: res.Interrupted,
		Usage:       res.Usage,
		Options:     res.Options,
	}
	if err != nil {
		out.Error = err.Error()
		return out, err
	}
	return out, nil
}

// Cancel sends session/cancel to the active ACP session for chatID.
func (s *HarnessSupervisor) Cancel(chatID string) error {
	if s == nil || s.mgr == nil {
		return nil
	}
	return s.mgr.Cancel(chatID)
}

// Steer queues a live steering prompt on chatID's active ACP session.
func (s *HarnessSupervisor) Steer(chatID, text string) error {
	if s == nil || s.mgr == nil {
		return fmt.Errorf("supervisor not initialized")
	}
	return s.mgr.Steer(chatID, text)
}

// SetOption updates a config option (model, mode, thought_level) on a live ACP session.
func (s *HarnessSupervisor) SetOption(ctx context.Context, chatID, configID, value string) (acp.SessionOptions, error) {
	if s == nil || s.mgr == nil {
		return acp.SessionOptions{}, fmt.Errorf("supervisor not initialized")
	}
	return s.mgr.SetOption(ctx, chatID, configID, value)
}

// CloseAll terminates all managed ACP agent subprocesses cleanly.
func (s *HarnessSupervisor) CloseAll() {
	if s == nil || s.mgr == nil {
		return
	}
	s.mgr.CloseAll()
}

func probeGPUs(ctx context.Context) []machines.GPUTelemetry {
	cmd := exec.CommandContext(ctx, "nvidia-smi",
		"--query-gpu=index,name,memory.used,memory.total,utilization.gpu,temperature.gpu",
		"--format=csv,noheader,nounits")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var gpus []machines.GPUTelemetry
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 6 {
			continue
		}
		idx, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
		used, _ := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
		total, _ := strconv.ParseInt(strings.TrimSpace(parts[3]), 10, 64)
		util, _ := strconv.Atoi(strings.TrimSpace(parts[4]))
		temp, _ := strconv.Atoi(strings.TrimSpace(parts[5]))
		gpus = append(gpus, machines.GPUTelemetry{
			Index:        idx,
			Name:         strings.TrimSpace(parts[1]),
			VRAMUsedMiB:  used,
			VRAMTotalMiB: total,
			UtilPct:      util,
			TempC:        temp,
		})
	}
	return gpus
}

func probeDisks(mounts []string) []machines.DiskTelemetry {
	var disks []machines.DiskTelemetry
	for _, mount := range mounts {
		mount = strings.TrimSpace(mount)
		if mount == "" {
			continue
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(mount, &st); err != nil {
			continue
		}
		disks = append(disks, machines.DiskTelemetry{
			Mount:      mount,
			FreeBytes:  int64(st.Bavail) * int64(st.Bsize),
			TotalBytes: int64(st.Blocks) * int64(st.Bsize),
		})
	}
	return disks
}

func harnessDisplayName(h string) string {
	switch h {
	case "agy":
		return "Antigravity"
	case "claude":
		return "Claude Code"
	case "codex":
		return "Codex CLI"
	case "pi":
		return "Pi Agent"
	default:
		return h
	}
}

func findHarnessBinary(home, name string) (string, bool) {
	if p, err := exec.LookPath(name); err == nil && p != "" {
		return p, true
	}
	candidates := []string{
		filepath.Join(home, ".local", "bin", name),
		filepath.Join(home, ".pi", "agent", "bin", name),
		filepath.Join(home, ".npm-global", "bin", name),
		filepath.Join(home, ".bun", "bin", name),
		filepath.Join(home, ".cargo", "bin", name),
		filepath.Join("/usr/local/bin", name),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() && st.Mode()&0111 != 0 {
			return c, true
		}
	}
	return "", false
}

func probePiModels(ctx context.Context, bin string) []string {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probeCtx, bin, "--list-models").CombinedOutput()
	if err != nil {
		return nil
	}
	var models []string
	seen := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if strings.EqualFold(fields[0], "provider") && strings.EqualFold(fields[1], "model") {
			continue
		}
		m := strings.TrimSpace(fields[1])
		if m != "" && !seen[m] {
			seen[m] = true
			models = append(models, m)
		}
	}
	return models
}

func probeAgyModelsAndAuth(ctx context.Context, bin string) (status string, signedIn bool, models []string, errMsg string) {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	home, _ := os.UserHomeDir()
	args := append([]string{"acp", "--process-per-session"}, acp.AgyProfileFlags(home)...)
	client, err := acp.Start(probeCtx, acp.CommandSpec{Binary: bin, Args: args}, home)
	if err != nil {
		return machines.HarnessStatusUnavailable, false, nil, err.Error()
	}
	defer client.Close()

	classifyErr := func(e error) (string, bool, []string, string) {
		msg := strings.TrimSpace(e.Error())
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "authentication required") ||
			strings.Contains(lower, "unauthenticated") ||
			strings.Contains(lower, "please sign in") ||
			strings.Contains(lower, "not signed in") ||
			strings.Contains(lower, "expired") {
			return machines.HarnessStatusExpired, false, nil, "Not signed in (run agy login to sign in)"
		}
		if strings.Contains(lower, "quota") || strings.Contains(lower, "usage limit") || strings.Contains(lower, "rate limit") {
			return machines.HarnessStatusOutOfUsage, true, nil, "Usage limit reached"
		}
		return machines.HarnessStatusUnavailable, false, nil, msg
	}

	if _, err := client.Initialize(probeCtx); err != nil {
		return classifyErr(err)
	}
	_, opts, err := client.NewSession(probeCtx, home, nil)
	if err != nil {
		return classifyErr(err)
	}

	seen := map[string]bool{}
	for _, co := range opts.ConfigOptions {
		if co.Category != "model" && co.ID != "model" {
			continue
		}
		for _, opt := range co.Options {
			m := strings.TrimSpace(opt.Value)
			if m != "" && !seen[m] {
				seen[m] = true
				models = append(models, m)
			}
		}
	}
	if len(models) == 0 && strings.TrimSpace(opts.Model) != "" {
		models = append(models, strings.TrimSpace(opts.Model))
	}
	return machines.HarnessStatusHealthy, true, models, ""
}

func probeHarnessHealth(ctx context.Context, names []string) []machines.HarnessHealth {
	home, _ := os.UserHomeDir()
	out := make([]machines.HarnessHealth, 0, len(names))
	for _, name := range names {
		h := strings.ToLower(strings.TrimSpace(name))
		if h == "" {
			continue
		}
		binPath, found := findHarnessBinary(home, h)
		if !found {
			out = append(out, machines.HarnessHealth{
				Harness:     h,
				DisplayName: harnessDisplayName(h),
				Installed:   false,
				Status:      machines.HarnessStatusUnavailable,
				SignedIn:    false,
				Error:       "binary not found on machine",
			})
			continue
		}
		health := machines.HarnessHealth{
			Harness:     h,
			DisplayName: harnessDisplayName(h),
			Installed:   true,
			BinaryPath:  binPath,
			Status:      machines.HarnessStatusHealthy,
			SignedIn:    true,
		}
		switch h {
		case "claude":
			credPath := filepath.Join(home, ".claude", ".credentials.json")
			if _, err := os.Stat(credPath); err != nil {
				health.Status = machines.HarnessStatusExpired
				health.SignedIn = false
				health.Error = "missing ~/.claude/.credentials.json"
			} else {
				health.Models = []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-haiku-4-5"}
			}
		case "codex":
			authPath := filepath.Join(home, ".codex", "auth.json")
			if _, err := os.Stat(authPath); err != nil {
				health.Status = machines.HarnessStatusExpired
				health.SignedIn = false
				health.Error = "missing ~/.codex/auth.json"
			} else {
				health.Models = []string{"gpt-5.4", "o3", "o4-mini"}
			}
		case "agy":
			st, signed, models, errMsg := probeAgyModelsAndAuth(ctx, binPath)
			health.Status = st
			health.SignedIn = signed
			health.Models = models
			health.Error = errMsg
		case "pi":
			health.Status = machines.HarnessStatusHealthy
			health.SignedIn = true
			health.Models = probePiModels(ctx, binPath)
		}
		out = append(out, health)
	}
	return out
}

func pushTelemetry(ctx context.Context, client *http.Client, cfg runnerConfig, tel machines.MachineTelemetry, harnesses []machines.HarnessHealth) error {
	if cfg.ServerURL == "" || cfg.MachineID == "" {
		return nil
	}
	payload, err := json.Marshal(map[string]any{
		"telemetry": tel,
		"harnesses": harnesses,
	})
	if err != nil {
		return err
	}
	endpoint := strings.TrimRight(cfg.ServerURL, "/") + "/api/v1/machines/" + cfg.MachineID + "/telemetry"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("telemetry push returned HTTP %d", resp.StatusCode)
	}
	return nil
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	if trimmed := strings.TrimSpace(v); trimmed != "" {
		*s = append(*s, trimmed)
	}
	return nil
}

func parseRootSpec(spec string) (folder string, isolationMode string) {
	spec = strings.TrimSpace(spec)
	isolationMode = "shared"
	if idx := strings.LastIndex(spec, ":"); idx > 0 {
		suffix := strings.ToLower(strings.TrimSpace(spec[idx+1:]))
		if suffix == "worktree" {
			isolationMode = "worktree"
			spec = strings.TrimSpace(spec[:idx])
		} else if suffix == "rw" || suffix == "ro" || suffix == "shared" {
			spec = strings.TrimSpace(spec[:idx])
		}
	}
	return spec, isolationMode
}

func enrollRunner(ctx context.Context, client *http.Client, serverURL, enrollToken, machineID, label, pool string, roots []string) (string, string, error) {
	origin, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil || (origin.Scheme != "https" && origin.Scheme != "http") || origin.Hostname() == "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" || origin.ForceQuery {
		return "", "", errors.New("enrollment requires an HTTP or HTTPS server URL without credentials, query or fragment")
	}
	scoped := *client
	scoped.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if strings.TrimSpace(enrollToken) == "" {
		return "", "", errors.New("--token is required for enroll")
	}
	if strings.TrimSpace(machineID) == "" {
		machineID = crypto.UUIDv7()
	}
	if strings.TrimSpace(label) == "" {
		if host, hErr := os.Hostname(); hErr == nil && strings.TrimSpace(host) != "" {
			label = strings.TrimSpace(host)
		} else {
			label = "team-executor"
		}
	}
	enrollRoots := make([]machines.EnrollRootInput, 0, len(roots))
	for _, rawRoot := range roots {
		folder, isoMode := parseRootSpec(rawRoot)
		if folder == "" {
			continue
		}
		enrollRoots = append(enrollRoots, machines.EnrollRootInput{
			Folder:        folder,
			Label:         filepath.Base(folder),
			IsolationMode: isoMode,
		})
	}
	body, _ := json.Marshal(map[string]any{
		"code":       strings.TrimSpace(enrollToken),
		"machine_id": machineID,
		"label":      label,
		"pool":       strings.TrimSpace(pool),
		"roots":      enrollRoots,
	})
	target := origin.JoinPath("api/v1/org/executors/enroll")
	// #nosec G704 -- Only the operator selects the validated origin, and the endpoint is constant.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	// #nosec G704 -- The scoped client refuses redirects from the configured server.
	resp, err := scoped.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("enroll team executor: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("enroll team executor returned HTTP %d", resp.StatusCode)
	}
	var res struct {
		Token     string `json:"token"`
		MachineID string `json:"machine_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&res); err != nil || strings.TrimSpace(res.Token) == "" {
		return "", "", errors.New("enrollment response missing machine-scoped runner token")
	}
	if strings.TrimSpace(res.MachineID) != "" {
		machineID = strings.TrimSpace(res.MachineID)
	}
	return strings.TrimSpace(res.Token), machineID, nil
}


type persistedRunnerCredentials struct {
	ServerURL      string   `json:"server_url"`
	MachineID      string   `json:"machine_id"`
	MachineLabel   string   `json:"machine_label,omitempty"`
	Token          string   `json:"token"`
	DefaultWorkdir string   `json:"default_workdir,omitempty"`
	WorktreeRoots  []string `json:"worktree_roots,omitempty"`
}

func defaultCredentialsPath() string {
	if v := strings.TrimSpace(os.Getenv("GUILD_RUNNER_CONFIG")); v != "" {
		return v
	}
	if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "guild-runner", "credentials.json")
	}
	return filepath.Join(os.TempDir(), "guild-runner-credentials.json")
}

func saveRunnerCredentials(path string, creds persistedRunnerCredentials) error {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o600)
}

func loadRunnerCredentials(path string) (*persistedRunnerCredentials, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var creds persistedRunnerCredentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		return nil, err
	}
	return &creds, nil
}

func main() {
	enrollMode := len(os.Args) > 1 && os.Args[1] == "enroll"
	fs := flag.NewFlagSet("guild-runner", flag.ExitOnError)
	args := os.Args[1:]
	if enrollMode {
		fs = flag.NewFlagSet("guild-runner enroll", flag.ExitOnError)
		args = os.Args[2:]
	}
	var (
		serverURL    = fs.String("server", os.Getenv("GUILD_SERVER_URL"), "Guild server base URL")
		machineID    = fs.String("machine-id", os.Getenv("GUILD_MACHINE_ID"), "Registered Team Machine ID")
		machineLabel = fs.String("label", os.Getenv("GUILD_MACHINE_LABEL"), "Display label for this machine")
		pool         = fs.String("pool", os.Getenv("GUILD_RUNNER_POOL"), "Executor pool name")
		token        = fs.String("token", os.Getenv("GUILD_RUNNER_TOKEN"), "Runner bearer or enrollment token")
		workdir      = fs.String("workdir", os.Getenv("GUILD_RUNNER_WORKDIR"), "Default working directory")
		harnessesCSV = fs.String("harnesses", "agy,claude,codex,pi", "Comma-separated external harnesses to probe/supervise")
		mountsCSV    = fs.String("mounts", "/", "Comma-separated disk mount points to monitor")
		pollSec      = fs.Int("poll-seconds", 30, "Telemetry poll interval in seconds")
		listenAddr   = fs.String("listen", os.Getenv("GUILD_RUNNER_LISTEN"), "Optional local HTTP supervisor listen address (e.g. 127.0.0.1:9099)")
		configPath   = fs.String("config", defaultCredentialsPath(), "Path to persist and load enrolled runner credentials")
		roots        stringSliceFlag
	)
	fs.Var(&roots, "root", "Approved folder root (may be repeated; optional :worktree|:rw|:ro suffix)")
	_ = fs.Parse(args)

	resolvedToken := strings.TrimSpace(*token)
	resolvedMachineID := strings.TrimSpace(*machineID)
	resolvedWorkdir := strings.TrimSpace(*workdir)
	var worktreeRoots []string
	for _, rawRoot := range roots {
		folder, isoMode := parseRootSpec(rawRoot)
		if folder != "" {
			if resolvedWorkdir == "" {
				resolvedWorkdir = folder
			}
			if isoMode == "worktree" {
				worktreeRoots = append(worktreeRoots, filepath.Clean(folder))
			}
		}
	}

	resolvedServerURL := strings.TrimSpace(*serverURL)
	resolvedLabel := strings.TrimSpace(*machineLabel)
	if enrollMode {
		enrollCtx, enrollCancel := context.WithTimeout(context.Background(), 30*time.Second)
		sessTok, enrolledID, err := enrollRunner(enrollCtx, &http.Client{Timeout: 15 * time.Second}, resolvedServerURL, resolvedToken, resolvedMachineID, resolvedLabel, *pool, roots)
		enrollCancel()
		if err != nil {
			slog.Error("guild-runner enrollment failed", "err", err)
			os.Exit(1)
		}
		resolvedToken = sessTok
		resolvedMachineID = enrolledID
		if saveErr := saveRunnerCredentials(*configPath, persistedRunnerCredentials{
			ServerURL:      resolvedServerURL,
			MachineID:      resolvedMachineID,
			MachineLabel:   resolvedLabel,
			Token:          resolvedToken,
			DefaultWorkdir: resolvedWorkdir,
			WorktreeRoots:  worktreeRoots,
		}); saveErr != nil {
			slog.Warn("failed to persist enrolled runner credentials", "path", *configPath, "err", saveErr)
		} else {
			slog.Info("persisted enrolled runner credentials", "path", *configPath)
		}
		slog.Info("guild-runner enrolled", "machine_id", resolvedMachineID, "pool", strings.TrimSpace(*pool))
	} else if saved, loadErr := loadRunnerCredentials(*configPath); loadErr == nil && saved != nil {
		if resolvedServerURL == "" {
			resolvedServerURL = strings.TrimSpace(saved.ServerURL)
		}
		if resolvedMachineID == "" {
			resolvedMachineID = strings.TrimSpace(saved.MachineID)
		}
		if resolvedLabel == "" {
			resolvedLabel = strings.TrimSpace(saved.MachineLabel)
		}
		if resolvedToken == "" {
			resolvedToken = strings.TrimSpace(saved.Token)
		}
		if resolvedWorkdir == "" {
			resolvedWorkdir = strings.TrimSpace(saved.DefaultWorkdir)
		}
		if len(worktreeRoots) == 0 && len(saved.WorktreeRoots) > 0 {
			worktreeRoots = saved.WorktreeRoots
		}
	}

	cfg := runnerConfig{
		ServerURL:      resolvedServerURL,
		MachineID:      resolvedMachineID,
		MachineLabel:   resolvedLabel,
		Token:          resolvedToken,
		DefaultWorkdir: resolvedWorkdir,
		WorktreeRoots:  worktreeRoots,
		PollInterval:   time.Duration(max(5, *pollSec)) * time.Second,
		EnabledHarness: strings.Split(*harnessesCSV, ","),
		DiskMounts:     strings.Split(*mountsCSV, ","),
		HTTPListenAddr: strings.TrimSpace(*listenAddr),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sup := NewHarnessSupervisor(cfg.DefaultWorkdir)
	defer sup.CloseAll()
	httpClient := &http.Client{Timeout: 15 * time.Second}

	if cfg.HTTPListenAddr != "" {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		})
		mux.HandleFunc("POST /harness/run", func(w http.ResponseWriter, r *http.Request) {
			var req RunRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "invalid json", http.StatusBadRequest)
				return
			}
			res, err := sup.Run(r.Context(), req)
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
			}
			_ = json.NewEncoder(w).Encode(res)
		})
		srv := &http.Server{Addr: cfg.HTTPListenAddr, Handler: mux}
		go func() {
			slog.Info("guild-runner supervisor listening", "addr", cfg.HTTPListenAddr)
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				slog.Error("guild-runner http server failed", "err", err)
			}
		}()
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
	}

	slog.Info("guild-runner started", "machine_id", cfg.MachineID, "server", cfg.ServerURL, "poll", cfg.PollInterval)
	go runMachineWSLoop(ctx, httpClient, cfg, sup)
	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()

	reportOnce := func() {
		tel := machines.MachineTelemetry{
			GPUs:             probeGPUs(ctx),
			Disks:            probeDisks(cfg.DiskMounts),
			ActiveRuns:       sup.ActiveRuns(),
			ActiveRunDetails: sup.ActiveRunDetails(),
		}
		harnesses := probeHarnessHealth(ctx, cfg.EnabledHarness)
		if err := pushTelemetry(ctx, httpClient, cfg, tel, harnesses); err != nil {
			slog.Warn("telemetry push failed", "err", err)
		}
	}

	reportOnce()
	for {
		select {
		case <-ctx.Done():
			slog.Info("guild-runner shutting down")
			return
		case <-ticker.C:
			reportOnce()
		}
	}
}
