package routines

import (
	"testing"
	"time"
)

func TestScheduleRejectsImpossibleCron(t *testing.T) {
	impossible := []string{
		"0 0 31 2 *",
		"0 0 30 2 *",
		"0 0 31 4 *",
	}
	ref := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, expr := range impossible {
		if _, err := NormalizeSchedule(expr); err == nil {
			t.Errorf("NormalizeSchedule(%q) succeeded, expected error for impossible schedule", expr)
		}
		if next, err := NextFireTime(expr, "UTC", ref); err == nil {
			t.Errorf("NextFireTime(%q) returned %v, expected error for impossible schedule", expr, next)
		}
	}

	valid := "0 9 * * 1-5"
	if norm, err := NormalizeSchedule(valid); err != nil || norm != valid {
		t.Fatalf("NormalizeSchedule(%q) = (%q, %v), want (%q, nil)", valid, norm, err, valid)
	}
	next, err := NextFireTime(valid, "UTC", ref)
	if err != nil || next.IsZero() {
		t.Fatalf("NextFireTime(%q) = (%v, %v), want non-zero next fire time", valid, next, err)
	}
}
