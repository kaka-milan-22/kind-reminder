package cron

import (
	"fmt"
	"strings"
	"time"

	robfigcron "github.com/robfig/cron/v3"
)

var parser = robfigcron.NewParser(
	robfigcron.Minute |
		robfigcron.Hour |
		robfigcron.Dom |
		robfigcron.Month |
		robfigcron.Dow,
)

func Parse(expr string) (robfigcron.Schedule, error) {
	// robfig/cron v3.0.1 assumes a space and a nonempty schedule after
	// an optional timezone prefix. Reject incomplete input before parsing.
	if strings.HasPrefix(expr, "TZ=") || strings.HasPrefix(expr, "CRON_TZ=") {
		prefix, schedule, _ := strings.Cut(expr, " ")
		if strings.HasSuffix(prefix, "=") || strings.TrimSpace(schedule) == "" {
			return nil, fmt.Errorf("invalid cron expression: expected timezone and schedule")
		}
	}
	s, err := parser.Parse(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid cron expression: %w", err)
	}
	return s, nil
}

func NextRun(expr, tz string, from time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid timezone: %w", err)
	}
	s, err := Parse(expr)
	if err != nil {
		return time.Time{}, err
	}
	scheduledLocal := from.In(loc)
	nextLocal := s.Next(scheduledLocal)
	if nextLocal.IsZero() || !nextLocal.After(scheduledLocal) {
		return time.Time{}, fmt.Errorf("cron expression %q has no next occurrence after %s", expr, scheduledLocal)
	}
	return nextLocal.UTC(), nil
}

func NextRunAfter(expr, tz string, from, afterUTC time.Time) (time.Time, error) {
	// No-catchup: skip the entire outage, regardless of its duration.
	if afterUTC.After(from) {
		from = afterUTC
	}
	return NextRun(expr, tz, from)
}

func ValidateTimezone(tz string) error {
	_, err := time.LoadLocation(tz)
	if err != nil {
		return fmt.Errorf("invalid timezone: %w", err)
	}
	return nil
}
