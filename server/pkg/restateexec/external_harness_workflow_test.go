package restateexec

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"guild.dev/server/pkg/agentloop"
)

func TestBuildExternalHarnessPromptSystemPromptInjection(t *testing.T) {
	const sysPrompt = "You are Research Coordinator. Always route work to the right board and swarm."
	const userPrompt = "Investigate GPU memory regression on branch main."

	t.Run("injects system instructions on new session", func(t *testing.T) {
		got := buildExternalHarnessPrompt(userPrompt, sysPrompt, "")
		wantPrefix := "<system_instructions>\n" + sysPrompt + "\n</system_instructions>\n\n" + userPrompt
		require.True(t, strings.HasPrefix(got, wantPrefix), "expected prompt to start with system instructions + user text, got:\n%s", got)
		require.Contains(t, got, externalHarnessNoSubagentsGuardrail)
		require.True(t, strings.HasSuffix(got, externalHarnessNoSubagentsGuardrail))
	})

	t.Run("does not duplicate system instructions when resuming session", func(t *testing.T) {
		got := buildExternalHarnessPrompt(userPrompt, sysPrompt, "acp-session-123")
		require.NotContains(t, got, "<system_instructions>")
		require.NotContains(t, got, sysPrompt)
		require.True(t, strings.HasPrefix(got, userPrompt))
		require.Contains(t, got, externalHarnessNoSubagentsGuardrail)
	})

	t.Run("omits system instructions block when system prompt is blank", func(t *testing.T) {
		got := buildExternalHarnessPrompt(userPrompt, "   \n\t  ", "")
		require.NotContains(t, got, "<system_instructions>")
		require.True(t, strings.HasPrefix(got, userPrompt))
		require.Contains(t, got, externalHarnessNoSubagentsGuardrail)
	})

	t.Run("handles empty user text with system prompt on new session", func(t *testing.T) {
		got := buildExternalHarnessPrompt("   ", sysPrompt, "")
		wantPrefix := "<system_instructions>\n" + sysPrompt + "\n</system_instructions>"
		require.True(t, strings.HasPrefix(got, wantPrefix))
		require.Contains(t, got, externalHarnessNoSubagentsGuardrail)
	})
}

type stubExternalHarnessBridge struct {
	result ExternalHarnessResult
	err    error
	gotReq ExternalHarnessRequest
}

func (s *stubExternalHarnessBridge) RunExternalHarness(_ context.Context, req ExternalHarnessRequest) (ExternalHarnessResult, error) {
	s.gotReq = req
	return s.result, s.err
}

func (s *stubExternalHarnessBridge) RunExternalHarnessStream(_ context.Context, req ExternalHarnessRequest, onChunk func(agentloop.LiveChunk)) (ExternalHarnessResult, error) {
	s.gotReq = req
	if onChunk != nil && s.result.Text != "" {
		onChunk(agentloop.LiveChunk{Kind: agentloop.LiveDelta, Content: s.result.Text})
	}
	return s.result, s.err
}

type spyExternalHarnessTelemetry struct {
	spyTraceTelemetry
	steps []ExternalHarnessTrace
}

func (s *spyExternalHarnessTelemetry) ExternalHarnessStepEnded(_ context.Context, trace ExternalHarnessTrace) {
	s.steps = append(s.steps, trace)
}

func TestExecuteExternalHarnessStepEmitsLangfuseTrace(t *testing.T) {
	const sysPrompt = "You are Ops Lead. Always verify cluster status."
	const userPrompt = "Check node disk pressure."
	fullPrompt := buildExternalHarnessPrompt(userPrompt, sysPrompt, "")

	bridge := &stubExternalHarnessBridge{
		result: ExternalHarnessResult{
			MachineID: "machine-gpu-1",
			SessionID: "acp-sess-42",
			Model:     "gemini-2.5-pro",
			Text:      "All nodes are healthy.",
			Thinking:  "Checking df output across nodes.",
			Usage: agentloop.Usage{
				InputTokens:  1200,
				OutputTokens: 340,
				CachedTokens: 200,
				Model:        "gemini-2.5-pro",
			},
			ToolCalls: []ExternalHarnessToolRecord{
				{
					CallID:    "tc-1",
					Name:      "bash",
					Arguments: `{"cmd":"df -h"}`,
					Content:   "/dev/nvme0n1 42% used",
					IsError:   false,
				},
				{
					CallID:    "",
					Kind:      "read_file",
					Arguments: `{"path":"/var/log/syslog"}`,
					Content:   "permission denied",
					IsError:   true,
				},
			},
		},
	}

	profileID := "prof-ext-1"
	in := TurnInput{
		SubmitRequest: SubmitRequest{
			MessageID:   "turn-ext-1",
			OrgID:       "org-1",
			UserID:      "user-1",
			ChatID:      "chat-ext-1",
			Text:        userPrompt,
			ProfileID:   &profileID,
			ProfileSlug: "ops-lead",
		},
		Number: 1,
	}
	settings := TurnSettings{
		ProfileID:          profileID,
		ProfileSlug:        "ops-lead",
		RuntimeKind:        "external_harness",
		ExternalHarness:    "agy",
		Model:              "gemini-2.5-flash",
		SystemPrompt:       sysPrompt,
		PricePerMTokInUSD:  1.0,
		PricePerMTokOutUSD: 2.0,
	}
	req := ExternalHarnessRequest{
		OrgID:     in.OrgID,
		UserID:    in.UserID,
		ChatID:    in.ChatID,
		TurnID:    in.MessageID,
		ProfileID: profileID,
		Harness:   settings.ExternalHarness,
		Model:     settings.Model,
		Prompt:    fullPrompt,
	}

	t.Run("emits ExternalHarnessTrace to ExternalHarnessTraceObserver", func(t *testing.T) {
		spy := &spyExternalHarnessTelemetry{}
		wf := &TurnWorkflow{
			deps: Deps{
				ExternalHarness: bridge,
				Telemetry:       spy,
			},
		}

		res, err := wf.executeExternalHarnessStep(context.Background(), in, settings, 1, req, sysPrompt)
		require.NoError(t, err)
		require.Equal(t, "All nodes are healthy.", res.Text)
		require.Len(t, spy.steps, 1)

		tr := spy.steps[0]
		require.Equal(t, "external_harness:agy", tr.Provider)
		require.Equal(t, "agy", tr.Harness)
		require.Equal(t, "gemini-2.5-pro", tr.Model)
		require.Equal(t, "gemini-2.5-pro", tr.ResponseModel)
		require.Equal(t, fullPrompt, tr.Prompt)
		require.Contains(t, tr.Prompt, "<system_instructions>\n"+sysPrompt+"\n</system_instructions>")
		require.Contains(t, tr.Prompt, externalHarnessNoSubagentsGuardrail)
		require.Equal(t, sysPrompt, tr.SystemPrompt)
		require.Equal(t, "All nodes are healthy.", tr.ResponseText)
		require.Equal(t, "Checking df output across nodes.", tr.Thinking)
		require.Equal(t, int64(1200), tr.Usage.InputTokens)
		require.Equal(t, int64(340), tr.Usage.OutputTokens)
		require.Equal(t, int64(200), tr.Usage.CachedTokens)
		require.InDelta(t, 0.00188, tr.CostUSD, 1e-9)
		require.Equal(t, in.ChatID, tr.Turn.ChatID)
		require.Equal(t, in.MessageID, tr.Turn.MessageID)
		require.Equal(t, in.OrgID, tr.Turn.OrgID)
		require.NotNil(t, tr.Turn.ProfileID)
		require.Equal(t, profileID, *tr.Turn.ProfileID)
		require.False(t, tr.StartedAt.IsZero())
		require.False(t, tr.FinishedAt.IsZero())
		require.False(t, tr.FinishedAt.Before(tr.StartedAt))
		require.False(t, tr.Failed)

		require.Len(t, tr.ToolCalls, 2)
		require.Equal(t, "tc-1", tr.ToolCalls[0].CallID)
		require.Equal(t, "bash", tr.ToolCalls[0].Name)
		require.Equal(t, `{"cmd":"df -h"}`, tr.ToolCalls[0].Arguments)
		require.Equal(t, "/dev/nvme0n1 42% used", tr.ToolCalls[0].Content)
		require.False(t, tr.ToolCalls[0].IsError)

		require.Equal(t, "acp-tc-1-1", tr.ToolCalls[1].CallID)
		require.Equal(t, "read_file", tr.ToolCalls[1].Name)
		require.Equal(t, "permission denied", tr.ToolCalls[1].Content)
		require.True(t, tr.ToolCalls[1].IsError)
	})

	t.Run("falls back to req.Model and TraceObserver when ExternalHarnessTraceObserver is absent", func(t *testing.T) {
		piBridge := &stubExternalHarnessBridge{
			result: ExternalHarnessResult{
				MachineID: "machine-gpu-2",
				SessionID: "acp-sess-99",
				Model:     "",
				Text:      "Done via pi.",
				ToolCalls: []ExternalHarnessToolRecord{
					{
						CallID:    "pi-tc-1",
						Name:      "exec",
						Arguments: `{"cmd":"uptime"}`,
						Content:   "up 10 days",
						IsError:   false,
					},
				},
			},
		}
		piSettings := settings
		piSettings.ExternalHarness = "pi"
		piSettings.Model = "claude-sonnet-4"
		piReq := req
		piReq.Harness = "pi"
		piReq.Model = "claude-sonnet-4"

		spy := &spyTraceTelemetry{}
		wf := &TurnWorkflow{
			deps: Deps{
				ExternalHarness: piBridge,
				Telemetry:       spy,
			},
		}

		_, err := wf.executeExternalHarnessStep(context.Background(), in, piSettings, 1, piReq, sysPrompt)
		require.NoError(t, err)
		require.Len(t, spy.models, 1)
		require.Equal(t, "claude-sonnet-4", spy.models[0].Model)
		require.Equal(t, "Done via pi.", spy.models[0].ResponseText)
		require.Equal(t, sysPrompt, spy.models[0].SystemPrompt)
		require.Len(t, spy.models[0].RequestMessages, 1)
		require.Equal(t, fullPrompt, spy.models[0].RequestMessages[0].Text)
		require.Len(t, spy.models[0].ToolCalls, 1)
		require.Equal(t, "exec", spy.models[0].ToolCalls[0].Name)

		require.Len(t, spy.tools, 1)
		require.Equal(t, "external_harness:pi", spy.tools[0].Executor)
		require.Equal(t, "exec", spy.tools[0].Call.Name)
		require.Equal(t, "up 10 days", spy.tools[0].Output.Content)
		require.False(t, spy.tools[0].Output.IsError)
	})
}
