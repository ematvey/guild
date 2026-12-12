package routines

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

const DefaultTimezone = "UTC"

var (
	cronParser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	reInterval = regexp.MustCompile(`^(?:every\s+)?(\d+)\s*(m|min|mins|minute|minutes|h|hr|hrs|hour|hours|d|day|days)$`)
)

// NormalizeSchedule validates a recurring cron expression (or interval sugar such as
// "every 15m", "2h", "1d") and returns its canonical 5-field cron expression.
func NormalizeSchedule(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errBadRequest("schedule must not be empty")
	}
	if m := reInterval.FindStringSubmatch(strings.ToLower(s)); m != nil {
		amount, err := strconv.Atoi(m[1])
		if err != nil || amount < 1 {
			return "", errBadRequest("interval must be at least 1 minute")
		}
		unit := m[2]
		switch {
		case strings.HasPrefix(unit, "m"):
			if amount > 59 {
				return "", errBadRequest("minute interval must be 1-59")
			}
			s = fmt.Sprintf("*/%d * * * *", amount)
		case strings.HasPrefix(unit, "h"):
			if amount > 23 {
				return "", errBadRequest("hour interval must be 1-23")
			}
			if amount == 1 {
				s = "0 * * * *"
			} else {
				s = fmt.Sprintf("0 */%d * * *", amount)
			}
		default:
			if amount > 1 {
				return "", errBadRequest("day interval must be 1")
			}
			s = "0 0 * * *"
		}
	}
	if len(strings.Fields(s)) != 5 {
		return "", errBadRequest("cron schedule must have five fields")
	}
	sched, err := cronParser.Parse(s)
	if err != nil {
		return "", errBadRequest("invalid cron schedule: " + err.Error())
	}
	if sched.Next(time.Now().UTC()).IsZero() {
		return "", errBadRequest("cron schedule has no future occurrence")
	}
	return s, nil
}

// ParseTimezone validates an IANA time zone name (defaulting to UTC when empty).
func ParseTimezone(raw string) (string, *time.Location, error) {
	tz := strings.TrimSpace(raw)
	if tz == "" {
		tz = DefaultTimezone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return "", nil, errBadRequest("invalid timezone: " + tz)
	}
	return tz, loc, nil
}

// NextFireTime computes the next scheduled UTC instant strictly after ref for a
// 5-field cron expression evaluated in timezone.
func NextFireTime(schedule, timezone string, ref time.Time) (time.Time, error) {
	sched, err := cronParser.Parse(schedule)
	if err != nil {
		return time.Time{}, errBadRequest("invalid cron schedule: " + err.Error())
	}
	_, loc, err := ParseTimezone(timezone)
	if err != nil {
		return time.Time{}, err
	}
	next := sched.Next(ref.In(loc))
	if next.IsZero() {
		return time.Time{}, errBadRequest("cron schedule has no future occurrence")
	}
	return next.UTC(), nil
}

// ScheduledOccurrenceKey builds the deterministic idempotency key for a scheduled fire instant.
func ScheduledOccurrenceKey(routineID string, scheduledFor time.Time) string {
	return routineID + ":" + scheduledFor.UTC().Truncate(time.Second).Format(time.RFC3339)
}

// ManualOccurrenceKey builds a unique occurrence key for a manual Run Now trigger.
func ManualOccurrenceKey(id string) string {
	return "manual:" + id
}
