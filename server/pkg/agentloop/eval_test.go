package agentloop

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

type harnessEvalReport struct {
	Variant string         `json:"variant"`
	Metrics map[string]any `json:"metrics"`
}

func sharedPrefixBytes(a, b []byte) int {
	limit := min(len(a), len(b))
	cut := 0
	for cut < limit && a[cut] == b[cut] {
		cut++
	}
	return cut
}

func evalRequestMessages(system string, history []ModelMessage) []ModelMessage {
	request := make([]ModelMessage, 0, len(history)+1)
	if system != "" {
		request = append(request, ModelMessage{Role: "system", Text: system})
	}
	return append(request, history...)
}

func currentEvalRequest(history []ModelMessage, sections PromptSections) (string, []ModelMessage) {
	stable := sections
	stable.SkillsCatalog = ""
	stable.MachineInstructions = ""
	stable.RoutineGuidance = ""
	stable.DeferredTools = ""
	system := AssembleSystemPrompt("Base system prompt.", stable)
	next := append([]ModelMessage(nil), history...)
	for _, block := range []struct{ source, content string }{
		{"skills", sections.SkillsCatalog},
		{"project_instructions", sections.MachineInstructions},
	} {
		if strings.TrimSpace(block.content) == "" {
			continue
		}
		digest := ContextDigest(block.content)
		if !HasContextMessage(next, block.source, digest) {
			next = append(next, ContextModelMessage(block.source, digest, block.content))
		}
	}
	return system, next
}

func legacyEvalRequest(history []ModelMessage, sections PromptSections) (string, []ModelMessage) {
	system := AssembleSystemPrompt("Base system prompt.", sections)
	next := append([]ModelMessage(nil), history...)
	return system, next
}

func evalContextCacheMetrics(historyFor []func(int) []ModelMessage, sections []PromptSections, current bool) map[string]any {
	systems := make([]string, len(sections))
	requests := make([][]ModelMessage, len(sections))
	for i := range sections {
		var system string
		var history []ModelMessage
		if historyFor != nil && historyFor[i] != nil {
			history = historyFor[i](i)
		}
		if current {
			system, history = currentEvalRequest(history, sections[i])
		} else {
			system, history = legacyEvalRequest(history, sections[i])
		}
		systems[i] = system
		requests[i] = evalRequestMessages(system, history)
	}
	encoded := make([][]byte, len(requests))
	for i := range requests {
		encoded[i], _ = json.Marshal(requests[i])
	}
	systemChanged := false
	for i := 1; i < len(systems); i++ {
		if systems[i] != systems[i-1] {
			systemChanged = true
		}
	}
	shared := 0
	if len(encoded) > 1 {
		shared = sharedPrefixBytes(encoded[0], encoded[1])
	}
	return map[string]any{
		"system_prompt_changed":       systemChanged,
		"shared_request_prefix_bytes": shared,
		"first_request_messages":      len(requests[0]),
		"second_request_messages":     len(requests[len(requests)-1]),
	}
}

func evalToolOutputMetrics() (current, legacy map[string]any) {
	content := "HEAD-MARKER " + strings.Repeat("a", 60*1024) + strings.Repeat("z", 10*1024) + " TAIL-MARKER"
	workspacePath := ".guild/tool-outputs/artifact-1.txt"
	currentBounded := BoundToolResultWithFile(content, workspacePath)
	// Legacy behavior: keep only the head, with the same 64 KiB budget.
	legacyBounded := content
	if len(content) > maxToolResultHistoryBytes {
		notice := fmt.Sprintf("\n...[tool output truncated: omitted %%d bytes of %d total bytes; full output stored as artifact %s]", len(content), "artifact-1")
		reserve := len(fmt.Sprintf(notice, len(content)))
		keep := maxToolResultHistoryBytes - reserve
		prefix, _ := truncateUTF8Bytes(content, keep)
		legacyBounded = prefix + fmt.Sprintf(notice, len(content)-len(prefix))
	}
	return map[string]any{
		"message_bytes":        len(currentBounded),
		"tail_marker_present":  strings.Contains(currentBounded, "TAIL-MARKER"),
		"workspace_file_path":  strings.Contains(currentBounded, workspacePath),
		"recovery_instruction": strings.Contains(currentBounded, "exec"),
	}, map[string]any{
		"message_bytes":        len(legacyBounded),
		"tail_marker_present":  strings.Contains(legacyBounded, "TAIL-MARKER"),
		"workspace_file_path":  strings.Contains(legacyBounded, workspacePath),
		"recovery_instruction": strings.Contains(legacyBounded, "exec"),
	}
}

func evalRepeatGuardMetrics(current bool) map[string]any {
	var history []ModelMessage
	reminders := 0
	for step := 1; step <= 8; step++ {
		history = append(history,
			ModelMessage{Role: "assistant", ToolCalls: []ToolCall{{ID: fmt.Sprintf("c%d", step), Name: "read", Arguments: `{"path":"same.txt"}`}}},
			ModelMessage{Role: "tool", ToolCallID: fmt.Sprintf("c%d", step), Name: "read", Text: "ok"},
		)
		if !current {
			continue
		}
		call, count := RepeatedToolCallStreak(history)
		if count == 3 || count == 5 || count == 8 {
			_ = RepeatToolReminder(call, count)
			reminders++
		}
	}
	return map[string]any{"reminders_emitted": reminders, "steps": 8}
}

func evalCompactionMetrics(t *testing.T) map[string]any {
	t.Helper()
	history := []ModelMessage{
		{Role: "user", Text: "investigate the failure"},
		{Role: "tool", ToolCallID: "c1", Name: "exec", Text: strings.Repeat("a", 12*1024)},
		{Role: "assistant", Text: "first result"},
		{Role: "user", Text: "continue"},
		{Role: "assistant", Text: "second result"},
		{Role: "user", Text: "finish"},
	}
	tools := []ToolDef{{Name: "read"}, {Name: "exec"}}
	req := CompactionRequest{
		History:      history,
		Mode:         CompactProactive,
		Occupancy:    ContextOccupancy{Tokens: 8500, ContextLimit: 10000},
		SystemPrompt: "eval stable system prompt",
		Step:         LLMStepRequest{Model: "eval-model", Tools: tools},
	}
	expectedPrefix, _ := SplitHistoryForCompaction(PruneLargeToolResults(history, maxPrunedToolResultBytes), keepRecentTokenBudget(10000), true, false)
	summary := "## Primary Request and Intent\nInvestigate.\n## Key Technical Concepts\nTools.\n## Files and Code\nNone.\n## Errors and Fixes\nNone.\n## Pending Jobs\nFinish.\n## Current Work\nDone.\n## Next Step\nReport.\n## Critical Context\nKeep facts."
	calls := 0
	sawPrune := false
	prefixReused := false
	toolsReused := false
	instructionLast := false
	out, err := Compact(context.Background(), req, func(_ context.Context, step LLMStepRequest) (LLMStepResult, error) {
		calls++
		for _, message := range step.Messages {
			if strings.Contains(message.Text, "pruned") {
				sawPrune = true
			}
		}
		if len(step.Messages) == len(expectedPrefix)+2 && step.Messages[0].Role == "system" && step.Messages[0].Text == req.SystemPrompt {
			matches := true
			for i, original := range expectedPrefix {
				if step.Messages[i+1].Role != original.Role || step.Messages[i+1].Text != original.Text {
					matches = false
					break
				}
			}
			prefixReused = matches
		}
		if len(step.Tools) == len(tools) && step.Tools[0].Name == tools[0].Name && step.Tools[1].Name == tools[1].Name {
			toolsReused = true
		}
		last := step.Messages[len(step.Messages)-1]
		instructionLast = last.Role == "user" && strings.Contains(last.Text, "compaction engine")
		return LLMStepResult{Text: summary, Model: "eval-model"}, nil
	})
	if err != nil {
		t.Fatalf("compaction eval: %v", err)
	}
	sections := 0
	for _, heading := range []string{"## Primary Request and Intent", "## Key Technical Concepts", "## Files and Code", "## Errors and Fixes", "## Pending Jobs", "## Current Work", "## Next Step", "## Critical Context"} {
		if strings.Contains(out.Summary, heading) {
			sections++
		}
	}
	summaryMessagesCount := 0
	for _, message := range out.Messages {
		if strings.Contains(message.Text, "<compacted-summary>") {
			summaryMessagesCount++
		}
	}
	return map[string]any{
		"compacted":                out.Compacted,
		"compaction_calls":         calls,
		"pruned_tool_result_seen":  sawPrune,
		"prefix_reused":            prefixReused,
		"tools_reused":             toolsReused,
		"instruction_final_user":   instructionLast,
		"summary_sections_present": sections,
		"summary_user_messages":    summaryMessagesCount,
		"tokens_before":            out.TokensBefore,
		"tokens_after":             out.TokensAfter,
		"compacted_messages":       len(out.Messages),
	}
}

func TestHarnessEvalComparedToLegacy(t *testing.T) {
	sections := []PromptSections{
		{
			SkillsCatalog:       "Installed Skills\nskill-alpha body",
			MachineInstructions: "Project AGENTS.md variant A",
			OpenUIGuidance:      "OpenUI guidance",
			HistoryGuidance:     DefaultHistoryGuidance,
			ToolGuidance:        ToolGuidance([]ToolDef{{Name: "read"}, {Name: "exec"}}),
		},
		{
			SkillsCatalog:       "Installed Skills\nskill-beta body",
			MachineInstructions: "Project AGENTS.md variant B",
			OpenUIGuidance:      "OpenUI guidance",
			HistoryGuidance:     DefaultHistoryGuidance,
			ToolGuidance:        ToolGuidance([]ToolDef{{Name: "read"}, {Name: "exec"}}),
		},
	}
	historyCurrent := []func(int) []ModelMessage{
		func(int) []ModelMessage { return []ModelMessage{{Role: "user", Text: "hello"}} },
		func(int) []ModelMessage {
			return []ModelMessage{
				{Role: "user", Text: "hello"},
				{Role: "user", Text: ContextModelMessage("skills", ContextDigest(sections[0].SkillsCatalog), sections[0].SkillsCatalog).Text},
				{Role: "user", Text: ContextModelMessage("project_instructions", ContextDigest(sections[0].MachineInstructions), sections[0].MachineInstructions).Text},
				{Role: "assistant", Text: "done"},
				{Role: "user", Text: "next"},
			}
		},
	}
	historyLegacy := []func(int) []ModelMessage{
		func(int) []ModelMessage { return []ModelMessage{{Role: "user", Text: "hello"}} },
		func(int) []ModelMessage {
			return []ModelMessage{
				{Role: "user", Text: "hello"},
				{Role: "assistant", Text: "done"},
				{Role: "user", Text: "next"},
			}
		},
	}
	contextCurrent := evalContextCacheMetrics(historyCurrent, sections, true)
	contextLegacy := evalContextCacheMetrics(historyLegacy, sections, false)
	toolCurrent, toolLegacy := evalToolOutputMetrics()
	repeatCurrent := evalRepeatGuardMetrics(true)
	repeatLegacy := evalRepeatGuardMetrics(false)
	compaction := evalCompactionMetrics(t)

	report := map[string]harnessEvalReport{
		"current": {
			Variant: "current",
			Metrics: map[string]any{
				"context_cache": contextCurrent,
				"tool_output":   toolCurrent,
				"repeat_guard":  repeatCurrent,
				"compaction":    compaction,
			},
		},
		"legacy": {
			Variant: "legacy",
			Metrics: map[string]any{
				"context_cache": contextLegacy,
				"tool_output":   toolLegacy,
				"repeat_guard":  repeatLegacy,
			},
		},
	}

	if contextCurrent["system_prompt_changed"] != false || contextLegacy["system_prompt_changed"] != true {
		t.Fatalf("context cache eval: current=%v legacy=%v", contextCurrent, contextLegacy)
	}
	if contextCurrent["shared_request_prefix_bytes"].(int) <= contextLegacy["shared_request_prefix_bytes"].(int) {
		t.Fatalf("current prefix cache reuse did not improve: current=%v legacy=%v", contextCurrent, contextLegacy)
	}
	if toolCurrent["tail_marker_present"] != true || toolLegacy["tail_marker_present"] != false || toolCurrent["recovery_instruction"] != true {
		t.Fatalf("tool output eval: current=%v legacy=%v", toolCurrent, toolLegacy)
	}
	if repeatCurrent["reminders_emitted"] != 3 || repeatLegacy["reminders_emitted"] != 0 {
		t.Fatalf("repeat guard eval: current=%v legacy=%v", repeatCurrent, repeatLegacy)
	}
	if compaction["summary_sections_present"] != 8 || compaction["pruned_tool_result_seen"] != true || compaction["summary_user_messages"] != 1 {
		t.Fatalf("compaction eval: %v", compaction)
	}

	encoded, _ := json.MarshalIndent(map[string]any{
		"description": "Deterministic model-facing harness evaluation. The legacy variant reproduces the previous prompt placement and head-only truncation for comparison.",
		"variants":    report,
	}, "", "  ")
	t.Logf("harness eval report:\n%s", encoded)
	if path := os.Getenv("GUILD_EVAL_REPORT"); path != "" {
		if err := os.WriteFile(path, encoded, 0o644); err != nil {
			t.Fatalf("write eval report: %v", err)
		}
	}
}
