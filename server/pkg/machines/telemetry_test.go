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
