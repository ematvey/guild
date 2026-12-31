//go:build !windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestTimeoutAfterShellExitsWithInheritedPipes(t *testing.T) {
	args, _ := json.Marshal(map[string]any{"folder": t.TempDir(), "command": "sleep 4 & exit 0", "timeout_ms": 300})
	start := time.Now()
	_, err := runShellWithLog(t.Context(), args, true)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("timeout while draining inherited pipes took %s: %v", time.Since(start), err)
	}
}
