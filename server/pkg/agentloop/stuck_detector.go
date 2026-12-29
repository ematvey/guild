package agentloop

import (
	"fmt"
	"strings"
)

const (
	defaultMaxConsecutiveFailing = 3
	defaultFailingWindowSize     = 6
	defaultFailingWindowCount    = 3
	defaultMinOscillationCycles  = 2
	defaultMaxEmptySteps         = 3
	defaultMaxIdenticalErrors    = 3
)

type callSignature struct {
	name string
	args string
}

type callOutcome struct {
	sig     callSignature
	isError bool
	content string
}

type stepObservation struct {
	step      int
	calls     []callOutcome
	text      string
	allErrors bool
	errorSig  string
}

// StuckDetector deterministically tracks recent tool calls and step outcomes
// within a single turn to detect non-progressing loops:
//   - Repeated identical failing calls (3 consecutive or 3 in a rolling window of 6)
//   - Alternating oscillation loops (A -> B -> A -> B with identical outcomes)
//   - Consecutive empty steps or identical error outputs
type StuckDetector struct {
	maxConsecutiveFailing int
	failingWindowSize     int
	failingWindowCount    int
	minOscillationCycles  int
	maxEmptySteps         int
	maxIdenticalErrors    int

	steps       []stepObservation
	recentCalls []callOutcome
}

// NewStuckDetector returns a StuckDetector configured with default thresholds.
func NewStuckDetector() *StuckDetector {
	return &StuckDetector{
		maxConsecutiveFailing: defaultMaxConsecutiveFailing,
		failingWindowSize:     defaultFailingWindowSize,
		failingWindowCount:    defaultFailingWindowCount,
		minOscillationCycles:  defaultMinOscillationCycles,
		maxEmptySteps:         defaultMaxEmptySteps,
		maxIdenticalErrors:    defaultMaxIdenticalErrors,
	}
}

func (d *StuckDetector) ensureDefaults() {
	if d.maxConsecutiveFailing <= 0 {
		d.maxConsecutiveFailing = defaultMaxConsecutiveFailing
	}
	if d.failingWindowSize <= 0 {
		d.failingWindowSize = defaultFailingWindowSize
	}
	if d.failingWindowCount <= 0 {
		d.failingWindowCount = defaultFailingWindowCount
	}
	if d.minOscillationCycles <= 0 {
		d.minOscillationCycles = defaultMinOscillationCycles
	}
	if d.maxEmptySteps <= 0 {
		d.maxEmptySteps = defaultMaxEmptySteps
	}
	if d.maxIdenticalErrors <= 0 {
		d.maxIdenticalErrors = defaultMaxIdenticalErrors
	}
}

// Observe records a completed step and reports whether the turn is stuck along
// with a human-readable explanation.
func (d *StuckDetector) Observe(step int, calls []ToolCall, results []ToolResult, text string) (bool, string) {
	d.ensureDefaults()

	outcomes := make([]callOutcome, len(calls))
	allErrors := len(calls) > 0
	var errParts []string
	for i, call := range calls {
		var res ToolResult
		if i < len(results) {
			res = results[i]
		}
		trimmedContent := strings.TrimSpace(res.Content)
		outcome := callOutcome{
			sig: callSignature{
				name: call.Name,
				args: canonicalToolArguments(call.Arguments),
			},
			isError: res.IsError,
			content: trimmedContent,
		}
		outcomes[i] = outcome
		d.recentCalls = append(d.recentCalls, outcome)
		if !res.IsError {
			allErrors = false
		} else if trimmedContent != "" {
			errParts = append(errParts, trimmedContent)
		}
	}

	obs := stepObservation{
		step:      step,
		calls:     outcomes,
		text:      strings.TrimSpace(text),
		allErrors: allErrors,
		errorSig:  strings.Join(errParts, "\n"),
	}
	d.steps = append(d.steps, obs)

	if stuck, reason := d.detectRepeatedFailingCall(outcomes); stuck {
		return true, reason
	}
	if stuck, reason := d.detectOscillation(); stuck {
		return true, reason
	}
	if stuck, reason := d.detectEmptyOrIdenticalErrorSteps(); stuck {
		return true, reason
	}
	return false, ""
}

func (d *StuckDetector) detectRepeatedFailingCall(stepCalls []callOutcome) (bool, string) {
	if len(stepCalls) == 0 {
		return false, ""
	}
	// Check consecutive failing calls ending at the latest call.
	last := d.recentCalls[len(d.recentCalls)-1]
	if last.isError {
		consecutive := 0
		for i := len(d.recentCalls) - 1; i >= 0; i-- {
			c := d.recentCalls[i]
			if !c.isError || c.sig != last.sig {
				break
			}
			consecutive++
		}
		if consecutive >= d.maxConsecutiveFailing {
			return true, fmt.Sprintf("repeated identical failing tool call %s(%s) failed %d consecutive times",
				last.sig.name, truncateArgs(last.sig.args), consecutive)
		}
	}

	// Check rolling window of recent calls for any failing call in this step.
	windowStart := len(d.recentCalls) - d.failingWindowSize
	if windowStart < 0 {
		windowStart = 0
	}
	window := d.recentCalls[windowStart:]
	checked := make(map[callSignature]bool, len(stepCalls))
	for _, cur := range stepCalls {
		if !cur.isError || checked[cur.sig] {
			continue
		}
		checked[cur.sig] = true
		count := 0
		for _, c := range window {
			if c.isError && c.sig == cur.sig {
				count++
			}
		}
		if count >= d.failingWindowCount {
			return true, fmt.Sprintf("repeated identical failing tool call %s(%s) failed %d times in the last %d calls",
				cur.sig.name, truncateArgs(cur.sig.args), count, len(window))
		}
	}
	return false, ""
}

func (d *StuckDetector) detectOscillation() (bool, string) {
	needed := d.minOscillationCycles * 2
	if len(d.steps) < needed {
		return false, ""
	}
	base := len(d.steps) - needed
	a := d.steps[base]
	b := d.steps[base+1]
	if len(a.calls) == 0 || len(b.calls) == 0 {
		return false, ""
	}
	if sameStepSignatures(a.calls, b.calls) {
		return false, ""
	}
	for cycle := 1; cycle < d.minOscillationCycles; cycle++ {
		nextA := d.steps[base+cycle*2]
		nextB := d.steps[base+cycle*2+1]
		if !sameStepOutcomes(a.calls, nextA.calls) || !sameStepOutcomes(b.calls, nextB.calls) {
			return false, ""
		}
	}
	return true, fmt.Sprintf("alternating tool oscillation loop detected (%s <-> %s repeated %d cycles with no progress)",
		formatStepCalls(a.calls), formatStepCalls(b.calls), d.minOscillationCycles)
}

func (d *StuckDetector) detectEmptyOrIdenticalErrorSteps() (bool, string) {
	// Consecutive empty steps (no text and no tool calls).
	if len(d.steps) >= d.maxEmptySteps {
		allEmpty := true
		for i := len(d.steps) - d.maxEmptySteps; i < len(d.steps); i++ {
			s := d.steps[i]
			if len(s.calls) > 0 || s.text != "" {
				allEmpty = false
				break
			}
		}
		if allEmpty {
			return true, fmt.Sprintf("%d consecutive empty steps with no text and no tool calls", d.maxEmptySteps)
		}
	}

	// Consecutive steps producing identical non-empty error outputs.
	if len(d.steps) >= d.maxIdenticalErrors {
		last := d.steps[len(d.steps)-1]
		if last.allErrors && last.errorSig != "" {
			identical := true
			for i := len(d.steps) - d.maxIdenticalErrors; i < len(d.steps)-1; i++ {
				s := d.steps[i]
				if !s.allErrors || s.errorSig != last.errorSig {
					identical = false
					break
				}
			}
			if identical {
				return true, fmt.Sprintf("%d consecutive steps produced identical tool error output", d.maxIdenticalErrors)
			}
		}
	}
	return false, ""
}

func sameStepSignatures(a, b []callOutcome) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].sig != b[i].sig {
			return false
		}
	}
	return true
}

func sameStepOutcomes(a, b []callOutcome) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func formatStepCalls(calls []callOutcome) string {
	names := make([]string, len(calls))
	for i, c := range calls {
		names[i] = fmt.Sprintf("%s(%s)", c.sig.name, truncateArgs(c.sig.args))
	}
	return strings.Join(names, ", ")
}

func truncateArgs(args string) string {
	if len(args) > 120 {
		return args[:120] + "..."
	}
	return args
}
