package main

import (
	"context"
	"encoding/json"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	configv1 "github.com/kagent-dev/kagent/go/api/gen/kagent/config/v1"
)

func TestPrimeDynamicTurnInstructionsAcrossAPIs(t *testing.T) {
	tests := []struct {
		name             string
		api              string
		body             string
		turnInstructions string
		wantSystem       string
		wantUser         string
	}{
		{
			name:             "openai-completions replaces placeholder",
			api:              "openai-completions",
			body:             `{"messages":[{"role":"system","content":"Header.\n\n{{GUILD_INSTRUCTIONS}}\n\nFooter."},{"role":"user","content":"Hello"}]}`,
			turnInstructions: "Project AGENTS.md guidance",
			wantSystem:       "Header.\n\nProject AGENTS.md guidance\n\nFooter.",
			wantUser:         "Hello",
		},
		{
			name:             "openai-completions strips placeholder when absent",
			api:              "openai-completions",
			body:             `{"messages":[{"role":"system","content":"Header.\n\n{{GUILD_INSTRUCTIONS}}\n\nFooter."},{"role":"user","content":"Hello"}]}`,
			turnInstructions: "",
			wantSystem:       "Header.\n\nFooter.",
			wantUser:         "Hello",
		},
		{
			name:             "openai-completions appends when placeholder absent",
			api:              "openai-completions",
			body:             `{"messages":[{"role":"system","content":"Base"},{"role":"user","content":"Hello"}]}`,
			turnInstructions: "Turn rule",
			wantSystem:       "Base\n\nTurn rule",
			wantUser:         "Hello",
		},
		{
			name:             "openai-responses replaces placeholder",
			api:              "openai-responses",
			body:             `{"instructions":"Intro\n\n{{GUILD_INSTRUCTIONS}}","input":"Member prompt"}`,
			turnInstructions: "Skill instructions",
			wantSystem:       "Intro\n\nSkill instructions",
			wantUser:         "Member prompt",
		},
		{
			name:             "openai-responses strips placeholder when empty",
			api:              "openai-responses",
			body:             `{"instructions":"Intro\n\n{{GUILD_INSTRUCTIONS}}","input":"Member prompt"}`,
			turnInstructions: "",
			wantSystem:       "Intro",
			wantUser:         "Member prompt",
		},
		{
			name:             "anthropic-messages replaces placeholder in block",
			api:              "anthropic-messages",
			body:             `{"system":[{"type":"text","text":"Base\n\n{{GUILD_INSTRUCTIONS}}"}],"messages":[{"role":"user","content":"Ask"}]}`,
			turnInstructions: "Anthropic turn rule",
			wantSystem:       "Base\n\nAnthropic turn rule",
			wantUser:         "Ask",
		},
		{
			name:             "anthropic-messages appends block when placeholder absent",
			api:              "anthropic-messages",
			body:             `{"system":[{"type":"text","text":"Base"}],"messages":[{"role":"user","content":"Ask"}]}`,
			turnInstructions: "Extra turn rule",
			wantSystem:       "Extra turn rule",
			wantUser:         "Ask",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rewritten, changed := applyModelSystemInstructions([]byte(tc.body), tc.api, tc.turnInstructions, "")
			if !changed {
				t.Fatal("expected request to be rewritten")
			}
			if strings.Contains(string(rewritten), GuildInstructionsPlaceholder) {
				t.Fatalf("raw placeholder leaked into rewritten body: %s", string(rewritten))
			}
			var doc map[string]json.RawMessage
			if err := json.Unmarshal(rewritten, &doc); err != nil {
				t.Fatalf("unmarshal rewritten: %v", err)
			}
			switch tc.api {
			case "openai-completions":
				var msgs []map[string]string
				if err := json.Unmarshal(doc["messages"], &msgs); err != nil {
					t.Fatal(err)
				}
				if msgs[0]["content"] != tc.wantSystem {
					t.Fatalf("system = %q, want %q", msgs[0]["content"], tc.wantSystem)
				}
				if msgs[1]["content"] != tc.wantUser {
					t.Fatalf("user message mutated: %q", msgs[1]["content"])
				}
			case "openai-responses":
				var inst, input string
				_ = json.Unmarshal(doc["instructions"], &inst)
				_ = json.Unmarshal(doc["input"], &input)
				if inst != tc.wantSystem {
					t.Fatalf("instructions = %q, want %q", inst, tc.wantSystem)
				}
				if input != tc.wantUser {
					t.Fatalf("input mutated: %q", input)
				}
			case "anthropic-messages":
				var blocks []map[string]string
				if err := json.Unmarshal(doc["system"], &blocks); err != nil {
					t.Fatal(err)
				}
				found := false
				for _, b := range blocks {
					if b["text"] == tc.wantSystem {
						found = true
					}
				}
				if !found {
					t.Fatalf("system blocks %+v missing %q", blocks, tc.wantSystem)
				}
			}
		})
	}
}

func TestPrimeExtractTurnInstructionsShapes(t *testing.T) {
	if got, ok := extractTurnInstructions(map[string]any{TurnInstructionsExtensionURI: "Direct string"}); !ok || got != "Direct string" {
		t.Fatalf("string shape = (%q, %v)", got, ok)
	}
	if got, ok := extractTurnInstructions(map[string]any{TurnInstructionsExtensionURI: map[string]any{"instructions": "Object form"}}); !ok || got != "Object form" {
		t.Fatalf("object shape = (%q, %v)", got, ok)
	}
	if got, ok := extractTurnInstructions(nil); ok || got != "" {
		t.Fatalf("nil metadata = (%q, %v)", got, ok)
	}
}

func TestPrimeTranslatePlaceholderHandling(t *testing.T) {
	dir := t.TempDir()
	compiled := &configv1.ADKConfig{
		Agent: &configv1.ADKAgentConfig{
			Instruction: "Base.\n\n{{GUILD_INSTRUCTIONS}}\n\nTail.",
			Model: &configv1.ADKModelConfig{
				Model: "fixture-model",
				Provider: &configv1.ADKModelConfig_Openai{Openai: &configv1.ADKOpenAI{
					BaseUrl: "http://llm.test/v1",
				}},
			},
		},
	}

	withoutProxy, err := translate(compiled, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(withoutProxy.append[0], GuildInstructionsPlaceholder) {
		t.Fatalf("placeholder leaked when proxy is nil: %q", withoutProxy.append[0])
	}

	proxy := &modelContextProxy{address: "http://127.0.0.1:9999"}
	withProxy, err := translate(compiled, dir, proxy)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(withProxy.append[0], GuildInstructionsPlaceholder) {
		t.Fatalf("expected placeholder preserved for proxy per-turn substitution, got %q", withProxy.append[0])
	}
}

func TestPrimeExtractProviderUsageAndOccupancyProxy(t *testing.T) {
	t.Run("openai-completions streaming", func(t *testing.T) {
		stream := "data: {\"model\":\"gpt-5\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
			"data: {\"model\":\"gpt-5\",\"choices\":[],\"usage\":{\"prompt_tokens\":1200,\"completion_tokens\":300}}\n\n" +
			"data: [DONE]\n\n"
		in, out, model, ok := extractProviderUsage("openai-completions", []byte(stream))
		if !ok || in != 1200 || out != 300 || model != "gpt-5" {
			t.Fatalf("got (%d, %d, %q, %v)", in, out, model, ok)
		}
	})

	t.Run("openai-responses streaming", func(t *testing.T) {
		stream := "event: response.completed\n" +
			"data: {\"type\":\"response.completed\",\"response\":{\"model\":\"o4-fixture\",\"usage\":{\"input_tokens\":2100,\"output_tokens\":400}}}\n\n"
		in, out, model, ok := extractProviderUsage("openai-responses", []byte(stream))
		if !ok || in != 2100 || out != 400 || model != "o4-fixture" {
			t.Fatalf("got (%d, %d, %q, %v)", in, out, model, ok)
		}
	})

	t.Run("anthropic-messages streaming", func(t *testing.T) {
		stream := "event: message_start\n" +
			"data: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-fixture\",\"usage\":{\"input_tokens\":800,\"cache_read_input_tokens\":200,\"output_tokens\":10}}}\n\n" +
			"event: message_delta\n" +
			"data: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":150}}\n\n"
		in, out, model, ok := extractProviderUsage("anthropic-messages", []byte(stream))
		if !ok || in != 1000 || out != 150 || model != "claude-fixture" {
			t.Fatalf("got (%d, %d, %q, %v)", in, out, model, ok)
		}
	})

	t.Run("proxy records last call occupancy not cumulative when capture disabled", func(t *testing.T) {
		callNum := 0
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			callNum++
			w.Header().Set("Content-Type", "application/json")
			if callNum == 1 {
				_, _ = io.WriteString(w, `{"model":"gpt-5-fixture","choices":[{"message":{"role":"assistant","content":"step1"}}],"usage":{"prompt_tokens":1000,"completion_tokens":200}}`)
				return
			}
			_, _ = io.WriteString(w, `{"model":"gpt-5-fixture","choices":[{"message":{"role":"assistant","content":"step2"}}],"usage":{"prompt_tokens":2500,"completion_tokens":350}}`)
		}))
		defer upstream.Close()

		proxy, err := startModelContextProxy(upstream.URL, "openai-completions", 0)
		if err != nil {
			t.Fatal(err)
		}
		turn := &modelTurn{turnInstructions: "Turn rule"}
		proxy.turn.Store(turn)

		for range 2 {
			req, _ := http.NewRequest(http.MethodPost, proxy.address+"/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}

		in, out, occupied, model, ok := turn.latestUsage()
		if !ok || in != 2500 || out != 350 || occupied != 2850 || model != "gpt-5-fixture" {
			t.Fatalf("latestUsage = (%d, %d, %d, %q, %v), want (2500, 350, 2850, gpt-5-fixture, true)", in, out, occupied, model, ok)
		}
	})
}

func TestPrimeConfiguredContextWindow(t *testing.T) {
	t.Setenv("GUILD_MODEL_CONTEXT_WINDOW", "")
	t.Setenv("PRIME_CONTEXT_WINDOW", "")
	if got := configuredContextWindow(); got != 0 {
		t.Fatalf("unset window = %d, want 0", got)
	}
	t.Setenv("PRIME_CONTEXT_WINDOW", "128000")
	if got := configuredContextWindow(); got != 128000 {
		t.Fatalf("PRIME_CONTEXT_WINDOW = %d, want 128000", got)
	}
	t.Setenv("GUILD_MODEL_CONTEXT_WINDOW", "200000")
	if got := configuredContextWindow(); got != 200000 {
		t.Fatalf("GUILD_MODEL_CONTEXT_WINDOW = %d, want 200000", got)
	}
}

func TestPrimeEvaluateCompaction(t *testing.T) {
	confirmed := evaluatePrimeCompaction(a2a.TaskStateCompleted, "Context compacted: 12,400 -> 1,800 tokens.", nil, 12000, 0, 0, nil)
	if !confirmed.Compacted || confirmed.BeforeTokens != 12400 || confirmed.AfterTokens != 1800 {
		t.Fatalf("expected confirmed compaction with parsed tokens, got %+v", confirmed)
	}

	nothing := evaluatePrimeCompaction(a2a.TaskStateCompleted, "Nothing to compact yet.", nil, 500, 0, 0, nil)
	if nothing.Compacted || nothing.Reason == "" {
		t.Fatalf("expected compacted=false for nothing to compact, got %+v", nothing)
	}

	unconfirmed := evaluatePrimeCompaction(a2a.TaskStateCompleted, "Sure, I can help with that!", nil, 500, 0, 0, nil)
	if unconfirmed.Compacted || unconfirmed.Reason == "" {
		t.Fatalf("expected compacted=false for unconfirmed generic reply, got %+v", unconfirmed)
	}

	failed := evaluatePrimeCompaction(a2a.TaskStateFailed, "", nil, 500, 0, 0, nil)
	if failed.Compacted || failed.Reason == "" {
		t.Fatalf("expected compacted=false for failed task, got %+v", failed)
	}
}

type mockPrimeBackend struct {
	replyText    string
	receivedText string
}

func (m *mockPrimeBackend) Execute(_ context.Context, ec *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		m.receivedText = messagePlainText(ec.Message)
		if !yield(a2a.NewSubmittedTask(ec, ec.Message), nil) {
			return
		}
		art := a2a.NewArtifactEvent(ec, a2a.NewTextPart(m.replyText))
		art.LastChunk = true
		if !yield(art, nil) {
			return
		}
		_ = yield(a2a.NewStatusUpdateEvent(ec, a2a.TaskStateCompleted, nil), nil)
	}
}

func (m *mockPrimeBackend) Cancel(context.Context, *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(func(a2a.Event, error) bool) {}
}

func TestPrimeExecutorManualCompactionForwardingAndReset(t *testing.T) {
	backend := &mockPrimeBackend{replyText: "Session compacted: 9000 -> 1200 tokens"}
	handler := a2asrv.NewHandler(backend)
	srv := httptest.NewServer(a2asrv.NewJSONRPCHandler(handler))
	defer srv.Close()

	tracker := newPrimeOccupancyTracker(200000, "fixture-model")
	tracker.record("sess-prime-1", 9000, "fixture-model")

	exec := &primeExecutor{
		url:               srv.URL,
		token:             "local-token",
		logger:            slog.New(slog.DiscardHandler),
		compactionCommand: "/compact",
		occupancy:         tracker,
	}

	// Valid /compact command forwards unchanged and emits confirmed metadata + reset occupancy.
	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("/compact"))
	msg.Metadata = map[string]any{ManualCompactionExtensionURI: map[string]any{"command": "/compact"}}
	var terminal *a2a.TaskStatusUpdateEvent
	for ev, err := range exec.Execute(t.Context(), &a2asrv.ExecutorContext{
		TaskID:    "task-c1",
		ContextID: "sess-prime-1",
		Message:   msg,
	}) {
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if st, ok := ev.(*a2a.TaskStatusUpdateEvent); ok && st.Status.State.Terminal() {
			terminal = st
		}
	}
	if backend.receivedText != "/compact" {
		t.Fatalf("backend received %q, want /compact", backend.receivedText)
	}
	if terminal == nil {
		t.Fatal("missing terminal status update")
	}
	resMeta, _ := terminal.Metadata[ManualCompactionExtensionURI].(map[string]any)
	if resMeta["compacted"] != true || resMeta["before_tokens"] != 9000 || resMeta["after_tokens"] != 1200 {
		t.Fatalf("unexpected compaction metadata: %#v", resMeta)
	}
	occMeta, _ := terminal.Metadata[ContextOccupancyExtensionURI].(map[string]any)
	if occMeta["session_id"] != "sess-prime-1" || occMeta["occupied_tokens"] != 1200 || occMeta["context_limit"] != 200000 {
		t.Fatalf("unexpected post-compaction occupancy: %#v", occMeta)
	}

	// Mismatched command returns compacted=false without forwarding to backend.
	backend.receivedText = ""
	badMsg := a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("/bogus"))
	badMsg.Metadata = map[string]any{ManualCompactionExtensionURI: map[string]any{"command": "/bogus"}}
	var badTerminal *a2a.TaskStatusUpdateEvent
	for ev, err := range exec.Execute(t.Context(), &a2asrv.ExecutorContext{
		TaskID:    "task-c2",
		ContextID: "sess-prime-1",
		Message:   badMsg,
	}) {
		if err != nil {
			t.Fatalf("Execute error: %v", err)
		}
		if st, ok := ev.(*a2a.TaskStatusUpdateEvent); ok && st.Status.State.Terminal() {
			badTerminal = st
		}
	}
	if backend.receivedText != "" {
		t.Fatalf("rejected command should not have been forwarded, got %q", backend.receivedText)
	}
	badRes, _ := badTerminal.Metadata[ManualCompactionExtensionURI].(map[string]any)
	if badRes["compacted"] != false || badRes["reason"] == "" {
		t.Fatalf("expected compacted=false on mismatch, got %#v", badRes)
	}
}

func TestPrimeDoesNotAdvertiseThinkingExtension(t *testing.T) {
	for _, hasProxy := range []bool{false, true} {
		for _, ext := range primeGuildExtensions(hasProxy) {
			if ext.URI == "https://guild.dev/extensions/thinking/v1" {
				t.Fatalf("prime harness must not advertise thinking extension (hasProxy=%v)", hasProxy)
			}
		}
	}
}
