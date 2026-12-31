package machines

import (
	"strings"
	"testing"
)

func TestFormatHarnessAlertMessage(t *testing.T) {
	expired := FormatHarnessAlertMessage("gpu-box-1", HarnessHealth{
		Harness: "codex",
		Status:  HarnessStatusExpired,
		Error:   "token expired",
	}, HarnessStatusHealthy)
	if !strings.Contains(expired, "codex") || !strings.Contains(expired, "gpu-box-1") || !strings.Contains(expired, "expired") {
		t.Fatalf("unexpected expired alert: %q", expired)
	}

	quota := FormatHarnessAlertMessage("gpu-box-1", HarnessHealth{
		Harness: "claude",
		Status:  HarnessStatusOutOfUsage,
		ResetAt: "2026-12-30T00:00:00Z",
	}, HarnessStatusHealthy)
	if !strings.Contains(quota, "out_of_usage") || !strings.Contains(quota, "2026-12-30T00:00:00Z") {
		t.Fatalf("unexpected quota alert: %q", quota)
	}

	recovered := FormatHarnessAlertMessage("gpu-box-1", HarnessHealth{
		Harness: "codex",
		Status:  HarnessStatusHealthy,
	}, HarnessStatusExpired)
	if !strings.Contains(recovered, "recovered") || !strings.Contains(recovered, "healthy") {
		t.Fatalf("unexpected recovery alert: %q", recovered)
	}
}

func TestRecordTelemetryEmptyModelsUnhealthy(t *testing.T) {
	// Installed + healthy but empty models -> unavailable with clear error.
	got := normalizeHarnessHealth(HarnessHealth{
		Harness:   "Codex ",
		Installed: true,
		Status:    HarnessStatusHealthy,
		SignedIn:  true,
		Models:    nil,
	})
	if got.Harness != "codex" {
		t.Fatalf("expected normalized harness name %q, got %q", "codex", got.Harness)
	}
	if got.Status != HarnessStatusUnavailable {
		t.Fatalf("expected status %q for empty model list, got %q", HarnessStatusUnavailable, got.Status)
	}
	if got.Error != "no models reported by harness" {
		t.Fatalf("expected error %q, got %q", "no models reported by harness", got.Error)
	}

	// Installed + signed_in (empty status) + empty models -> unavailable with error.
	signedInNoModels := normalizeHarnessHealth(HarnessHealth{
		Harness:   "claude",
		Installed: true,
		SignedIn:  true,
		Models:    []string{},
	})
	if signedInNoModels.Status != HarnessStatusUnavailable {
		t.Fatalf("expected status %q, got %q", HarnessStatusUnavailable, signedInNoModels.Status)
	}
	if signedInNoModels.Error != "no models reported by harness" {
		t.Fatalf("expected error %q, got %q", "no models reported by harness", signedInNoModels.Error)
	}

	// Installed + healthy + non-empty models -> remains healthy.
	healthy := normalizeHarnessHealth(HarnessHealth{
		Harness:   "codex",
		Installed: true,
		Status:    HarnessStatusHealthy,
		SignedIn:  true,
		Models:    []string{"gpt-5.2-codex"},
	})
	if healthy.Status != HarnessStatusHealthy || healthy.Error != "" {
		t.Fatalf("expected healthy harness with models to stay healthy, got status=%q error=%q", healthy.Status, healthy.Error)
	}

	// Already rate_limited with empty models -> keeps specific bad status.
	rateLimited := normalizeHarnessHealth(HarnessHealth{
		Harness:   "codex",
		Installed: true,
		Status:    HarnessStatusRateLimited,
		SignedIn:  true,
		Error:     "429 too many requests",
	})
	if rateLimited.Status != HarnessStatusRateLimited || rateLimited.Error != "429 too many requests" {
		t.Fatalf("expected rate_limited status to be preserved, got status=%q error=%q", rateLimited.Status, rateLimited.Error)
	}
}

func TestSelectCompatibleMachine(t *testing.T) {
	pct80 := 80.0
	pct50 := 50.0
	candidates := []MachineCandidate{
		{
			MachineID: "mach-offline",
			Label:     "Offline Box",
			Pool:      "gpu-pool",
			Harnesses: []HarnessHealth{
				{Harness: "pi", Installed: true, Status: HarnessStatusHealthy, Models: []string{"pi-1"}},
			},
		},
		{
			MachineID: "mach-claude-only",
			Label:     "Claude Box",
			Pool:      "cpu-pool",
			Harnesses: []HarnessHealth{
				{Harness: "claude", Installed: true, Status: HarnessStatusHealthy, Models: []string{"claude-sonnet"}, RemainingPct: &pct80},
				{Harness: "pi", Installed: true, Status: HarnessStatusExpired, Models: []string{"pi-1"}, Error: "auth expired"},
			},
		},
		{
			MachineID: "mach-pi-busy",
			Label:     "Pi Busy Box",
			Pool:      "gpu-pool",
			Telemetry: MachineTelemetry{ActiveRuns: 3},
			Harnesses: []HarnessHealth{
				{Harness: "pi", Installed: true, Status: HarnessStatusHealthy, Models: []string{"pi-1"}, RemainingPct: &pct50},
			},
		},
		{
			MachineID: "mach-pi-ready",
			Label:     "Pi Ready Box",
			Pool:      "gpu-pool",
			Telemetry: MachineTelemetry{ActiveRuns: 0},
			Harnesses: []HarnessHealth{
				{Harness: "pi", Installed: true, Status: HarnessStatusHealthy, Models: []string{"pi-1"}, RemainingPct: &pct80},
			},
		},
		{
			MachineID: "mach-no-models",
			Label:     "Empty Models Box",
			Pool:      "empty-pool",
			Harnesses: []HarnessHealth{
				{Harness: "codex", Installed: true, Status: HarnessStatusHealthy, Models: nil},
			},
		},
	}

	isOnline := func(id string) bool { return id != "mach-offline" }

	// 1. Any compatible machine (pool == "") auto-selects best online healthy machine for "pi".
	got, err := SelectCompatibleMachine(candidates, "", "", "pi", isOnline)
	if err != nil {
		t.Fatalf("expected compatible pi machine, got err: %v", err)
	}
	if got != "mach-pi-ready" {
		t.Fatalf("expected mach-pi-ready, got %q", got)
	}

	// 2. Any compatible machine prefers preferredMachineID when online & healthy.
	got, err = SelectCompatibleMachine(candidates, "mach-pi-busy", "", "pi", isOnline)
	if err != nil {
		t.Fatalf("expected preferred pi machine, got err: %v", err)
	}
	if got != "mach-pi-busy" {
		t.Fatalf("expected preferred mach-pi-busy, got %q", got)
	}

	// 3. Any compatible machine rejects when NO online machine has healthy harness.
	_, err = SelectCompatibleMachine(candidates, "", "", "codex", isOnline)
	if err == nil {
		t.Fatalf("expected error when no online machine has healthy codex")
	}
	if !strings.Contains(err.Error(), `no online machine has a healthy "codex" harness`) {
		t.Fatalf("unexpected error: %v", err)
	}

	// 4. Pinned machine_pool succeeds when matching machine is online & healthy.
	got, err = SelectCompatibleMachine(candidates, "", "cpu-pool", "claude", isOnline)
	if err != nil || got != "mach-claude-only" {
		t.Fatalf("expected mach-claude-only for cpu-pool/claude, got (%q, %v)", got, err)
	}

	// 5. Pinned machine_pool rejects when machine has expired/unhealthy harness.
	_, err = SelectCompatibleMachine(candidates, "", "mach-claude-only", "pi", isOnline)
	if err == nil {
		t.Fatalf("expected error for pinned machine with expired pi harness")
	}
	if !strings.Contains(err.Error(), `machine "mach-claude-only" does not have a healthy "pi" harness`) {
		t.Fatalf("unexpected error: %v", err)
	}

	// 6. Pinned machine_pool rejects when machine is offline.
	_, err = SelectCompatibleMachine(candidates, "", "mach-offline", "pi", isOnline)
	if err == nil {
		t.Fatalf("expected error for offline pinned machine")
	}
	if !strings.Contains(err.Error(), `mach-offline`) || !strings.Contains(err.Error(), `healthy "pi" harness`) {
		t.Fatalf("unexpected error: %v", err)
	}

	// 7. Pinned machine_pool rejects when harness is missing completely.
	_, err = SelectCompatibleMachine(candidates, "", "cpu-pool", "agy", isOnline)
	if err == nil {
		t.Fatalf("expected error for pinned pool missing agy harness")
	}
	if !strings.Contains(err.Error(), `machine "cpu-pool" does not have a healthy "agy" harness`) {
		t.Fatalf("unexpected error: %v", err)
	}

	// 8. Machines at MaxConcurrentRuns capacity are skipped and rejected when none have capacity.
	capped := []MachineCandidate{
		{
			MachineID:         "mach-cap-1",
			Label:             "Cap 1",
			Pool:              "gpu-pool",
			MaxConcurrentRuns: 1,
			Harnesses:         []HarnessHealth{{Harness: "pi", Installed: true, Status: HarnessStatusHealthy, Models: []string{"m1"}}},
			Telemetry:         MachineTelemetry{ActiveRuns: 1},
		},
	}
	if _, err := SelectCompatibleMachine(capped, "mach-cap-1", "gpu-pool", "pi", func(string) bool { return true }); err == nil || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf("expected capacity error for saturated machine, got: %v", err)
	}
	if _, err := SelectCompatibleMachine(capped, "", "", "pi", func(string) bool { return true }); err == nil || !strings.Contains(err.Error(), "capacity") {
		t.Fatalf("expected capacity error when all compatible machines are saturated, got: %v", err)
	}
}
