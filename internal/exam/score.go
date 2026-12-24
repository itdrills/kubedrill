package exam

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"
)

// Settle is the simulated time that passes before grading, so that rollouts
// started in the last minute are finished (like the website).
const Settle = "40s"

// SetupPause is the simulated time after each setup command.
const SetupPause = "1m"

// TaskResult are the points of one task and the checks that count.
type TaskResult struct {
	Points int      `json:"points"`
	Passed []string `json:"passed"`
}

// Score turns fulfilled checks into points. Points of a check with keep
// need another fulfilled check: they were met from the start.
func Score(t *Task, passed map[string]bool) TaskResult {
	own := false
	for _, c := range t.Checks {
		if !c.Keep && passed[c.ID] {
			own = true
		}
	}
	r := TaskResult{Passed: []string{}}
	for _, c := range t.Checks {
		if passed[c.ID] && (own || !c.Keep) {
			r.Points += c.Points
			r.Passed = append(r.Passed, c.ID)
		}
	}
	return r
}

// Verdict of one check: "ok", "no", or "later" (met from the start, only
// counts together with own work – not a mistake).
func Verdict(t *Task, r TaskResult, id string) string {
	for _, p := range r.Passed {
		if p == id {
			return "ok"
		}
	}
	for _, c := range t.Checks {
		if c.ID == id && c.Keep && r.Points == 0 {
			return "later"
		}
	}
	return "no"
}

// AreaSummary are the points of one area.
type AreaSummary struct {
	Title  Text
	Points int
	Of     int
}

// Summary is the result of a round.
type Summary struct {
	Points  int
	Of      int
	Percent int
	Reached bool
	Areas   []AreaSummary
}

// Summarize adds up the results of the tasks of a round (same order).
func Summarize(e *Exam, tasks []string, results []TaskResult) Summary {
	var s Summary
	byArea := map[string]*AreaSummary{}
	for i, id := range tasks {
		t := e.Task(id)
		if t == nil {
			continue
		}
		pts := 0
		if i < len(results) {
			pts = results[i].Points
		}
		s.Points += pts
		s.Of += t.Total()
		a := byArea[t.Area]
		if a == nil {
			a = &AreaSummary{}
			byArea[t.Area] = a
		}
		a.Points += pts
		a.Of += t.Total()
	}
	if s.Of > 0 {
		// round down: 65.9 % is not 66 %
		s.Percent = 100 * s.Points / s.Of
	}
	s.Reached = s.Percent >= e.Target
	for _, a := range e.Areas {
		if x := byArea[a.ID]; x != nil && x.Of > 0 {
			x.Title = a.Title
			s.Areas = append(s.Areas, *x)
		}
	}
	return s
}

// Pick chooses the tasks of a round: "all", "short" (one task from each of
// four random areas, like the website), the id of an area, or a number of
// random tasks spread over the areas. The order of the package is kept.
func Pick(e *Exam, scope string, r *rand.Rand) ([]string, error) {
	if r == nil {
		r = rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 0)) //nolint:gosec // choosing practice tasks
	}
	of := func(area string) []string {
		var ids []string
		for _, t := range e.Tasks {
			if t.Area == area {
				ids = append(ids, t.ID)
			}
		}
		return ids
	}
	chosen := map[string]bool{}
	switch {
	case scope == "" || scope == "all":
		for _, t := range e.Tasks {
			chosen[t.ID] = true
		}
	case scope == "short":
		areas := make([]string, 0, len(e.Areas))
		for _, a := range e.Areas {
			areas = append(areas, a.ID)
		}
		for len(areas) > 4 {
			i := r.IntN(len(areas))
			areas = append(areas[:i], areas[i+1:]...)
		}
		for _, a := range areas {
			ids := of(a)
			chosen[ids[r.IntN(len(ids))]] = true
		}
	case e.Area(scope) != nil:
		for _, id := range of(scope) {
			chosen[id] = true
		}
	default:
		n, err := strconv.Atoi(scope)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("--tasks %q: use all, short, a number or an area (%s)", scope, areaIDs(e))
		}
		n = min(n, len(e.Tasks))
		// round robin over the areas in random order, a random task each
		pools := map[string][]string{}
		order := make([]string, 0, len(e.Areas))
		for _, a := range e.Areas {
			ids := of(a.ID)
			r.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
			pools[a.ID] = ids
			order = append(order, a.ID)
		}
		r.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		for len(chosen) < n {
			for _, a := range order {
				if len(chosen) < n && len(pools[a]) > 0 {
					chosen[pools[a][0]] = true
					pools[a] = pools[a][1:]
				}
			}
		}
	}
	var out []string
	for _, t := range e.Tasks {
		if chosen[t.ID] {
			out = append(out, t.ID)
		}
	}
	return out, nil
}

func areaIDs(e *Exam) string {
	s := ""
	for i, a := range e.Areas {
		if i > 0 {
			s += ", "
		}
		s += a.ID
	}
	return s
}

// Minutes is the time of a round: the sum of the minutes of its tasks.
func Minutes(e *Exam, tasks []string) int {
	n := 0
	for _, id := range tasks {
		if t := e.Task(id); t != nil {
			n += t.Minutes
		}
	}
	return n
}

// Round is a running or finished practice round. The simulator keeps it
// with the cluster state, so it survives a restart of the simulator.
type Round struct {
	Exam      string       `json:"exam"`
	Version   string       `json:"version"`
	Tasks     []string     `json:"tasks"`
	StartedAt time.Time    `json:"startedAt"`
	EndsAt    time.Time    `json:"endsAt"`
	Dir       string       `json:"dir"`
	Hints     []int        `json:"hints"`
	EndedAt   *time.Time   `json:"endedAt,omitempty"`
	Results   []TaskResult `json:"results,omitempty"`
}

// Left is the remaining time in whole seconds (rounded up), never negative.
func (r *Round) Left(now time.Time) time.Duration {
	d := r.EndsAt.Sub(now)
	if d <= 0 {
		return 0
	}
	return (d + time.Second - 1).Truncate(time.Second)
}

// Clock formats a duration as hh:mm:ss.
func Clock(d time.Duration) string {
	s := int(d.Round(time.Second).Seconds())
	return fmt.Sprintf("%02d:%02d:%02d", s/3600, s/60%60, s%60)
}
