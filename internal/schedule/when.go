package schedule

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrPastTime reports a valid relative-day time (such as "today 08:00") that
// resolves to an instant at or before now.
var ErrPastTime = errors.New("time is not after now")

// ParseWhen parses a command-line time relative to now in loc:
//
//	CLOCK                  next occurrence after now (today if ahead, else tomorrow)
//	today CLOCK            today; returns ErrPastTime if not after now
//	tomorrow CLOCK         next calendar day
//	WEEKDAY CLOCK          nearest occurrence on that weekday strictly after now
//
// Input is trimmed and matched case-insensitively with a single ASCII space
// between day and clock. Wall-clock times resolve through ResolveWall.
func ParseWhen(text string, now time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.UTC
	}
	trimmed := strings.ToLower(strings.TrimSpace(text))
	if trimmed == "" {
		return time.Time{}, fmt.Errorf("empty time")
	}
	local := now.In(loc)
	y, m, d := local.Date()

	first, second, hasSpace := strings.Cut(trimmed, " ")
	if !hasSpace {
		hour, minute, err := parseClock(first)
		if err != nil {
			return time.Time{}, err
		}
		candidate := ResolveWall(time.Date(y, m, d, hour, minute, 0, 0, time.UTC), loc)
		if !candidate.After(now) {
			candidate = ResolveWall(time.Date(y, m, d+1, hour, minute, 0, 0, time.UTC), loc)
		}
		return candidate, nil
	}

	hour, minute, err := parseClock(second)
	if err != nil {
		return time.Time{}, err
	}
	switch first {
	case "today":
		candidate := ResolveWall(time.Date(y, m, d, hour, minute, 0, 0, time.UTC), loc)
		if !candidate.After(now) {
			return time.Time{}, fmt.Errorf("%q %w", text, ErrPastTime)
		}
		return candidate, nil
	case "tomorrow":
		return ResolveWall(time.Date(y, m, d+1, hour, minute, 0, 0, time.UTC), loc), nil
	default:
		target := -1
		for i, name := range dayNames {
			if first == name || first == name[:3] {
				target = i
				break
			}
		}
		if target < 0 {
			return time.Time{}, fmt.Errorf("unknown day %q", first)
		}
		offset := (target - int(local.Weekday()) + 7) % 7
		candidate := ResolveWall(time.Date(y, m, d+offset, hour, minute, 0, 0, time.UTC), loc)
		if !candidate.After(now) {
			candidate = ResolveWall(time.Date(y, m, d+offset+7, hour, minute, 0, 0, time.UTC), loc)
		}
		return candidate, nil
	}
}
