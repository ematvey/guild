package channels

import (
	"slices"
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

func TestHumanSwarmOpeningName(t *testing.T) {
	members := []TaskSwarmMember{{ID: "1", Handle: "team-lead-1"}, {ID: "2", Handle: "team-builder-1"}, {ID: "3", Handle: "team-builder-2"}}
	for body, want := range map[string]string{"lead why is this open?": "1", "Lead, check": "1", "builder-2: check": "3", "builder check": "", "hello swarm": "", "ask the lead": "", "lead ask @team-builder-1": "2"} {
		got := humanSwarmTargets(body, members)
		if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || got[0].ID != want) {
			t.Errorf("%s: %v", body, got)
		}
	}
}
