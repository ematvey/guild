package channels

import (
	"slices"
	"strings"
	"testing"
)

func TestSharedSwarmAddresses(t *testing.T) {
	peers := []SwarmPeer{{ID: "1", Handle: "builder-1"}, {ID: "2", Handle: "reviewer-1"}, {ID: "3", Handle: "builder-10"}}
	for body, want := range map[string][]string{
		"ready":                               nil,
		"@builder-1 `@reviewer-1`":            nil,
		"check @builder-10":                   {"builder-10"},
		"@REVIEWER-1 @builder-10 @reviewer-1": {"reviewer-1", "builder-10"},
	} {
		if got := addressedPeerHandles(body, "builder-1", peers); !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", body, got, want)
		}
	}
}

func TestSharedHumanContextAndTaskBridge(t *testing.T) {
	peers := []SwarmPeer{
		{ID: "1", Handle: "team-lead-1", Status: SwarmStatusIdle},
		{ID: "2", Handle: "team-builder-1", Status: SwarmStatusWorking},
	}
	body := "lead why is this open?"
	if got := addressedPeerHandles(body, "", peers); len(got) != 0 {
		t.Fatalf("plain name routed: %v", got)
	}
	task := &ChannelTask{
		ID:          "task-1",
		TaskKey:     "ENG-42",
		Title:       "Harden retry budget",
		Description: "Verify backoff behavior.",
		Status:      "in_progress",
	}
	prompt := buildSwarmPeerPrompt(
		"team-builder-1",
		peers,
		3,
		"Coordinate across peers.",
		"",
		"",
		&swarmTaskContext{Task: task, CanWrite: true},
		[]SwarmPost{{Author: "Alice", Body: body}},
		true,
	)
	for _, want := range []string{
		"Alice (human)",
		"Audience: Everyone",
		"@team-builder-1",
		"@team-lead-1",
		"+ 3 older idle peers",
		"ENG-42",
		"Harden retry budget",
		"Verify backoff behavior.",
		"Card rights: writable",
		"NO_REPLY",
		body,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("missing %q in:\n%s", want, prompt)
		}
	}
	roPrompt := buildSwarmPeerPrompt(
		"team-builder-1",
		peers,
		0,
		"",
		"",
		"",
		&swarmTaskContext{Task: task, CanWrite: false},
		nil,
		false,
	)
	if !strings.Contains(roPrompt, "Card rights: read-only") {
		t.Errorf("expected read-only card rights in:\n%s", roPrompt)
	}
	if swarmReply(" `NO_REPLY` ") != "" || swarmReply("I saw NO_REPLY") != "I saw NO_REPLY" {
		t.Fatal("silence must be an exact response")
	}
}

func TestSwarmPeerBaseHandles(t *testing.T) {
	tests := []struct {
		name      string
		slugs     []string
		swarmSlug string
		want      []string
	}{
		{
			name:      "strips shared template prefix across distinct roles",
			slugs:     []string{"eval-guild-lead", "eval-guild-operator", "eval-guild-verifier"},
			swarmSlug: "eval-guild-swarm",
			want:      []string{"lead", "operator", "verifier"},
		},
		{
			name:      "strips shared prefix against swarm slug for identical roles",
			slugs:     []string{"eval-guild-worker", "eval-guild-worker"},
			swarmSlug: "eval-guild-swarm",
			want:      []string{"worker", "worker"},
		},
		{
			name:      "preserves distinct prefixes when not shared",
			slugs:     []string{"alpha-lead", "beta-verifier"},
			swarmSlug: "mixed-swarm",
			want:      []string{"alpha-lead", "beta-verifier"},
		},
		{
			name:      "keeps single-segment slugs intact",
			slugs:     []string{"worker", "worker"},
			swarmSlug: "team-pair",
			want:      []string{"worker", "worker"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := swarmPeerBaseHandles(tc.slugs, tc.swarmSlug); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}
