package exam

import (
	"math/rand/v2"
	"strings"
	"testing"
	"time"
)

func TestScoreKeepNeedsOwnWork(t *testing.T) {
	task := &Task{Checks: []Check{{ID: "a", Points: 2}, {ID: "b", Points: 1, Keep: true}}}
	if r := Score(task, map[string]bool{"b": true}); r.Points != 0 || len(r.Passed) != 0 {
		t.Fatalf("keep alone: %+v", r)
	}
	if Verdict(task, Score(task, map[string]bool{"b": true}), "b") != "later" {
		t.Fatal("keep alone should be 'later'")
	}
	r := Score(task, map[string]bool{"a": true, "b": true})
	if r.Points != 3 || strings.Join(r.Passed, ",") != "a,b" || Verdict(task, r, "a") != "ok" {
		t.Fatalf("both: %+v", r)
	}
	if r := Score(task, map[string]bool{"a": true}); Verdict(task, r, "b") != "no" {
		t.Fatal("missing keep check after own work is a mistake")
	}
}

func TestSummarizeRoundsDown(t *testing.T) {
	e, err := Parse(encode(t, samplePackage()))
	if err != nil {
		t.Fatal(err)
	}
	// 4 of 6 points = 66.6 % → 66 %, target 66 reached
	s := Summarize(e, []string{"roll-back", "last-words"}, []TaskResult{{Points: 3}, {Points: 1}})
	if s.Points != 4 || s.Of != 6 || s.Percent != 66 || !s.Reached || len(s.Areas) != 2 {
		t.Fatalf("%+v", s)
	}
	s = Summarize(e, []string{"roll-back"}, []TaskResult{{Points: 1}})
	if s.Percent != 33 || s.Reached || len(s.Areas) != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestPick(t *testing.T) {
	p := samplePackage()
	areas := []any{}
	tasks := []any{}
	for _, a := range []string{"a", "b", "c", "d", "e"} {
		areas = append(areas, map[string]any{"id": a, "weight": 20, "title": map[string]any{"de": a, "en": a}})
		for _, n := range []string{"1", "2"} {
			tk := samplePackage()["tasks"].([]any)[0].(map[string]any)
			tk["id"], tk["area"] = a+n, a
			tasks = append(tasks, tk)
		}
	}
	p["areas"], p["tasks"] = areas, tasks
	e, err := Parse(encode(t, p))
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(1, 2))
	if got, _ := Pick(e, "all", r); len(got) != 10 {
		t.Fatalf("all: %v", got)
	}
	got, _ := Pick(e, "short", r)
	seen := map[byte]bool{}
	for _, id := range got {
		seen[id[0]] = true
	}
	if len(got) != 4 || len(seen) != 4 {
		t.Fatalf("short: one task from four areas, got %v", got)
	}
	if got, _ := Pick(e, "c", r); strings.Join(got, ",") != "c1,c2" {
		t.Fatalf("area: %v", got)
	}
	got, _ = Pick(e, "5", r)
	seen = map[byte]bool{}
	for _, id := range got {
		seen[id[0]] = true
	}
	if len(got) != 5 || len(seen) != 5 {
		t.Fatalf("5 tasks spread over the areas, got %v", got)
	}
	if got, _ := Pick(e, "99", r); len(got) != 10 {
		t.Fatalf("more than there are: %v", got)
	}
	for _, bad := range []string{"0", "-1", "nope"} {
		if _, err := Pick(e, bad, r); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if Minutes(e, []string{"a1", "b2"}) != 8 {
		t.Fatal("minutes")
	}
}

func TestRoundClock(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	r := &Round{EndsAt: now.Add(90*time.Minute + 500*time.Millisecond)}
	if got := Clock(r.Left(now)); got != "01:30:01" {
		t.Fatalf("left %s", got)
	}
	if r.Left(now.Add(3*time.Hour)) != 0 {
		t.Fatal("negative time left")
	}
}

func TestValueSemantics(t *testing.T) {
	if parseIntJS("50%") != 50 || parseIntJS(" -3x") != -3 || parseIntJS("%") == parseIntJS("%") {
		t.Fatal("parseInt")
	}
	if stripZeros("02") != "2" || stripZeros("00") != "0" || stripZeros("0") != "0" || stripZeros("0*") != "0*" || stripZeros("007a") != "7a" || stripZeros("000/") != "0/" {
		t.Fatal("leading zeros")
	}
	if cron(of("15 02 * * *")) != "15 2 * * *" {
		t.Fatal("cron")
	}
	if mebibytes(of("2Gi")) != 2048 || mebibytes(of("1024Mi")) != 1024 || mebibytes(of(float64(1048576))) != 1 || mebibytes(undefined) == mebibytes(undefined) {
		t.Fatal("mebibytes")
	}
	if millicores(of("0.5")) != 500 || millicores(of("250m")) != 250 {
		t.Fatal("millicores")
	}
	if !strictEq(undefined, undefined) || strictEq(of(nil), undefined) || strictEq(of(map[string]any{}), of(map[string]any{})) {
		t.Fatal("strict equality")
	}
	if of([]any{"a", nil, 1.0}).String() != "a,,1" || undefined.String() != "undefined" {
		t.Fatal("String()")
	}
	if numberJS(of("8080")) != 8080 || numberJS(of("http")) == numberJS(of("http")) {
		t.Fatal("Number()")
	}
	if trimSlashJS("/var/lib/etcd/") != "/var/lib/etcd" || trimSlashJS("/") != "/" {
		t.Fatal("trailing slash")
	}
}
