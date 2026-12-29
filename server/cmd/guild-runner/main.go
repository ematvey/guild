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
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"guild.dev/server/pkg/machines"
)

type runnerConfig struct {
	ServerURL      string
	MachineID      string
	MachineLabel   string
	Token          string
	DefaultWorkdir string
	PollInterval   time.Duration
	EnabledHarness []string
	DiskMounts     []string
	HTTPListenAddr string
}

type sessionEntry struct {
	Harness    string
	WorkingDir string
	SessionID  string
	UpdatedAt  time.Time
}

// HarnessSupervisor supervises persistent external CLI/ACP harness sessions
// keyed by Guild chat_id, delegating conversation persistence to the external
// harness's own session resume mechanism.
type HarnessSupervisor struct {
	mu             sync.Mutex
	sessions       map[string]*sessionEntry
	defaultWorkdir string
	activeRuns     int
}

func NewHarnessSupervisor(defaultWorkdir string) *HarnessSupervisor {
	return &HarnessSupervisor{
		sessions:       make(map[string]*sessionEntry),
		defaultWorkdir: defaultWorkdir,
	}
}

func (s *HarnessSupervisor) ActiveRuns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.activeRuns
}

// RunRequest invokes or resumes an external harness session for chat_id.
type RunRequest struct {
	ChatID     string `json:"chat_id"`
	Harness    string `json:"harness"`
	Model      string `json:"model,omitempty"`
	Prompt     string `json:"prompt"`
	WorkingDir string `json:"working_dir,omitempty"`
}

// RunResponse carries the external harness output and session identifier.
type RunResponse struct {
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
	Error     string `json:"error,omitempty"`
}

func (s *HarnessSupervisor) Run(ctx context.Context, req RunRequest) (RunResponse, error) {
	harness := strings.ToLower(strings.TrimSpace(req.Harness))
	if harness == "" {
		return RunResponse{}, fmt.Errorf("harness is required")
	}
	workdir := strings.TrimSpace(req.WorkingDir)
	if workdir == "" {
		workdir = s.defaultWorkdir
	}
	if workdir == "" {
		workdir, _ = os.Getwd()
	}

	s.mu.Lock()
	entry := s.sessions[req.ChatID]
	s.activeRuns++
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.activeRuns--
		s.mu.Unlock()
	}()

	var cmd *exec.Cmd
	sessionID := ""
	if entry != nil {
		sessionID = entry.SessionID
	}

	home, _ := os.UserHomeDir()
	binPath, found := findHarnessBinary(home, harness)
	if !found {
		return RunResponse{}, fmt.Errorf("harness %q binary not found on machine", harness)
	}
	model := strings.TrimSpace(req.Model)

	switch harness {
	case "claude":
		args := []string{"-p", req.Prompt, "--output-format", "text"}
		if model != "" {
			args = append(args, "--model", model)
		}
		if sessionID != "" {
			args = append([]string{"--resume", sessionID}, args...)
		}
		cmd = exec.CommandContext(ctx, binPath, args...)
	case "codex":
		args := []string{"exec", req.Prompt}
		if model != "" {
			args = []string{"exec", "--model", model, req.Prompt}
		}
		if sessionID != "" {
			args = []string{"exec", "resume", sessionID, req.Prompt}
		}
		cmd = exec.CommandContext(ctx, binPath, args...)
	case "agy":
		args := []string{"-p", req.Prompt, "--output-format", "text"}
		if model != "" {
			args = append(args, "--model", model)
		}
		if sessionID != "" {
			args = append(args, "--conversation", sessionID)
		}
		cmd = exec.CommandContext(ctx, binPath, args...)
	case "pi":
		args := []string{"-p", req.Prompt}
		if model != "" {
			args = append(args, "--model", model)
		}
		if sessionID != "" {
			args = append(args, "--session", sessionID)
		}
		cmd = exec.CommandContext(ctx, binPath, args...)
	default:
		return RunResponse{}, fmt.Errorf("unsupported external harness %q", harness)
	}

	cmd.Dir = workdir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return RunResponse{
			SessionID: sessionID,
			Text:      strings.TrimSpace(stdout.String()),
			Error:     fmt.Sprintf("%v: %s", err, strings.TrimSpace(stderr.String())),
		}, err
	}

	if sessionID == "" {
		sessionID = fmt.Sprintf("%s-%s", harness, req.ChatID)
	}
	s.mu.Lock()
	s.sessions[req.ChatID] = &sessionEntry{
		Harness:    harness,
		WorkingDir: workdir,
		SessionID:  sessionID,
		UpdatedAt:  time.Now().UTC(),
	}
	s.mu.Unlock()

	return RunResponse{
		SessionID: sessionID,
		Text:      strings.TrimSpace(stdout.String()),
	}, nil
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
		return "Antigravity (agy)"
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
	out, err := exec.CommandContext(probeCtx, bin, "--list-models").Output()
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
	probeCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	outBytes, err := exec.CommandContext(probeCtx, bin, "models").CombinedOutput()
	text := string(outBytes)
	lower := strings.ToLower(text)
	if strings.Contains(lower, "please sign in") || strings.Contains(lower, "expired") || strings.Contains(lower, "unauthenticated") {
		return machines.HarnessStatusExpired, false, nil, "Not signed in (run agy to sign in)"
	}
	if strings.Contains(lower, "quota") || strings.Contains(lower, "usage limit") {
		return machines.HarnessStatusOutOfUsage, true, nil, "Usage limit reached"
	}
	if err != nil {
		return machines.HarnessStatusUnavailable, false, nil, strings.TrimSpace(text)
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Fetching") || strings.HasPrefix(line, "Available") || strings.HasPrefix(line, "-") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		m := strings.Trim(fields[0], "•*`")
		if m != "" && !seen[m] && !strings.EqualFold(m, "model") && !strings.EqualFold(m, "id") {
			seen[m] = true
			models = append(models, m)
		}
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

func main() {
	var (
		serverURL    = flag.String("server", os.Getenv("GUILD_SERVER_URL"), "Guild server base URL")
		machineID    = flag.String("machine-id", os.Getenv("GUILD_MACHINE_ID"), "Registered Team Machine ID")
		machineLabel = flag.String("label", os.Getenv("GUILD_MACHINE_LABEL"), "Display label for this machine")
		token        = flag.String("token", os.Getenv("GUILD_RUNNER_TOKEN"), "Runner bearer token")
		workdir      = flag.String("workdir", os.Getenv("GUILD_RUNNER_WORKDIR"), "Default working directory")
		harnessesCSV = flag.String("harnesses", "agy,claude,codex,pi", "Comma-separated external harnesses to probe/supervise")
		mountsCSV    = flag.String("mounts", "/", "Comma-separated disk mount points to monitor")
		pollSec      = flag.Int("poll-seconds", 30, "Telemetry poll interval in seconds")
		listenAddr   = flag.String("listen", os.Getenv("GUILD_RUNNER_LISTEN"), "Optional local HTTP supervisor listen address (e.g. 127.0.0.1:9099)")
	)
	flag.Parse()

	cfg := runnerConfig{
		ServerURL:      strings.TrimSpace(*serverURL),
		MachineID:      strings.TrimSpace(*machineID),
		MachineLabel:   strings.TrimSpace(*machineLabel),
		Token:          strings.TrimSpace(*token),
		DefaultWorkdir: strings.TrimSpace(*workdir),
		PollInterval:   time.Duration(max(5, *pollSec)) * time.Second,
		EnabledHarness: strings.Split(*harnessesCSV, ","),
		DiskMounts:     strings.Split(*mountsCSV, ","),
		HTTPListenAddr: strings.TrimSpace(*listenAddr),
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sup := NewHarnessSupervisor(cfg.DefaultWorkdir)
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
			GPUs:       probeGPUs(ctx),
			Disks:      probeDisks(cfg.DiskMounts),
			ActiveRuns: sup.ActiveRuns(),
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
