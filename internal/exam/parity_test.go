package exam

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// fixtureFile is the shared test data of the Go and the TypeScript graders:
// what kubectl answered (and which files there were) after a test case of
// grade.test.ts / grade-cka.test.ts, and what the TypeScript grader decided.
// The cases were recorded on the KubeDrill WebAssembly module, so they
// include the sample solutions, the typical mistakes and "nothing done".
type fixtureFile struct {
	Format string `json:"format"`
	Exam   string `json:"exam"`
	Source string `json:"source"`
	Cases  []struct {
		Name     string          `json:"name"`
		Task     string          `json:"task"`
		Results  []Result        `json:"results"`
		Files    Files           `json:"files"`
		Expected map[string]bool `json:"expected"`
	} `json:"cases"`
}

func loadFixtures(t *testing.T, exam string) *fixtureFile {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "fixtures", exam+".json.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var fx fixtureFile
	dec := json.NewDecoder(zr)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fx); err != nil {
		t.Fatal(err)
	}
	if fx.Format != "kubedrill-exam-fixtures/v1" || fx.Exam != exam || len(fx.Cases) == 0 {
		t.Fatalf("unexpected fixture header %q %q (%d cases)", fx.Format, fx.Exam, len(fx.Cases))
	}
	return &fx
}

// TestParityWithTypeScript makes sure that the Go graders decide every check
// point exactly like the TypeScript graders of the website.
func TestParityWithTypeScript(t *testing.T) {
	for _, exam := range []string{"ckad", "cka"} {
		fx := loadFixtures(t, exam)
		tasks := map[string]int{}
		compared, fulfilled := 0, 0
		for _, c := range fx.Cases {
			tasks[c.Task]++
			g, ok := GraderFor(exam, c.Task)
			if !ok {
				t.Errorf("%s: no grader for task %s", exam, c.Task)
				continue
			}
			if len(c.Results) != len(g.Commands) {
				t.Errorf("%s: %d results for %d commands", c.Name, len(c.Results), len(g.Commands))
				continue
			}
			for name := range c.Files {
				if !contains(g.Reads, name) {
					t.Errorf("%s: fixture has file %q, but the grader does not read it", c.Name, name)
				}
			}
			got := g.Check(c.Results, c.Files)
			ids := make([]string, 0, len(got))
			for id := range got {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			for id := range c.Expected {
				if _, ok := got[id]; !ok {
					t.Errorf("%s: check %q missing in Go", c.Name, id)
				}
			}
			for _, id := range ids {
				compared++
				if c.Expected[id] {
					fulfilled++
				}
				if got[id] != c.Expected[id] {
					t.Errorf("%s: check %q: Go %v, TypeScript %v", c.Name, id, got[id], c.Expected[id])
				}
			}
		}
		t.Logf("%s: %d cases, %d check points compared (%d fulfilled)", exam, len(fx.Cases), compared, fulfilled)
		// every task of the exam has cases
		if len(tasks) != len(graders[exam]) {
			t.Errorf("%s: fixtures cover %d tasks, Go has %d graders", exam, len(tasks), len(graders[exam]))
		}
	}
}
