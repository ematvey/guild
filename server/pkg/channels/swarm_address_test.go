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
