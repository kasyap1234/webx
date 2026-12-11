// Package cron is a minimal 5-field cron parser — schedules fire on minute
// granularity, which is all server-side recurring crawls need. Supports:
// "*", "*/n", "n", "a-b", "a-b/n", comma lists, and names aren't supported
// (numbers only — keeps the grammar honest). Day matching follows Vixie
// cron: when both day-of-month and day-of-week are restricted, a day
// matches if EITHER does; otherwise both must match.
package cron

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule is a parsed 5-field cron expression (min hour dom mon dow).
type Schedule struct {
	min, hour, dom, mon, dow *field
	tz                       *time.Location
}

type field struct {
	vals map[int]bool
	star bool // spec began with "*" — unrestricted for Vixie's DOM/DOW rule
}

// Parse compiles a 5-field expression + optional IANA timezone.
func Parse(expr, tzname string) (*Schedule, error) {
	parts := strings.Fields(expr)
	if len(parts) != 5 {
		return nil, fmt.Errorf("cron: want 5 fields, got %d", len(parts))
	}
	ranges := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	s := &Schedule{tz: time.UTC}
	if tzname != "" {
		loc, err := time.LoadLocation(tzname)
		if err != nil {
			return nil, fmt.Errorf("cron: bad timezone %q", tzname)
		}
		s.tz = loc
	}
	var err error
	if s.min, err = parseField(parts[0], ranges[0]); err != nil {
		return nil, err
	}
	if s.hour, err = parseField(parts[1], ranges[1]); err != nil {
		return nil, err
	}
	if s.dom, err = parseField(parts[2], ranges[2]); err != nil {
		return nil, err
	}
	if s.mon, err = parseField(parts[3], ranges[3]); err != nil {
		return nil, err
	}
	if s.dow, err = parseField(parts[4], ranges[4]); err != nil {
		return nil, err
	}
	if s.dow.vals[7] { // 7 is Sunday, same as 0
		s.dow.vals[0] = true
		delete(s.dow.vals, 7)
	}
	return s, nil
}

func parseField(spec string, bounds [2]int) (*field, error) {
	f := &field{vals: map[int]bool{}, star: strings.HasPrefix(spec, "*")}
	for _, item := range strings.Split(spec, ",") {
		step := 1
		base := item
		if i := strings.Index(item, "/"); i >= 0 {
			base = item[:i]
			n, err := strconv.Atoi(item[i+1:])
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("cron: bad step in %q", item)
			}
			step = n
		}
		lo, hi := bounds[0], bounds[1]
		switch {
		case base == "*":
		case strings.Contains(base, "-"):
			ab := strings.SplitN(base, "-", 2)
			a, e1 := strconv.Atoi(ab[0])
			b, e2 := strconv.Atoi(ab[1])
			if e1 != nil || e2 != nil || a > b {
				return nil, fmt.Errorf("cron: bad range %q", base)
			}
			lo, hi = a, b
		default:
			v, err := strconv.Atoi(base)
			if err != nil {
				return nil, fmt.Errorf("cron: bad value %q", base)
			}
			lo, hi = v, v
		}
		for v := lo; v <= hi; v += step {
			if v < bounds[0] || v > bounds[1] {
				return nil, fmt.Errorf("cron: %d out of range %d-%d", v, bounds[0], bounds[1])
			}
			f.vals[v] = true
		}
	}
	return f, nil
}

// searchHorizon bounds Next: a pathological "0 0 29 2 *" still resolves
// (leap years are ≤8 years apart), "0 0 31 2 *" never does.
const searchHorizon = 8 * 366 * 24 * time.Hour

// Next returns the first time strictly after `from` matching the schedule,
// or the zero time if none exists within the search horizon (an impossible
// date such as Feb 31). It skips whole months/days/hours that cannot match
// instead of stepping minute by minute.
func (s *Schedule) Next(from time.Time) time.Time {
	t := from.In(s.tz).Truncate(time.Minute).Add(time.Minute)
	limit := t.Add(searchHorizon)
	for t.Before(limit) {
		switch {
		case !s.mon.vals[int(t.Month())]:
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, s.tz)
		case !s.dayMatches(t):
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, s.tz)
		case !s.hour.vals[t.Hour()]:
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, s.tz)
		case !s.min.vals[t.Minute()]:
			t = t.Add(time.Minute)
		default:
			return t
		}
	}
	return time.Time{}
}

// dayMatches applies Vixie's DOM/DOW rule.
func (s *Schedule) dayMatches(t time.Time) bool {
	dom, dow := s.dom.vals[t.Day()], s.dow.vals[int(t.Weekday())]
	if !s.dom.star && !s.dow.star {
		return dom || dow
	}
	return dom && dow
}
