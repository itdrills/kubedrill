package sim

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cronSpec is a parsed cron expression: one bit set per field.
type cronSpec struct {
	minute, hour, dom, month, dow uint64
	domStar, dowStar              bool
	every                         time.Duration // @every
}

var cronMacros = map[string]string{
	"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *", "@weekly": "0 0 * * 0",
	"@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *",
}

// parseCron parses a schedule; error texts follow github.com/robfig/cron,
// which the API server uses for validation.
func parseCron(s string) (*cronSpec, error) {
	if strings.HasPrefix(s, "@") {
		if d, ok := strings.CutPrefix(s, "@every "); ok {
			every, err := time.ParseDuration(d)
			if err != nil {
				return nil, fmt.Errorf("failed to parse duration %s: %w", s, err)
			}
			return &cronSpec{every: max(every, time.Second)}, nil
		}
		m, ok := cronMacros[s]
		if !ok {
			return nil, fmt.Errorf("unrecognized descriptor: %s", s)
		}
		s = m
	}
	f := strings.Fields(s)
	if len(f) != 5 {
		return nil, fmt.Errorf("expected exactly 5 fields, found %d: %v", len(f), f)
	}
	c := &cronSpec{domStar: strings.HasPrefix(f[2], "*") || f[2] == "?", dowStar: strings.HasPrefix(f[4], "*") || f[4] == "?"}
	months := map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
	days := map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}
	for i, d := range []struct {
		out      *uint64
		min, max int
		names    map[string]int
	}{{&c.minute, 0, 59, nil}, {&c.hour, 0, 23, nil}, {&c.dom, 1, 31, nil}, {&c.month, 1, 12, months}, {&c.dow, 0, 6, days}} {
		for _, part := range strings.Split(f[i], ",") {
			bits, err := cronRange(part, d.min, d.max, d.names)
			if err != nil {
				return nil, err
			}
			*d.out |= bits
		}
	}
	return c, nil
}

func cronRange(expr string, lo, hi int, names map[string]int) (uint64, error) {
	num := func(s string) (int, error) {
		if n, ok := names[strings.ToLower(s)]; ok {
			return n, nil
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			return 0, fmt.Errorf("failed to parse int from %s: %w", s, err)
		}
		if n < 0 {
			return 0, fmt.Errorf("negative number (%d) not allowed: %s", n, s)
		}
		return n, nil
	}
	rng, stepStr, hasStep := strings.Cut(expr, "/")
	from, to, step := lo, hi, 1
	if rng != "*" && rng != "?" {
		a, b, isRange := strings.Cut(rng, "-")
		var err error
		if from, err = num(a); err != nil {
			return 0, err
		}
		to = from
		if isRange {
			if to, err = num(b); err != nil {
				return 0, err
			}
		} else if hasStep {
			to = hi
		}
	}
	if hasStep {
		var err error
		if step, err = num(stepStr); err != nil {
			return 0, err
		}
		if step == 0 {
			return 0, fmt.Errorf("step of range should be a positive number: %s", expr)
		}
	}
	switch {
	case from < lo:
		return 0, fmt.Errorf("beginning of range (%d) below minimum (%d): %s", from, lo, expr)
	case to > hi:
		return 0, fmt.Errorf("end of range (%d) above maximum (%d): %s", to, hi, expr)
	case from > to:
		return 0, fmt.Errorf("beginning of range (%d) beyond end of range (%d): %s", from, to, expr)
	}
	var bits uint64
	for i := from; i <= to; i += step {
		bits |= 1 << uint(i)
	}
	return bits, nil
}

func (c *cronSpec) matches(t time.Time) bool {
	has := func(bits uint64, n int) bool { return bits&(1<<uint(n)) != 0 }
	if !has(c.minute, t.Minute()) || !has(c.hour, t.Hour()) || !has(c.month, int(t.Month())) {
		return false
	}
	dom, dow := has(c.dom, t.Day()), has(c.dow, int(t.Weekday()))
	if c.domStar || c.dowStar {
		return dom && dow
	}
	return dom || dow
}

// last returns the most recent schedule time in (since, now].
func (c *cronSpec) last(since, now time.Time) (time.Time, bool) {
	if c.every > 0 {
		n := now.Sub(since) / c.every
		return since.Add(n * c.every), n > 0
	}
	// A cluster that was seeded with an old CronJob looks back far enough for
	// yearly schedules.
	limit := now.AddDate(-1, 0, -1)
	for t := now.Truncate(time.Minute); t.After(since) && t.After(limit); t = t.Add(-time.Minute) {
		if c.matches(t) {
			return t, true
		}
	}
	return time.Time{}, false
}
