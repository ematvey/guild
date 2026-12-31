package acp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestHelperFakeThoughtACPAgent is invoked as a subprocess by manager tests when
// GO_WANT_FAKE_THOUGHT_ACP_AGENT=1 is set in the environment.
func TestHelperFakeThoughtACPAgent(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_THOUGHT_ACP_AGENT") != "1" {
		return
	}
	runFakeThoughtACPAgent()
	os.Exit(0)
}

func fakeThoughtCommandFactory(t *testing.T, initialThought string, advertisedLevels []string) CommandFactory {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return func(harness string) (CommandSpec, error) {
		return CommandSpec{
			Binary: exe,
			Args:   []string{"-test.run=^TestHelperFakeThoughtACPAgent$"},
			Env: []string{
				"GO_WANT_FAKE_THOUGHT_ACP_AGENT=1",
				"FAKE_HARNESS=" + harness,
				"FAKE_INITIAL_THOUGHT=" + initialThought,
				"FAKE_THOUGHT_OPTIONS=" + strings.Join(advertisedLevels, ","),
			},
		}, nil
	}
}

func runFakeThoughtACPAgent() {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	enc := json.NewEncoder(os.Stdout)
	var writeMu sync.Mutex
	send := func(v any) {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = enc.Encode(v)
	}

	currentThought := os.Getenv("FAKE_INITIAL_THOUGHT")
	if currentThought == "" {
		currentThought = "high"
	}
	var thoughtOptions []ConfigOptionValue
	for _, raw := range strings.Split(os.Getenv("FAKE_THOUGHT_OPTIONS"), ",") {
		v := strings.TrimSpace(raw)
		if v != "" {
			thoughtOptions = append(thoughtOptions, ConfigOptionValue{Value: v})
		}
	}

	sessionID := "acp-thought-sess-001"
	setConfigCalls := 0

	thoughtConfigID := os.Getenv("FAKE_THOUGHT_CONFIG_ID")
	if thoughtConfigID == "" {
		thoughtConfigID = "thought_level"
	}
	buildConfigOptions := func() []ConfigOption {
		return []ConfigOption{
			{ID: "model", Category: "model", CurrentValue: "default-model", Options: []ConfigOptionValue{{Value: "default-model"}}},
			{ID: thoughtConfigID, Category: "thought_level", CurrentValue: currentThought, Options: thoughtOptions},
		}
	}

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg rpcMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		switch msg.Method {
		case "initialize":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "fake-thought-acp", "version": "1.0"},
					"agentCapabilities": map[string]any{
						"loadSession": true,
					},
				},
			})

		case "session/new":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"sessionId":     sessionID,
					"configOptions": buildConfigOptions(),
				},
			})

		case "session/load":
			if os.Getenv("FAKE_LOAD_FAIL") == "1" {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"error": map[string]any{
						"code":    -32001,
						"message": "session not found",
					},
				})
				continue
			}
			var p SessionLoadParams
			_ = json.Unmarshal(msg.Params, &p)
			sessionID = p.SessionID
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"sessionId":     p.SessionID,
					"configOptions": buildConfigOptions(),
				},
			})

		case "session/set_config_option":
			var p SetConfigOptionParams
			_ = json.Unmarshal(msg.Params, &p)
			if p.ConfigID != "model" && p.ConfigID != "mode" && p.ConfigID != thoughtConfigID {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"error":   map[string]any{"code": -32602, "message": "unknown config option: " + p.ConfigID},
				})
				continue
			}
			setConfigCalls++
			if p.ConfigID == thoughtConfigID {
				currentThought = p.Value
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"configOptions": buildConfigOptions(),
				},
			})

		case "session/prompt":
			if errMsg := os.Getenv("FAKE_PROMPT_ERROR"); errMsg != "" {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"error": map[string]any{
						"code":    -32000,
						"message": errMsg,
					},
				})
				continue
			}
			replyText := fmt.Sprintf("thought=%s|setCalls=%d", currentThought, setConfigCalls)
			if os.Getenv("FAKE_ECHO_PROMPT") == "1" {
				var p struct {
					Prompt []ContentBlock `json:"prompt"`
				}
				_ = json.Unmarshal(msg.Params, &p)
				if len(p.Prompt) > 0 {
					replyText = fmt.Sprintf("blocks=%d|%s", len(p.Prompt), p.Prompt[0].Text)
					if len(p.Prompt) > 1 {
						replyText += fmt.Sprintf("|extra=%s:%s", p.Prompt[1].Type, p.Prompt[1].MimeType)
					}
				}
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": sessionID,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content": map[string]any{
							"type": "text",
							"text": replyText,
						},
					},
				},
			})
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
		}
	}
}

func TestAgyDefaultThoughtLevelMedium(t *testing.T) {
	t.Run("defaults high to medium when unset on agy", func(t *testing.T) {
		mgr := NewSessionManager(fakeThoughtCommandFactory(t, "high", []string{"low", "medium", "high", "xhigh"}))
		defer mgr.CloseAll()

		res, err := mgr.Run(t.Context(), RunOptions{
			ChatID:  "chat-agy-default-high",
			Harness: "agy",
			Prompt:  "ping",
		}, nil, nil)
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Options.ThoughtLevel != "medium" {
			t.Fatalf("expected Options.ThoughtLevel = %q, got %q", "medium", res.Options.ThoughtLevel)
		}
		if res.Text != "thought=medium|setCalls=1" {
			t.Fatalf("expected thought=medium|setCalls=1, got %q", res.Text)
		}
	})

	t.Run("defaults xhigh to medium when unset on agy", func(t *testing.T) {
		mgr := NewSessionManager(fakeThoughtCommandFactory(t, "xhigh", []string{"low", "medium", "high", "xhigh"}))
		defer mgr.CloseAll()

		res, err := mgr.Run(t.Context(), RunOptions{
			ChatID:          "chat-agy-default-xhigh",
			Harness:         "agy",
			ResumeSessionID: "acp-resumed-xhigh",
			Prompt:          "ping",
		}, nil, nil)
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Options.ThoughtLevel != "medium" {
			t.Fatalf("expected Options.ThoughtLevel = %q, got %q", "medium", res.Options.ThoughtLevel)
		}
		if res.Text != "thought=medium|setCalls=1" {
			t.Fatalf("expected thought=medium|setCalls=1, got %q", res.Text)
		}
	})

	t.Run("respects explicit high override on agy", func(t *testing.T) {
		mgr := NewSessionManager(fakeThoughtCommandFactory(t, "high", []string{"low", "medium", "high", "xhigh"}))
		defer mgr.CloseAll()

		res, err := mgr.Run(t.Context(), RunOptions{
			ChatID:       "chat-agy-explicit-high",
			Harness:      "agy",
			ThoughtLevel: "high",
			Prompt:       "ping",
		}, nil, nil)
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Options.ThoughtLevel != "high" {
			t.Fatalf("expected Options.ThoughtLevel = %q, got %q", "high", res.Options.ThoughtLevel)
		}
		if res.Text != "thought=high|setCalls=0" {
			t.Fatalf("expected thought=high|setCalls=0, got %q", res.Text)
		}
	})

	t.Run("respects explicit low override on agy", func(t *testing.T) {
		mgr := NewSessionManager(fakeThoughtCommandFactory(t, "high", []string{"low", "medium", "high"}))
		defer mgr.CloseAll()

		res, err := mgr.Run(t.Context(), RunOptions{
			ChatID:       "chat-agy-explicit-low",
			Harness:      "agy",
			ThoughtLevel: "low",
			Prompt:       "ping",
		}, nil, nil)
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Options.ThoughtLevel != "low" {
			t.Fatalf("expected Options.ThoughtLevel = %q, got %q", "low", res.Options.ThoughtLevel)
		}
		if res.Text != "thought=low|setCalls=1" {
			t.Fatalf("expected thought=low|setCalls=1, got %q", res.Text)
		}
	})

	t.Run("does not set medium if not advertised", func(t *testing.T) {
		mgr := NewSessionManager(fakeThoughtCommandFactory(t, "high", []string{"low", "high"}))
		defer mgr.CloseAll()

		res, err := mgr.Run(t.Context(), RunOptions{
			ChatID:  "chat-agy-no-medium",
			Harness: "agy",
			Prompt:  "ping",
		}, nil, nil)
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Options.ThoughtLevel != "high" {
			t.Fatalf("expected Options.ThoughtLevel = %q, got %q", "high", res.Options.ThoughtLevel)
		}
		if res.Text != "thought=high|setCalls=0" {
			t.Fatalf("expected thought=high|setCalls=0, got %q", res.Text)
		}
	})

	t.Run("does not override non-agy harness", func(t *testing.T) {
		mgr := NewSessionManager(fakeThoughtCommandFactory(t, "high", []string{"low", "medium", "high"}))
		defer mgr.CloseAll()

		res, err := mgr.Run(t.Context(), RunOptions{
			ChatID:  "chat-claude-high",
			Harness: "claude",
			Prompt:  "ping",
		}, nil, nil)
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if res.Options.ThoughtLevel != "high" {
			t.Fatalf("expected Options.ThoughtLevel = %q, got %q", "high", res.Options.ThoughtLevel)
		}
		if res.Text != "thought=high|setCalls=0" {
			t.Fatalf("expected thought=high|setCalls=0, got %q", res.Text)
		}
	})
}

func TestResolveAgentCommandAgyOmitsProcessPerSession(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", binDir)

	agyBin := filepath.Join(binDir, "agy")
	if err := os.WriteFile(agyBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	spec, err := ResolveAgentCommand("agy")
	if err != nil {
		t.Fatalf("ResolveAgentCommand(agy): %v", err)
	}
	if !slices.Equal(spec.Args, []string{"acp"}) {
		t.Fatalf("expected agy args [acp], got %v", spec.Args)
	}
	if slices.Contains(spec.Args, "--process-per-session") {
		t.Fatalf("agy args must not include --process-per-session: %v", spec.Args)
	}
	if !slices.Contains(spec.Env, "AGY_DISABLE_SUBAGENTS=1") {
		t.Fatalf("agy env missing AGY_DISABLE_SUBAGENTS=1: %v", spec.Env)
	}
}

func TestSessionManager_PropagatesPromptProviderError(t *testing.T) {
	t.Setenv("FAKE_PROMPT_ERROR", "upstream provider rejected request")
	mgr := NewSessionManager(fakeThoughtCommandFactory(t, "medium", []string{"medium"}))
	defer mgr.CloseAll()

	res, err := mgr.Run(t.Context(), RunOptions{
		ChatID:  "chat-provider-err",
		Harness: "claude",
		Prompt:  "hello",
	}, nil, nil)
	if err == nil {
		t.Fatalf("expected provider error from Run, got nil (result=%+v)", res)
	}
	if !strings.Contains(err.Error(), "upstream provider rejected request") {
		t.Fatalf("expected error to mention provider failure, got %v", err)
	}
	if res.Interrupted {
		t.Fatalf("provider error must not be classified as Interrupted=true (stop_reason=%q)", res.StopReason)
	}
}

func TestSessionManager_UsesFallbackPromptWhenResumeFails(t *testing.T) {
	t.Setenv("FAKE_LOAD_FAIL", "1")
	t.Setenv("FAKE_ECHO_PROMPT", "1")
	mgr := NewSessionManager(fakeThoughtCommandFactory(t, "medium", []string{"medium"}))
	defer mgr.CloseAll()

	res, err := mgr.Run(t.Context(), RunOptions{
		ChatID:          "chat-resume-fallback",
		Harness:         "claude",
		ResumeSessionID: "stale-session-id",
		Prompt:          "short follow-up",
		FallbackPrompt:  "<system_instructions>be thorough</system_instructions>\n\nshort follow-up",
	}, nil, nil)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !strings.Contains(res.Text, "<system_instructions>be thorough</system_instructions>") {
		t.Fatalf("expected FallbackPrompt to be sent when session/load failed, got %q", res.Text)
	}
}

func TestSessionManager_UsesAdvertisedReasoningEffortConfigID(t *testing.T) {
	t.Setenv("FAKE_THOUGHT_CONFIG_ID", "reasoning_effort")
	mgr := NewSessionManager(fakeThoughtCommandFactory(t, "low", []string{"low", "medium", "high"}))
	defer mgr.CloseAll()

	res, err := mgr.Run(t.Context(), RunOptions{
		ChatID:       "chat-reasoning-effort",
		Harness:      "codex",
		ThoughtLevel: "high",
		Prompt:       "ping",
	}, nil, nil)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Options.ThoughtLevel != "high" {
		t.Fatalf("expected ThoughtLevel=high via advertised reasoning_effort ID, got %q", res.Options.ThoughtLevel)
	}
	if res.Text != "thought=high|setCalls=1" {
		t.Fatalf("expected thought=high|setCalls=1, got %q", res.Text)
	}
}

func TestSessionManager_ForwardsAttachmentContentBlocks(t *testing.T) {
	t.Setenv("FAKE_ECHO_PROMPT", "1")
	mgr := NewSessionManager(fakeThoughtCommandFactory(t, "medium", []string{"medium"}))
	defer mgr.CloseAll()

	res, err := mgr.Run(t.Context(), RunOptions{
		ChatID:  "chat-attachments",
		Harness: "claude",
		Prompt:  "analyze this screenshot",
		Attachments: []ContentBlock{
			{Type: "image", MimeType: "image/png", Data: "iVBORw0KGgo="},
		},
	}, nil, nil)
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !strings.Contains(res.Text, "blocks=2|analyze this screenshot|extra=image:image/png") {
		t.Fatalf("expected attachment content block to be forwarded, got %q", res.Text)
	}
}
