package httpapi

import (
	"encoding/json"
	"testing"

	"guild.dev/server/pkg/routines"
)

func TestRoutineListPreservesExplicitProfile(t *testing.T) {
	profileID := "018f0b7c-0000-7000-8000-000000000091"
	for _, id := range []*string{&profileID, nil} {
		raw, err := json.Marshal(toWireRoutine(routines.Routine{ProfileID: id}))
		if err != nil {
			t.Fatal(err)
		}
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		got, present := row["profile_id"]
		if id == nil && present || id != nil && got != profileID {
			t.Fatalf("profile_id = %v, want explicit profile only when selected", got)
		}
	}
}
