package guildext

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestExtractTurnInstructionsAcceptsStringAndObject(t *testing.T) {
	cases := []struct {
		name string
		meta map[string]any
		want string
		ok   bool
	}{
		{
			name: "nil metadata",
			meta: nil,
			want: "",
			ok:   false,
		},
		{
			name: "string value",
			meta: map[string]any{TurnInstructionsExtensionURI: "  Follow AGENTS.md  "},
			want: "Follow AGENTS.md",
			ok:   true,
		},
		{
			name: "object value",
			meta: map[string]any{TurnInstructionsExtensionURI: map[string]any{"instructions": "Use skill alpha."}},
			want: "Use skill alpha.",
			ok:   true,
		},
		{
			name: "empty object value",
			meta: map[string]any{TurnInstructionsExtensionURI: map[string]any{"instructions": "   "}},
			want: "",
			ok:   false,
		},
		{
			name: "wrong type",
			meta: map[string]any{TurnInstructionsExtensionURI: 12345},
			want: "",
			ok:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ExtractTurnInstructions(tc.meta)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("ExtractTurnInstructions() = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestApplyTurnInstructionsPlaceholderAndFallback(t *testing.T) {
	t.Run("replaces placeholder with turn instructions", func(t *testing.T) {
		base := "System header.\n\n{{GUILD_INSTRUCTIONS}}\n\nSystem footer."
		got := ApplyTurnInstructions(base, "Project rules from AGENTS.md")
		want := "System header.\n\nProject rules from AGENTS.md\n\nSystem footer."
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		if strings.Contains(got, GuildInstructionsPlaceholder) {
			t.Fatal("raw placeholder leaked")
		}
	})

	t.Run("strips placeholder when turn instructions absent", func(t *testing.T) {
		base := "System header.\n\n{{GUILD_INSTRUCTIONS}}\n\nSystem footer."
		got := ApplyTurnInstructions(base, "")
		want := "System header.\n\nSystem footer."
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
		if strings.Contains(got, GuildInstructionsPlaceholder) {
			t.Fatal("raw placeholder leaked")
		}
	})

	t.Run("handles escaped placeholder", func(t *testing.T) {
		escaped := EscapePlaceholder("Base\n\n{{GUILD_INSTRUCTIONS}}")
		if strings.Contains(escaped, "{") || strings.Contains(escaped, "}") {
			t.Fatalf("escaped placeholder still contains braces: %q", escaped)
		}
		got := ApplyTurnInstructions(escaped, "Dynamic rule")
		if got != "Base\n\nDynamic rule" {
			t.Fatalf("got %q", got)
		}
		stripped := ApplyTurnInstructions(escaped, "")
		if stripped != "Base" {
			t.Fatalf("stripped = %q, want %q", stripped, "Base")
		}
	})

	t.Run("appends when placeholder absent", func(t *testing.T) {
		base := "Base prompt."
		got := ApplyTurnInstructions(base, "Turn-only guidance.")
		want := "Base prompt.\n\nTurn-only guidance."
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("unchanged when placeholder absent and turn instructions empty", func(t *testing.T) {
		base := "Base prompt."
		if got := ApplyTurnInstructions(base, ""); got != base {
			t.Fatalf("got %q, want %q", got, base)
		}
	})
}

func TestMatchManualCompaction(t *testing.T) {
	cases := []struct {
		name       string
		configured string
		text       string
		meta       map[string]any
		matched    bool
		wantReject bool
	}{
		{
			name:       "configured command with matching metadata",
			configured: "/compact",
			text:       "/compact",
			meta:       map[string]any{ManualCompactionExtensionURI: map[string]any{"command": "/compact"}},
			matched:    true,
		},
		{
			name:       "configured command without metadata",
			configured: "/compact",
			text:       "/compact",
			matched:    true,
		},
		{
			name:       "configured command mismatch in metadata",
			configured: "/compact",
			text:       "/summarize",
			meta:       map[string]any{ManualCompactionExtensionURI: map[string]any{"command": "/summarize"}},
			matched:    true,
			wantReject: true,
		},
		{
			name:       "unconfigured harness ignores plain slash command",
			configured: "",
			text:       "/compact",
			matched:    false,
		},
		{
			name:       "unconfigured harness honors explicit extension metadata",
			configured: "",
			text:       "/compact",
			meta:       map[string]any{ManualCompactionExtensionURI: map[string]any{"command": "/compact"}},
			matched:    true,
		},
		{
			name:       "ordinary message passes through",
			configured: "/compact",
			text:       "Please summarize this file",
			matched:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			matched, reason := MatchManualCompaction(tc.configured, tc.text, tc.meta)
			if matched != tc.matched {
				t.Fatalf("matched = %v, want %v (reason=%q)", matched, tc.matched, reason)
			}
			if tc.wantReject && reason == "" {
				t.Fatal("expected rejection reason, got empty string")
			}
			if !tc.wantReject && reason != "" {
				t.Fatalf("unexpected rejection reason: %q", reason)
			}
		})
	}
}

func TestCompactionResultMetadata(t *testing.T) {
	okMeta := CompactionResultMetadata(CompactionResult{
		Compacted:    true,
		BeforeTokens: 12000,
		AfterTokens:  1500,
		Summary:      "Concise summary",
	})
	if okMeta["compacted"] != true || okMeta["before_tokens"] != 12000 || okMeta["after_tokens"] != 1500 || okMeta["summary"] != "Concise summary" {
		t.Fatalf("unexpected confirmed metadata: %#v", okMeta)
	}
	if _, hasReason := okMeta["reason"]; hasReason {
		t.Fatalf("confirmed result should not carry reason: %#v", okMeta)
	}

	failMeta := CompactionResultMetadata(CompactionResult{
		Compacted: false,
		Reason:    "no conversation history to compact",
	})
	if failMeta["compacted"] != false || failMeta["reason"] != "no conversation history to compact" {
		t.Fatalf("unexpected failed metadata: %#v", failMeta)
	}
	if _, hasBefore := failMeta["before_tokens"]; hasBefore {
		t.Fatalf("failed result should not carry before_tokens: %#v", failMeta)
	}
}

func TestSessionOccupancyTrackerLastCallAndConcurrency(t *testing.T) {
	tracker := NewSessionOccupancyTracker(200000, "model-default")

	// Multi-call turn: second call replaces first rather than summing.
	first := tracker.Record("sess-a", 1000, 200, "gpt-5")
	if first.OccupiedTokens != 1200 || first.ContextLimit != 200000 || first.Model != "gpt-5" || first.SessionID != "sess-a" {
		t.Fatalf("unexpected first occupancy: %+v", first)
	}
	second := tracker.Record("sess-a", 2400, 300, "")
	if second.OccupiedTokens != 2700 || second.Model != "model-default" {
		t.Fatalf("expected last-call occupancy 2700, got %+v", second)
	}

	// Reset after compaction updates occupancy and preserves known model.
	reset := tracker.Reset("sess-a", 450, "")
	if reset.OccupiedTokens != 450 || reset.Model != "model-default" || reset.ContextLimit != 200000 {
		t.Fatalf("unexpected reset occupancy: %+v", reset)
	}

	// Unknown context window omits context_limit.
	noLimit := NewSessionOccupancyTracker(0, "model-x")
	occ := noLimit.Record("sess-b", 500, 100, "")
	meta := ContextOccupancyMetadata(occ)
	if _, exists := meta["context_limit"]; exists {
		t.Fatalf("expected context_limit omitted when unknown, got %#v", meta)
	}
	if meta["session_id"] != "sess-b" || meta["occupied_tokens"] != 600 || meta["model"] != "model-x" {
		t.Fatalf("unexpected occupancy metadata: %#v", meta)
	}

	// Concurrent isolation across sessions.
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			sid := fmt.Sprintf("session-%d", id)
			tracker.Record(sid, id*100, 50, fmt.Sprintf("model-%d", id))
			got, ok := tracker.Get(sid)
			if !ok || got.SessionID != sid || got.OccupiedTokens != id*100+50 {
				t.Errorf("session %s mismatch: ok=%v got=%+v", sid, ok, got)
			}
		}(i)
	}
	wg.Wait()
}

func TestThinkingAndTurnPhaseContract(t *testing.T) {
	if ThinkingExtensionURI != "https://guild.dev/extensions/thinking/v1" {
		t.Fatalf("ThinkingExtensionURI = %q", ThinkingExtensionURI)
	}
	if ThinkingLabel != "guild.dev/thinking" {
		t.Fatalf("ThinkingLabel = %q", ThinkingLabel)
	}
	if TurnPhaseMetadataKey != "guild.dev/phase" ||
		TurnPhaseRecallingMemory != "recalling_memory" ||
		TurnPhaseWorking != "working" {
		t.Fatalf("unexpected phase constants: key=%q recall=%q work=%q",
			TurnPhaseMetadataKey, TurnPhaseRecallingMemory, TurnPhaseWorking)
	}
	meta := ThinkingPartMetadata("")
	if meta["kind"] != "thinking" {
		t.Fatalf("ThinkingPartMetadata(\"\") = %#v, want kind=thinking", meta)
	}
	summaryMeta := ThinkingPartMetadata("summary")
	if summaryMeta["kind"] != "summary" {
		t.Fatalf("ThinkingPartMetadata(\"summary\") = %#v, want kind=summary", summaryMeta)
	}
}
