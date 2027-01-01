package channels

import (
	"slices"
	"strings"
	"testing"
)

func TestSharedSwarmAddresses(t *testing.T) {
	members := []TaskSwarmMember{{ID: "1", Handle: "builder-1"}, {ID: "2", Handle: "reviewer-1"}, {ID: "3", Handle: "builder-10"}}
	for body, want := range map[string][]string{
		"ready":                               nil,
		"@builder-1 `@reviewer-1`":            nil,
		"check @builder-10":                   {"builder-10"},
		"@REVIEWER-1 @builder-10 @reviewer-1": {"reviewer-1", "builder-10"},
	} {
		if got := addressedHandles(body, "builder-1", members); !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", body, got, want)
		}
	}
}

func TestSharedHumanContext(t *testing.T) {
	members := []TaskSwarmMember{{ID: "1", Handle: "team-lead-1"}, {ID: "2", Handle: "team-builder-1"}}
	body := "lead why is this open?"
	if got := matchSwarmMembersInBody(body, members); len(got) != 0 {
		t.Fatalf("plain name routed: %v", got)
	}
	for _, prompt := range []string{
		taskHumanMessage(TaskComment{AuthorLabel: "Alice", Body: body}, "team-builder-1", members),
		directSwarmPrompt("team-builder-1", []string{"team-lead-1", "team-builder-1"}, "", []DirectPost{{Author: "Alice", Body: body}}, false),
	} {
		for _, want := range []string{"Alice (human)", "Audience: Everyone", "@team-builder-1", "@team-lead-1", "NO_REPLY", body} {
			if !strings.Contains(prompt, want) {
				t.Errorf("missing %s in %s", want, prompt)
			}
		}
	}
	if swarmReply(" `NO_REPLY` ") != "" || swarmReply("I saw NO_REPLY") != "I saw NO_REPLY" {
		t.Fatal("silence must be an exact response")
	}
}
