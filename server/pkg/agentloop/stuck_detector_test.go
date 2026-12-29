package agentloop

import (
	"strings"
	"testing"
)

func TestStuckDetectorRepeatedConsecutiveFailingCall(t *testing.T) {
	d := NewStuckDetector()

	// Equivalent JSON arguments with different key ordering / whitespace.
	calls := []ToolCall{
		{ID: "c1", Name: "exec", Arguments: `{"cmd": "ls", "cwd": "/tmp"}`},
		{ID: "c2", Name: "exec", Arguments: `{"cwd":"/tmp","cmd":"ls"}`},
		{ID: "c3", Name: "exec", Arguments: ` { "cmd" : "ls" , "cwd" : "/tmp" } `},
	}
	res := ToolResult{Content: "permission denied", IsError: true}

	if stuck, _ := d.Observe(1, calls[0:1], []ToolResult{res}, ""); stuck {
		t.Fatal("should not be stuck after 1 failure")
	}
	if stuck, _ := d.Observe(2, calls[1:2], []ToolResult{res}, ""); stuck {
		t.Fatal("should not be stuck after 2 failures")
	}
	stuck, reason := d.Observe(3, calls[2:3], []ToolResult{res}, "")
	if !stuck {
		t.Fatal("expected stuck after 3 consecutive identical failing calls")
	}
	if !strings.Contains(reason, "exec") || !strings.Contains(reason, "3 consecutive") {
		t.Fatalf("unexpected reason: %q", reason)
	}
}

func TestStuckDetectorRepeatedFailingCallRollingWindow(t *testing.T) {
	d := NewStuckDetector()
	failCall := ToolCall{ID: "f", Name: "read", Arguments: `{"path":"missing.txt"}`}
	failRes := ToolResult{Content: "not found", IsError: true}
	okCall1 := ToolCall{ID: "o1", Name: "exec", Arguments: `{"cmd":"pwd"}`}
	okRes1 := ToolResult{Content: "/data/workspace", IsError: false}
	okCall2 := ToolCall{ID: "o2", Name: "exec", Arguments: `{"cmd":"ls"}`}
	okRes2 := ToolResult{Content: "README.md", IsError: false}

	// fail(1), ok(2), fail(3), ok(4), fail(5) => 3 failures within rolling window of 6.
	steps := []struct {
		call ToolCall
		res  ToolResult
	}{
		{failCall, failRes},
		{okCall1, okRes1},
		{failCall, failRes},
		{okCall2, okRes2},
	}
	for i, s := range steps {
		if stuck, reason := d.Observe(i+1, []ToolCall{s.call}, []ToolResult{s.res}, ""); stuck {
			t.Fatalf("step %d unexpectedly stuck: %s", i+1, reason)
		}
	}

	stuck, reason := d.Observe(5, []ToolCall{failCall}, []ToolResult{failRes}, "")
	if !stuck {
		t.Fatal("expected stuck after 3 identical failures within rolling window of 6")
	}
	if !strings.Contains(reason, "read") || !strings.Contains(reason, "last 5 calls") {
		t.Fatalf("unexpected reason: %q", reason)
	}
}

func TestStuckDetectorRepeatedSucceedingCallsNotStuck(t *testing.T) {
	d := NewStuckDetector()
	call := ToolCall{ID: "c", Name: "fixture_tool", Arguments: `{}`}
	res := ToolResult{Content: "tool succeeded", IsError: false}

	for step := 1; step <= 8; step++ {
		if stuck, reason := d.Observe(step, []ToolCall{call}, []ToolResult{res}, ""); stuck {
			t.Fatalf("succeeding identical call should not trigger stuck detector at step %d: %s", step, reason)
		}
	}
}

func TestStuckDetectorAlternatingOscillationNoProgress(t *testing.T) {
	d := NewStuckDetector()
	callA := ToolCall{ID: "a", Name: "read", Arguments: `{"path":"app.go"}`}
	resA := ToolResult{Content: "package main", IsError: false}
	callB := ToolCall{ID: "b", Name: "exec", Arguments: `{"cmd":"go test ./..."}`}
	resB := ToolResult{Content: "FAIL", IsError: true}

	if stuck, _ := d.Observe(1, []ToolCall{callA}, []ToolResult{resA}, ""); stuck {
		t.Fatal("unexpected stuck at step 1")
	}
	if stuck, _ := d.Observe(2, []ToolCall{callB}, []ToolResult{resB}, ""); stuck {
		t.Fatal("unexpected stuck at step 2")
	}
	if stuck, _ := d.Observe(3, []ToolCall{callA}, []ToolResult{resA}, ""); stuck {
		t.Fatal("unexpected stuck at step 3")
	}
	stuck, reason := d.Observe(4, []ToolCall{callB}, []ToolResult{resB}, "")
	if !stuck {
		t.Fatal("expected stuck on A -> B -> A -> B with identical outcomes")
	}
	if !strings.Contains(reason, "oscillation") {
		t.Fatalf("expected oscillation reason, got: %q", reason)
	}
}

func TestStuckDetectorAlternatingWithProgressNotStuck(t *testing.T) {
	d := NewStuckDetector()
	callA := ToolCall{ID: "a", Name: "read", Arguments: `{"path":"app.go"}`}
	callB := ToolCall{ID: "b", Name: "exec", Arguments: `{"cmd":"go test ./..."}`}

	if stuck, _ := d.Observe(1, []ToolCall{callA}, []ToolResult{{Content: "v1"}}, ""); stuck {
		t.Fatal("unexpected stuck at step 1")
	}
	if stuck, _ := d.Observe(2, []ToolCall{callB}, []ToolResult{{Content: "1 failure", IsError: true}}, ""); stuck {
		t.Fatal("unexpected stuck at step 2")
	}
	// Content changed -> progress was made!
	if stuck, _ := d.Observe(3, []ToolCall{callA}, []ToolResult{{Content: "v2"}}, ""); stuck {
		t.Fatal("unexpected stuck at step 3")
	}
	if stuck, reason := d.Observe(4, []ToolCall{callB}, []ToolResult{{Content: "PASS", IsError: false}}, ""); stuck {
		t.Fatalf("expected no stuck when progress is made, got: %s", reason)
	}
}

func TestStuckDetectorConsecutiveEmptySteps(t *testing.T) {
	d := NewStuckDetector()

	if stuck, _ := d.Observe(1, nil, nil, "   "); stuck {
		t.Fatal("unexpected stuck at step 1")
	}
	if stuck, _ := d.Observe(2, nil, nil, "\n\t"); stuck {
		t.Fatal("unexpected stuck at step 2")
	}
	stuck, reason := d.Observe(3, nil, nil, "")
	if !stuck {
		t.Fatal("expected stuck after 3 consecutive empty steps")
	}
	if !strings.Contains(reason, "3 consecutive empty steps") {
		t.Fatalf("unexpected reason: %q", reason)
	}
}

func TestStuckDetectorEmptyStreakBrokenByText(t *testing.T) {
	d := NewStuckDetector()

	if stuck, _ := d.Observe(1, nil, nil, ""); stuck {
		t.Fatal("unexpected stuck at step 1")
	}
	if stuck, _ := d.Observe(2, nil, nil, "making progress"); stuck {
		t.Fatal("unexpected stuck at step 2")
	}
	if stuck, _ := d.Observe(3, nil, nil, ""); stuck {
		t.Fatal("unexpected stuck at step 3")
	}
	if stuck, _ := d.Observe(4, nil, nil, ""); stuck {
		t.Fatal("unexpected stuck at step 4")
	}
	stuck, _ := d.Observe(5, nil, nil, "")
	if !stuck {
		t.Fatal("expected stuck after 3 consecutive empty steps (steps 3-5)")
	}
}

func TestStuckDetectorIdenticalErrorOutputsAcrossDifferentArgs(t *testing.T) {
	d := NewStuckDetector()
	errRes := ToolResult{Content: "Error: sandbox daemon unreachable", IsError: true}

	if stuck, _ := d.Observe(1, []ToolCall{{ID: "1", Name: "exec", Arguments: `{"cmd":"a"}`}}, []ToolResult{errRes}, ""); stuck {
		t.Fatal("unexpected stuck at step 1")
	}
	if stuck, _ := d.Observe(2, []ToolCall{{ID: "2", Name: "exec", Arguments: `{"cmd":"b"}`}}, []ToolResult{errRes}, ""); stuck {
		t.Fatal("unexpected stuck at step 2")
	}
	stuck, reason := d.Observe(3, []ToolCall{{ID: "3", Name: "read", Arguments: `{"path":"c"}`}}, []ToolResult{errRes}, "")
	if !stuck {
		t.Fatal("expected stuck after 3 consecutive identical error outputs")
	}
	if !strings.Contains(reason, "identical tool error output") {
		t.Fatalf("unexpected reason: %q", reason)
	}
}

func TestStuckDetectorZeroValueSafe(t *testing.T) {
	var d StuckDetector
	if stuck, _ := d.Observe(1, nil, nil, ""); stuck {
		t.Fatal("unexpected stuck at step 1")
	}
	if stuck, _ := d.Observe(2, nil, nil, ""); stuck {
		t.Fatal("unexpected stuck at step 2")
	}
	if stuck, _ := d.Observe(3, nil, nil, ""); !stuck {
		t.Fatal("expected zero-value StuckDetector to use defaults and detect stuck at step 3")
	}
}
