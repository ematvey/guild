package restateexec

import (
	"testing"

	"guild.dev/server/pkg/agentloop"
)

func TestResolvePromptAudience(t *testing.T) {
	cases := []struct {
		name     string
		in       TurnInput
		settings TurnSettings
		want     agentloop.PromptAudience
	}{
		{
			name: "interactive user chat",
			in: TurnInput{
				SubmitRequest: SubmitRequest{Kind: "user_message"},
			},
			want: agentloop.AudienceUserChat,
		},
		{
			name: "subagent by subagent_id",
			in: TurnInput{
				SubmitRequest: SubmitRequest{SubagentID: "sub-1", Unattended: true},
			},
			want: agentloop.AudienceSubagent,
		},
		{
			name: "subagent by kind",
			in: TurnInput{
				SubmitRequest: SubmitRequest{Kind: "async_subagent", Unattended: true},
			},
			want: agentloop.AudienceSubagent,
		},
		{
			name: "headless channel mention with Unattended=true resolves to ChannelAgent",
			in: TurnInput{
				SubmitRequest: SubmitRequest{
					Kind:       "headless_run",
					Unattended: true,
					Metadata:   map[string]string{"source": "channel_mention"},
				},
			},
			want: agentloop.AudienceChannelAgent,
		},
		{
			name: "headless task swarm lead with Unattended=true resolves to ChannelAgent",
			in: TurnInput{
				SubmitRequest: SubmitRequest{
					Kind:       "headless_run",
					Unattended: true,
					Metadata:   map[string]string{"source": "task_swarm_lead"},
				},
			},
			want: agentloop.AudienceChannelAgent,
		},
		{
			name: "headless swarm worker with Unattended=true resolves to ChannelAgent",
			in: TurnInput{
				SubmitRequest: SubmitRequest{
					Kind:       "headless_run",
					Unattended: true,
					Metadata:   map[string]string{"source": "task_swarm"},
				},
			},
			want: agentloop.AudienceChannelAgent,
		},
		{
			name: "singleton coordinator with Unattended=true resolves to ChannelAgent",
			in: TurnInput{
				SubmitRequest: SubmitRequest{
					Kind:       "headless_run",
					Unattended: true,
					Metadata:   map[string]string{"source": "task_coordinator_feedback"},
				},
			},
			settings: TurnSettings{SessionMode: "singleton"},
			want:     agentloop.AudienceChannelAgent,
		},
		{
			name: "routine by RoutineID resolves to Routine even with headless_run kind",
			in: TurnInput{
				SubmitRequest: SubmitRequest{
					RoutineID:  "routine-1",
					Kind:       "headless_run",
					Unattended: true,
				},
			},
			want: agentloop.AudienceRoutine,
		},
		{
			name: "routine by Kind=routine resolves to Routine",
			in: TurnInput{
				SubmitRequest: SubmitRequest{
					Kind:       "routine",
					Unattended: true,
				},
			},
			want: agentloop.AudienceRoutine,
		},
		{
			name: "routine by metadata source=routine resolves to Routine",
			in: TurnInput{
				SubmitRequest: SubmitRequest{
					Kind:       "headless_run",
					Unattended: true,
					Metadata:   map[string]string{"source": "routine"},
				},
			},
			want: agentloop.AudienceRoutine,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolvePromptAudience(tc.in, tc.settings)
			if got != tc.want {
				t.Fatalf("ResolvePromptAudience = %q, want %q", got, tc.want)
			}
		})
	}
}
